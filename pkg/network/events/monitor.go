// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:generate go run github.com/DataDog/datadog-agent/pkg/security/generators/event_copy -scope "(h *eventConsumerWrapper)" -pkg events -output event_copy_linux.go Process .

//go:build linux || windows

// Package events handles process events
package events

import (
	"slices"
	"strings"
	"sync"

	"go.uber.org/atomic"
	"go4.org/intern"

	tracermetadata "github.com/DataDog/datadog-agent/pkg/discovery/tracermetadata/model"
	sprobe "github.com/DataDog/datadog-agent/pkg/security/probe"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const (
	// chanSize is the size of the channel the event monitor sends process
	// events on. The event monitor drops events when the channel is full. When
	// system-probe starts, it replays every running process at once, and that
	// replay event is the only one a long-running process gets, so a dropped
	// one leaves the process's connections without tags or a container ID
	// until the next restart. The replay burst grows with the number of running
	// processes, so a large or busy host can still overflow this; overflows show
	// up as datadog.runtime_security.event_monitoring.events.dropped with
	// consumer_id:network. A buffered channel allocates its whole buffer up
	// front (16 bytes per slot here).
	chanSize = 1024
)

var (
	theMonitor atomic.Value
	once       sync.Once
	initErr    error
	envFilter  = map[string]bool{
		"DD_SERVICE": true,
		"DD_VERSION": true,
		"DD_ENV":     true,
	}
	envTagNames = map[string]string{
		"DD_SERVICE": "service",
		"DD_VERSION": "version",
		"DD_ENV":     "env",
	}
)

// Process is a process
type Process struct {
	Pid         uint32
	Tags        []*intern.Value
	ContainerID *intern.Value
	StartTime   int64
	Expiry      int64
}

// Init initializes the events package
func Init() error {
	once.Do(func() {
		var m *eventMonitor
		m, initErr = newEventMonitor()
		if initErr == nil {
			theMonitor.Store(m)
		}
	})

	return initErr
}

// Initialized returns true if Init() has been called successfully
func Initialized() bool {
	return theMonitor.Load() != nil
}

// ProcessEventHandler represents a handler function triggered for process events
type ProcessEventHandler interface {
	HandleProcessEvent(*Process)
}

// RegisterHandler registers a handler function for getting process events
func RegisterHandler(handler ProcessEventHandler) {
	m := theMonitor.Load().(*eventMonitor)
	m.RegisterHandler(handler)
}

// UnregisterHandler unregisters a handler function for getting process events
func UnregisterHandler(handler ProcessEventHandler) {
	m := theMonitor.Load().(*eventMonitor)
	m.UnregisterHandler(handler)
}

type eventConsumerWrapper struct{}

func (h *eventConsumerWrapper) HandleEvent(ev any) {
	if ev == nil {
		log.Errorf("Received nil event")
		return
	}

	evProcess, ok := ev.(*Process)
	if !ok {
		log.Errorf("Event is not a process")
		return
	}

	m := theMonitor.Load()
	if m != nil {
		m.(*eventMonitor).HandleEvent(evProcess)
	}
}

// Copy copies the necessary fields from the event received from the event monitor
func (h *eventConsumerWrapper) Copy(ev *model.Event) any {
	if theMonitor.Load() == nil {
		return nil
	}

	// If this consumer subscribes to more event types, this block will have to account for those additional event types
	processStartTime := getProcessStartTime(ev)

	p := &Process{
		Pid:       ev.GetProcessPid(),
		StartTime: processStartTime.UnixNano(),
	}

	// we need to keep looking for settings until all of the desired
	// key/value pairs are found, following the precedence order.

	// the precedence order is
	// 1. environment variables
	// 2. tags from the web.config file
	// 3. tags from the datadog.json file

	// keep the map of tagsFound, so that entries found at lower levels
	// don't supercede those at higher.  However, we must actually parse
	// all of the inputs to ensure that we don't miss any tags that are
	var tagsFound map[string]string
	p.Tags, tagsFound = envTags(ev.GetProcessEnvp())

	if len(tagsFound) < len(envFilter) {
		apmTags := getAPMTags(tagsFound, ev.GetExecFilePath())
		if len(apmTags) > 0 {
			p.Tags = append(p.Tags, apmTags...)
		}
	}

	if tmeta := ev.GetProcessTracerMetadata(); !tmeta.IsZero() {
		for key, value := range tmeta.Tags() {
			if tracermetadata.ShouldSkipServiceTagKV(key, value,
				tagsFound["DD_SERVICE"],
				tagsFound["DD_ENV"],
				tagsFound["DD_VERSION"]) {
				continue
			}
			p.Tags = append(p.Tags, intern.GetByString(key+":"+value))
		}
	}

	if cid := ev.GetContainerID(); cid != "" {
		p.ContainerID = intern.GetByString(cid)
	}

	return p
}

// TagsFromEnv returns the service, env and version tags that the DD_SERVICE, DD_ENV and
// DD_VERSION variables in envp set, the same tags the event monitor attaches to a process
// from its environment.
func TagsFromEnv(envp []string) []*intern.Value {
	tags, _ := envTags(envp)
	return tags
}

// envTags returns the tags set by the DD_SERVICE, DD_ENV and DD_VERSION variables in envp, and
// the variables it found with their values.
func envTags(envp []string) ([]*intern.Value, map[string]string) {
	tagsFound := make(map[string]string)
	envs := model.FilterEnvs(envp, envFilter)
	if len(envs) == 0 {
		return nil, tagsFound
	}

	tags := make([]*intern.Value, 0, len(envs))
	for _, env := range envs {
		k, v, _ := strings.Cut(env, "=")
		if len(v) > 0 {
			if t := envTagNames[k]; t != "" {
				tags = append(tags, intern.GetByString(t+":"+v))
				tagsFound[k] = v
			}
		}
	}
	return tags, tagsFound
}

// EventTypes returns the event types handled by this consumer
func (h *eventConsumerWrapper) EventTypes() []model.EventType {
	return []model.EventType{
		model.ForkEventType,
		model.ExecEventType,
		model.TracerMemfdSealEventType,
	}
}

// ChanSize returns the chan size used by this consumer
func (h *eventConsumerWrapper) ChanSize() int {
	return chanSize
}

// ID returns the id of this consumer
func (h eventConsumerWrapper) ID() string {
	return "network"
}

var _eventConsumerWrapper = &eventConsumerWrapper{}

// Consumer returns an event consumer to handle events from the runtime security module
func Consumer() sprobe.EventConsumerHandler {
	return _eventConsumerWrapper
}

type eventMonitor struct {
	sync.Mutex

	handlers []ProcessEventHandler
}

func newEventMonitor() (*eventMonitor, error) {
	return &eventMonitor{}, nil
}

func (e *eventMonitor) HandleEvent(ev *Process) {
	e.Lock()
	defer e.Unlock()

	for _, h := range e.handlers {
		h.HandleProcessEvent(ev)
	}
}

func (e *eventMonitor) RegisterHandler(handler ProcessEventHandler) {
	if handler == nil {
		return
	}

	e.Lock()
	defer e.Unlock()

	e.handlers = append(e.handlers, handler)
}

func (e *eventMonitor) UnregisterHandler(handler ProcessEventHandler) {
	if handler == nil {
		return
	}

	e.Lock()
	defer e.Unlock()

	if idx := slices.Index(e.handlers, handler); idx >= 0 {
		e.handlers = slices.Delete(e.handlers, idx, idx+1)
	}
}
