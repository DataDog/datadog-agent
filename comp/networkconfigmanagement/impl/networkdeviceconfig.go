// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package networkconfigmanagementimpl

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"time"

	"github.com/benbjohnson/clock"

	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	"github.com/DataDog/datadog-agent/pkg/aggregator/sender"
	ncmconfig "github.com/DataDog/datadog-agent/pkg/networkconfigmanagement/config"
	ncmprofile "github.com/DataDog/datadog-agent/pkg/networkconfigmanagement/profile"
	ncmremote "github.com/DataDog/datadog-agent/pkg/networkconfigmanagement/remote"
	ncmreport "github.com/DataDog/datadog-agent/pkg/networkconfigmanagement/report"
	ncmsender "github.com/DataDog/datadog-agent/pkg/networkconfigmanagement/sender"
	ncmstore "github.com/DataDog/datadog-agent/pkg/networkconfigmanagement/store"
	"github.com/DataDog/datadog-agent/pkg/networkconfigmanagement/types"
)

// connFn is a function that gets a connection to a device; it is an argument
// instead of a baked-in method so that A) it is easier to test, and B) it will
// be easy to swap out for non-ssh connections if we ever need to.
type connFn = func(ctx context.Context, device *ncmconfig.DeviceInstance) (ncmremote.Connection, error)

func newNetworkDeviceConfigImpl(
	log log.Component,
	store ncmstore.ConfigStore,
	sender sender.Sender,
	hostname string,
	profiles ncmprofile.Map,
	connectFn connFn,
	clock clock.Clock,
) *networkDeviceConfigImpl {
	return &networkDeviceConfigImpl{
		log:      log,
		store:    store,
		sender:   sender,
		devices:  NewDeviceMap(),
		hostname: hostname,
		profiles: profiles,
		connect:  connectFn,
		clock:    clock,
	}
}

// deviceTimeout is the maximum time to wait when attempting to lock a device.
// Lock contention should be extremely rare - it only happens if two processes
// try to access the same device at the same time, e.g. if a rollback triggers
// at the same time that the NCM check tries to fetch the config.
const deviceTimeout = time.Second * 30

// checkTimeout is the maximum time to wait across every step of an entire
// config check.
const checkTimeout = time.Minute * 5

// rollbackTimeout is the maximum time to wait across every step of a
// rollback: pushing the config and then reporting it.
const rollbackTimeout = time.Minute * 10

type networkDeviceConfigImpl struct {
	log    log.Component
	store  ncmstore.ConfigStore
	sender sender.Sender

	devices *DeviceMap

	inventoryMaxInterval  time.Duration
	lastInventoryReportAt time.Time
	inventoryLock         sync.Mutex
	clock                 clock.Clock
	hostname              string
	profiles              ncmprofile.Map

	connect connFn
}

// RegisterDevice tells the component how to connect to a device.
func (n *networkDeviceConfigImpl) RegisterDevice(device *ncmconfig.DeviceInstance) error {
	var profile *ncmprofile.NCMProfile
	if device.Profile != "" {
		var ok bool
		profile, ok = n.profiles[ncmprofile.ProfileName(device.Profile)]
		if !ok {
			return fmt.Errorf("nonexistent NCM profile %q specified for device %s", device.Profile, device.DeviceID())
		}
	}
	return n.devices.RegisterDevice(context.Background(), device, profile)
}

// SetMaxReportInterval sets a maximum time to wait between sending inventory
// reports - if a check runs and doesn't find any new configs to report, but
// it's been at least this long since the last time inventory was reported, we
// will send an inventory report anyway.
func (n *networkDeviceConfigImpl) SetMaxReportInterval(interval time.Duration) {
	if n.inventoryMaxInterval != 0 && n.inventoryMaxInterval != interval {
		n.log.Warnf("Changing inventory max interval from %v to %v - all check runners are supposed to agree on this", n.inventoryMaxInterval, interval)
	}
	n.inventoryMaxInterval = interval
}

// ReportConfig runs the NCM check - it fetches the running and startup config
// and communicates them to the DD backend, along with an inventory report if
// necessary. The inventory report will be included if the device had new
// configuration, or if more than n.inventoryMaxInterval has elapsed since the
// last time inventory was reported.
func (n *networkDeviceConfigImpl) ReportConfig(ctx context.Context, deviceID string, baseSender sender.Sender) error {
	var log log.Component = NewLogWrapper(n.log, fmt.Sprintf("ncm[%s]: ", deviceID))
	log.Debug("Running config check.")
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	ctx = WithLogger(ctx, log)
	dc, err := n.devices.GetAndLock(ctx, deviceID)
	if err != nil {
		return err
	}
	defer dc.UnlockOrLog(log)
	return n.reportConfig(ctx, dc, baseSender)
}

