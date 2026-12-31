// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package serializer

import (
	cryptorand "crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	telemetryimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl"
	forwarder "github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/impl"
	"github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/transaction"
	metricscompressionimpl "github.com/DataDog/datadog-agent/comp/serializer/metricscompression/impl"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/serializer/marshaler"
	"github.com/DataDog/datadog-agent/pkg/serializer/sizeguard"
	"github.com/DataDog/datadog-agent/pkg/serializer/split"
	"github.com/DataDog/datadog-agent/pkg/util/compression"
)

const guardTestType = marshaler.MetadataPayloadTypeClusterCheck

// guardPayload is a typed payload with a {group: [entries]} section and an optional blob.
type guardPayload struct {
	Section map[string][]string `json:"section"`
	Blob    string              `json:"blob,omitempty"`
}

func (p *guardPayload) MarshalJSON() ([]byte, error) {
	type alias guardPayload
	return json.Marshal((*alias)(p))
}

func (p *guardPayload) PayloadType() marshaler.MetadataPayloadType { return guardTestType }

// splitGuardPayload implements sizeguard.Splitter.
type splitGuardPayload struct{ guardPayload }

func (p *splitGuardPayload) Split(target, maxChunks int) ([]sizeguard.Chunk, error) {
	base, err := (&guardPayload{Section: map[string][]string{}, Blob: p.Blob}).MarshalJSON()
	if err != nil {
		return nil, err
	}
	packs, err := sizeguard.PackGroups(p.Section, len(base), target, maxChunks)
	if err != nil {
		return nil, err
	}
	chunks := make([]sizeguard.Chunk, len(packs))
	for i, pack := range packs {
		chunks[i] = sizeguard.Chunk{Payload: &splitGuardPayload{guardPayload{Section: pack.Groups, Blob: p.Blob}}, Size: pack.Size}
	}
	return chunks, nil
}

// trimGuardPayload implements sizeguard.Trimmer with one step that removes the blob.
type trimGuardPayload struct{ guardPayload }

func (p *trimGuardPayload) TrimLadder() []sizeguard.TrimStep {
	return []sizeguard.TrimStep{{
		Name:   "blob",
		Action: sizeguard.ActionRemove,
		Apply: func() (int, int, error) {
			saved, err := sizeguard.MemberSize("blob", p.Blob)
			if err != nil {
				return 0, 0, err
			}
			p.Blob = ""
			return saved + 1, 1, nil // and the comma before it
		},
	}}
}

type guardTest struct {
	s       *Serializer
	f       *forwarder.MockedForwarder
	metrics *metadataGuardMetrics
}

func newGuardTest(t *testing.T, mode sizeguard.Mode) *guardTest {
	f := &forwarder.MockedForwarder{}
	cfg := configmock.New(t)
	cfg.SetInTest("serializer_compressor_kind", compression.ZstdKind)
	compressor := metricscompressionimpl.NewComponent(metricscompressionimpl.Requires{Cfg: cfg}).Comp
	s := NewSerializer(f, nil, compressor, cfg, logmock.New(t), "testhost")
	s.metadataDropMetrics = newMetadataDropMetrics(telemetryimpl.NewMock(t))
	s.metadataGuard = newMetadataGuard(mode)
	s.metadataGuard.metrics = newMetadataGuardMetrics(telemetryimpl.NewMock(t))
	s.metadataGuard.refreshers = sizeguard.NewRefreshers()
	return &guardTest{s: s, f: f, metrics: s.metadataGuard.metrics}
}

func (g *guardTest) advertise(t *testing.T, header string) {
	h := http.Header{}
	h.Set(sizeguard.LimitHeader, header)
	require.True(t, g.s.metadataGuard.limits.Observe("https://intake|0", h))
}

// expectSubmit captures the payloads submitted for metadata.
func (g *guardTest) expectSubmit() *transaction.BytesPayloads {
	var got transaction.BytesPayloads
	g.f.On("SubmitMetadata", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
		got = args.Get(0).(transaction.BytesPayloads)
	}).Return(nil).Once()
	return &got
}

