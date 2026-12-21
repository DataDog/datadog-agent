// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package logsdropped

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/DataDog/agent-payload/v5/healthplatform"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/DataDog/datadog-agent/comp/healthplatform/issues/internal/logshared"
	logsmetrics "github.com/DataDog/datadog-agent/comp/logs-library/metrics"
)

// reasonPhrases says what happened, as the clause after "because".
var reasonPhrases = map[logsmetrics.DropReason]string{
	logsmetrics.DropReasonAuth:         "Datadog rejected the API key, or the Agent had none (HTTP 401/403)",
	logsmetrics.DropReasonTooLarge:     "payloads or single log lines were too large (HTTP 413)",
	logsmetrics.DropReasonMalformed:    "Datadog or a proxy rejected payloads as a bad request (HTTP 400)",
	logsmetrics.DropReasonBufferFull:   "an endpoint fell behind and its buffer filled",
	logsmetrics.DropReasonSendFailed:   "sends to an endpoint failed and were not retried",
	logsmetrics.DropReasonEncodeFailed: "the Agent could not encode or compress logs",
}

// opwPhrases and opwLabels replace reasonPhrases and reasonLabels for a refusal
// by an Observability Pipelines Worker: the Worker refused the logs, not a
// Datadog intake or API key.
var opwPhrases = map[logsmetrics.DropReason]string{
	logsmetrics.DropReasonAuth:      "the Observability Pipelines Worker rejected the Agent's requests (HTTP 401/403)",
	logsmetrics.DropReasonTooLarge:  "the Observability Pipelines Worker rejected payloads as too large (HTTP 413)",
	logsmetrics.DropReasonMalformed: "the Observability Pipelines Worker rejected payloads as a bad request (HTTP 400)",
}

// preSendPhrases replace reasonPhrases for logs dropped before any request was
// sent: no endpoint refused them.
var preSendPhrases = map[logsmetrics.DropReason]string{
	logsmetrics.DropReasonTooLarge: "single log lines were larger than a whole batch, so the Agent dropped them before sending",
}

var opwLabels = map[logsmetrics.DropReason]string{
	logsmetrics.DropReasonAuth:      "Rejected by the Observability Pipelines Worker (HTTP 401/403)",
	logsmetrics.DropReasonTooLarge:  "Payload too large for the Observability Pipelines Worker (HTTP 413)",
	logsmetrics.DropReasonMalformed: "Bad request to the Observability Pipelines Worker (HTTP 400)",
}

// reasonLabels name the top reason at the end of the title, short enough for a
// list view.
var reasonLabels = map[logsmetrics.DropReason]string{
	logsmetrics.DropReasonAuth:         "API key rejected or missing (HTTP 401/403)",
	logsmetrics.DropReasonTooLarge:     "Payload too large (HTTP 413)",
	logsmetrics.DropReasonMalformed:    "Bad request (HTTP 400)",
	logsmetrics.DropReasonBufferFull:   "Endpoint fell behind (buffer full)",
	logsmetrics.DropReasonSendFailed:   "Send failed, not retried",
	logsmetrics.DropReasonEncodeFailed: "Agent could not encode logs",
}

// sustainedRefusal is how long the main endpoint must keep refusing logs as too
// large or as a bad request before the issue reads Broken: one odd batch is a
// Warning, a proxy that rejects every upload is not.
const sustainedRefusal = 5 * time.Minute

// LogsDroppedIssue is the template for "logs-dropped-before-delivery" issues.
type LogsDroppedIssue struct{}

// BuildIssue builds the proto Issue from the check's context.
func (LogsDroppedIssue) BuildIssue(ctx map[string]string) (*healthplatform.Issue, error) {
	f := parseFacts(ctx)

	startedAt, lastDropAt := formatTime(f.StartedAt), formatTime(f.LastDropAt)

	// Flat on purpose: Fleet renders scalars as rows and string lists as tags, and
	// drops lists of objects.
	extra, err := structpb.NewStruct(map[string]any{
		keyImpact:      f.impact(),
		keyMainLogs:    f.MainLogs,
		keyMainBytes:   f.MainBytes,
		keyCopyLogs:    f.CopyLogs,
		keyCopyBytes:   f.CopyBytes,
		keySourceCount: f.SourceCount,
		keyTopSources:  stringsAsExtra(f.sourceLabels()),
		keyReasons:     stringsAsExtra(reasonNames(f.Reasons)),
		keyEndpoints:   stringsAsExtra(f.allEndpoints()),
		keyStartedAt:   startedAt,
		keyLastDropAt:  lastDropAt,
		keyCountsSince: formatTime(f.CountsSince),
		keyOPW:         f.anyOPW(),
	})
	if err != nil {
		return nil, fmt.Errorf("logsdropped: build issue extra: %w", err)
	}

	return &healthplatform.Issue{
		IssueName: IssueName,
		IssueType: IssueType,
		Title:     f.title(),
		// One block, no newlines or markdown: `agent diagnose` prints this verbatim
		// behind a fixed prefix (comp/core/diagnose/format/format.go).
		Description: f.description(),
		Category:    logshared.Category,
		Location:    logshared.Location,
		Severity:    f.severity(),
		Source:      logshared.Source,
		Extra:       extra,
		Tags:        append([]string{"logs", "data-loss", "dropped-logs"}, reasonNames(f.Reasons)...),
		Remediation: remediation(f),
	}, nil
}

