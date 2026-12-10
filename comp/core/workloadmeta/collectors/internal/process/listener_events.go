// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && systemprobechecks

package process

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/discovery/model"
	"github.com/DataDog/datadog-agent/pkg/process/procutil"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/version"
)

const (
	listenerEventsEnabledConfigKey = "discovery.listener_events.enabled"
	listenerRequestType            = "process-listener"
	listenerTelemetryPath          = "/telemetry/proxy/api/v2/apmtelemetry"
	listenerQueueSize              = 1000
	listenerDeliveryWindow         = 2 * time.Minute
)

// listenerReporter reports the TCP listening ports of newly discovered processes as
// process-listener telemetry through the local trace-agent's telemetry proxy. The first
// service collection after Agent startup covers every running process, so processes that
// were listening before the Agent (or the APM injector) started are reported too.
type listenerReporter struct {
	queue    chan listenerEvent
	client   *http.Client
	url      string
	hostname string
	bootID   string
}

type listenerEvent struct {
	SchemaVersion    int    `json:"schema_version"`
	Kind             string `json:"kind"`
	Observation      string `json:"observation"`
	EventID          string `json:"event_id"`
	ObservedAtMs     int64  `json:"observed_at_ms"`
	Source           string `json:"source"`
	Hostname         string `json:"hostname"`
	BootID           string `json:"boot_id"`
	PID              int32  `json:"pid"`
	StartTimeMs      int64  `json:"start_time_ms"`
	CommandLine      string `json:"command_line"`
	Exe              string `json:"exe"`
	Protocol         string `json:"protocol"`
	Port             uint16 `json:"port"`
	Component        string `json:"component"`
	ComponentVersion string `json:"component_version"`
}

type listenerEnvelope struct {
	APIVersion  string            `json:"api_version"`
	RequestType string            `json:"request_type"`
	TracerTime  int64             `json:"tracer_time"`
	Host        map[string]string `json:"host"`
	Payload     listenerEvent     `json:"payload"`
}

// newListenerReporter returns nil when listener events are disabled.
func newListenerReporter(config, systemProbeConfig pkgconfigmodel.Reader) *listenerReporter {
	if !systemProbeConfig.GetBool(listenerEventsEnabledConfigKey) {
		return nil
	}
	hostname, _ := os.Hostname()
	bootID, _ := os.ReadFile("/proc/sys/kernel/random/boot_id")

	transport := &http.Transport{}
	url := "http://localhost:" + strconv.Itoa(config.GetInt("apm_config.receiver_port")) + listenerTelemetryPath
	if socket := config.GetString("apm_config.receiver_socket"); socket != "" {
		if _, err := os.Stat(socket); err == nil {
			transport.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", socket)
			}
			url = "http://trace-agent" + listenerTelemetryPath
		}
	}
	return &listenerReporter{
		queue:    make(chan listenerEvent, listenerQueueSize),
		client:   &http.Client{Transport: transport, Timeout: 5 * time.Second},
		url:      url,
		hostname: hostname,
		bootID:   strings.TrimSpace(string(bootID)),
	}
}

// report queues one event per TCP listening port of each newly discovered service.
func (r *listenerReporter) report(newPids []int32, pidsToService map[int32]*model.Service, procs map[int32]*procutil.Process, now time.Time) {
	if r == nil {
		return
	}
	for _, pid := range newPids {
		service := pidsToService[pid]
		if service == nil || len(service.TCPPorts) == 0 {
			continue
		}
		var cmdline, exe string
		var startMs int64
		if proc, ok := procs[pid]; ok {
			cmdline = strings.Join(proc.Cmdline, " ")
			exe = proc.Exe
			if proc.Stats != nil {
				startMs = proc.Stats.CreateTime
			}
		}
		for _, port := range service.TCPPorts {
			event := listenerEvent{
				SchemaVersion:    1,
				Kind:             "process_listener",
				Observation:      "tcp_listener",
				EventID:          listenerEventID(r.bootID, pid, startMs, port),
				ObservedAtMs:     now.UnixMilli(),
				Source:           "agent_discovery",
				Hostname:         r.hostname,
				BootID:           r.bootID,
				PID:              pid,
				StartTimeMs:      startMs,
				CommandLine:      cmdline,
				Exe:              exe,
				Protocol:         "tcp",
				Port:             port,
				Component:        "agent",
				ComponentVersion: version.AgentVersion,
			}
			select {
			case r.queue <- event:
			default:
				log.Debugf("listener events queue full, dropping event for pid %d port %d", pid, port)
			}
		}
	}
}

// listenerEventID is stable per (boot, process instance, port) so repeated discovery of the
// same listener yields the same ID.
func listenerEventID(bootID string, pid int32, startMs int64, port uint16) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%d|%d|%d", bootID, pid, startMs, port)))
	return "agent_discovery:" + hex.EncodeToString(sum[:12])
}

// run delivers queued events until ctx is done. The trace-agent may not be up yet when the
// Agent starts, so each event is retried for up to listenerDeliveryWindow.
func (r *listenerReporter) run(ctx context.Context) {
	if r == nil {
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case event := <-r.queue:
			r.deliver(ctx, event)
		}
	}
}

func (r *listenerReporter) deliver(ctx context.Context, event listenerEvent) {
	body, err := json.Marshal(listenerEnvelope{
		APIVersion:  "v2",
		RequestType: listenerRequestType,
		TracerTime:  event.ObservedAtMs / 1000,
		Host:        map[string]string{"hostname": event.Hostname},
		Payload:     event,
	})
	if err != nil {
		return
	}
	deadline := time.Now().Add(listenerDeliveryWindow)
	backoff := 500 * time.Millisecond
	for {
		retry, err := r.post(ctx, body)
		if err == nil {
			return
		}
		if !retry || time.Now().Add(backoff).After(deadline) {
			log.Debugf("dropping listener event %s: %v", event.EventID, err)
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 10*time.Second)
	}
}

func (r *listenerReporter) post(ctx context.Context, body []byte) (retry bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.url, bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("DD-Telemetry-API-Version", "v2")
	req.Header.Set("DD-Telemetry-Request-Type", listenerRequestType)
	resp, err := r.client.Do(req)
	if err != nil {
		return true, err
	}
	resp.Body.Close()
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return false, nil
	case resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests:
		return true, fmt.Errorf("status %d", resp.StatusCode)
	default:
		return false, fmt.Errorf("status %d", resp.StatusCode)
	}
}