func (g *guardTest) decision(d sizeguard.Decision, r sizeguard.Reason, m sizeguard.Mode) float64 {
	return g.metrics.decisions.WithValues(string(guardTestType), string(d), string(r), string(m)).Get()
}

func (g *guardTest) bodies(t *testing.T, payloads transaction.BytesPayloads) [][]byte {
	out := make([][]byte, len(payloads))
	for i, p := range payloads {
		b, err := g.s.Strategy.Decompress(p.GetContent())
		require.NoError(t, err)
		out[i] = b
	}
	return out
}

// sectionOf returns a section of n groups of one entry of size bytes each.
func sectionOf(n, size int) map[string][]string {
	section := make(map[string][]string, n)
	for i := 0; i < n; i++ {
		section[fmt.Sprintf("group%03d", i)] = []string{strings.Repeat("x", size)}
	}
	return section
}

func TestGuardCompressedLimitSetAtStart(t *testing.T) {
	g := newMetadataGuard(sizeguard.ModeReshape)
	assert.Equal(t, float64(split.MaxPayloadSizeCompressed()), g.metrics.limit.WithValues("compressed").Get())
}

func TestGuardNoLimitAdvertised(t *testing.T) {
	g := newGuardTest(t, sizeguard.ModeReshape)
	got := g.expectSubmit()

	p := &splitGuardPayload{guardPayload{Section: sectionOf(15, 100<<10)}}
	require.NoError(t, g.s.SendMetadata(p))

	require.Len(t, *got, 1)
	assert.NotNil(t, (*got)[0].ResponseHandler)
	body := g.bodies(t, *got)[0]
	want, _ := p.MarshalJSON()
	assert.Equal(t, want, body)
	assert.Zero(t, g.decision(sizeguard.DecisionNoop, sizeguard.ReasonNone, ""))
	assert.Equal(t, float64(split.MaxPayloadSizeCompressed()), g.metrics.limit.WithValues("compressed").Get(),
		"the serializer's own compressed limit is in effect")
	assert.Zero(t, g.metrics.limit.WithValues("uncompressed").Get(), "no uncompressed limit is advertised")
}

func TestGuardReportMode(t *testing.T) {
	g := newGuardTest(t, sizeguard.ModeReshape)
	g.advertise(t, "uncompressed=1048576,mode=report")
	got := g.expectSubmit()

	p := &splitGuardPayload{guardPayload{Section: sectionOf(15, 100<<10)}}
	require.NoError(t, g.s.SendMetadata(p))

	require.Len(t, *got, 1)
	want, _ := p.MarshalJSON()
	assert.Equal(t, want, g.bodies(t, *got)[0])
	assert.Equal(t, float64(1), g.decision(sizeguard.DecisionOverLimit, sizeguard.ReasonNone, sizeguard.ModeReport))
}

func TestGuardEnforceUnderTarget(t *testing.T) {
	g := newGuardTest(t, sizeguard.ModeReshape)
	g.advertise(t, "uncompressed=1048576,mode=enforce")
	got := g.expectSubmit()

	require.NoError(t, g.s.SendMetadata(&splitGuardPayload{guardPayload{Section: sectionOf(3, 1<<10)}}))
	require.Len(t, *got, 1)
	assert.Equal(t, float64(1), g.decision(sizeguard.DecisionNoop, sizeguard.ReasonNone, sizeguard.ModeReshape))
}

func TestGuardEnforceSplit(t *testing.T) {
	g := newGuardTest(t, sizeguard.ModeReshape)
	g.advertise(t, "uncompressed=1048576,mode=enforce")
	got := g.expectSubmit()

	section := sectionOf(15, 100<<10)
	require.NoError(t, g.s.SendMetadata(&splitGuardPayload{guardPayload{Section: section}}))

	require.Greater(t, len(*got), 1)
	merged := map[string][]string{}
	for _, body := range g.bodies(t, *got) {
		assert.LessOrEqual(t, len(body), 1<<20)
		var part struct {
			Section map[string][]string `json:"section"`
			Chunk   struct {
				Count int `json:"count"`
			} `json:"_chunk"`
		}
		require.NoError(t, json.Unmarshal(body, &part))
		assert.Equal(t, len(*got), part.Chunk.Count)
		for k, v := range part.Section {
			merged[k] = append(merged[k], v...)
		}
	}
	assert.Equal(t, section, merged)
	for _, p := range *got {
		assert.NotNil(t, p.ResponseHandler)
	}
	assert.Equal(t, float64(1), g.decision(sizeguard.DecisionSplit, sizeguard.ReasonNone, sizeguard.ModeReshape))
}

