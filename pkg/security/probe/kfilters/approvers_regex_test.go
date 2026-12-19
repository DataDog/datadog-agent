// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package kfilters

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/security/probe/config"
	"github.com/DataDog/datadog-agent/pkg/security/probe/kfilters/regexdfa"
	"github.com/DataDog/datadog-agent/pkg/security/secl/compiler/eval"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/secl/rules"
)

func regexApprovers(t *testing.T, eventType eval.EventType, approverModels map[eval.EventType]rules.ApproverModel, exprs ...string) rules.Approvers {
	t.Helper()

	ruleOpts, evalOpts := rules.NewBothOpts(map[eval.EventType]bool{"*": true})
	rs := rules.NewRuleSet(&model.Model{}, newFakeEvent, ruleOpts, evalOpts)
	rules.AddTestRuleExpr(t, rs, exprs...)

	approvers, _, _, err := rs.GetEventTypeApprovers(eventType, approverModels[eventType])
	require.NoError(t, err)
	return approvers
}

func TestModelsFor(t *testing.T) {
	assert.Equal(t, len(models), len(regexModels))
	assert.NotNil(t, modelsFor(&config.Config{EnableRegexApprovers: true})["open"])

	// the regex models are only used when enabled
	approvers := regexApprovers(t, "open", modelsFor(&config.Config{}), `open.file.name =~ r"\.php$"`)
	assert.Nil(t, approvers)
}

func TestApproverRegex(t *testing.T) {
	approvers := regexApprovers(t, "open", regexModels, `open.file.name =~ r"\.(php|phtml)[0-9]?$"`, `open.file.name == "passwd"`)

	values := approvers["open.file.name"]
	require.Len(t, values, 2)
	for _, value := range values {
		switch value.Value {
		case `\.(php|phtml)[0-9]?$`:
			assert.Equal(t, eval.RegexpValueType, value.Type)
			assert.Equal(t, regex{pattern: `\.(php|phtml)[0-9]?$`}, value.Approver)
		case "passwd":
			assert.Equal(t, eval.ScalarValueType, value.Type)
		default:
			t.Fatalf("unexpected approver %v", value)
		}
	}

	kfilters, err := NewKFilters("open", approvers)
	require.NoError(t, err)
	assert.True(t, kfilters.HasKey(makeKFilterKey(regexApproversFrontBuffer, `\.(php|phtml)[0-9]?$`)))

	entries, err := RegexEntries("open", approvers)
	require.NoError(t, err)
	assert.Equal(t, []regexdfa.Entry{{Pattern: `\.(php|phtml)[0-9]?$`, Mask: 1 << (model.FileOpenEventType - 1)}}, entries)
}

func TestApproverRegexNotApprovable(t *testing.T) {
	for _, expr := range []string{
		// matches every name
		`open.file.name =~ r".*"`,
		`open.file.name =~ r"x*"`,
		// needs too many states
		`open.file.name =~ r"a` + strings.Repeat(`[ab]`, 12) + `$"`,
		// a negation has no approvers
		`open.file.name !~ r"\.php$"`,
	} {
		t.Run(expr, func(t *testing.T) {
			assert.Nil(t, regexApprovers(t, "open", regexModels, expr))
		})
	}
}

// A regular expression is weighed as an affix of a basename: above the flags.
func TestApproverRegexWeightVsFlags(t *testing.T) {
	approvers := regexApprovers(t, "open", regexModels, `open.file.name =~ r"^secret" && open.flags & O_CREAT > 0`)
	assert.Contains(t, approvers, eval.Field("open.file.name"))
	assert.NotContains(t, approvers, eval.Field("open.flags"))

	// and below an exact basename
	approvers = regexApprovers(t, "open", regexModels, `open.file.name =~ r"^secret" && open.file.path == "/etc/passwd"`)
	assert.Contains(t, approvers, eval.Field("open.file.path"))
	assert.NotContains(t, approvers, eval.Field("open.file.name"))
}

