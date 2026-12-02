// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package hardening

import (
	"context"
	"errors"
	"io"
	"slices"
	"sync"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"

	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	telemetryimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// TelemetrySubsystem prefixes every workload hardening metric.
const TelemetrySubsystem = "workload_hardening"

// The values of the tags the leader's metrics carry beside the policy and its
// control. They are small fixed sets, so that no metric grows with the cluster.
const (
	unmarkInactive      = "inactive"
	unmarkException     = "exception"
	unmarkEmergencyStop = "emergency_stop"
	unmarkOptOut        = "opt_out"

	triggerProgressDeadline = "progress_deadline"
	triggerUnavailable      = "unavailable"
	triggerRestart          = "restart"
	triggerNonRootRefused   = "non_root_refused"

	rejectNoProbe       = "no_probe"
	rejectManifest      = "manifest"
	rejectRolloutSafety = "rollout_safety"
	rejectDryRun        = "dry_run"
	rejectWebhook       = "webhook_declined"
	rejectRewritten     = "rewritten"

	sourceRC   = "remote_config"
	sourceFile = "file"
)

// The Kubernetes API calls that hardening counts errors of.
const (
	opPatchDeployment  = "patch_deployment"
	opDryRunDeployment = "dry_run_deployment"
	opListReplicaSets  = "list_replicasets"
	opListPods         = "list_pods"
	opAccessReview     = "access_review"
	opWatchDeployments = "list_watch_deployments"
	opWatchPods        = "list_watch_pods"
)

// unknownPolicy tags a count about a mark whose policy the leader does not hold.
const unknownPolicy = "unknown"

// metrics counts what workload hardening does on this replica: the leader's
// changes and findings, by policy and control, and the configs the Store loaded.
type metrics struct {
	// The counters count inside the passes' loops over every Deployment.
	marks, unmarks, requeues, reverts, revertFailures, rejections, pauses, apiErrors *series
	paused, batchSize, leftToHarden                                                  telemetry.Gauge
	passDuration                                                                     telemetry.Histogram
	configsIgnored, configsRefused                                                   telemetry.Gauge
}

// series caches the series of a counter with two or three tags, so that a
// count allocates nothing once its series exists.
type series struct {
	counter telemetry.Counter
	tags    int
	mu      sync.Mutex
	byTags  map[[3]string]telemetry.SimpleCounter
}

func newSeries(counter telemetry.Counter, tags int) *series {
	return &series{counter: counter, tags: tags, byTags: map[[3]string]telemetry.SimpleCounter{}}
}

// count counts one for p, with value as the third tag if the counter has one.
func (s *series) count(p *Policy, value string) {
	s.inc([3]string{p.ID, string(p.Control), value})
}

func (s *series) inc(tags [3]string) {
	s.mu.Lock()
	c, ok := s.byTags[tags]
	if !ok {
		c = s.create(tags)
		s.byTags[tags] = c
	}
	s.mu.Unlock()
	c.Inc()
}

func (s *series) create(tags [3]string) telemetry.SimpleCounter {
	if s.tags == 2 {
		return s.counter.WithValues(tags[0], tags[1])
	}
	return s.counter.WithValues(tags[0], tags[1], tags[2])
}

var defaultMetrics = newMetrics(telemetryimpl.GetCompatComponent())

var policyTags = []string{"policy", "control"}

func newMetrics(t telemetry.Component) *metrics {
	counter := func(name string, extra []string, help string) *series {
		tags := slices.Concat(policyTags, extra)
		return newSeries(t.NewCounterWithOpts(TelemetrySubsystem, name, tags, help, telemetry.DefaultOptions), len(tags))
	}
	gauge := func(name string, tags []string, help string) telemetry.Gauge {
		return t.NewGaugeWithOpts(TelemetrySubsystem, name, tags, help, telemetry.DefaultOptions)
	}
	return &metrics{
		marks:          counter("marks", nil, "Deployments the leader marked."),
		unmarks:        counter("unmarks", []string{"reason"}, "Marks the leader removed, as the policy stopped or no longer lists the cluster, an exception or an emergency stop covers the containers, or a person opted the Deployment out."),
		requeues:       counter("requeues", nil, "Marked Deployments the leader unmarked to mark again, as their rollout ran without the control."),
		reverts:        counter("reverts", []string{"trigger"}, "Rollouts the leader reverted, by the failure that triggered the revert."),
		revertFailures: counter("revert_failures", nil, "Reverts the API server refused, which the leader tries again."),
		rejections:     counter("rejections", []string{"reason"}, "Rejections the leader reported, by reason category: once per Deployment and reason."),
		pauses:         counter("pauses", nil, "Times the leader paused the cluster for a policy."),
		paused:         gauge("paused", policyTags, "1 while the leader holds the cluster paused for a policy."),
		batchSize:      gauge("batch_size", policyTags, "How many Deployments the leader's next batch marks."),
		leftToHarden:   gauge("left_to_harden", policyTags, "Deployments the policy has yet to harden in the cluster."),
		passDuration: t.NewHistogramWithOpts(TelemetrySubsystem, "pass_duration_seconds", policyTags,
			"How long a pass of the leader over a policy took.", []float64{0.01, 0.05, 0.1, 0.5, 1, 5, 10, 30, 60, 300}, telemetry.DefaultOptions),
		apiErrors: newSeries(t.NewCounterWithOpts(TelemetrySubsystem, "api_errors", []string{"operation", "reason"},
			"Kubernetes API calls of workload hardening that failed, by call and Kubernetes reason.", telemetry.DefaultOptions), 2),
		configsIgnored: gauge("configs_ignored", []string{"source"}, "Configs this replica ignores as invalid."),
		configsRefused: gauge("configs_refused", []string{"source"}, "Configs this replica refuses, as they require features it does not know."),
	}
}

// countAPIError counts a failed Kubernetes API call. A cancelled context means
// the Cluster Agent stops, not that the call failed.
func (m *metrics) countAPIError(operation string, err error) {
	if err == nil || errors.Is(err, context.Canceled) {
		return
	}
	m.apiErrors.inc([3]string{operation, errorReason(err)})
}

// knownReasons are the reasons the API server gives. An admission webhook
// that refuses a call may give any other, such as one that names the Deployment.
var knownReasons = []metav1.StatusReason{
	metav1.StatusReasonUnauthorized, metav1.StatusReasonForbidden, metav1.StatusReasonNotFound,
	metav1.StatusReasonAlreadyExists, metav1.StatusReasonConflict, metav1.StatusReasonGone,
	metav1.StatusReasonInvalid, metav1.StatusReasonServerTimeout, metav1.StatusReasonTimeout,
	metav1.StatusReasonTooManyRequests, metav1.StatusReasonBadRequest, metav1.StatusReasonMethodNotAllowed,
	metav1.StatusReasonNotAcceptable, metav1.StatusReasonRequestEntityTooLarge, metav1.StatusReasonUnsupportedMediaType,
	metav1.StatusReasonInternalError, metav1.StatusReasonExpired, metav1.StatusReasonServiceUnavailable,
}

// errorReason returns err's Kubernetes reason, from a fixed set.
func errorReason(err error) string {
	switch reason := statusReason(err); {
	case reason == metav1.StatusReasonUnknown:
		return "Unknown"
	case slices.Contains(knownReasons, reason):
		return string(reason)
	}
	return "Other"
}

// statusReason is apierrors.ReasonForError without the allocation of its
// errors.As target: an informer wraps the errors it reports.
func statusReason(err error) metav1.StatusReason {
	for ; err != nil; err = errors.Unwrap(err) {
		if status, ok := err.(apierrors.APIStatus); ok {
			return status.Status().Reason
		}
	}
	return metav1.StatusReasonUnknown
}

// countWatchErrors counts the failed list and watch calls of informer.
func (m *metrics) countWatchErrors(informer cache.SharedIndexInformer, operation string) {
	if err := informer.SetWatchErrorHandlerWithContext(m.watchErrorHandler(operation)); err != nil {
		log.Warnf("hardening: cannot count the errors of the %s informer: %v", operation, err)
	}
}

// watchErrorHandler counts an informer's failed list and watch calls, and
// logs them as client-go does by default. A watch the API server closes, or
// whose resource version expired, is the informer's normal course.
func (m *metrics) watchErrorHandler(operation string) cache.WatchErrorHandlerWithContext {
	return func(ctx context.Context, r *cache.Reflector, err error) {
		if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) && !apierrors.IsResourceExpired(err) && !apierrors.IsGone(err) {
			m.countAPIError(operation, err)
		}
		cache.DefaultWatchErrorHandler(ctx, r, err)
	}
}

// setLeaderGauges sets the gauges of the policies the leader's last pass
// reconciled, and drops those of the policies it no longer reconciles.
func (m *metrics) setLeaderGauges(previous, current map[string]leaderStatus) {
	for id, was := range previous {
		if now, ok := current[id]; !ok || now.Control != was.Control {
			for _, g := range []telemetry.Gauge{m.paused, m.batchSize, m.leftToHarden} {
				g.DeletePartialMatch(map[string]string{"policy": id})
			}
		}
	}
	for id, s := range current {
		control := string(s.Control)
		paused := 0.0
		if s.Paused {
			paused = 1
		}
		m.paused.Set(paused, id, control)
		m.batchSize.Set(float64(s.BatchSize), id, control)
		m.leftToHarden.Set(float64(s.LeftToHarden), id, control)
	}
}

// setConfigs sets the gauges of what the Store loaded from source.
func (m *metrics) setConfigs(source string, ignored, refused int) {
	m.configsIgnored.Set(float64(ignored), source)
	m.configsRefused.Set(float64(refused), source)
}
