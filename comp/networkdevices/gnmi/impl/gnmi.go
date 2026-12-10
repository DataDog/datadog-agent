// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package gnmiimpl implements the gnmi component interface.
package gnmiimpl

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"reflect"
	"slices"
	"strconv"
	"sync"

	secrets "github.com/DataDog/datadog-agent/comp/core/secrets/def"
	corestatus "github.com/DataDog/datadog-agent/comp/core/status"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	gnmidef "github.com/DataDog/datadog-agent/comp/networkdevices/gnmi/def"
	"github.com/DataDog/datadog-agent/comp/networkdevices/gnmi/impl/profile"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/network-devices/gnmi/client"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/network-devices/gnmi/config"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/network-devices/gnmi/report"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/network-devices/gnmi/status"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// Requires defines the dependencies of the gnmi component.
type Requires struct {
	compdef.In

	Lifecycle compdef.Lifecycle
	Secrets   secrets.Component
}

// Provides defines the output of the gnmi component.
type Provides struct {
	compdef.Out

	Comp           gnmidef.Component
	StatusProvider corestatus.InformationProvider
}

type component struct {
	// ctx is the parent of every device client. It is cancelled on stop.
	ctx    context.Context
	cancel context.CancelFunc

	secrets secrets.Component

	// profiles is the source of device profiles.
	profiles profile.Provider

	mu sync.Mutex
	// devices indexes the current registration by address and port.
	devices map[string]*device
	// live holds every device with a running client, including replaced
	// devices that are still held.
	live map[*device]struct{}
}

type device struct {
	cfg    gnmidef.DeviceConfig
	client *client.Client
	// refs counts the holders returned by Register; guarded by component.mu.
	refs int
}

// NewComponent creates the gnmi component. Device clients run until they are
// unregistered or the component stops.
func NewComponent(reqs Requires) Provides {
	ctx, cancel := context.WithCancel(context.Background())
	comp := &component{
		ctx:      ctx,
		cancel:   cancel,
		secrets:  reqs.Secrets,
		profiles: profile.NewEmbeddedProvider(),
		devices:  make(map[string]*device),
		live:     make(map[*device]struct{}),
	}
	reqs.Lifecycle.Append(compdef.Hook{OnStop: func(context.Context) error {
		comp.stop()
		return nil
	}})
	return Provides{
		Comp:           comp,
		StatusProvider: corestatus.NewInformationProvider(status.NewProvider(comp.statuses)),
	}
}

func deviceKey(address string, port int) string {
	return net.JoinHostPort(address, strconv.Itoa(port))
}

// Register implements gnmidef.Component.
func (c *component) Register(ctx context.Context, cfg gnmidef.DeviceConfig) (gnmidef.Device, error) {
	if cfg.Credentials == nil {
		return nil, errors.New("credentials are required")
	}
	// Fail fast on unusable credentials; the registration ctx is not retained.
	username, password, err := cfg.Credentials.Credentials(ctx)
	if err != nil {
		return nil, fmt.Errorf("resolve credentials failed: %w", err)
	}
	if username == "" || password == "" {
		return nil, errors.New("username and password are required")
	}

	key := deviceKey(cfg.Address, cfg.Port)

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.ctx.Err() != nil {
		return nil, errors.New("gNMI component is stopped")
	}
	if existing, ok := c.devices[key]; ok {
		if reflect.DeepEqual(existing.cfg, cfg) {
			existing.refs++
			return existing, nil
		}
	}

	if !cfg.UseTLS {
		log.Warnf("gNMI device %s:%d: TLS is disabled, credentials are sent in clear text", cfg.Address, cfg.Port)
	}
	gnmiClient, err := client.New(clientConfig(cfg))
	if err != nil {
		return nil, fmt.Errorf("create gNMI client failed: %w", err)
	}
	if err := gnmiClient.Start(c.ctx); err != nil {
		return nil, fmt.Errorf("start gNMI client failed: %w", err)
	}

	// The replaced device keeps running until its holders release it.
	dev := &device{cfg: cfg, client: gnmiClient, refs: 1}
	c.devices[key] = dev
	c.live[dev] = struct{}{}
	return dev, nil
}

// Device implements gnmidef.Component.
func (c *component) Device(address string, port int) (gnmidef.Device, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	dev, ok := c.devices[deviceKey(address, port)]
	if !ok {
		return nil, false
	}
	return dev, true
}

// Unregister implements gnmidef.Component.
func (c *component) Unregister(handle gnmidef.Device) {
	dev, ok := handle.(*device)
	if !ok || dev == nil {
		return
	}
	key := deviceKey(dev.cfg.Address, dev.cfg.Port)

	c.mu.Lock()
	if dev.refs <= 0 {
		c.mu.Unlock()
		return
	}
	dev.refs--
	last := dev.refs == 0
	if last {
		delete(c.live, dev)
		if c.devices[key] == dev {
			delete(c.devices, key)
		}
	}
	c.mu.Unlock()

	if last {
		closeClient(dev.client)
	}
}

// Profile implements gnmidef.Component.
func (c *component) Profile(name string) (*config.ProfileDefinition, error) {
	return c.profiles.Get(name)
}

// Connection implements gnmidef.Component.
func (c *component) Connection(address string, port int) (gnmidef.ConnectionConfig, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	dev, ok := c.devices[deviceKey(address, port)]
	if !ok {
		return gnmidef.ConnectionConfig{}, false
	}
	return dev.cfg.ConnectionConfig, true
}