// reportConfig implements the NCM check, applied to a device context that is
// already locked.
func (n *networkDeviceConfigImpl) reportConfig(ctx context.Context, dc *DeviceContext, baseSender sender.Sender) error {
	startTime := n.clock.Now()
	log := LoggerFromContext(ctx)
	deviceID := dc.device.DeviceID()
	device := dc.device
	sender := ncmsender.NewNCMSender(baseSender, device.Namespace, n.clock, n.hostname)
	sender.SetDeviceTags(dc.GetTags())
	defer sender.Commit()

	if dc.profileSearchBlocked(startTime) {
		log.Debugf("All profiles tested on past runs with no matches.")
		sender.SendNCMCheckFailure(types.ErrNoProfile)
		return fmt.Errorf("no matching NCM profile for device %s", deviceID)
	}

	conn, connErr := n.connectAndEnsureProfile(ctx, dc)
	if connErr != nil {
		sender.SendNCMCheckFailure(connErr.Type())
		return connErr
	}
	defer conn.Close()

	// Update the remote client's device profile to access the correct commands
	conn.SetProfile(dc.profile)

	// dc.profile is now resolved, so refresh the device tags to include it.
	sender.SetDeviceTags(dc.GetTags())
	var nonBlockingErrors []error

	if err := sender.SendDeviceMetadata(deviceID, device.IPAddress); err != nil {
		log.Warnf("failed to send device metadata: %s", err)
		nonBlockingErrors = append(nonBlockingErrors, types.WrapErrorf(types.ErrMetadataSendFailed, "failed to send device metadata: %w", err))
	}

	configs, localStoreChanged, confErrs := retrieveAndStoreBothConfigs(ctx, dc, conn, n.store, sender)
	nonBlockingErrors = append(nonBlockingErrors, confErrs...)

	var inventoryEntries []ncmreport.InventoryEntry
	timeSinceInventory := startTime.Sub(n.getLastInventoryTime())
	hasStore := n.store != nil
	if !hasStore {
		log.Debugf("rollback is disabled, so no inventory will be reported.")
	} else if localStoreChanged {
		log.Debugf("local configstore has updated, so inventory will be reported.")
	} else if timeSinceInventory > n.inventoryMaxInterval {
		log.Debugf("inventory hasn't been reported in %v > %v and so will be reported.", timeSinceInventory, n.inventoryMaxInterval)
	} else {
		log.Debugf("local config store unchanged since last report %v ago (< %v).", timeSinceInventory, n.inventoryMaxInterval)
	}
	if hasStore && (localStoreChanged || timeSinceInventory > n.inventoryMaxInterval) {
		var err error
		inventoryEntries, err = n.buildInventoryReport()
		if err != nil {
			log.Errorf("skipping inventory report due to error: %v", err)
		}
	}
	if len(configs)+len(inventoryEntries) > 0 {
		log.Debugf("Sending NCM payload with %d configs and %d inventory entries", len(configs), len(inventoryEntries))
		err := sender.SendNCMPayload(ncmreport.ToNCMPayload(device.Namespace, n.hostname, configs, inventoryEntries, n.clock.Now().Unix()))
		if err != nil {
			log.Warnf("Failed to send payload to backend: %v", err)
			nonBlockingErrors = append(nonBlockingErrors, types.WrapErrorf(types.ErrPayloadSendFailed, "failed to send payload to backend: %w", err))
		} else if len(inventoryEntries) > 0 {
			n.setLastInventoryTime(n.clock.Now())
		}
	} else {
		log.Debugf("no new config and no need to send inventory data")
	}
	if len(nonBlockingErrors) == 0 {
		sender.SendNCMCheckMetrics(startTime, dc.lastReportTime, true)
		dc.lastReportTime = startTime
		return nil
	}
	errTypes := make([]types.ErrorType, 0, len(nonBlockingErrors))
	for _, nbErr := range nonBlockingErrors {
		errTypes = append(errTypes, types.AsTypedError(nbErr).Type())
	}
	sender.SendNCMCheckFailure(errTypes...)
	sender.SendNCMCheckMetrics(startTime, dc.lastReportTime, false)
	return fmt.Errorf("check completed but with errors: %v", errors.Join(nonBlockingErrors...))
}

func (n *networkDeviceConfigImpl) buildInventoryReport() ([]ncmreport.InventoryEntry, error) {
	if n.store == nil {
		return nil, nil
	}
	configMeta, err := n.store.GetAllConfigMetadata()
	if err != nil {
		return nil, err
	}
	entries := make([]ncmreport.InventoryEntry, 0, len(configMeta))
	for _, m := range configMeta {
		entries = append(entries, ncmreport.InventoryEntry{
			Namespace: m.GetNamespace(),
			ConfigID:  m.ConfigUUID,
			DeviceID:  m.DeviceID,
		})
	}
	return entries, nil
}

// closeOnDone wraps a Connection so that it is closed when ctx ends, as well
// as when Close is called.
//
// Canceling a step doesn't always unblock it: closing an SSH session sends a
// message to the device, and that waits behind any write already stuck on a
// device that stopped reading. Closing the connection fails those writes.
type closeOnDone struct {
	ncmremote.Connection
	stop     func() bool
	once     sync.Once
	closeErr error
}