// severity is HIGH (the Fleet UI's "Agent Health: Broken") when the main endpoint
// refuses logs until the customer fixes something, and MEDIUM (Warning) otherwise.
// Volume never matters.
//   - auth at the main endpoint: HIGH from the first drop. A rejected or missing key
//     refuses every payload, so a first drop and a sustained one are the same.
//   - too_large or malformed at the main endpoint: HIGH once one incident has kept
//     refusing logs for sustainedRefusal, MEDIUM before that. Lines too large for a
//     batch are dropped before sending, so the endpoint refused nothing: they add no
//     span and stay MEDIUM.
//   - buffer_full, send_failed, encode_failed, and copies lost at additional
//     endpoints: MEDIUM.
func (f facts) severity() healthplatform.IssueSeverity {
	if f.MainByReason[logsmetrics.DropReasonAuth] > 0 {
		return healthplatform.IssueSeverity_ISSUE_SEVERITY_HIGH
	}
	for _, r := range []logsmetrics.DropReason{logsmetrics.DropReasonTooLarge, logsmetrics.DropReasonMalformed} {
		if f.MainByReason[r] > 0 && f.MainSpanByReason[r] >= sustainedRefusal {
			return healthplatform.IssueSeverity_ISSUE_SEVERITY_HIGH
		}
	}
	return healthplatform.IssueSeverity_ISSUE_SEVERITY_MEDIUM
}

// headline is what the title counts: logs the main endpoint lost, or, when it lost
// none, the copies other endpoints lost.
func (f facts) headline() (logs, bytes int64, noun string) {
	if f.MainLogs > 0 {
		return f.MainLogs, f.MainBytes, logshared.Pluralize(f.MainLogs, "log")
	}
	return f.CopyLogs, f.CopyBytes, logshared.Pluralize(f.CopyLogs, "log") + " bound for " + f.copyTarget()
}

// copyTarget names the endpoints other than main that lost copies, by host. MRF
// and OPW copies are not additional_endpoints entries, so a host is named rather
// than a setting.
func (f facts) copyTarget() string {
	switch len(f.CopyHosts) {
	case 0:
		return "an endpoint other than the main one"
	case 1:
		return f.CopyHosts[0]
	}
	others := int64(len(f.CopyHosts) - 1)
	return fmt.Sprintf("%s and %d other %s", f.CopyHosts[0], others, logshared.Pluralize(others, "endpoint"))
}

// title says what was lost, from where, and the top reason.
func (f facts) title() string {
	logs, bytes, noun := f.headline()
	title := fmt.Sprintf("Dropped %s %s (%s)%s from %s",
		f.counted(logs), noun, logshared.HumanizeBytes(bytes), f.window(), f.scope())
	if label := f.topLabel(); label != "" {
		title += ": " + label
	}
	return title
}

// topLabel names the top reason. When the main endpoint's too_large loss was all
// lines larger than a whole batch, dropped before any request was sent, no 413 is
// named, whatever copies saw.
func (f facts) topLabel() string {
	if f.MainLogs > 0 && f.TopReason == logsmetrics.DropReasonTooLarge && f.preSendOnly(f.TopReason) {
		return "Log line larger than a batch"
	}
	if label, ok := opwLabels[f.TopReason]; ok && f.workerFirst(f.TopReason) {
		return label
	}
	return reasonLabels[f.TopReason]
}

// preSendOnly reports whether every log the main endpoint lost to reason r was
// dropped before sending.
func (f facts) preSendOnly(r logsmetrics.DropReason) bool {
	return f.PreSendByReason[r] > 0 && f.PreSendByReason[r] >= f.MainByReason[r]
}