func (c *component) stop() {
	c.cancel()

	c.mu.Lock()
	devices := c.live
	c.devices = make(map[string]*device)
	c.live = make(map[*device]struct{})
	c.mu.Unlock()

	for dev := range devices {
		closeClient(dev.client)
	}
}

// Devices implements gnmidef.Component.
func (c *component) Devices() []gnmidef.DeviceStatus {
	return c.statuses()
}

func (c *component) statuses() []gnmidef.DeviceStatus {
	c.mu.Lock()
	devices := make([]*device, 0, len(c.live))
	for dev := range c.live {
		devices = append(devices, dev)
	}
	c.mu.Unlock()

	statuses := make([]gnmidef.DeviceStatus, 0, len(devices))
	for _, dev := range devices {
		statuses = append(statuses, dev.Status())
	}
	return statuses
}

func closeClient(gnmiClient *client.Client) {
	if err := gnmiClient.Close(); err != nil {
		log.Warnf("error closing gNMI client: %s", err)
	}
}

func clientConfig(cfg gnmidef.DeviceConfig) client.Config {
	return client.Config{
		Address:            cfg.Address,
		Port:               cfg.Port,
		Credentials:        cfg.Credentials,
		Profile:            cfg.Profile,
		CollectTopology:    cfg.CollectTopology,
		UseTLS:             cfg.UseTLS,
		InsecureSkipVerify: cfg.InsecureSkipVerify,
		SampleInterval:     cfg.SampleInterval,
		Encoding:           cfg.Encoding,
	}
}

// Snapshot implements gnmidef.Device.
func (d *device) Snapshot() gnmidef.Snapshot {
	return d.client.Snapshot()
}

// Status implements gnmidef.Device. All fields are derived from the client at
// call time; nothing is stored.
func (d *device) Status() gnmidef.DeviceStatus {
	_, st := d.SnapshotAndStatus()
	return st
}

// SnapshotAndStatus implements gnmidef.Device. The status is derived from the
// returned snapshot.
func (d *device) SnapshotAndStatus() (gnmidef.Snapshot, gnmidef.DeviceStatus) {
	snapshot := d.client.Snapshot()
	streamState := d.client.StreamState()
	conn := d.client.ConnectionStatus()
	specs := client.SubscriptionPaths(clientConfig(d.cfg))

	st := gnmidef.DeviceStatus{
		Address:             d.cfg.Address,
		Port:                d.cfg.Port,
		Connected:           streamState == client.StreamStateConnected,
		LastUpdate:          conn.LastUpdate,
		ConsecutiveFailures: conn.ConsecutiveFailures,
		AttemptsTotal:       conn.AttemptsTotal,
		FailuresTotal:       conn.FailuresTotal,
		ProfileName:         d.cfg.ProfileName,
		DeviceName:          report.ResolveDeviceHostname(snapshot, d.cfg.Profile.Metadata),
		CollectTopology:     d.cfg.CollectTopology,
		Started:             true,
		Synchronized:        d.client.Synchronized(),
		StreamState:         streamState,
		Transport:           string(d.client.TransportMode()),
		ReconnectCount:      d.client.ReconnectAttempts(),
		ReceivedSamples:     d.client.ReceivedSamples(),
		CachedPaths:         len(snapshot),
		MetricsCollected:    countProfileMetricValues(d.cfg, snapshot),
		EverConnected:       conn.EverConnected,
		LastConnectedAt:     conn.LastConnectedAt,
	}
	// A connected stream clears the connection error and reconnect schedule.
	if !st.Connected {
		if conn.LastError != "" {
			st.LastError = errors.New(conn.LastError)
		}
		st.LastErrorAt = conn.LastErrorAt
		st.NextReconnectAt = conn.NextReconnectAt
	}

	st.SubscriptionPaths = make([]string, 0, len(specs))
	for _, spec := range specs {
		label := spec.String()
		st.SubscriptionPaths = append(st.SubscriptionPaths, label)
		if _, rejected := conn.RejectedSubscriptions[label]; rejected {
			continue
		}
		state := gnmidef.PathPending
		if st.Connected {
			state = gnmidef.PathActive
		}
		st.Paths = append(st.Paths, gnmidef.PathStatus{Path: label, State: state})
	}
	rejectedPaths := slices.Sorted(maps.Keys(conn.RejectedSubscriptions))
	for _, path := range rejectedPaths {
		st.Paths = append(st.Paths, gnmidef.PathStatus{Path: path, State: gnmidef.PathRejected, Error: conn.RejectedSubscriptions[path]})
	}
	return snapshot, st
}

func countProfileMetricValues(cfg gnmidef.DeviceConfig, snapshot gnmidef.Snapshot) int {
	if len(cfg.Profile.Metrics) == 0 || len(snapshot) == 0 {
		return 0
	}

	byPath := make(map[string]int, len(snapshot))
	for _, item := range snapshot {
		byPath[item.Key.Path]++
	}

	total := 0
	for _, metric := range cfg.Profile.Metrics {
		path := metric.Path
		if path == "" {
			continue
		}
		if path[0] != '/' {
			path = "/" + path
		}
		total += byPath[path]
	}
	return total
}
