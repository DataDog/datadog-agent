// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package ndmdiscoveryimpl

import (
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/providers/ndm/credentials"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	"github.com/DataDog/datadog-agent/pkg/networkdevice/probe"
	"github.com/DataDog/datadog-agent/pkg/networkdevice/probe/pingprobe"
	"github.com/DataDog/datadog-agent/pkg/networkdevice/probe/snmpprobe"
)

// The probe kinds a range can ask for, as they appear in the RC document.
const (
	kindPing = "ping"
	kindSNMP = "snmp"
)

// Defaults and bounds of the ping probe options. An out-of-bounds value falls back to its default.
const (
	defaultPingCount      = 1
	defaultPingIntervalMs = 1000
	defaultPingTimeoutMs  = 1000
	maxPingCount          = 1000
	maxPingIntervalMs     = 3_600_000
	maxPingTimeoutMs      = 3_600_000
)

// Defaults and bounds of the snmp probe options. An out-of-bounds value falls back to its default.
const (
	defaultSNMPPort       = 161
	defaultSNMPTimeoutSec = 2
	defaultSNMPRetries    = 1
	maxSNMPTimeoutSec     = 3600
	maxSNMPRetries        = 100
)

// pingJSON is the ping block of a range's probes object.
type pingJSON struct {
	Count      int            `json:"count"`
	IntervalMs int            `json:"interval_ms"`
	TimeoutMs  int            `json:"timeout_ms"`
	Linux      *pingLinuxJSON `json:"linux"`
}

// pingLinuxJSON is the linux block of a range's ping options.
type pingLinuxJSON struct {
	UseRawSocket *bool `json:"use_raw_socket"`
}

// snmpJSON is the snmp block of a range's probes object.
type snmpJSON struct {
	CredIDs    []string `json:"cred_ids"`
	Port       int      `json:"port"`
	TimeoutSec int      `json:"timeout_sec"`
	Retries    *int     `json:"retries"`
}

// snmpParams is the snmp probe's per-range configuration.
type snmpParams struct {
	Port    uint16
	Timeout time.Duration
	Retries int
	CredIDs []string
}

// probeParams is one range's usable probes. A nil field is a probe that does not run.
type probeParams struct {
	Ping *pingprobe.Options
	SNMP *snmpParams
	// Dropped is why each requested probe that is not in the params was left out.
	Dropped []string
}

func (p probeParams) equal(o probeParams) bool {
	return pingEqual(p.Ping, o.Ping) && p.SNMP.equal(o.SNMP) && slices.Equal(p.Dropped, o.Dropped)
}

func pingEqual(a, b *pingprobe.Options) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func (s *snmpParams) equal(o *snmpParams) bool {
	if s == nil || o == nil {
		return s == o
	}
	return s.Port == o.Port && s.Timeout == o.Timeout && s.Retries == o.Retries && slices.Equal(s.CredIDs, o.CredIDs)
}

// errCredentialsMissing is returned when none of a range's snmp credentials is on this agent.
var errCredentialsMissing = errors.New("none of the snmp credentials the range references is on this agent yet")

// credentialStore reads the credentials of one kind from the Agent configuration.
type credentialStore interface {
	Load() (map[string]credentials.Credential, error)
}

// parseProbes validates one range's probes object, dropping and logging each unusable probe.
func parseProbes(rangeID string, raw map[string]json.RawMessage, logger log.Component) probeParams {
	var params probeParams

	for kind, body := range raw {
		switch kind {
		case kindPing:
			opts, err := parsePing(body, logger)
			if err != nil {
				params.drop(logger, rangeID, fmt.Sprintf("dropping the ping probe: %v", err))
				continue
			}
			params.Ping = opts
		case kindSNMP:
			opts, err := parseSNMP(body, logger)
			if err != nil {
				params.drop(logger, rangeID, fmt.Sprintf("dropping the snmp probe: %v", err))
				continue
			}
			params.SNMP = opts
		default:
			params.drop(logger, rangeID, fmt.Sprintf("dropping the unknown probe %q", kind))
		}
	}
	sort.Strings(params.Dropped)

	return params
}

// drop logs why a requested probe was left out and records the reason for the status.
func (p *probeParams) drop(logger log.Component, rangeID, reason string) {
	logger.Warnf("ndmdiscovery: range %s: %s", rangeID, reason)
	p.Dropped = append(p.Dropped, reason)
}

func parsePing(body json.RawMessage, logger log.Component) (*pingprobe.Options, error) {
	var opts pingJSON
	if err := json.Unmarshal(body, &opts); err != nil {
		return nil, fmt.Errorf("the ping options are not an object: %w", err)
	}

	count := defaultPingCount
	if opts.Count != 0 {
		if opts.Count >= 1 && opts.Count <= maxPingCount {
			count = opts.Count
		} else {
			logger.Warnf("ndmdiscovery: ping count %d is out of range (expected 1-%d), using %d", opts.Count, maxPingCount, defaultPingCount)
		}
	}

	intervalMs := defaultPingIntervalMs
	if opts.IntervalMs != 0 {
		if opts.IntervalMs >= 1 && opts.IntervalMs <= maxPingIntervalMs {
			intervalMs = opts.IntervalMs
		} else {
			logger.Warnf("ndmdiscovery: ping interval_ms %d is out of range (expected 1-%d), using %d", opts.IntervalMs, maxPingIntervalMs, defaultPingIntervalMs)
		}
	}

	timeoutMs := defaultPingTimeoutMs
	if opts.TimeoutMs != 0 {
		if opts.TimeoutMs >= 1 && opts.TimeoutMs <= maxPingTimeoutMs {
			timeoutMs = opts.TimeoutMs
		} else {
			logger.Warnf("ndmdiscovery: ping timeout_ms %d is out of range (expected 1-%d), using %d", opts.TimeoutMs, maxPingTimeoutMs, defaultPingTimeoutMs)
		}
	}

	var override *bool
	if opts.Linux != nil {
		override = opts.Linux.UseRawSocket
	}

	return &pingprobe.Options{
		Count:        count,
		Interval:     time.Duration(intervalMs) * time.Millisecond,
		Timeout:      time.Duration(timeoutMs) * time.Millisecond,
		UseRawSocket: pingprobe.ResolveRawSocket(runtime.GOOS, override),
	}, nil
}

