// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package processor

import (
	"errors"
	"fmt"
	"regexp"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	hostnameinterface "github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/mock"
	"github.com/DataDog/datadog-agent/comp/logs-library/diagnostic"
	"github.com/DataDog/datadog-agent/comp/logs-library/metrics"
	"github.com/DataDog/datadog-agent/comp/logs-library/quota"
	"github.com/DataDog/datadog-agent/comp/logs-library/tagfilter"
	"github.com/DataDog/datadog-agent/comp/logs/agent/config"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/logs/message"
	"github.com/DataDog/datadog-agent/pkg/logs/sources"
)

type processorTestCase struct {
	source        *sources.LogSource
	input         []byte
	output        []byte
	shouldProcess bool
	matchCount    int64
	ruleType      string
}

// exclusions tests
// ----------------
var exclusionRuleType = "exclude_at_match"
var exclusionTests = []processorTestCase{
	{
		source:        newSource(exclusionRuleType, "", "world"),
		input:         []byte("hello"),
		output:        []byte("hello"),
		shouldProcess: true,
		matchCount:    0,
		ruleType:      exclusionRuleType,
	},
	{
		source:        newSource(exclusionRuleType, "", "world"),
		input:         []byte("world"),
		output:        []byte{},
		shouldProcess: false,
		matchCount:    1,
		ruleType:      exclusionRuleType,
	},
	{
		source:        newSource(exclusionRuleType, "", "world"),
		input:         []byte("a brand new world"),
		output:        []byte{},
		shouldProcess: false,
		matchCount:    1,
		ruleType:      exclusionRuleType,
	},
	{
		source:        newSource(exclusionRuleType, "", "$world"),
		input:         []byte("a brand new world"),
		output:        []byte("a brand new world"),
		shouldProcess: true,
		matchCount:    0,
		ruleType:      exclusionRuleType,
	},
}

func TestExclusion(t *testing.T) {
	p := &Processor{}
	assert := assert.New(t)

	// unstructured messages

	for idx, test := range exclusionTests {
		msg := newMessage(test.input, test.source, "")
		shouldProcess := p.applyRedactingRules(msg)
		assert.Equal(test.shouldProcess, shouldProcess)
		assert.Equal(test.matchCount, msg.Origin.LogSource.ProcessingInfo.GetCount(test.ruleType+":"+ruleName), "match count should be equal for test %d", idx)
		if test.shouldProcess {
			assert.Equal(test.output, msg.GetContent())
		}
		msg.Origin.LogSource.ProcessingInfo.Reset()
	}

	// structured messages

	for idx, test := range exclusionTests {
		msg := newStructuredMessage(test.input, test.source, "")
		shouldProcess := p.applyRedactingRules(msg)
		assert.Equal(test.shouldProcess, shouldProcess)
		assert.Equal(test.matchCount, msg.Origin.LogSource.ProcessingInfo.GetCount(test.ruleType+":"+ruleName), "match count should be equal for test %d", idx)
		if test.shouldProcess {
			assert.Equal(test.output, msg.GetContent())
		}
		msg.Origin.LogSource.ProcessingInfo.Reset()
	}
}

// inclusion tests
// ---------------

var inclusionRuleType = "include_at_match"
var inclusionTests = []processorTestCase{
	{
		source:        sources.NewLogSource("", &config.LogsConfig{}),
		input:         []byte("hello"),
		output:        []byte("hello"),
		shouldProcess: false,
		matchCount:    0,
		ruleType:      inclusionRuleType,
	},
	{
		source:        sources.NewLogSource("", &config.LogsConfig{}),
		input:         []byte("world"),
		output:        []byte("world"),
		shouldProcess: true,
		matchCount:    1,
		ruleType:      inclusionRuleType,
	},
	{
		source:        sources.NewLogSource("", &config.LogsConfig{}),
		input:         []byte("a brand new world"),
		output:        []byte("a brand new world"),
		shouldProcess: true,
		matchCount:    1,
	},
	{
		source:        newSource(inclusionRuleType, "", "^world"),
		input:         []byte("a brand new world"),
		output:        []byte("a brand new world"),
		shouldProcess: false,
		matchCount:    1,
	},
}