// sentAtMain reports whether the main endpoint itself lost logs to reason r, apart
// from those dropped before sending.
func (f facts) sentAtMain(r logsmetrics.DropReason) bool {
	return f.MainByReason[r] > f.PreSendByReason[r]
}

// workerFirst reports whether the Observability Pipelines Worker is what the title
// and impact name for reason r: it refused logs and no other endpoint did, or, when
// both did, the main endpoint was the Worker.
func (f facts) workerFirst(r logsmetrics.DropReason) bool {
	return f.OPW[r] && (!f.NonOPW[r] || f.MainOPW[r])
}

// phrase says why logs were dropped for reason r, as the clause after "because".
// It names the cause that workerFirst picks; phrases has them all.
func (f facts) phrase(r logsmetrics.DropReason) string {
	if p := f.phrases(r); len(p) > 0 {
		return p[0]
	}
	return ""
}

// phrases says every cause of reason r at every endpoint, the one workerFirst picks
// first. A reason refused by both a Worker and another endpoint has both, so neither
// fix is lost. It describes copies when the main endpoint lost nothing.
func (f facts) phrases(r logsmetrics.DropReason) []string {
	other := reasonPhrases[r]
	worker, ok := opwPhrases[r]
	switch {
	case !ok || !f.OPW[r]:
		return []string{other}
	case !f.NonOPW[r]:
		return []string{worker}
	case f.workerFirst(r):
		return []string{worker, other}
	}
	return []string{other, worker}
}

// mainPhrases says why the main endpoint lost logs to reason r: its own refusal (a
// Worker's when the Worker is the main endpoint), lines dropped before sending, or
// both.
func (f facts) mainPhrases(r logsmetrics.DropReason) []string {
	var p []string
	if f.sentAtMain(r) {
		if worker, ok := opwPhrases[r]; ok && f.workerFirst(r) {
			p = append(p, worker)
		} else {
			p = append(p, reasonPhrases[r])
		}
	}
	if f.PreSendByReason[r] > 0 {
		pre, ok := preSendPhrases[r]
		if !ok {
			pre = reasonPhrases[r]
		}
		if !slices.Contains(p, pre) {
			p = append(p, pre)
		}
	}
	return p
}

// copyPhrases says why copies were lost to reason r: at a Worker, at another
// endpoint, or both.
func (f facts) copyPhrases(r logsmetrics.DropReason) []string {
	var p []string
	if f.CopyNonOPW[r] {
		p = append(p, reasonPhrases[r])
	}
	if f.CopyOPW[r] {
		worker, ok := opwPhrases[r]
		if !ok {
			worker = reasonPhrases[r]
		}
		if !slices.Contains(p, worker) {
			p = append(p, worker)
		}
	}
	return p
}

// headlineCauses says why the logs the headline counts were lost: the main
// endpoint's reasons when it lost any, every reason when only copies were lost.
func (f facts) headlineCauses() []string {
	var causes []string
	if f.MainLogs > 0 {
		for _, r := range f.Reasons {
			if f.MainByReason[r] > 0 {
				causes = append(causes, f.mainPhrases(r)...)
			}
		}
		if len(causes) > 0 {
			return causes
		}
	}
	// Only copies were lost, or the context names no main-endpoint reason.
	for _, r := range f.Reasons {
		causes = append(causes, f.phrases(r)...)
	}
	return causes
}

// headlinePhrase is the first cause of the headline's top reason, for the impact line.
func (f facts) headlinePhrase() string {
	if f.MainLogs > 0 {
		if p := f.mainPhrases(f.TopReason); len(p) > 0 {
			return p[0]
		}
	}
	return f.phrase(f.TopReason)
}

// headlineStart is when the losses the headline counts started.
func (f facts) headlineStart() time.Time {
	if f.MainLogs > 0 && !f.MainStartedAt.IsZero() {
		return f.MainStartedAt
	}
	return f.StartedAt
}

// anyOPW reports whether an Observability Pipelines Worker refused logs, so the
// catalog can point at the Worker instead of a Datadog API key.
func (f facts) anyOPW() bool {
	for _, opw := range f.OPW {
		if opw {
			return true
		}
	}
	return false
}

// restarted reports whether an incident outlasted a day, so its totals restarted
// and the counts no longer cover the whole incident.
func (f facts) restarted() bool {
	return f.CountsSince.After(f.StartedAt)
}

// window says what the counts cover once the totals restarted: the time since
// CountsSince, not a trailing 24 hours.
func (f facts) window() string {
	if !f.restarted() {
		return ""
	}
	return " since " + f.CountsSince.UTC().Format("2006-01-02 15:04 UTC")
}

