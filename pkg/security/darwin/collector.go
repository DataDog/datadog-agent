// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build darwin

package darwin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/DataDog/datadog-agent/pkg/security/darwin/eslogger"
	"github.com/DataDog/datadog-agent/pkg/security/events"
	"github.com/DataDog/datadog-agent/pkg/security/proto/api"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/process"
	"github.com/DataDog/datadog-agent/pkg/security/secl/compiler/eval"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/serializers"
	"github.com/DataDog/datadog-agent/pkg/security/utils"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/version"
)

// EventSender ships a security event to the intake.
type EventSender interface {
	Send(msg *api.SecurityEventMessage, expire func(*api.SecurityEventMessage))
}

// CollectorConfig configures the macOS collector.
type CollectorConfig struct {
	Events      []string
	PoliciesDir string
	Hostname    string
	Sender      EventSender
	Pktap       *PktapConfig
}

// ruleEvaluator is the subset of *rules.RuleSet the collector uses.
type ruleEvaluator interface {
	Evaluate(event eval.Event) bool
}

// Collector wires eslogger to the SECL rule engine and the intake.
type Collector struct {
	cfg        CollectorConfig
	translator *Translator
	recorder   *MatchRecorder
	scrubber   *utils.Scrubber
	ruleSet    ruleEvaluator
	deduper    *signalDeduper

	sent uint64
}

// NewCollector builds a collector.
func NewCollector(cfg CollectorConfig) (*Collector, error) {
	if cfg.Pktap != nil && (cfg.Pktap.Interfaces == "" || cfg.Pktap.Filter == "") {
		return nil, errors.New("pktap requires interfaces and a capture filter")
	}
	if cfg.Hostname == "" {
		return nil, errors.New("hostname is required: without it the intake cannot attribute events")
	}

	// nil/nil still installs procutil's default sensitive-word set plus the
	// *token* / *jwt* additions, which is what argv redaction relies on.
	scrubber, err := utils.NewScrubber(nil, nil)
	if err != nil {
		return nil, fmt.Errorf("scrubber: %w", err)
	}

	pr, err := process.NewEBPFLessResolver(nil, nil, scrubber, process.NewResolverOpts())
	if err != nil {
		return nil, fmt.Errorf("process resolver: %w", err)
	}

	fh := NewFieldHandlers(pr, cfg.Hostname)
	// NewTranslator builds its own user/group resolver via the platform seam in
	// names_darwin.go, so the collector does not need to know about usergroup.
	translator := NewTranslator(pr, fh)
	recorder := &MatchRecorder{}

	rs, err := NewRuleSet(cfg.PoliciesDir, func() eval.Event { return translator.newEvent() })
	if err != nil {
		return nil, err
	}
	rs.AddListener(recorder)

	deduper, err := newSignalDeduper()
	if err != nil {
		return nil, err
	}

	log.Infof("macOS CWS collector loaded %d rules from %s", len(rs.GetRules()), cfg.PoliciesDir)

	return &Collector{
		cfg:        cfg,
		translator: translator,
		recorder:   recorder,
		scrubber:   scrubber,
		ruleSet:    rs,
		deduper:    deduper,
	}, nil
}