func TestGuardEnforceTrim(t *testing.T) {
	g := newGuardTest(t, sizeguard.ModeReshape)
	g.advertise(t, "uncompressed=1048576,mode=enforce")
	got := g.expectSubmit()

	p := &trimGuardPayload{guardPayload{Section: sectionOf(2, 1<<10), Blob: strings.Repeat("b", 1500<<10)}}
	require.NoError(t, g.s.SendMetadata(p))

	require.Len(t, *got, 1)
	body := g.bodies(t, *got)[0]
	assert.LessOrEqual(t, len(body), 1<<20)
	assert.NotContains(t, string(body), `"blob":`)
	assert.Contains(t, string(body), `"_trimmed":[{"step":"blob","action":"remove"`)
	assert.Equal(t, float64(1), g.decision(sizeguard.DecisionTrim, sizeguard.ReasonNone, sizeguard.ModeReshape))
	assert.Equal(t, float64(1), g.metrics.trimmed.WithValues(string(guardTestType), "blob", string(sizeguard.ActionRemove)).Get())
}

func TestGuardOutputRecordedOnlyOnceSubmitted(t *testing.T) {
	g := newGuardTest(t, sizeguard.ModeReshape)
	g.advertise(t, "uncompressed=1048576,mode=enforce")
	g.f.On("SubmitMetadata", mock.Anything, mock.Anything).Return(errors.New("queue full")).Once()

	p := &trimGuardPayload{guardPayload{Section: sectionOf(2, 1<<10), Blob: strings.Repeat("b", 1500<<10)}}
	require.ErrorContains(t, g.s.SendMetadata(p), "queue full")
	assert.Zero(t, g.metrics.trimmed.WithValues(string(guardTestType), "blob", string(sizeguard.ActionRemove)).Get(),
		"nothing was sent")
	assert.Equal(t, float64(1), g.decision(sizeguard.DecisionTrim, sizeguard.ReasonNone, sizeguard.ModeReshape),
		"the decision is recorded whatever the submission")
}

func TestGuardEnforceDrop(t *testing.T) {
	g := newGuardTest(t, sizeguard.ModeReshape)
	g.advertise(t, "uncompressed=1048576,mode=enforce")

	// the section alone is over the target, and the only step removes the blob
	p := &trimGuardPayload{guardPayload{Section: sectionOf(20, 100<<10), Blob: "b"}}
	err := g.s.SendMetadata(p)
	require.ErrorContains(t, err, "dropped by the size guard")
	g.f.AssertNotCalled(t, "SubmitMetadata", mock.Anything, mock.Anything)
	assert.Equal(t, float64(1), g.decision(sizeguard.DecisionDrop, sizeguard.ReasonOverTarget, sizeguard.ModeReshape))
}

func TestGuardReshapeDropsWithoutPolicies(t *testing.T) {
	g := newGuardTest(t, sizeguard.ModeReshape)
	g.advertise(t, "uncompressed=1048576,mode=enforce")

	// guardPayload implements neither Splitter nor Trimmer: the intake would reject it
	err := g.s.SendMetadata(&guardPayload{Section: sectionOf(15, 100<<10)})
	require.ErrorContains(t, err, "dropped by the size guard")
	g.f.AssertNotCalled(t, "SubmitMetadata", mock.Anything, mock.Anything)
	assert.Equal(t, float64(1), g.decision(sizeguard.DecisionDrop, sizeguard.ReasonOverTarget, sizeguard.ModeReshape))
}

func TestGuardAgentReportMode(t *testing.T) {
	g := newGuardTest(t, sizeguard.ModeReport)
	g.advertise(t, "uncompressed=1048576,mode=enforce")
	got := g.expectSubmit()

	require.NoError(t, g.s.SendMetadata(&splitGuardPayload{guardPayload{Section: sectionOf(15, 100<<10)}}))
	require.Len(t, *got, 1)
	assert.Equal(t, float64(1), g.decision(sizeguard.DecisionOverLimit, sizeguard.ReasonNone, sizeguard.ModeReport))
}

