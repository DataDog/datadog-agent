// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package logsdropped

import (
	"fmt"
	"strings"

	"github.com/DataDog/agent-payload/v5/healthplatform"

	"github.com/DataDog/datadog-agent/comp/healthplatform/issues/internal/logsissue"
	logsmetrics "github.com/DataDog/datadog-agent/comp/logs-library/metrics"
)

// What the issue tells a customer to do, kept apart from detection so a copy edit
// touches one file. Summary is plain text (not rendered as markdown).
const remediationSummary = "Fix what makes the intake or a destination reject logs, so the Agent stops dropping logs it has already read."

const (
	firstStep = "Run the Agent `status` command (`sudo datadog-agent status` on Linux) and check the Logs Agent section for the endpoints in use, their API key status, and any errors. On Kubernetes, run the Agent commands in these steps inside the Agent pod, for example `kubectl exec <agent-pod> -- agent status`."
	logStep   = "Search the Agent log file (`agent.log` in the Agent's log directory) for `failed to post http payload`, `could not send payload`, `dropped message` or `dropping payload` to see each status code and endpoint (on Linux, `grep -iE \"failed to post http payload|could not send payload|dropped message|dropping payload\" /var/log/datadog/agent.log`). An endpoint whose buffer fills logs nothing."
	lastStep  = "Run the Agent `status` command again and confirm the Logs Agent section shows no new errors. This issue clears about an hour after the last dropped log, or within 30 minutes of running the Agent `logs clear-health` command once the cause is fixed."
)

// remediation lists the shared diagnosis, then one step per reason present, in
// reasonOrder, naming the endpoints it was seen at.
func remediation(f facts) *healthplatform.Remediation {
	texts := []string{firstStep, logStep}
	for _, r := range f.Reasons {
		texts = append(texts, reasonStep(r, f.Endpoints[r]))
	}
	texts = append(texts, lastStep)
	return &healthplatform.Remediation{Summary: remediationSummary, Steps: logsissue.Steps(texts...)}
}

func reasonStep(r logsmetrics.DropReason, hosts []string) string {
	at := ""
	if len(hosts) > 0 {
		at = " (" + strings.Join(hosts, ", ") + ")"
	}
	switch r {
	case logsmetrics.DropReasonAuth:
		return fmt.Sprintf("The intake%s rejected the API key, or the Agent had none to send. Check that the key for that endpoint is valid for its Datadog site: `logs_config.api_key` (DD_LOGS_CONFIG_API_KEY), which overrides `api_key` for logs when set, otherwise `api_key`, or for an additional endpoint the `api_key` of its entry under `logs_config.additional_endpoints`. If the key comes from a secrets backend, run the Agent `secret` command (`sudo datadog-agent secret` on Linux) to check that it resolves. Then restart the Agent.", at)
	case logsmetrics.DropReasonTooLarge:
		return fmt.Sprintf("Payloads were too large for the intake%s, or single log lines were larger than a whole batch. If `logs_config.batch_max_content_size` or `logs_config.batch_max_size` was raised, set it back to its default (5000000 bytes and 1000 logs), and keep `logs_config.max_message_size_bytes` (default 900000) below `logs_config.batch_max_content_size` so long lines are truncated instead of dropped.", at)
	case logsmetrics.DropReasonBufferFull:
		return fmt.Sprintf("The endpoint%s fell behind until its buffer filled. Check connectivity from this host to it (proxy, DNS, firewall) and the Agent log for its send errors.", at)
	case logsmetrics.DropReasonSendFailed:
		return fmt.Sprintf("Sends to a best-effort endpoint%s failed. Endpoints with `is_reliable: false` never retry, so any network error loses that copy: check connectivity to it, or set `is_reliable: true` if every log must arrive there.", at)
	case logsmetrics.DropReasonMalformed:
		return fmt.Sprintf("The intake%s rejected payloads as a bad request (HTTP 400). If logs go through a proxy (`proxy.https`, `logs_config.logs_dd_url`), check that it forwards the log upload unchanged; a 400 often comes from the proxy. Otherwise, run the Agent `flare` command (`sudo datadog-agent flare` on Linux) and send the flare to Datadog support.", at)
	case logsmetrics.DropReasonEncodeFailed:
		return "The Agent could not serialize or compress a batch of logs, so it dropped them before sending. Run the Agent `flare` command (`sudo datadog-agent flare` on Linux) and send the flare to Datadog support."
	}
	return "Run the Agent `flare` command (`sudo datadog-agent flare` on Linux) and send the flare to Datadog support."
}
