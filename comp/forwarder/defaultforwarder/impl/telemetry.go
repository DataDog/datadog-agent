// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package defaultforwarderimpl

import (
	"expvar"

	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	telemetryimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl"
	"github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/endpoints"
	"github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/transaction"
	pkgorchestratormodel "github.com/DataDog/datadog-agent/pkg/orchestrator/model"
)

var (
	transactionsIntakeOrchestrator = map[pkgorchestratormodel.NodeType]*expvar.Int{}

	highPriorityQueueFull            = expvar.Int{}
	transactionsInputBytesByEndpoint = expvar.Map{}
	transactionsInputCountByEndpoint = expvar.Map{}
	transactionsRequeued             = expvar.Int{}
	transactionsRequeuedByEndpoint   = expvar.Map{}
	transactionsRetried              = expvar.Int{}
	transactionsRetriedByEndpoint    = expvar.Map{}
	transactionsRetryQueueSize       = expvar.Int{}
	transactionsOrchestratorManifest = expvar.Int{}

	tlmTxInputBytes = telemetryimpl.GetCompatComponent().NewCounter("transactions", "input_bytes",
		[]string{"domain", "endpoint"}, "Incoming transaction sizes in bytes")
	tlmTxInputCount = telemetryimpl.GetCompatComponent().NewCounter("transactions", "input_count",
		[]string{"domain", "endpoint"}, "Incoming transaction count")
	tlmTxHighPriorityQueueFull = telemetryimpl.GetCompatComponent().NewCounter("transactions", "high_priority_queue_full",
		[]string{"domain", "endpoint"}, "Count of transactions added to the retry queue because the high priority queue is full")
	tlmTxRequeued = telemetryimpl.GetCompatComponent().NewCounter("transactions", "requeued",
		[]string{"domain", "endpoint"}, "Transaction requeue count")
	tlmTxRetried = telemetryimpl.GetCompatComponent().NewCounter("transactions", "retries",
		[]string{"domain", "endpoint"}, "Transaction retry count")
	tlmTxRetryQueueSize = telemetryimpl.GetCompatComponent().NewGauge("transactions", "retry_queue_size",
		[]string{"domain"}, "Retry queue size")
	tlmConcurrencyLimit = telemetryimpl.GetCompatComponent().NewGauge("transactions", "concurrency_limit",
		[]string{"domain"}, "Current dynamic limit on concurrent requests of the forwarder")
	tlmConcurrencySaturation = telemetryimpl.GetCompatComponent().NewGauge("transactions", "concurrency_saturation",
		[]string{"domain"}, "Fraction of the last evaluation interval during which all allowed concurrent requests of the forwarder were in flight")
	tlmTxDroppedOnStop = telemetryimpl.GetCompatComponent().NewCounter("transactions", "dropped_on_stop",
		[]string{"endpoint", "reason"}, "Transactions dropped while the forwarder was stopping")
	tlmStopDuration = telemetryimpl.GetCompatComponent().NewGauge("transactions", "stop_duration_seconds",
		[]string{"timed_out"}, "Time the forwarder took to stop")
	tlmStopTimeoutPending = telemetryimpl.GetCompatComponent().NewGauge("transactions", "stop_timeout_pending",
		nil, "Transactions queued or in flight when the forwarder stop timeout fired; some may still be sent or persisted before exit")
)

func init() {
	initOrchestratorExpVars()
	initTransactionsExpvars()
	initForwarderHealthExpvars()
	initEndpointExpvars()
}

func initEndpointExpvars() {
	endpoints := []transaction.Endpoint{
		endpoints.ConnectionsEndpoint,
		endpoints.ContainerEndpoint,
		endpoints.EventsEndpoint,
		endpoints.HostMetadataEndpoint,
		endpoints.OrchestratorEndpoint,
		endpoints.ProcessesEndpoint,
		endpoints.RtContainerEndpoint,
		endpoints.RtProcessesEndpoint,
		endpoints.SeriesEndpoint,
		endpoints.ServiceChecksEndpoint,
		endpoints.SketchSeriesEndpoint,
		endpoints.V1CheckRunsEndpoint,
		endpoints.V1IntakeEndpoint,
		endpoints.V1SeriesEndpoint,
		endpoints.V1SketchSeriesEndpoint,
		endpoints.V1ValidateEndpoint,
	}

	for _, endpoint := range endpoints {
		transaction.TransactionsSuccessByEndpoint.Set(endpoint.Name, expvar.NewInt(endpoint.Name))
	}
}

func initOrchestratorExpVars() {
	for _, nodeType := range pkgorchestratormodel.NodeTypes() {
		transactionsIntakeOrchestrator[nodeType] = &expvar.Int{}
		transaction.TransactionsExpvars.Set(nodeType.String(), transactionsIntakeOrchestrator[nodeType])
	}
	transaction.TransactionsExpvars.Set("OrchestratorManifest", &transactionsOrchestratorManifest)
}

func bumpOrchestratorPayload(log log.Component, nodeType int) {
	e, ok := transactionsIntakeOrchestrator[pkgorchestratormodel.NodeType(nodeType)]
	if !ok {
		log.Errorf("Unknown NodeType %v, cannot bump expvar", nodeType)
		return
	}
	e.Add(1)
}

func initTransactionsExpvars() {
	transactionsInputBytesByEndpoint.Init()
	transactionsInputCountByEndpoint.Init()
	transactionsRequeuedByEndpoint.Init()
	transactionsRetriedByEndpoint.Init()
	transaction.TransactionsExpvars.Set("InputCountByEndpoint", &transactionsInputCountByEndpoint)
	transaction.TransactionsExpvars.Set("InputBytesByEndpoint", &transactionsInputBytesByEndpoint)
	transaction.TransactionsExpvars.Set("HighPriorityQueueFull", &highPriorityQueueFull)
	transaction.TransactionsExpvars.Set("Requeued", &transactionsRequeued)
	transaction.TransactionsExpvars.Set("RequeuedByEndpoint", &transactionsRequeuedByEndpoint)
	transaction.TransactionsExpvars.Set("Retried", &transactionsRetried)
	transaction.TransactionsExpvars.Set("RetriedByEndpoint", &transactionsRetriedByEndpoint)
	transaction.TransactionsExpvars.Set("RetryQueueSize", &transactionsRetryQueueSize)
}