func TestGuardDropOnly(t *testing.T) {
	g := newGuardTest(t, sizeguard.ModeDropOnly)
	g.advertise(t, "uncompressed=1048576,mode=enforce")

	err := g.s.SendMetadata(&splitGuardPayload{guardPayload{Section: sectionOf(15, 100<<10)}})
	require.ErrorContains(t, err, "dropped by the size guard")
	g.f.AssertNotCalled(t, "SubmitMetadata", mock.Anything, mock.Anything)
	assert.Equal(t, float64(1), g.decision(sizeguard.DecisionDrop, sizeguard.ReasonOverTarget, sizeguard.ModeDropOnly),
		"a splittable payload is dropped, not split")

	got := g.expectSubmit()
	require.NoError(t, g.s.SendMetadata(&splitGuardPayload{guardPayload{Section: sectionOf(2, 100<<10)}}))
	require.Len(t, *got, 1)
	assert.Equal(t, float64(1), g.decision(sizeguard.DecisionNoop, sizeguard.ReasonNone, sizeguard.ModeDropOnly))
}

func TestMetadataSizeGuardMode(t *testing.T) {
	for value, want := range map[string]sizeguard.Mode{
		"":          sizeguard.ModeReshape, // the default
		"report":    sizeguard.ModeReport,
		"drop_only": sizeguard.ModeDropOnly,
		"reshape":   sizeguard.ModeReshape,
		"fit":       sizeguard.ModeReport,
		"enforce":   sizeguard.ModeReport,
	} {
		t.Run(value, func(t *testing.T) {
			cfg := configmock.New(t)
			if value != "" {
				cfg.SetInTest(metadataSizeGuardModeSetting, value)
			}
			assert.Equal(t, want, metadataSizeGuardMode(cfg, logmock.New(t)))
		})
	}
}

func TestGuardAdvertisedCompressedLimit(t *testing.T) {
	g := newGuardTest(t, sizeguard.ModeReshape)
	g.advertise(t, "uncompressed=4194304,compressed=1048576,mode=enforce")

	// random bytes don't compress: the payload fits the uncompressed target but not the compressed limit
	raw := make([]byte, 1200<<10)
	_, err := cryptorand.Read(raw)
	require.NoError(t, err)
	p := &guardPayload{Section: map[string][]string{"a": {base64.StdEncoding.EncodeToString(raw)}}}

	err = g.s.SendMetadata(p)
	require.ErrorContains(t, err, "over_compressed_limit")
	g.f.AssertNotCalled(t, "SubmitMetadata", mock.Anything, mock.Anything)
	assert.Equal(t, float64(1), g.decision(sizeguard.DecisionDrop, sizeguard.ReasonOverCompressedLimit, sizeguard.ModeReshape))
}

func TestGuardReportOverAdvertisedCompressedLimitOnly(t *testing.T) {
	g := newGuardTest(t, sizeguard.ModeReshape)
	g.advertise(t, "uncompressed=4194304,compressed=1048576,mode=report")
	got := g.expectSubmit()

	// random bytes don't compress: the payload fits the uncompressed target but not the compressed limit
	raw := make([]byte, 1200<<10)
	_, err := cryptorand.Read(raw)
	require.NoError(t, err)
	p := &guardPayload{Section: map[string][]string{"a": {base64.StdEncoding.EncodeToString(raw)}}}

	require.NoError(t, g.s.SendMetadata(p))
	require.Len(t, *got, 1)
	want, _ := p.MarshalJSON()
	assert.Equal(t, want, g.bodies(t, *got)[0], "the payload is sent unchanged")
	assert.Equal(t, float64(1), g.decision(sizeguard.DecisionOverLimit, sizeguard.ReasonNone, sizeguard.ModeReport))
	assert.Zero(t, g.decision(sizeguard.DecisionNoop, sizeguard.ReasonNone, sizeguard.ModeReport))
}

