// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package logsdropped

import (
	"fmt"
	"strings"
	"time"

	"github.com/DataDog/agent-payload/v5/healthplatform"

	"github.com/DataDog/datadog-agent/comp/healthplatform/issues/internal/logshared"
	logsmetrics "github.com/DataDog/datadog-agent/comp/logs-library/metrics"
)

// What the issue tells a customer to do, kept apart from detection so a copy edit
// touches one file. Summary is plain text (not rendered as markdown).
const remediationSummary = "Fix what makes Datadog or another destination reject logs, so the Agent stops dropping logs it has already read."

const (
	firstStep = "Run the Agent `status` command (`sudo datadog-agent status` on Linux) and check the Logs Agent section for the endpoints in use. On Kubernetes, run the Agent commands in these steps inside the Agent pod, for example `kubectl exec <agent-pod> -- agent status`."
	logStep   = "Search the Agent log file (`agent.log` in the Agent's log directory) for `failed to post http payload`, `could not send payload`, `dropped message` or `dropping payload` to see each status code and endpoint (on Linux, `grep -iE \"failed to post http payload|could not send payload|dropped message|dropping payload\" /var/log/datadog/agent.log`). When an endpoint's buffer fills, the Agent writes no line to its log, so those drops show up only in this issue."
	lastStep  = "Run the Agent `status` command twice, a minute apart, and confirm `LogsSent` in the Logs Agent section keeps growing, and that no new `failed to post http payload` lines appear in the Agent log. This issue clears within 30 minutes once the endpoint accepts logs again, or within an hour after the last dropped log."
)

// remediation lists the shared diagnosis, then one step per reason present, in
// reasonOrder, naming the endpoints it was seen at.
func remediation(f facts) *healthplatform.Remediation {
	texts := []string{firstStep, logStep}
	for _, r := range f.Reasons {
		texts = append(texts, reasonSteps(f, r)...)
	}
	texts = append(texts, lastStep)
	return &healthplatform.Remediation{Summary: remediationSummary, Steps: logshared.Steps(texts...)}
}

// reasonSteps is the step for reason r. A reason refused by both a Worker and
// another endpoint gets both steps, the one the title names first, each naming
// its own endpoints: the Worker's fix alone would hide a rejected Datadog API key.
func reasonSteps(f facts, r logsmetrics.DropReason) []string {
	worker, isWorker := "", false
	if f.OPW[r] {
		worker, isWorker = opwStep(r, f.OPWHosts[r])
	}
	if !isWorker {
		return []string{reasonStep(r, f.Endpoints[r], f.StartedAt)}
	}
	if !f.NonOPW[r] {
		return []string{worker}
	}
	other := reasonStep(r, f.nonWorkerHosts(r), f.StartedAt)
	if f.workerFirst(r) {
		return []string{worker, other}
	}
	return []string{other, worker}
}