func TestInclusion(t *testing.T) {
	p := &Processor{processingRules: []*config.ProcessingRule{newProcessingRule(inclusionRuleType, "", "world")}}
	assert := assert.New(t)

	// unstructured messages

	for idx, test := range inclusionTests {
		msg := newMessage(test.input, test.source, "")
		shouldProcess := p.applyRedactingRules(msg)
		assert.Equal(test.shouldProcess, shouldProcess)
		assert.Equal(test.matchCount, msg.Origin.LogSource.ProcessingInfo.GetCount(inclusionRuleType+":"+ruleName), "match count should be equal for test %d", idx)
		if test.shouldProcess {
			assert.Equal(test.output, msg.GetContent())
		}
		msg.Origin.LogSource.ProcessingInfo.Reset()
	}

	// structured messages

	for idx, test := range inclusionTests {
		msg := newStructuredMessage(test.input, test.source, "")
		shouldProcess := p.applyRedactingRules(msg)
		assert.Equal(test.shouldProcess, shouldProcess)
		assert.Equal(test.matchCount, msg.Origin.LogSource.ProcessingInfo.GetCount(inclusionRuleType+":"+ruleName), "match count should be equal for test %d", idx)
		if test.shouldProcess {
			assert.Equal(test.output, msg.GetContent())
		}
		msg.Origin.LogSource.ProcessingInfo.Reset()
	}

}

// exclusion with inclusion tests
// ------------------------------

var exclusionRule *config.ProcessingRule = newProcessingRule(exclusionRuleType, "", "^bob")
var inclusionRule *config.ProcessingRule = newProcessingRule(inclusionRuleType, "", ".*@datadoghq.com$")

var exclusionInclusionTests = []processorTestCase{
	{
		source:        sources.NewLogSource("", &config.LogsConfig{ProcessingRules: []*config.ProcessingRule{inclusionRule}}),
		input:         []byte("bob@datadoghq.com"),
		output:        []byte("bob@datadoghq.com"),
		shouldProcess: false,
		matchCount:    1,
		ruleType:      exclusionRuleType,
	},
	{
		source:        sources.NewLogSource("", &config.LogsConfig{ProcessingRules: []*config.ProcessingRule{inclusionRule}}),
		input:         []byte("bill@datadoghq.com"),
		output:        []byte("bill@datadoghq.com"),
		shouldProcess: true,
		matchCount:    1,
		ruleType:      inclusionRuleType,
	},
	{
		source:        sources.NewLogSource("", &config.LogsConfig{ProcessingRules: []*config.ProcessingRule{inclusionRule}}),
		input:         []byte("bob@amail.com"),
		output:        []byte("bob@amail.com"),
		shouldProcess: false,
		matchCount:    1,
		ruleType:      exclusionRuleType,
	},
	{
		source:        sources.NewLogSource("", &config.LogsConfig{ProcessingRules: []*config.ProcessingRule{inclusionRule}}),
		input:         []byte("bill@amail.com"),
		output:        []byte("bill@amail.com"),
		shouldProcess: false,
		matchCount:    0,
		ruleType:      inclusionRuleType,
	},
}

func TestExclusionWithInclusion(t *testing.T) {
	p := &Processor{processingRules: []*config.ProcessingRule{exclusionRule}}
	assert := assert.New(t)

	// unstructured messages

	for idx, test := range exclusionInclusionTests {
		msg := newMessage(test.input, test.source, "")
		shouldProcess := p.applyRedactingRules(msg)
		assert.Equal(test.shouldProcess, shouldProcess)
		assert.Equal(test.matchCount, msg.Origin.LogSource.ProcessingInfo.GetCount(test.ruleType+":"+ruleName), "match count should be equal for test %d", idx)
		if test.shouldProcess {
			assert.Equal(test.output, msg.GetContent())
		}
		msg.Origin.LogSource.ProcessingInfo.Reset()
	}

	// structured messages

	for idx, test := range exclusionInclusionTests {
		msg := newStructuredMessage(test.input, test.source, "")
		shouldProcess := p.applyRedactingRules(msg)
		assert.Equal(test.shouldProcess, shouldProcess)
		assert.Equal(test.matchCount, msg.Origin.LogSource.ProcessingInfo.GetCount(test.ruleType+":"+ruleName), "match count should be equal for test %d", idx)
		if test.shouldProcess {
			assert.Equal(test.output, msg.GetContent())
		}
		msg.Origin.LogSource.ProcessingInfo.Reset()
	}
}