func TestRegexEntriesOfEventTypes(t *testing.T) {
	var entries []regexdfa.Entry
	for eventType, expr := range map[eval.EventType]string{
		"open":  `open.file.name =~ r"\.php$"`,
		"chmod": `chmod.file.name =~ r"^secret"`,
		"link":  `link.file.destination.name =~ r"\.so$"`,
	} {
		approvers := regexApprovers(t, eventType, regexModels, expr)
		require.NotNil(t, approvers, expr)
		eventEntries, err := RegexEntries(eventType, approvers)
		require.NoError(t, err)
		require.Len(t, eventEntries, 1, expr)
		entries = append(entries, eventEntries...)
	}

	dfa, err := regexdfa.Compile(entries, RegexDFAMaxStates)
	require.NoError(t, err)

	open := uint64(1 << (model.FileOpenEventType - 1))
	chmod := uint64(1 << (model.FileChmodEventType - 1))
	link := uint64(1 << (model.FileLinkEventType - 1))

	assert.True(t, dfa.Matches("index.php", open))
	assert.False(t, dfa.Matches("index.php", chmod))
	assert.True(t, dfa.Matches("secret.txt", chmod))
	assert.False(t, dfa.Matches("secret.txt", open))
	assert.True(t, dfa.Matches("libc.so", link))
	assert.False(t, dfa.Matches("libc.so", open))
}

// The regular expressions of the ransomware note rule of the default policy each fit in the automaton, but not
// together: the approvers are computed without them, the rule keeping its flags approver.
func TestComputeFiltersRegexOverflow(t *testing.T) {
	const (
		notes   = `r"(?i)(restore|recover|instruction|help|how_to|how\ to|ransom).*(your_|recover|crypt|lock|ransom|instruction|files)"`
		recover = `r"RECOVER.*\.txt"`
	)
	ransomwareNote := func(names ...string) string {
		var exprs []string
		for _, name := range names {
			exprs = append(exprs, `open.file.name in [`+name+`]`)
		}
		return `open.flags & O_CREAT > 0 && open.file.path in [~"/home/**", ~"/root/**"] && (` + strings.Join(exprs, " || ") + `)`
	}

	computeFilters := func(t *testing.T, cfg *config.Config, expr string) *FilterReport {
		t.Helper()
		ruleOpts, evalOpts := rules.NewBothOpts(map[eval.EventType]bool{"*": true})
		rs := rules.NewRuleSet(&model.Model{}, newFakeEvent, ruleOpts, evalOpts)
		rules.AddTestRuleExpr(t, rs, expr)
		report, err := ComputeFilters(cfg, rs)
		require.NoError(t, err)
		return report
	}

	cfg := &config.Config{EnableKernelFilters: true, EnableApprovers: true, EnableRegexApprovers: true}
	open := uint64(1 << (model.FileOpenEventType - 1))

	t.Run("fits", func(t *testing.T) {
		report := computeFilters(t, cfg, ransomwareNote(notes))
		require.NotNil(t, report.RegexDFA)
		assert.Equal(t, PolicyModeDeny, report.ApproverReports["open"].Mode)
		assert.Contains(t, report.ApproverReports["open"].Approvers, eval.Field("open.file.name"))
		assert.True(t, report.RegexDFA.Matches("HOW_TO_RECOVER_YOUR_FILES.txt", open))
	})

	t.Run("overflows", func(t *testing.T) {
		report := computeFilters(t, cfg, ransomwareNote(notes, recover))
		assert.Nil(t, report.RegexDFA)
		assert.Equal(t, PolicyModeDeny, report.ApproverReports["open"].Mode)
		approvers := report.ApproverReports["open"].Approvers
		assert.Contains(t, approvers, eval.Field("open.flags"))
		assert.NotContains(t, approvers, eval.Field("open.file.name"))
	})

	t.Run("disabled", func(t *testing.T) {
		report := computeFilters(t, &config.Config{EnableKernelFilters: true, EnableApprovers: true}, ransomwareNote(notes))
		assert.Nil(t, report.RegexDFA)
		assert.Contains(t, report.ApproverReports["open"].Approvers, eval.Field("open.flags"))
	})
}