func reasonStep(r logsmetrics.DropReason, hosts []string, startedAt time.Time) string {
	at := ""
	if len(hosts) > 0 {
		at = " (" + strings.Join(hosts, ", ") + ")"
	}
	switch r {
	case logsmetrics.DropReasonAuth:
		return fmt.Sprintf("Datadog's logs endpoint%s rejected the API key, or the Agent had none to send. Check that the key for that endpoint is valid for its Datadog site. For the main endpoint, that is `logs_config.api_key` (DD_LOGS_CONFIG_API_KEY), which overrides `api_key` for logs when set, otherwise `api_key`. For an additional endpoint, it is the `api_key` of its entry under `logs_config.additional_endpoints`. For the Multi-Region Failover endpoint, it is `multi_region_failover.api_key`. If the key comes from a secrets backend, run the Agent `secret` command (`sudo datadog-agent secret` on Linux) to check that it resolves. Then restart the Agent.", at)
	case logsmetrics.DropReasonTooLarge:
		return fmt.Sprintf("Payloads were too large for Datadog's logs endpoint%s, or single log lines were larger than a whole batch. If `logs_config.batch_max_content_size` or `logs_config.batch_max_size` was raised, set it back to its default (5000000 bytes and 1000 logs), and keep `logs_config.max_message_size_bytes` (default 900000) below `logs_config.batch_max_content_size` so long lines are truncated instead of dropped.", at)
	case logsmetrics.DropReasonBufferFull:
		return fmt.Sprintf("The endpoint%s fell behind until its buffer filled. Check connectivity from this host to it (proxy, DNS, firewall) and the Agent log for its send errors.", at)
	case logsmetrics.DropReasonSendFailed:
		return fmt.Sprintf("Sends to the endpoint%s failed and were not retried. Check connectivity from this host to it (proxy, DNS, firewall). HTTP error statuses from it appear in the Agent log as `failed to post http payload`, but network errors and timeouts on an endpoint that does not retry are logged only at debug level: to see them, set `log_level: debug` in `datadog.yaml` and restart the Agent. Endpoints with `is_reliable: false` never retry, so any network error loses that copy: set `is_reliable: true` if every log must arrive there.", at)
	case logsmetrics.DropReasonMalformed:
		return fmt.Sprintf("Datadog's logs endpoint%s rejected payloads as a bad request (HTTP 400). If logs go through a proxy (`proxy.https`, `logs_config.logs_dd_url`), check that it forwards the log upload unchanged; a 400 often comes from the proxy. Otherwise, contact Datadog support: %s", at, flareAsk(startedAt, hosts))
	case logsmetrics.DropReasonEncodeFailed:
		return "The Agent could not encode or compress some logs, so it dropped them before sending. Contact Datadog support: " + flareAsk(startedAt, nil)
	}
	return "Contact Datadog support: " + flareAsk(startedAt, hosts)
}

// flareAsk is what support needs to act on a drop at once: a debug flare taken
// while the drops happen, when the issue started, and the endpoint it names.
func flareAsk(startedAt time.Time, hosts []string) string {
	when := "the time this issue started"
	if !startedAt.IsZero() {
		when += " (" + startedAt.UTC().Format("2006-01-02 15:04 UTC") + ")"
	}
	give := when
	if len(hosts) > 0 {
		give += " and the endpoint (" + strings.Join(hosts, ", ") + ")"
	}
	return "set `log_level: debug` in `datadog.yaml`, restart the Agent and wait for the next drop, then run the Agent `flare` command (`sudo datadog-agent flare <case ID>` on Linux) while the problem is happening. Give support " + give + "."
}

// opwStep is the step for a refusal by an Observability Pipelines Worker: the
// Worker, not a Datadog API key or intake limit, refused the logs. It reports
// false for reasons whose step already fits a Worker.
func opwStep(r logsmetrics.DropReason, hosts []string) (string, bool) {
	at := ""
	if len(hosts) > 0 {
		at = " (" + strings.Join(hosts, ", ") + ")"
	}
	switch r {
	case logsmetrics.DropReasonAuth:
		return fmt.Sprintf("The Observability Pipelines Worker%s rejected the Agent's requests (HTTP 401/403). Check the authentication settings of the Worker's Datadog Agent source and of any proxy in front of it, then restart the Agent.", at), true
	case logsmetrics.DropReasonTooLarge:
		return fmt.Sprintf("The Observability Pipelines Worker%s rejected payloads as too large (HTTP 413). Raise the request size limit of the Worker's Datadog Agent source or of a proxy in front of it, or lower `logs_config.batch_max_content_size` below that limit.", at), true
	case logsmetrics.DropReasonMalformed:
		return fmt.Sprintf("The Observability Pipelines Worker%s rejected payloads as a bad request (HTTP 400). Check the Worker's logs for why, and that any proxy in front of it forwards the upload unchanged.", at), true
	}
	return "", false
}