// Run consumes eslogger until the context is cancelled or the stream ends.
func (c *Collector) Run(ctx context.Context) error {
	// Snapshot before subscribing. Everything already running -- the login shell,
	// the terminal, the package manager that started the activity -- is invisible
	// to the event stream, so without this every process tree truncates at
	// startup. A failure degrades the trees but must not stop collection.
	//
	// This leaves a small race: a process created between the snapshot and the
	// subscription is in neither. The orphan-exec counter in the shutdown summary
	// measures how often that actually happens.
	if n, err := Snapshot(c.translator.resolver, c.translator.userGroup); err != nil {
		log.Warnf("process snapshot failed, trees will be truncated: %v", err)
	} else {
		log.Infof("snapshotted %d running processes", n)
	}

	runner := eslogger.NewRunner(c.cfg.Events)

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stdout, err := runner.Start(runCtx)
	if err != nil {
		return err
	}

	log.Infof("subscribed to Endpoint Security events: %v", c.cfg.Events)

	decoder := eslogger.NewDecoder(stdout)
	type observation struct {
		msg     *eslogger.Message
		dropped uint64
	}
	events := make(chan observation)
	sourceErr := make(chan error, 2)
	var readers sync.WaitGroup
	readers.Go(func() {
		for {
			msg, err := decoder.Next()
			if err != nil {
				_ = stdout.Close()
				if !errors.Is(err, io.EOF) {
					cancel() // A read failure must not leave the child running.
					_ = runner.Wait()
					sourceErr <- fmt.Errorf("decode eslogger: %w", err)
				} else {
					sourceErr <- runner.Wait()
				}
				return
			}
			select {
			case events <- observation{msg, decoder.Stats().Dropped + decoder.Stats().Malformed}:
			case <-runCtx.Done():
				_ = stdout.Close()
				_ = runner.Wait()
				return
			}
		}
	})
	defer func() {
		cancel()
		readers.Wait()
		c.logSummary(decoder.Stats(), runner.Stderr())
	}()

	var join *pktapJoin
	var packets chan pktapPacket
	var ticks <-chan time.Time
	if c.cfg.Pktap != nil {
		join = newPktapJoin()
		// The startup snapshot supplies ancestry. Use live lifecycle events
		// to establish ownership of each network PID.
		packets = make(chan pktapPacket, 128)
		readers.Go(func() { sourceErr <- readPktap(runCtx, *c.cfg.Pktap, packets) })
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		ticks = ticker.C
		defer func() {
			log.Infof("pktap discarded %d flows and %d process versions at capacity; %d unfinished flows at shutdown",
				join.discardedFlows, join.discardedImages, len(join.flows))
		}()
	}

	var dropped uint64
	active := false
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-sourceErr:
			if ctx.Err() != nil {
				return nil
			}
			if err == nil {
				return errors.New("event source stopped while collection was active")
			}
			return err
		case packet := <-packets:
			join.addPacket(packet, time.Now())
		case <-ticks:
			join.flush(time.Now())
		case o := <-events:
			if !active {
				log.Info("Endpoint Security stream active")
				active = true
			}
			if join != nil && dropped != o.dropped {
				// A missed exit or exec can make an old PID owner look live.
				join.noteProcessGap()
				dropped = o.dropped
			}
			var pidVersion uint32
			event, err := c.translator.translate(o.msg, &pidVersion)
			if err != nil {
				log.Debugf("translate: %v", err)
				if join != nil {
					join.noteProcessGap()
				}
				continue
			}
			if event == nil {
				continue
			}
			if join != nil {
				at, err := time.Parse(time.RFC3339Nano, o.msg.Time)
				if err != nil {
					join.noteProcessGap()
				} else {
					switch event.GetEventType() {
					case model.ExecEventType, model.ForkEventType:
						join.recordImage(event.ProcessCacheEntry, at, event.GetEventType().String(), pidVersion)
					case model.ExitEventType:
						join.finishImage(event.PIDContext.Pid, pidVersion, at)
					}
				}
			}
			if c.cfg.Sender != nil {
				c.evaluate(event)
			}
		}
	}
}

func (c *Collector) evaluate(event *model.Event) {
	c.traceEvent(event)
	c.recorder.Reset()
	c.ruleSet.Evaluate(event)
	for _, match := range c.recorder.Matches() {
		// macOS /bin/sh re-execs itself as /bin/bash, so one shell invocation
		// matches twice at the same pid. See signalDeduper.
		if !c.deduper.allow(match.RuleID, match.Event) {
			log.Tracef("suppressed duplicate match for %s (pid %d)",
				match.RuleID, match.Event.PIDContext.Pid)
			continue
		}

		raw, err := c.buildPayload(match)
		if err != nil {
			log.Warnf("serialize %s: %v", match.RuleID, err)
			continue
		}

		// rule_id also travels as a tag, which is how it becomes a facet.
		// The attribute that detection rules match on is @agent.rule_id, and
		// that comes from the payload body -- see buildPayload.
		tags := []string{"rule_id:" + match.RuleID}
		tags = append(tags, match.Event.GetTags()...)

		c.cfg.Sender.Send(&api.SecurityEventMessage{
			RuleID:    match.RuleID,
			Data:      raw,
			Tags:      tags,
			Service:   "runtime-security-agent",
			Hostname:  c.cfg.Hostname,
			Timestamp: timestamppb.New(time.Now()),
		}, func(*api.SecurityEventMessage) {})

		c.sent++
		log.Infof("sent signal for rule %s (pid %d)", match.RuleID, match.Event.PIDContext.Pid)
	}
}