// mask_sequences test cases
// -------------------------
var maskSequenceRule = "mask_sequences"
var masksTests = []processorTestCase{
	{
		source:        newSource(maskSequenceRule, "[masked_world]", "world"),
		input:         []byte("hello"),
		output:        []byte("hello"),
		shouldProcess: true,
		matchCount:    0,
		ruleType:      maskSequenceRule,
	},
	{
		source:        newSource(maskSequenceRule, "[masked_world]", "world"),
		input:         []byte("hello world!"),
		output:        []byte("hello [masked_world]!"),
		shouldProcess: true,
		matchCount:    1,
		ruleType:      maskSequenceRule,
	},
	{
		source:        newSource(maskSequenceRule, "[masked_user]", "User=\\w+@datadoghq.com"),
		input:         []byte("new test launched by User=beats@datadoghq.com on localhost"),
		output:        []byte("new test launched by [masked_user] on localhost"),
		shouldProcess: true,
		matchCount:    1,
		ruleType:      maskSequenceRule,
	},
	{
		source:        newSource(maskSequenceRule, "[masked_credit_card]", "(?:4[0-9]{12}(?:[0-9]{3})?|[25][1-7][0-9]{14}|6(?:011|5[0-9][0-9])[0-9]{12}|3[47][0-9]{13}|3(?:0[0-5]|[68][0-9])[0-9]{11}|(?:2131|1800|35\\d{3})\\d{11})"),
		input:         []byte("The credit card 4323124312341234 was used to buy some time"),
		output:        []byte("The credit card [masked_credit_card] was used to buy some time"),
		shouldProcess: true,
		matchCount:    1,
		ruleType:      maskSequenceRule,
	},
	{
		source:        newSource(maskSequenceRule, "${1}[masked_value]", "([Dd]ata_?values=)\\S+"),
		input:         []byte("New data added to Datavalues=123456 on prod"),
		output:        []byte("New data added to Datavalues=[masked_value] on prod"),
		shouldProcess: true,
		matchCount:    1,
		ruleType:      maskSequenceRule,
	},
	{
		source:        newSource(maskSequenceRule, "${1}[masked_value]", "([Dd]ata_?values=)\\S+"),
		input:         []byte("New data added to data_values=123456 on prod"),
		output:        []byte("New data added to data_values=[masked_value] on prod"),
		shouldProcess: true,
		matchCount:    1,
		ruleType:      maskSequenceRule,
	},
	{
		source:        newSource(maskSequenceRule, "${1}[masked_value]", "([Dd]ata_?values=)\\S+"),
		input:         []byte("New data added to data_values= on prod"),
		output:        []byte("New data added to data_values= on prod"),
		shouldProcess: true,
		matchCount:    0,
		ruleType:      maskSequenceRule,
	},
}

func TestMask(t *testing.T) {
	p := &Processor{}
	assert := assert.New(t)

	// unstructured messages

	for idx, maskTest := range masksTests {
		msg := newMessage(maskTest.input, maskTest.source, "")
		shouldProcess := p.applyRedactingRules(msg)
		assert.Equal(maskTest.shouldProcess, shouldProcess)
		assert.Equal(maskTest.matchCount, msg.Origin.LogSource.ProcessingInfo.GetCount(maskSequenceRule+":"+ruleName), "match count should be equal for test %d", idx)
		if maskTest.shouldProcess {
			assert.Equal(maskTest.output, msg.GetContent())
		}
		msg.Origin.LogSource.ProcessingInfo.Reset()
	}

	// structured messages

	for idx, maskTest := range masksTests {
		msg := newStructuredMessage(maskTest.input, maskTest.source, "")
		shouldProcess := p.applyRedactingRules(msg)
		assert.Equal(maskTest.shouldProcess, shouldProcess)
		assert.Equal(maskTest.matchCount, msg.Origin.LogSource.ProcessingInfo.GetCount(maskSequenceRule+":"+ruleName), "match count should be equal for test %d", idx)
		if maskTest.shouldProcess {
			assert.Equal(maskTest.output, msg.GetContent())
		}
		msg.Origin.LogSource.ProcessingInfo.Reset()
	}
}

func TestTruncate(t *testing.T) {
	p := &Processor{}
	source := sources.NewLogSource("", &config.LogsConfig{})
	msg := newMessage([]byte("hello"), source, "")
	_ = p.applyRedactingRules(msg)
	assert.Equal(t, []byte("hello"), msg.GetContent())
}

func TestGetHostname(t *testing.T) {
	hostnameComponent, _ := hostnameinterface.NewMock("testHostnameFromEnvVar")
	p := &Processor{
		hostname: hostnameComponent,
	}
	m := message.NewMessage([]byte("hello"), nil, "", 0)
	assert.Equal(t, "testHostnameFromEnvVar", p.GetHostname(m))
}

func TestFailoverConfigUpdateDoesNotBlock(t *testing.T) {
	cfg := configmock.New(t)
	// Not started, like a processor stopped by a pipeline restart: nothing consumes its config updates.
	p := New(cfg, make(chan *message.Message), make(chan *message.Message), nil, nil, JSONEncoder, nil, nil, metrics.NewNoopPipelineMonitor(""), "")

	done := make(chan struct{})
	go func() {
		defer close(done)
		cfg.Set(configMRFServiceAllowlist, []string{"web"}, pkgconfigmodel.SourceRC)
		cfg.Set(configMRFFailoverLogs, true, pkgconfigmodel.SourceRC)
		cfg.Set(configMRFServiceAllowlist, []string{"web", "api"}, pkgconfigmodel.SourceRC)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("config updates blocked on a processor that does not consume them")
	}

	// Only the latest failover config is pending
	require.Len(t, p.configChan, 1)
	conf := <-p.configChan
	assert.True(t, conf.isFailoverActive)
	assert.Equal(t, map[string]struct{}{"web": {}, "api": {}}, conf.failoverServiceAllowlist)
}

