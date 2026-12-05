// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

//go:build test

// Package tagenrichment is a Tier-B integration harness: it wires the real agent
// tagging pipeline (workloadmeta -> tagger -> aggregator/serializer -> forwarder)
// in-process and asserts the metrics (and their tags) that reach an in-process
// fakeintake, exactly as the Kubernetes containers E2E suite asserts them, but
// without a cluster, a VM or a container runtime.
//
// Only the two cluster boundaries are faked:
//   - workloadmeta is seeded directly (the "store-seeded" variant from the design
//     doc), standing in for the kubelet/apiserver collectors;
//   - the Datadog intake is the in-process fakeintake.
//
// Everything between them - the tagger's tag building, the aggregator, the
// serializer and the real forwarder - is production code.
package tagenrichment

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/fx"

	demultiplexerimpl "github.com/DataDog/datadog-agent/comp/aggregator/demultiplexer/impl"
	config "github.com/DataDog/datadog-agent/comp/core/config"
	"github.com/DataDog/datadog-agent/comp/core/hostname/hostnameimpl"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	secrets "github.com/DataDog/datadog-agent/comp/core/secrets/def"
	secretsmock "github.com/DataDog/datadog-agent/comp/core/secrets/mock"
	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	taggerfx "github.com/DataDog/datadog-agent/comp/core/tagger/fx"
	taggertypes "github.com/DataDog/datadog-agent/comp/core/tagger/types"
	telemetrymock "github.com/DataDog/datadog-agent/comp/core/telemetry/mock"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	workloadmetafxmock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/fx-mock"
	workloadmetamock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/mock"
	filterlistfx "github.com/DataDog/datadog-agent/comp/filterlist/fx-mock"
	defaultforwarderdef "github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/def"
	defaultforwarderfx "github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/fx"
	eventplatformmock "github.com/DataDog/datadog-agent/comp/forwarder/eventplatform/mock"
	orchestratormock "github.com/DataDog/datadog-agent/comp/forwarder/orchestrator/mock"
	haagentmock "github.com/DataDog/datadog-agent/comp/haagent/mock"
	metricscompressionfx "github.com/DataDog/datadog-agent/comp/serializer/metricscompression/fx"
	"github.com/DataDog/datadog-agent/pkg/aggregator"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
	fakeintakeclient "github.com/DataDog/datadog-agent/test/fakeintake/client"
	fakeintakeserver "github.com/DataDog/datadog-agent/test/fakeintake/server"
)

// hostName is the hostname reported by the harness; kept stable so tests can
// filter on it if needed.
const hostName = "tagenrichment-host"

// Harness owns the in-process pipeline and the fakeintake it feeds.
type Harness struct {
	t      testing.TB
	wlm    workloadmetamock.Mock
	tagger tagger.Component
	demux  aggregator.Demultiplexer
	intake *fakeintakeclient.Client
}

type pipelineDeps struct {
	fx.In

	WLM    workloadmetamock.Mock
	Tagger tagger.Component
	Demux  aggregator.Demultiplexer
}