// buildPayload produces the wire payload for a rule match.
//
// The serialized event is only half of it. A Workload Protection detection rule
// matches on @agent.rule_id, which is an ATTRIBUTE of the payload body, not a
// log tag -- so the event has to be wrapped in an events.BackendEvent supplying
// the "agent" object and a "title". Sending the rule id only as a tag makes it a
// facet, which looks right in the events explorer but cannot be turned into a
// signal.
//
// pkg/security/module/server.go does the same on Linux and merges the two JSON
// objects with an unexported mergeJSON; the same concatenation is repeated here
// rather than exporting it.
func (c *Collector) buildPayload(match Match) ([]byte, error) {
	eventJSON, err := serializers.MarshalEvent(match.Event, c.scrubber)
	if err != nil {
		return nil, fmt.Errorf("serialize event: %w", err)
	}

	backendEvent := events.BackendEvent{
		AgentContext: events.AgentContext{
			RuleID:         match.RuleID,
			OriginalRuleID: match.RuleID,
			Version:        version.AgentVersion,
			OS:             runtime.GOOS,
			Arch:           utils.RuntimeArch(),
			// Origin distinguishes this event source from the eBPF and ptrace
			// ones, which matters as soon as macOS events sit next to Linux ones.
			Origin: "eslogger",
		},
	}
	if match.Rule != nil && match.Rule.PolicyRule != nil {
		if def := match.Rule.Def; def != nil {
			backendEvent.Title = def.Description
			backendEvent.AgentContext.RuleVersion = def.Version
		}
		backendEvent.AgentContext.PolicyName = match.Rule.Policy.Name
		backendEvent.AgentContext.PolicyVersion = match.Rule.Policy.Version
	}

	backendJSON, err := json.Marshal(backendEvent)
	if err != nil {
		return nil, fmt.Errorf("serialize agent context: %w", err)
	}

	return mergeJSONObjects(backendJSON, eventJSON)
}

// mergeJSONObjects concatenates two JSON objects into one.
func mergeJSONObjects(j1, j2 []byte) ([]byte, error) {
	if len(j1) < 2 || len(j2) < 2 {
		return nil, errors.New("malformed json")
	}
	merged := append(j1[:len(j1)-1], ',')
	return append(merged, j2[1:]...), nil
}

// traceEvent logs the exact values the rule engine will match on: the event's
// own file name and its ancestor lineage. Without this, a rule that does not
// fire is indistinguishable from an event that never arrived, and the difference
// matters -- for interpreted entry points Endpoint Security reports the
// interpreter as the executable, not the script.
//
// Guarded on the log level because building the lineage string allocates per
// event, and exec volume on a laptop is high.
func (c *Collector) traceEvent(event *model.Event) {
	if !log.ShouldLog(log.TraceLvl) {
		return
	}

	eventType := event.GetEventType()
	if eventType != model.ExecEventType && eventType != model.ForkEventType {
		return
	}

	var lineage []string
	for entry := event.ProcessCacheEntry; entry != nil; entry = entry.Ancestor {
		name := entry.Process.FileEvent.BasenameStr
		if name == "" {
			name = "<none>"
		}
		lineage = append(lineage, fmt.Sprintf("%s(%d)", name, entry.Process.Pid))
		if len(lineage) > 12 {
			lineage = append(lineage, "...")
			break
		}
	}

	// argv matters here: when the executable is an interpreter, the script path
	// appears in the arguments rather than in file.path.
	argv := event.FieldHandlers.ResolveProcessArgvScrubbed(event, &event.ProcessContext.Process)

	log.Tracef("%s pid=%d file.name=%q file.path=%q argv0=%q argv=%v lineage=%s",
		eventType,
		event.PIDContext.Pid,
		event.ProcessContext.Process.FileEvent.BasenameStr,
		event.ProcessContext.Process.FileEvent.PathnameStr,
		event.ProcessContext.Process.Argv0,
		argv,
		strings.Join(lineage, " <- "),
	)
}

// logSummary reports what the run saw. The counters matter as much as the events:
// a run that decodes nothing usually means Full Disk Access was never granted,
// and dropped messages mean the process tree is incomplete.
func (c *Collector) logSummary(stats eslogger.Stats, stderr []string) {
	log.Infof("eslogger stream ended: %d lines, %d decoded, %d unknown, %d malformed, %d dropped",
		stats.Lines, stats.Decoded, stats.Unknown, stats.Malformed, stats.Dropped)
	log.Infof("collector: %d signals sent, %d duplicates suppressed, %d recycled pids, %d orphan execs",
		c.sent, c.deduper.Suppressed, c.translator.RecycledPIDs, c.translator.OrphanExecs)

	if stats.Dropped > 0 {
		log.Warnf("Endpoint Security dropped %d messages; process trees may be incomplete", stats.Dropped)
	}
	if stats.Lines == 0 {
		log.Warn("eslogger produced no output at all. The usual cause is missing Full Disk Access " +
			"for the hosting terminal, which lets eslogger start but emit nothing.")
	}
	for _, line := range stderr {
		log.Warnf("eslogger: %s", line)
	}
}