func TestFilterMRFMessages(t *testing.T) {
	web := sources.NewLogSource("web", &config.LogsConfig{Service: "web"})
	api := sources.NewLogSource("api", &config.LogsConfig{Service: "api"})

	tests := []struct {
		name      string
		allowlist map[string]struct{}
		wantWeb   bool
		wantAPI   bool
	}{
		{name: "empty allowlist forwards every service", wantWeb: true, wantAPI: true},
		{name: "allowlist forwards listed services only", allowlist: map[string]struct{}{"web": {}}, wantWeb: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &Processor{failoverConfig: failoverConfig{isFailoverActive: true, failoverServiceAllowlist: tt.allowlist}}
			webMsg := newMessage([]byte("hello"), web, "")
			apiMsg := newMessage([]byte("hello"), api, "")
			p.filterMRFMessages(webMsg)
			p.filterMRFMessages(apiMsg)
			assert.Equal(t, tt.wantWeb, webMsg.IsMRFAllow)
			assert.Equal(t, tt.wantAPI, apiMsg.IsMRFAllow)
		})
	}
}

// helpers
// -

var ruleName = "test"

func newProcessingRule(ruleType, replacePlaceholder, pattern string) *config.ProcessingRule {
	return &config.ProcessingRule{
		Type:               ruleType,
		Name:               ruleName,
		ReplacePlaceholder: replacePlaceholder,
		Placeholder:        []byte(replacePlaceholder),
		Pattern:            pattern,
		Regex:              regexp.MustCompile(pattern),
	}
}

func newSource(ruleType, replacePlaceholder, pattern string) *sources.LogSource {
	return sources.NewLogSource("", &config.LogsConfig{ProcessingRules: []*config.ProcessingRule{newProcessingRule(ruleType, replacePlaceholder, pattern)}})
}

func newMessage(content []byte, source *sources.LogSource, status string) *message.Message {
	return message.NewMessageWithSource(content, status, source, 0)
}

func newStructuredMessage(content []byte, source *sources.LogSource, status string) *message.Message {
	structuredContent := message.BasicStructuredContent{
		Data: make(map[string]interface{}),
	}
	msg := message.NewStructuredMessage(&structuredContent, message.NewOrigin(source), status, 0)
	msg.SetContent(content)
	return msg
}

func BenchmarkMaskSequences(b *testing.B) {
	processor := &Processor{
		processingRules: []*config.ProcessingRule{
			{
				Type:               config.MaskSequences,
				Regex:              regexp.MustCompile("(?:api_key=[a-f0-9]{28})"),
				ReplacePlaceholder: "api_key=****************************",
			},
		},
	}

	msg := newMessage(nil, &sources.LogSource{
		Config: &config.LogsConfig{},
	}, "")

	b.Run("always matching", func(b *testing.B) {
		// what we benchmark here is the worse case scenario where the regex matches every time
		content := []byte("[1234] log message, api_key=1234567890123456789012345678")
		b.ResetTimer()

		for range b.N {
			msg.SetContent(content)
			processor.applyRedactingRules(msg)
		}
	})

	b.Run("never matching", func(b *testing.B) {
		// what we benchmark here is the best case scenario where the regex never matches
		content := []byte("nothing to see here")
		b.ResetTimer()

		for range b.N {
			msg.SetContent(content)
			processor.applyRedactingRules(msg)
		}
	})

}

// quotaTest runs f in a synctest bubble, then sleeps past its hour-long quotas so the enforcer's clock exits.
func quotaTest(t *testing.T, f func(t *testing.T)) {
	synctest.Test(t, func(t *testing.T) {
		defer time.Sleep(2 * time.Hour)
		f(t)
	})
}

// quotaProcessor returns a processor with filters and encoder whose enforcer holds one quota on scope, with
// hostTags for hostname, and its output channel.
func quotaProcessor(t *testing.T, filters *tagfilter.Filters, encoder Encoder, scope string, hostTags []string, hostname string) (*Processor, chan *message.Message) {
	out := make(chan *message.Message, 10)
	p := New(nil, make(chan *message.Message), out, nil, filters, encoder, &diagnostic.NoopMessageReceiver{},
		nil, metrics.NewNoopPipelineMonitor("0"), "0")
	e := quota.NewEnforcer()
	p.SetQuotaEnforcer(e)
	res := e.UpdateWithHostTags(map[string][]byte{"q": fmt.Appendf(nil, `{"quotas":[{"id":"q","tag_scope_query":%q,"expires_at":%d}]}`,
		scope, time.Now().Add(time.Hour).Unix())}, hostTags, hostname)
	require.NoError(t, res["q"])
	return p, out
}

