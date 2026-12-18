// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package logssourceimpl

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"

	observer "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
	compConfig "github.com/DataDog/datadog-agent/comp/core/config"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	logsconfig "github.com/DataDog/datadog-agent/comp/logs/agent/config"
	pkglog "github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/option"
)

// observerSpy records the handles NewComponent asks for. A handle is registered
// with the observer, so the component must request one only once it has
// committed to starting the log pipeline.
type observerSpy struct {
	observer.Component
	handles []string
}

func (o *observerSpy) GetHandle(name string) observer.Handle {
	o.handles = append(o.handles, name)
	return &captureObserverHandle{}
}

type errorLogBuffer struct{ entries []string }

func (b *errorLogBuffer) Write(p []byte) (int, error) {
	b.entries = append(b.entries, string(p))
	return len(p), nil
}

// captureErrorLogs routes the global logger to a buffer that keeps only errors.
func captureErrorLogs(t *testing.T) *errorLogBuffer {
	t.Helper()
	buffer := &errorLogBuffer{}
	logger, err := pkglog.LoggerFromWriterWithMinLevelAndMsgFormat(buffer, pkglog.ErrorLvl)
	require.NoError(t, err)
	t.Cleanup(func() {
		pkglog.SetupLogger(pkglog.Default(), pkglog.InfoStr)
		logger.Close()
	})
	pkglog.SetupLogger(logger, pkglog.ErrorStr)
	return buffer
}

// newStartableDeps returns dependencies that pass every start gate (observer
// present, recording on, kubelet source on), with the given global rules.
func newStartableDeps(t *testing.T, rules []map[string]interface{}) (Requires, *observerSpy, *compdef.TestLifecycle) {
	t.Helper()
	cfg := compConfig.NewMock(t)
	cfg.SetInTest("anomaly_detection.recording.enabled", true)
	cfg.SetInTest("logs_config.processing_rules", rules)
	spy := &observerSpy{}
	lc := compdef.NewTestLifecycle(t)
	return Requires{
		Lc:       lc,
		Config:   cfg,
		Observer: option.New[observer.Component](spy),
	}, spy, lc
}

var (
	validRegexMask = map[string]interface{}{
		"type":                "mask_sequences",
		"name":                "redact_secret",
		"pattern":             `secret=\w+`,
		"replace_placeholder": "secret=[redacted]",
	}
	// Invalid with the OTTL runtime (it does not parse) and in builds without it
	// (any OTTL rule is rejected), so the test does not depend on the build tags.
	invalidOTTLRule = map[string]interface{}{
		"type": logsconfig.ExcludeAtMatch,
		"name": "bad_ottl",
		"ottl": "this is not an OTTL condition",
	}
)

// An invalid global rule next to a valid regex mask used to be logged as a
// warning, and the pipeline then ran without any global rules, masks included.
// The component must stay off instead, without registering anything.
func TestNewComponent_InvalidGlobalRuleDisablesComponent(t *testing.T) {
	deps, spy, lc := newStartableDeps(t, []map[string]interface{}{validRegexMask, invalidOTTLRule})
	logs := captureErrorLogs(t)
	ignoreStarted := goleak.IgnoreCurrent()
	defer goleak.VerifyNone(t, ignoreStarted)

	provides, err := NewComponent(deps)

	require.NoError(t, err, "an invalid rule must not fail Agent startup")
	assert.NotNil(t, provides.Comp)
	assert.Empty(t, spy.handles, "no observer handle may be registered for a disabled component")
	lc.AssertHooksNumber(0)
	require.Len(t, logs.entries, 1)
	assert.Contains(t, logs.entries[0], "logssource disabled")
	assert.Contains(t, logs.entries[0], "bad_ottl")
}

// The same dependencies with only the valid rule do start the pipeline, so the
// assertions above show the rules gate and not another start gate.
func TestNewComponent_ValidGlobalRulesStartPipeline(t *testing.T) {
	deps, spy, lc := newStartableDeps(t, []map[string]interface{}{validRegexMask})
	logs := captureErrorLogs(t)

	provides, err := NewComponent(deps)

	require.NoError(t, err)
	assert.NotNil(t, provides.Comp)
	assert.Equal(t, []string{"logs"}, spy.handles)
	lc.AssertHooksNumber(1)
	assert.Empty(t, logs.entries)
}
