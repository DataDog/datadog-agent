// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2022-present Datadog, Inc.

// Package listenerimpl implements the Listener component.
package listenerimpl

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/gosnmp/gosnmp"

	"github.com/DataDog/datadog-agent/pkg/aggregator/sender"

	demultiplexer "github.com/DataDog/datadog-agent/comp/aggregator/demultiplexer/def"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	config "github.com/DataDog/datadog-agent/comp/snmptraps/config/def"
	listener "github.com/DataDog/datadog-agent/comp/snmptraps/listener/def"
	"github.com/DataDog/datadog-agent/comp/snmptraps/packet"
	status "github.com/DataDog/datadog-agent/comp/snmptraps/status/def"
	utillog "github.com/DataDog/datadog-agent/pkg/util/log"
)

// Requires defines the dependencies for the listener component.
type Requires struct {
	compdef.In

	Lifecycle compdef.Lifecycle
	Config    config.Component
	Demux     demultiplexer.Component
	Logger    log.Component
	Status    status.Component
}

// Provides defines the output of the listener component.
type Provides struct {
	compdef.Out

	Comp listener.Component
}

// NewComponent creates a new listener component.
func NewComponent(reqs Requires) (Provides, error) {
	comp, err := newTrapListener(reqs.Lifecycle, dependencies{
		Config: reqs.Config,
		Demux:  reqs.Demux,
		Logger: reqs.Logger,
		Status: reqs.Status,
	})
	if err != nil {
		return Provides{}, err
	}
	return Provides{Comp: comp}, nil
}

// trapListener opens an UDP socket and put all received traps in a channel
type trapListener struct {
	config        *config.TrapsConfig
	sender        sender.Sender
	packets       packet.PacketsChannel
	listener      *gosnmp.TrapListener
	errorsChannel chan error
	logger        log.Component
	status        status.Component
	panicLogLimit *utillog.Limit
	listening     <-chan bool
	runDone       chan struct{}

	// mu orders restarts with start() and stop(): a restart must not drain the startup readiness signal or
	// begin after stop(), and stop() must not close the listener while a restart is opening its socket.
	mu        sync.Mutex
	stopping  bool
	restarted bool
}

type dependencies struct {
	Config config.Component
	Demux  demultiplexer.Component
	Logger log.Component
	Status status.Component
}

// newTrapListener creates a TrapListener and registers it with the lifecycle.
func newTrapListener(lc compdef.Lifecycle, dep dependencies) (listener.Component, error) {
	sender, err := dep.Demux.GetDefaultSender()
	if err != nil {
		return nil, err
	}
	cfg := dep.Config.Get()
	gosnmpListener := gosnmp.NewTrapListener()
	gosnmpListener.Params, err = cfg.BuildSNMPParams(dep.Logger)
	if err != nil {
		return nil, err
	}
	errorsChan := make(chan error, 1)
	tl := &trapListener{
		config:        cfg,
		sender:        sender,
		packets:       make(packet.PacketsChannel, cfg.GetPacketChannelSize()),
		listener:      gosnmpListener,
		errorsChannel: errorsChan,
		logger:        dep.Logger,
		status:        dep.Status,
		panicLogLimit: utillog.NewLogLimit(10, 10*time.Minute),
		runDone:       make(chan struct{}),
	}

	gosnmpListener.OnNewTrap = tl.receiveTrap
	if cfg.Enabled {
		lc.Append(compdef.Hook{
			OnStart: func(_ context.Context) error {
				return tl.start()
			},
			OnStop: func(_ context.Context) error {
				return tl.stop()
			},
		})
	}

	return tl, nil
}

// Packets returns the packets channel to which the listener publishes.
func (t *trapListener) Packets() packet.PacketsChannel {
	return t.packets
}

// start the TrapListener instance.
func (t *trapListener) start() error {
	t.logger.Infof("Start listening for traps on %s", t.config.Addr())
	// Read once here: Close holds the lock Listening() takes while it waits for the listen loop to exit.
	t.listening = t.listener.Listening()
	t.mu.Lock()
	defer t.mu.Unlock()
	go t.run()
	return t.blockUntilReady()
}