func TestQuotaDrops(t *testing.T) {
	for _, c := range []struct {
		name    string
		scope   string
		exclude []string
		kept    []string // the sources of the logs sent on
	}{
		{"matching tag", "team:payments", nil, []string{"redis", ""}},
		{"filtered tag doesn't match", "team:payments", []string{"team:*"}, []string{"nginx", "redis", ""}},
		{"empty scope drops all", "", []string{"team:*", "source:*"}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			quotaTest(t, func(t *testing.T) {
				filters, report := tagfilter.Compile(nil, c.exclude)
				require.Empty(t, report.Rejected)
				p, out := quotaProcessor(t, filters, PassthroughEncoder, c.scope, nil, "")
				for _, cfg := range []*config.LogsConfig{{Source: "nginx", Tags: []string{"team:payments"}}, {Source: "redis"}, {}} {
					p.processMessage(newMessage([]byte("a"), sources.NewLogSource("", cfg), ""))
				}
				var kept []string
				for len(out) > 0 {
					kept = append(kept, (<-out).Origin.Source())
				}
				assert.Equal(t, c.kept, kept)
			})
		})
	}
}

func TestExcludeTruncated(t *testing.T) {
	p := &Processor{}
	assert := assert.New(t)

	ruleType := config.ExcludeTruncated
	source := newSource(ruleType, "", "")

	// A non-truncated message should be processed
	msg1 := newMessage([]byte("hello"), source, "")
	msg1.IsTruncated = false
	shouldProcess1 := p.applyRedactingRules(msg1)
	assert.True(shouldProcess1)
	assert.Equal(int64(0), msg1.Origin.LogSource.ProcessingInfo.GetCount(ruleType+":"+ruleName))

	// A truncated message should not be processed
	msg2 := newMessage([]byte("hello"), source, "")
	msg2.IsTruncated = true
	shouldProcess2 := p.applyRedactingRules(msg2)
	assert.False(shouldProcess2)
	assert.Equal(int64(1), msg2.Origin.LogSource.ProcessingInfo.GetCount(ruleType+":"+ruleName))
}