func parseSNMP(body json.RawMessage, logger log.Component) (*snmpParams, error) {
	var opts snmpJSON
	if err := json.Unmarshal(body, &opts); err != nil {
		return nil, fmt.Errorf("the snmp options are not an object: %w", err)
	}
	if len(opts.CredIDs) == 0 {
		return nil, errors.New("cred_ids must hold at least one credential id")
	}
	for _, id := range opts.CredIDs {
		if id == "" {
			return nil, errors.New("every entry of cred_ids must be a credential id")
		}
	}

	port := defaultSNMPPort
	if opts.Port != 0 {
		if opts.Port >= 1 && opts.Port <= 65535 {
			port = opts.Port
		} else {
			logger.Warnf("ndmdiscovery: snmp port %d is out of range (expected 1-65535), using %d", opts.Port, defaultSNMPPort)
		}
	}

	timeoutSec := defaultSNMPTimeoutSec
	if opts.TimeoutSec != 0 {
		if opts.TimeoutSec >= 1 && opts.TimeoutSec <= maxSNMPTimeoutSec {
			timeoutSec = opts.TimeoutSec
		} else {
			logger.Warnf("ndmdiscovery: snmp timeout_sec %d is out of range (expected 1-%d), using %d", opts.TimeoutSec, maxSNMPTimeoutSec, defaultSNMPTimeoutSec)
		}
	}

	retries := defaultSNMPRetries
	if opts.Retries != nil {
		// An explicit zero is a legitimate do-not-retry setting.
		if *opts.Retries >= 0 && *opts.Retries <= maxSNMPRetries {
			retries = *opts.Retries
		} else {
			logger.Warnf("ndmdiscovery: snmp retries %d is out of range (expected 0-%d), using %d", *opts.Retries, maxSNMPRetries, defaultSNMPRetries)
		}
	}

	return &snmpParams{
		Port:    uint16(port),
		Timeout: time.Duration(timeoutSec) * time.Second,
		Retries: retries,
		CredIDs: opts.CredIDs,
	}, nil
}

// resolve builds this cycle's probe options, returning a reason per dropped probe
// and whether none of the snmp credentials the range references is on this agent yet.
func (p probeParams) resolve(store credentialStore) (probe.Options, []string, bool) {
	var (
		opts    probe.Options
		dropped []string
		missing bool
	)

	if p.Ping != nil {
		ping := *p.Ping
		opts.Ping = &ping
	}

	if p.SNMP != nil {
		creds, unusable, err := resolveSNMPCredentials(store, p.SNMP.CredIDs)
		if err != nil {
			missing = errors.Is(err, errCredentialsMissing)
			dropped = append(dropped, fmt.Sprintf("skipping the snmp probe for this cycle: %v", err))
		} else {
			for _, reason := range unusable {
				dropped = append(dropped, "probing without one snmp credential for this cycle: "+reason)
			}
			opts.SNMP = &snmpprobe.Options{
				Port:        p.SNMP.Port,
				Timeout:     p.SNMP.Timeout,
				Retries:     p.SNMP.Retries,
				Credentials: creds,
			}
		}
	}

	return opts, dropped, missing
}

// resolveSNMPCredentials maps a range's credential ids to credentials, in the
// configured order, with a reason per id it had to drop.
func resolveSNMPCredentials(store credentialStore, ids []string) ([]snmpprobe.Credential, []string, error) {
	if len(ids) == 0 {
		return nil, nil, errors.New("the range references no credentials")
	}

	available, err := store.Load()
	if err != nil {
		return nil, nil, err
	}

	var unusable []string
	absent := 0
	creds := make([]snmpprobe.Credential, 0, len(ids))
	for _, id := range ids {
		c, ok := available[id]
		if !ok {
			absent++
			unusable = append(unusable, fmt.Sprintf("credential %q is not available on this agent", id))
			continue
		}
		if err := credentials.Validate(c); err != nil {
			unusable = append(unusable, err.Error())
			continue
		}
		creds = append(creds, snmpprobe.Credential{
			ID:              id,
			Version:         c.SNMPVersion,
			Community:       c.CommunityString,
			User:            c.User,
			AuthProtocol:    c.AuthProtocol,
			AuthKey:         c.AuthKey,
			PrivProtocol:    c.PrivProtocol,
			PrivKey:         c.PrivKey,
			ContextName:     c.ContextName,
			ContextEngineID: c.ContextEngineID,
		})
	}
	if absent == len(ids) {
		return nil, nil, fmt.Errorf("%w: %s", errCredentialsMissing, strings.Join(unusable, "; "))
	}
	if len(creds) == 0 {
		return nil, nil, fmt.Errorf("no credential the range references is usable on this agent: %s", strings.Join(unusable, "; "))
	}
	return creds, unusable, nil
}