func TestGuardWithdrawnCompressedLimit(t *testing.T) {
	g := newGuardTest(t, sizeguard.ModeReshape)
	p := &guardPayload{Section: sectionOf(1, 1<<10)}

	g.advertise(t, "uncompressed=4194304,compressed=1048576,mode=enforce")
	g.expectSubmit()
	require.NoError(t, g.s.SendMetadata(p))
	assert.Equal(t, float64(1048576), g.metrics.limit.WithValues("compressed").Get())

	g.advertise(t, "uncompressed=4194304,mode=enforce")
	g.expectSubmit()
	require.NoError(t, g.s.SendMetadata(p))
	assert.Equal(t, float64(split.MaxPayloadSizeCompressed()), g.metrics.limit.WithValues("compressed").Get(),
		"the serializer's own limit applies again")
}

func TestGuardCompressedLimitInEffect(t *testing.T) {
	g := newGuardTest(t, sizeguard.ModeReshape)
	p := &guardPayload{Section: sectionOf(1, 1<<10)}

	g.advertise(t, "uncompressed=4194304,mode=enforce")
	g.expectSubmit()
	require.NoError(t, g.s.SendMetadata(p))
	assert.Equal(t, float64(split.MaxPayloadSizeCompressed()), g.metrics.limit.WithValues("compressed").Get(),
		"no compressed limit advertised: the serializer's own")

	g.advertise(t, "uncompressed=4194304,compressed=104857600,mode=enforce")
	g.expectSubmit()
	require.NoError(t, g.s.SendMetadata(p))
	assert.Equal(t, float64(split.MaxPayloadSizeCompressed()), g.metrics.limit.WithValues("compressed").Get(),
		"an advertised limit above the serializer's own doesn't apply")
}

func TestGuardDropOnlyOverBothCompressedLimits(t *testing.T) {
	g := newGuardTest(t, sizeguard.ModeDropOnly)
	g.advertise(t, "uncompressed=8388608,compressed=1048576,mode=enforce")

	// random bytes don't compress: the payload fits the uncompressed target, but compressed it is
	// over the serializer's own limit as well as the advertised one
	raw := make([]byte, 2560<<10)
	_, err := cryptorand.Read(raw)
	require.NoError(t, err)
	p := &guardPayload{Section: map[string][]string{"a": {base64.StdEncoding.EncodeToString(raw)}}}

	require.ErrorContains(t, g.s.SendMetadata(p), "too big to send")
	g.f.AssertNotCalled(t, "SubmitMetadata", mock.Anything, mock.Anything)
	assert.Equal(t, float64(1), g.decision(sizeguard.DecisionDrop, sizeguard.ReasonOverCompressedLimit, sizeguard.ModeDropOnly))
}

func TestGuardSplitOverAdvertisedCompressedLimitOnly(t *testing.T) {
	g := newGuardTest(t, sizeguard.ModeReshape)
	g.advertise(t, "uncompressed=4194304,compressed=1048576,mode=enforce")
	got := g.expectSubmit()

	// random groups: the payload fits the uncompressed target, but not the compressed limit
	section := map[string][]string{}
	for i := 0; i < 24; i++ {
		raw := make([]byte, 64<<10)
		_, err := cryptorand.Read(raw)
		require.NoError(t, err)
		section[fmt.Sprintf("g%02d", i)] = []string{base64.StdEncoding.EncodeToString(raw)}
	}
	require.NoError(t, g.s.SendMetadata(&splitGuardPayload{guardPayload{Section: section}}))
	require.Greater(t, len(*got), 1)
	for _, p := range *got {
		assert.LessOrEqual(t, len(p.GetContent()), 1<<20)
	}
	assert.Equal(t, float64(1), g.decision(sizeguard.DecisionSplit, sizeguard.ReasonNone, sizeguard.ModeReshape))
}

func TestGuardSplitOverSerializerCompressedLimit(t *testing.T) {
	g := newGuardTest(t, sizeguard.ModeReshape)
	g.advertise(t, "uncompressed=1048576,mode=enforce")
	got := g.expectSubmit()

	// random groups over the serializer's compressed limit, each one small enough to fit a chunk
	section := map[string][]string{}
	for i := 0; i < 40; i++ {
		raw := make([]byte, 64<<10)
		_, err := cryptorand.Read(raw)
		require.NoError(t, err)
		section[fmt.Sprintf("g%02d", i)] = []string{base64.StdEncoding.EncodeToString(raw)}
	}
	require.NoError(t, g.s.SendMetadata(&splitGuardPayload{guardPayload{Section: section}}))
	assert.Greater(t, len(*got), 1)
	assert.Zero(t, g.s.metadataDropMetrics.payloads.WithValues("compressed", string(guardTestType)).Get())
}