func TestRemapSource(t *testing.T) {
	assert := assert.New(t)

	t.Run("matching mapping remaps source", func(_ *testing.T) {
		source := sources.NewLogSource("", &config.LogsConfig{
			Source: "syslog_fallback",
			ProcessingRules: []*config.ProcessingRule{{
				Type: config.RemapSource,
				Name: "siem_remap",
				Matching: []*config.SourceMatchEntry{
					{Attribute: "siem.device_vendor", Value: "Security", NewSource: "arcsight"},
					{Attribute: "siem.device_product", Value: "palo alto", NewSource: "pan"},
				},
			}},
		})
		sc := &message.BasicStructuredContent{Data: map[string]interface{}{
			"message": "test",
			"siem": map[string]interface{}{
				"device_vendor": "Security",
			},
		}}
		msg := message.NewStructuredMessage(sc, message.NewOrigin(source), "", 0)

		p := &Processor{}
		shouldProcess := p.applyRedactingRules(msg)
		assert.True(shouldProcess)
		assert.Equal("arcsight", msg.Origin.Source())
	})

	t.Run("second mapping matches", func(_ *testing.T) {
		source := sources.NewLogSource("", &config.LogsConfig{
			Source: "syslog_fallback",
			ProcessingRules: []*config.ProcessingRule{{
				Type: config.RemapSource,
				Name: "siem_remap",
				Matching: []*config.SourceMatchEntry{
					{Attribute: "siem.device_vendor", Value: "Security", NewSource: "arcsight"},
					{Attribute: "siem.device_product", Value: "palo alto", NewSource: "pan"},
				},
			}},
		})
		sc := &message.BasicStructuredContent{Data: map[string]interface{}{
			"message": "test",
			"siem": map[string]interface{}{
				"device_product": "palo alto",
			},
		}}
		msg := message.NewStructuredMessage(sc, message.NewOrigin(source), "", 0)

		p := &Processor{}
		shouldProcess := p.applyRedactingRules(msg)
		assert.True(shouldProcess)
		assert.Equal("pan", msg.Origin.Source())
	})

	t.Run("no match falls back to config source", func(_ *testing.T) {
		source := sources.NewLogSource("", &config.LogsConfig{
			Source: "syslog_fallback",
			ProcessingRules: []*config.ProcessingRule{{
				Type: config.RemapSource,
				Name: "siem_remap",
				Matching: []*config.SourceMatchEntry{
					{Attribute: "siem.device_vendor", Value: "Security", NewSource: "arcsight"},
				},
			}},
		})
		sc := &message.BasicStructuredContent{Data: map[string]interface{}{
			"message": "test",
			"siem": map[string]interface{}{
				"device_vendor": "UnknownVendor",
			},
		}}
		msg := message.NewStructuredMessage(sc, message.NewOrigin(source), "", 0)

		p := &Processor{}
		shouldProcess := p.applyRedactingRules(msg)
		assert.True(shouldProcess)
		assert.Equal("syslog_fallback", msg.Origin.Source())
	})

	t.Run("unstructured message is a no-op", func(_ *testing.T) {
		source := sources.NewLogSource("", &config.LogsConfig{
			Source: "syslog_fallback",
			ProcessingRules: []*config.ProcessingRule{{
				Type: config.RemapSource,
				Name: "siem_remap",
				Matching: []*config.SourceMatchEntry{
					{Attribute: "siem.device_vendor", Value: "Security", NewSource: "arcsight"},
				},
			}},
		})
		msg := newMessage([]byte("plain text"), source, "")

		p := &Processor{}
		shouldProcess := p.applyRedactingRules(msg)
		assert.True(shouldProcess)
		assert.Equal("syslog_fallback", msg.Origin.Source())
	})

	t.Run("first match wins", func(_ *testing.T) {
		source := sources.NewLogSource("", &config.LogsConfig{
			Source: "syslog_fallback",
			ProcessingRules: []*config.ProcessingRule{{
				Type: config.RemapSource,
				Name: "siem_remap",
				Matching: []*config.SourceMatchEntry{
					{Attribute: "siem.format", Value: "CEF", NewSource: "cef_source"},
					{Attribute: "siem.device_vendor", Value: "Security", NewSource: "arcsight"},
				},
			}},
		})
		sc := &message.BasicStructuredContent{Data: map[string]interface{}{
			"message": "test",
			"siem": map[string]interface{}{
				"format":        "CEF",
				"device_vendor": "Security",
			},
		}}
		msg := message.NewStructuredMessage(sc, message.NewOrigin(source), "", 0)

		p := &Processor{}
		shouldProcess := p.applyRedactingRules(msg)
		assert.True(shouldProcess)
		assert.Equal("cef_source", msg.Origin.Source())
	})
}

func TestRemapSource_EscapedDotPath(t *testing.T) {
	assert := assert.New(t)

	t.Run("escaped dot matches dotted SD-ID key", func(_ *testing.T) {
		source := sources.NewLogSource("", &config.LogsConfig{
			Source: "fallback",
			ProcessingRules: []*config.ProcessingRule{{
				Type: config.RemapSource,
				Name: "sd_remap",
				Matching: []*config.SourceMatchEntry{
					{Attribute: `syslog.structured_data.my\.org@99999.status`, Value: "ok", NewSource: "matched_sd"},
				},
			}},
		})
		sc := &message.BasicStructuredContent{Data: map[string]interface{}{
			"message": "test",
			"syslog": map[string]interface{}{
				"structured_data": map[string]interface{}{
					"my.org@99999": map[string]interface{}{
						"status": "ok",
					},
				},
			},
		}}
		msg := message.NewStructuredMessage(sc, message.NewOrigin(source), "", 0)

		p := &Processor{}
		shouldProcess := p.applyRedactingRules(msg)
		assert.True(shouldProcess)
		assert.Equal("matched_sd", msg.Origin.Source())
	})

	t.Run("unescaped dot in dotted key does not match", func(_ *testing.T) {
		source := sources.NewLogSource("", &config.LogsConfig{
			Source: "fallback",
			ProcessingRules: []*config.ProcessingRule{{
				Type: config.RemapSource,
				Name: "sd_remap",
				Matching: []*config.SourceMatchEntry{
					{Attribute: "syslog.structured_data.my.org@99999.status", Value: "ok", NewSource: "should_not_match"},
				},
			}},
		})
		sc := &message.BasicStructuredContent{Data: map[string]interface{}{
			"message": "test",
			"syslog": map[string]interface{}{
				"structured_data": map[string]interface{}{
					"my.org@99999": map[string]interface{}{
						"status": "ok",
					},
				},
			},
		}}
		msg := message.NewStructuredMessage(sc, message.NewOrigin(source), "", 0)

		p := &Processor{}
		shouldProcess := p.applyRedactingRules(msg)
		assert.True(shouldProcess)
		assert.Equal("fallback", msg.Origin.Source())
	})
}