// NewHarness starts an in-process fakeintake, points a real forwarder at it, and
// wires the real workloadmeta/tagger/aggregator pipeline through fx. Everything
// is torn down via t.Cleanup.
//
// configOverrides are applied on top of the baseline config BEFORE the pipeline
// is built, so they exercise config that components read at construction time
// (tagger label/annotation-as-tags and cardinality, forwarder endpoints, ...).
// To compare two settings, build two harnesses.
func NewHarness(t testing.TB, configOverrides ...map[string]interface{}) *Harness {
	t.Helper()

	ready := make(chan bool, 1)
	fi := fakeintakeserver.NewServer(
		fakeintakeserver.WithAddress("127.0.0.1:0"),
		fakeintakeserver.WithReadyChannel(ready),
	)
	fi.Start()
	require.True(t, <-ready, "fakeintake server did not become ready")
	t.Cleanup(func() { _ = fi.Stop() })

	cfg := configmock.New(t)
	cfg.SetInTest("dd_url", fi.URL())
	cfg.SetInTest("api_key", "00000000000000000000000000000000")
	cfg.SetInTest("hostname", hostName)
	// Keep the test fast and deterministic: no retries piling up, no telemetry.
	cfg.SetInTest("forwarder_num_workers", 1)
	cfg.SetInTest("forwarder_backoff_max", 1)
	for _, overrides := range configOverrides {
		for k, v := range overrides {
			cfg.SetInTest(k, v)
		}
	}

	deps := fxutil.Test[pipelineDeps](t,
		fx.Provide(func() config.Component { return cfg }),
		fx.Provide(func() log.Component { return logmock.New(t) }),
		fx.Provide(func() secrets.Component { return secretsmock.New(t) }),
		telemetrymock.Module(),
		hostnameimpl.MockModule(),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
		taggerfx.Module(),
		defaultforwarderfx.Module(defaultforwarderdef.NewParams()),
		orchestratormock.MockModule(),
		eventplatformmock.MockModule(),
		haagentmock.Module(),
		metricscompressionfx.Module(),
		filterlistfx.MockModule(),
		demultiplexerimpl.Module(demultiplexerimpl.Params{}),
	)

	return &Harness{
		t:      t,
		wlm:    deps.WLM,
		tagger: deps.Tagger,
		demux:  deps.Demux,
		intake: fakeintakeclient.NewClient(fi.URL()),
	}
}

// Seed pushes a workloadmeta entity into the store, standing in for what a
// kubelet/apiserver collector would produce.
func (h *Harness) Seed(entities ...workloadmeta.Entity) {
	h.t.Helper()
	for _, e := range entities {
		h.wlm.Set(e)
	}
}

// Tagger exposes the real tagger so tests can inspect what it built.
func (h *Harness) Tagger() tagger.Component {
	return h.tagger
}

// Intake returns a client of the in-process fakeintake.
func (h *Harness) Intake() *fakeintakeclient.Client {
	return h.intake
}

// WaitForTags blocks until the tagger has built at least one tag for the entity,
// i.e. workloadmeta has been processed. Returns the tags at high cardinality.
func (h *Harness) WaitForTags(entityID taggertypes.EntityID) []string {
	h.t.Helper()
	var tags []string
	require.Eventuallyf(h.t, func() bool {
		var err error
		tags, err = h.tagger.Tag(entityID, taggertypes.HighCardinality)
		return err == nil && len(tags) > 0
	}, 10*time.Second, 50*time.Millisecond, "tagger never produced tags for %s", entityID)
	return tags
}

// EmitGauge reproduces what a core check does (processor.go: tagger.Tag(entity)
// -> sender.Gauge(..., tags)): it tags the metric with the real tagger output for
// the given entity and submits it through the real sender. Call Flush (directly
// or via the assertion helpers) to push it down the serializer/forwarder to
// fakeintake. It uses HighCardinality, like a check that requested every tag.
func (h *Harness) EmitGauge(metric string, value float64, entityID taggertypes.EntityID) {
	h.EmitGaugeWithCardinality(metric, value, entityID, taggertypes.HighCardinality)
}

// EmitGaugeWithCardinality is like EmitGauge but lets the caller choose the
// cardinality the tagger is queried at. Pass taggertypes.ChecksConfigCardinality
// to exercise the `checks_tag_cardinality` config exactly as a real check does.
func (h *Harness) EmitGaugeWithCardinality(metric string, value float64, entityID taggertypes.EntityID, card taggertypes.TagCardinality) {
	h.t.Helper()

	tags, err := h.tagger.Tag(entityID, card)
	require.NoErrorf(h.t, err, "tagger.Tag(%s) failed", entityID)

	sender, err := h.demux.GetDefaultSender()
	require.NoError(h.t, err, "GetDefaultSender failed")

	sender.Gauge(metric, value, "", tags)
	sender.Commit()
}

// Flush forces the aggregator to serialize and the forwarder to deliver. It is
// safe to call repeatedly; committed samples that have not yet been aggregated
// when an earlier flush ran are picked up by the next one.
func (h *Harness) Flush() {
	// start, waitForSerializer, forceFlushAll
	h.demux.ForceFlushToSerializer(time.Now(), true, true)
}