func TestGuardResponseHandler(t *testing.T) {
	enforce := http.Header{}
	enforce.Set(sizeguard.LimitHeader, "uncompressed=2097152,mode=enforce")
	lower := http.Header{}
	lower.Set(sizeguard.LimitHeader, "uncompressed=1048576,mode=enforce")
	report := http.Header{}
	report.Set(sizeguard.LimitHeader, "uncompressed=1048576,mode=report")

	compressed := http.Header{}
	compressed.Set(sizeguard.LimitHeader, "uncompressed=2097152,compressed=1048576,mode=enforce")

	tests := []struct {
		name             string
		header           http.Header
		status           int
		shapedTarget     int
		shapedCompressed int
		refresh          bool
	}{
		{"accepted", enforce, http.StatusAccepted, 0, 0, false},
		{"rejected unshaped in enforce mode", enforce, http.StatusRequestEntityTooLarge, 0, 0, true},
		{"rejected at a lower limit", lower, http.StatusRequestEntityTooLarge, 2 << 20, 0, true},
		{"rejected at the shaped limit", enforce, http.StatusRequestEntityTooLarge, 2 << 20, 0, false},
		{"rejected at a new compressed limit", compressed, http.StatusRequestEntityTooLarge, 2 << 20, 0, true},
		{"rejected at the shaped compressed limit", compressed, http.StatusRequestEntityTooLarge, 2 << 20, 1 << 20, false},
		{"rejected in report mode", report, http.StatusRequestEntityTooLarge, 0, 0, false},
		{"rejected without header", http.Header{}, http.StatusRequestEntityTooLarge, 0, 0, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := newGuardTest(t, sizeguard.ModeReshape)
			refreshed := 0
			g.s.metadataGuard.refreshers.Register(guardTestType, func() { refreshed++ })

			handler := g.s.metadataGuard.responseHandler(guardTestType, sizeguard.Effective{}, tc.shapedTarget, tc.shapedCompressed)
			tr := transaction.NewHTTPTransaction()
			tr.Domain = "https://intake"
			handler(tr, tc.status, tc.header)

			assert.Equal(t, tc.refresh, refreshed == 1)
			if tc.header.Get(sizeguard.LimitHeader) != "" {
				assert.True(t, g.s.metadataGuard.limits.Effective().Advertised)
			}
		})
	}
}

func TestGuardResponseHandlerCountsRejections(t *testing.T) {
	g := newGuardTest(t, sizeguard.ModeReshape)
	g.advertise(t, "uncompressed=1048576,mode=enforce")
	eff := g.s.metadataGuard.limits.Effective()

	handler := g.s.metadataGuard.responseHandler(guardTestType, eff, eff.Target, eff.Compressed)
	handler(transaction.NewHTTPTransaction(), http.StatusRequestEntityTooLarge, http.Header{})
	assert.Equal(t, float64(1), g.metrics.rejected.WithValues(string(guardTestType), string(sizeguard.ModeReshape)).Get())
}

// TestGuardSendMetadataPayloadsAreComplete checks that a split payload is submitted in one call,
// so that the forwarder sends all chunks or none.
func TestGuardSendMetadataPayloadsAreComplete(t *testing.T) {
	g := newGuardTest(t, sizeguard.ModeReshape)
	g.advertise(t, "uncompressed=1048576,mode=enforce")
	g.f.On("SubmitMetadata", mock.MatchedBy(func(p transaction.BytesPayloads) bool { return len(p) > 1 }), mock.Anything).Return(nil).Once()

	require.NoError(t, g.s.SendMetadata(&splitGuardPayload{guardPayload{Section: sectionOf(15, 100<<10)}}))
	g.f.AssertNumberOfCalls(t, "SubmitMetadata", 1)
}