// counted states a count. Once the totals restarted it is a lower bound: incidents
// restart at different times, so a later restart dropped some of the losses after
// CountsSince from the sum.
func (f facts) counted(n int64) string {
	if f.restarted() {
		return "at least " + logshared.HumanizeCount(n)
	}
	return logshared.HumanizeCount(n)
}

// scope names the one source and service when they are the whole loss. With the
// overflow key present, the count is a lower bound.
func (f facts) scope() string {
	n := int64(f.SourceCount)
	if f.Overflow {
		return fmt.Sprintf("at least %d %s", n, logshared.Pluralize(n, "source"))
	}
	if f.SourceCount == 1 && len(f.TopSources) == 1 {
		s := f.TopSources[0]
		return fmt.Sprintf("source %q (service %q)", s.Source, s.Service)
	}
	return fmt.Sprintf("%d %s", n, logshared.Pluralize(n, "source"))
}

// description names the sources and causes the headline counts first, then the
// copies' causes on their own, so a source is never blamed for another endpoint's
// refusal.
func (f facts) description() string {
	subject := "Logs from " + f.scope()
	if start := f.headlineStart(); !start.IsZero() {
		subject = "Since " + start.UTC().Format("2006-01-02 15:04 UTC") + ", logs from " + f.scope()
	}
	sentences := []string{fmt.Sprintf("%s were read by the Agent but never delivered%s.", subject, because(f.headlineCauses()))}
	if labels := f.sourceLabels(); len(labels) > 1 {
		sentences = append(sentences, "Most affected: "+strings.Join(labels, ", ")+".")
	}
	switch {
	case f.MainLogs == 0:
		sentences = append(sentences, "No drops were recorded at the main endpoint; only copies bound for other endpoints were lost.")
	case f.CopyLogs > 0:
		var causes []string
		for _, r := range f.Reasons {
			causes = append(causes, f.copyPhrases(r)...)
		}
		sentences = append(sentences, fmt.Sprintf("Copies bound for %s were also lost%s.", f.copyTarget(), because(causes)))
	}
	return strings.Join(sentences, " ")
}

// because joins causes into the clause after a verb, or nothing when none is known.
func because(causes []string) string {
	if len(causes) == 0 {
		return ""
	}
	return " because " + strings.Join(causes, "; ")
}

// impact is the one line the View Fix modal shows above the steps.
func (f facts) impact() string {
	logs, _, noun := f.headline()
	names := make([]string, 0, 2)
	for _, s := range f.TopSources[:min(len(f.TopSources), 2)] {
		names = append(names, s.Source+"/"+s.Service)
	}
	from := strings.Join(names, " and ")
	if len(f.TopSources) > len(names) {
		from += " and others"
	}
	line := fmt.Sprintf("Lost %s %s%s", f.counted(logs), noun, f.window())
	if from != "" {
		line += " from " + from
	}
	if phrase := f.headlinePhrase(); phrase != "" {
		line += ": " + phrase
	}
	if f.MainLogs == 0 {
		return line + ". No drops were recorded at the main endpoint."
	}
	return line + "."
}

// sourceLabels renders "nginx/web: 12,000 logs".
func (f facts) sourceLabels() []string {
	labels := make([]string, 0, len(f.TopSources))
	for _, s := range f.TopSources {
		labels = append(labels, fmt.Sprintf("%s/%s: %s %s", s.Source, s.Service, logshared.HumanizeCount(s.Logs), logshared.Pluralize(s.Logs, "log")))
	}
	return labels
}

func (f facts) allEndpoints() []string {
	seen := map[string]bool{}
	var hosts []string
	for _, r := range f.Reasons {
		for _, h := range f.Endpoints[r] {
			if !seen[h] {
				seen[h] = true
				hosts = append(hosts, h)
			}
		}
	}
	return hosts
}

func reasonNames(reasons []logsmetrics.DropReason) []string {
	names := make([]string, 0, len(reasons))
	for _, r := range reasons {
		names = append(names, string(r))
	}
	return names
}

func stringsAsExtra(values []string) []any {
	out := make([]any, 0, len(values))
	for _, v := range values {
		out = append(out, v)
	}
	return out
}

// formatTime renders a timestamp for Extra, or Unknown when it is missing.
func formatTime(t time.Time) string {
	if t.IsZero() {
		return logshared.Unknown
	}
	return t.UTC().Format(time.RFC3339)
}