// run keeps the gosnmp listener running: gosnmp parses packets on this goroutine without recovering
// panics, so a recovered panic restarts the listen loop instead of stopping the Agent.
func (t *trapListener) run() {
	defer close(t.runDone)
	for {
		panicked, err := t.listen()
		if !panicked {
			if err != nil {
				if t.restarted {
					t.logger.Errorf("SNMP traps listener on %s stopped: %s", t.config.Addr(), err)
				}
				t.errorsChannel <- err
			}
			return
		}
		if !t.prepareRestart() {
			return
		}
	}
}

func (t *trapListener) prepareRestart() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.stopping {
		return false
	}
	// Each Listen call signals readiness on a 1-slot channel; drain it so the next call does not block.
	select {
	case <-t.listening:
	default:
	}
	t.restarted = true
	return true
}

func (t *trapListener) listen() (panicked bool, err error) {
	defer func() {
		if r := recover(); r != nil {
			panicked = true
			if t.panicLogLimit.ShouldLog() {
				t.logger.Warnf("Restarting SNMP traps listener on %s after a panic while handling a packet: %v", t.config.Addr(), r)
			}
		}
	}()
	return false, t.listener.Listen(t.config.Addr()) // blocking call
}

func (t *trapListener) blockUntilReady() error {
	select {
	// Wait for listener to be started and listening to traps.
	// See: https://godoc.org/github.com/gosnmp/gosnmp#TrapListener.Listening
	case <-t.listening:
		return nil
	// If the listener failed to start (eg because it couldn't bind to a socket),
	// we'll get an error here.
	case err := <-t.errorsChannel:
		return fmt.Errorf("error happened when listening for SNMP Traps: %s", err)
	}
}

// stop the current TrapListener instance
func (t *trapListener) stop() error {
	t.mu.Lock()
	t.stopping = true
	restarted := t.restarted
	t.mu.Unlock()

	stopped := make(chan interface{})

	go func() {
		t.logger.Infof("Stop listening on %s", t.config.Addr())
		if restarted {
			// Close only once the restarted Listen has opened its socket; gosnmp does not lock that setup.
			select {
			case <-t.listening:
			case <-t.runDone:
				return
			}
		}
		t.listener.Close()
		close(stopped)
	}()

	select {
	case <-stopped:
	case <-t.runDone:
	case <-time.After(time.Duration(t.config.StopTimeout) * time.Second):
		return fmt.Errorf("TrapListener.Stop() timed out after %d seconds", t.config.StopTimeout)
	}
	return nil
}

func (t *trapListener) receiveTrap(p *gosnmp.SnmpPacket, u *net.UDPAddr) {
	pkt := &packet.SnmpPacket{Content: p, Addr: u, Timestamp: time.Now().UnixMilli(), Namespace: t.config.Namespace, Tags: t.config.Tags}

	if err := validatePacket(p, t.config); err != nil {
		// Omit the sender address: rejected traps may come from any source, and each tag value adds a metric context.
		tags := pkt.GetTagsWithoutDevice()
		t.sender.Count("datadog.snmp_traps.received", 1, "", tags)
		t.logger.Debugf("Invalid credentials from %s on listener %s, dropping traps", u.String(), t.config.Addr())
		t.status.AddTrapsPacketsUnknownCommunityString(1)
		t.sender.Count("datadog.snmp_traps.invalid_packet", 1, "", append(tags, "reason:unknown_community_string"))
		return
	}
	t.sender.Count("datadog.snmp_traps.received", 1, "", pkt.GetTags())
	t.logger.Debugf("Packet received from %s on listener %s", u.String(), t.config.Addr())
	t.status.AddTrapsPackets(1)
	t.packets <- pkt
}

func validatePacket(p *gosnmp.SnmpPacket, c *config.TrapsConfig) error {
	if p.Version == gosnmp.Version3 {
		// v3 Packets are already decrypted and validated by gosnmp
		return nil
	}

	// At least one of the known community strings must match.
	for _, community := range c.CommunityStrings {
		// Simple string equality check, but in constant time to avoid timing attacks
		if subtle.ConstantTimeCompare([]byte(community), []byte(p.Community)) == 1 {
			return nil
		}
	}

	return errors.New("unknown community string")
}