func TestQuotaMatchesRemappedSource(t *testing.T) {
	for _, c := range []struct {
		scope string
		want  int
	}{{"source:syslog_fallback", 1}, {"source:pan", 0}} {
		quotaTest(t, func(t *testing.T) {
			p, out := quotaProcessor(t, nil, PassthroughEncoder, c.scope, nil, "")
			src := sources.NewLogSource("", &config.LogsConfig{
				Source: "syslog_fallback",
				ProcessingRules: []*config.ProcessingRule{{Type: config.RemapSource, Name: "r",
					Matching: []*config.SourceMatchEntry{{Attribute: "vendor", Value: "palo", NewSource: "pan"}}}},
			})
			sc := &message.BasicStructuredContent{Data: map[string]interface{}{"message": "x", "vendor": "palo"}}
			p.processMessage(message.NewStructuredMessage(sc, message.NewOrigin(src), "", 0))
			assert.Len(t, out, c.want, c.scope)
		})
	}
}

func TestQuotaSkipsRawRFC5424Passthrough(t *testing.T) {
	forwarded := []byte(`<14>1 2026-12-08T00:00:00Z origin-host app - - [dd ddtags="team:payments"] hello`)
	src := func() *sources.LogSource {
		return sources.NewLogSource("", &config.LogsConfig{Source: "syslog", Service: "relaysvc", Tags: []string{"team:relay"}})
	}
	for _, c := range []struct {
		name    string
		encoder Encoder
		line    []byte
		scope   string
		dropped bool
	}{
		{"raw forwarded line is not matched on relay config tags", NewRawEncoder(false), forwarded, "team:relay", false},
		{"raw forwarded line is not matched on relay service", NewRawEncoder(false), forwarded, "service:relaysvc", false},
		{"raw forwarded line is not matched on relay source", NewRawEncoder(false), forwarded, "source:syslog", false},
		{"raw forwarded line is not matched on relay host tags", NewRawEncoder(false), forwarded, "env:relay", false},
		{"raw forwarded line is not matched on its own tags", NewRawEncoder(false), forwarded, "team:payments", false},
		{"raw forwarded line is not matched on its own host", NewRawEncoder(false), forwarded, "host:origin-host", false},
		{"raw forwarded line is not matched by an empty scope", NewRawEncoder(false), forwarded, "", false},
		{"raw line without header is local", NewRawEncoder(false), []byte("hello"), "team:relay", true},
		{"json forwarded line is local", NewJSONEncoder(false), forwarded, "team:relay", true},
		{"json forwarded line does not match its header host", NewJSONEncoder(false), forwarded, "host:origin-host", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			quotaTest(t, func(t *testing.T) {
				p, out := quotaProcessor(t, nil, c.encoder, c.scope, []string{"env:relay"}, "relay-host")
				p.processMessage(newMessage(c.line, src(), ""))
				require.Equal(t, c.dropped, len(out) == 0)
				if !c.dropped {
					if _, raw := c.encoder.(*rawEncoder); raw && string(c.line) == string(forwarded) {
						assert.Equal(t, forwarded, (<-out).GetContent())
					}
				}
			})
		})
	}
}

// A dropped log counts the uncompressed bytes of its encoded record, not its raw source bytes.
func TestQuotaDroppedBytesAreSentSize(t *testing.T) {
	dockerLine := `{"log":"password=hunter2 hello\n","stream":"stdout","time":"2026-12-09T10:00:00.000000000Z"}` + "\n"
	mask := &config.ProcessingRule{Type: config.MaskSequences, Name: "m", Pattern: `password=\S+`, ReplacePlaceholder: "password=***"}
	require.NoError(t, config.CompileProcessingRules([]*config.ProcessingRule{mask}))
	src := sources.NewLogSource("", &config.LogsConfig{Source: "nginx", ProcessingRules: []*config.ProcessingRule{mask}})
	// What the docker parser hands the processor: the content without its wrapper, RawDataLen the framed line.
	newDockerMsg := func() *message.Message {
		msg := message.NewMessageWithSource([]byte("password=hunter2 hello"), message.StatusInfo, src, 0)
		msg.RawDataLen = len(dockerLine)
		return msg
	}
	for name, encoder := range map[string]Encoder{"json": NewJSONEncoder(false), "raw": NewRawEncoder(false), "proto": ProtoEncoder} {
		t.Run(name, func(t *testing.T) {
			quotaTest(t, func(t *testing.T) {
				sent := New(nil, nil, make(chan *message.Message, 1), nil, nil, encoder, &diagnostic.NoopMessageReceiver{},
					nil, metrics.NewNoopPipelineMonitor("0"), "0")
				sent.processMessage(newDockerMsg())
				want := len((<-sent.outputChan).GetContent())

				e := quota.NewEnforcer()
				res := e.Update(map[string][]byte{"q": fmt.Appendf(nil, `{"quotas":[{"id":"sent-size-%s","tag_scope_query":"source:nginx","expires_at":%d}]}`,
					name, time.Now().Add(time.Hour).Unix())})
				require.NoError(t, res["q"])
				p := New(nil, nil, make(chan *message.Message, 1), nil, nil, encoder, &diagnostic.NoopMessageReceiver{},
					nil, metrics.NewNoopPipelineMonitor("0"), "0")
				p.SetQuotaEnforcer(e)
				p.processMessage(newDockerMsg())
				require.Empty(t, p.outputChan)

				_, configs := e.Status()
				assert.EqualValues(t, want, configs[0].Quotas[0].DroppedBytes)
				assert.NotEqualValues(t, len(dockerLine), configs[0].Quotas[0].DroppedBytes)
			})
		})
	}
}