func newCloseOnDone(ctx context.Context, conn ncmremote.Connection) *closeOnDone {
	c := &closeOnDone{Connection: conn}
	c.stop = context.AfterFunc(ctx, func() { _ = c.closeInner() })
	return c
}

func (c *closeOnDone) closeInner() error {
	c.once.Do(func() { c.closeErr = c.Connection.Close() })
	return c.closeErr
}

// Close closes the connection. It is safe to call more than once.
func (c *closeOnDone) Close() error {
	c.stop()
	return c.closeInner()
}

// connectAndEnsureProfile connects to dc.device and sets the profile on the
// connection, calling findMatchingProfile if dc.profile is not yet set. The
// connection is closed when ctx ends, so the caller must not use it after
// that.
func (n *networkDeviceConfigImpl) connectAndEnsureProfile(ctx context.Context, dc *DeviceContext) (ncmremote.Connection, types.TypedError) {
	log := LoggerFromContext(ctx)
	rawConn, err := n.connect(ctx, dc.device)
	if err != nil {
		log.Errorf("unable to connect to device: %s", err)
		return nil, types.WrapErrorf(types.ErrCannotConnect, "unable to connect to %s: %w", dc.device.DeviceID(), err)
	}
	conn := newCloseOnDone(ctx, rawConn)
	if dc.profile == nil {
		log.Debug("No profile specified, testing known profiles")
		prof, ok, retryErr := n.findMatchingProfile(ctx, conn)
		if !ok {
			_ = conn.Close()
			if retryErr != nil {
				// We couldn't tell whether any profile matches, so don't
				// remember a miss: try again on the next run.
				return nil, types.WrapErrorf(types.ErrCannotConnect, "unable to determine NCM profile for device %s: %w", dc.device.DeviceID(), retryErr)
			}
			dc.noMatchingProfileUntil = n.clock.Now().Add(noMatchingProfileRetryInterval)
			return nil, types.WrapErrorf(types.ErrNoProfile, "no matching NCM profile for device %s", dc.device.DeviceID())
		}
		dc.profile = prof
	}
	conn.SetProfile(dc.profile)
	log.Debugf("Using profile %q", dc.profile.Name)
	return conn, nil
}

// connectVerifiedProfile is like connectAndEnsureProfile, but also guarantees
// that the profile's Verify command has succeeded on the device. It is meant
// for paths that change the device or run arbitrary commands. A profile that
// was just discovered has already been verified; a preconfigured one has not.
func (n *networkDeviceConfigImpl) connectVerifiedProfile(ctx context.Context, dc *DeviceContext) (ncmremote.Connection, types.TypedError) {
	preset := dc.profile != nil
	conn, err := n.connectAndEnsureProfile(ctx, dc)
	if err != nil {
		return nil, err
	}
	if preset && dc.profile.Commands.Verify != nil {
		if verr := conn.Verify(ctx); verr != nil {
			_ = conn.Close()
			return nil, types.WrapErrorf(types.ErrProfileNotMatched, "device %s does not match profile %q: %w", dc.device.DeviceID(), dc.profile.Name, verr)
		}
	}
	return conn, nil
}

// noMatchingProfileRetryInterval is how long a device that matched no profile
// is left alone before we test the profiles again.
const noMatchingProfileRetryInterval = time.Hour

// findMatchingProfile tests each profile until one is successful. If none
// match, retryErr is non-nil when at least one profile could not be tested
// because of a retryable problem (e.g. lost connectivity), meaning the lack of a
// match is not definitive.
func (n *networkDeviceConfigImpl) findMatchingProfile(ctx context.Context, conn ncmremote.Connection) (_ *ncmprofile.NCMProfile, matched bool, retryErr error) {
	logger := LoggerFromContext(ctx)
	logger.Debugf("Testing %d profiles", len(n.profiles))
	for profName, prof := range n.profiles {
		if prof.Commands.Verify == nil {
			continue
		}
		logger.Debugf("testing profile %s", profName)
		conn.SetProfile(prof)
		if err := conn.Verify(ctx); err != nil {
			logger.Debugf("Profile %s does not match: %s", profName, err)
			var typed types.TypedError
			if errors.As(err, &typed) && typed.Type() == types.ErrCannotConnect {
				retryErr = err
			}
			continue
		}
		logger.Infof("Profile match: %s", profName)
		return prof, true, nil
	}
	if retryErr == nil {
		retryErr = ctx.Err()
	}
	return nil, false, retryErr
}

func (n *networkDeviceConfigImpl) getLastInventoryTime() time.Time {
	n.inventoryLock.Lock()
	defer n.inventoryLock.Unlock()
	return n.lastInventoryReportAt
}

func (n *networkDeviceConfigImpl) setLastInventoryTime(now time.Time) {
	n.inventoryLock.Lock()
	defer n.inventoryLock.Unlock()
	n.lastInventoryReportAt = now
}