type routingTestEncoder struct {
	calls int
	err   error
}

func (e *routingTestEncoder) Encode(*message.Message, string) error { e.calls++; return e.err }

type routingTestDiagnostic struct{}

func (routingTestDiagnostic) HandleMessage(*message.Message, []byte, string) {}

func TestRoutingSelectionOwnsItsOutcomeAndPrecedesEncoding(t *testing.T) {
	for _, tc := range []struct {
		name                                       string
		selected                                   bool
		drop, failEncoding, failRendering, barrier bool
		selections, encodings, losses, outputs     int
	}{
		{name: "selected", selected: true, selections: 1, encodings: 1, outputs: 1},
		{name: "not selected", selections: 1},
		{name: "common drop", drop: true, losses: 1},
		{name: "encoding loss", selected: true, failEncoding: true, selections: 1, encodings: 1, losses: 1},
		{name: "rendering loss", selected: true, failRendering: true, selections: 1, losses: 1},
		{name: "flush barrier", barrier: true, outputs: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			enc := &routingTestEncoder{}
			if tc.failEncoding {
				enc.err = errors.New("test encoding failure")
			}
			output := make(chan *message.Message, 1)
			selections, losses := 0, 0
			var rules []*config.ProcessingRule
			if tc.drop {
				rules = []*config.ProcessingRule{{Type: config.ExcludeAtMatch, Regex: regexp.MustCompile("secret")}}
			}
			p := NewForRouting(configmock.New(t), nil, output, rules, nil, enc, routingTestDiagnostic{}, nil, metrics.NewNoopPipelineMonitor(""), "", func(*message.Message) { losses++ }, func(m *message.Message) bool {
				selections++
				require.Equal(t, message.StateStructured, m.State)
				require.Zero(t, enc.calls)
				value, ok := m.GetStructuredAttribute("field")
				require.True(t, ok)
				require.Equal(t, "value", value)
				return tc.selected
			})
			content := &message.BasicStructuredContent{Data: map[string]interface{}{"message": "secret", "field": "value"}}
			if tc.failRendering {
				content.Data["unserializable"] = func() {}
			}
			m := message.NewStructuredMessage(content, message.NewOrigin(sources.NewLogSource("test", &config.LogsConfig{})), "info", 0)
			if tc.barrier {
				m.SetRoutingBarrier(make(chan struct{}))
			}
			p.processMessage(m)
			require.Equal(t, tc.selections, selections)
			require.Equal(t, tc.encodings, enc.calls)
			require.Equal(t, tc.losses, losses)
			require.Len(t, output, tc.outputs)
		})
	}
}

// A message the processor cannot render or encode goes to the encode-loss
// callback, so the main logs pipeline can record it as dropped. A message that
// goes through does not.
func TestEncodeLossReportsRenderAndEncodeFailures(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		failEncoding, failRendering bool
		losses, outputs             int
	}{
		{name: "delivered", outputs: 1},
		{name: "encoding fails", failEncoding: true, losses: 1},
		{name: "rendering fails", failRendering: true, losses: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			enc := &routingTestEncoder{}
			if tc.failEncoding {
				enc.err = errors.New("test encoding failure")
			}
			output := make(chan *message.Message, 1)
			p := New(configmock.New(t), nil, output, nil, nil, enc, routingTestDiagnostic{}, nil, metrics.NewNoopPipelineMonitor(""), "")
			var lost []*message.Message
			p.SetEncodeLoss(func(m *message.Message) { lost = append(lost, m) })

			content := &message.BasicStructuredContent{Data: map[string]interface{}{"message": "hello"}}
			if tc.failRendering {
				content.Data["unserializable"] = func() {}
			}
			m := message.NewStructuredMessage(content, message.NewOrigin(sources.NewLogSource("test", &config.LogsConfig{})), "info", 0)
			p.processMessage(m)

			require.Len(t, lost, tc.losses)
			require.Len(t, output, tc.outputs)
		})
	}
}
