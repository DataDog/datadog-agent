// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package ndmdiscoveryimpl

import (
	"encoding/json"
	"errors"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/providers/ndm/credentials"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	"github.com/DataDog/datadog-agent/pkg/networkdevice/probe/pingprobe"
)

type stubCredentialStore struct {
	creds map[string]credentials.Credential
	err   error

	mu    sync.Mutex
	loads int
}

func (s *stubCredentialStore) Load() (map[string]credentials.Credential, error) {
	s.mu.Lock()
	s.loads++
	defer s.mu.Unlock()
	if s.err != nil {
		return nil, s.err
	}
	return s.creds, nil
}

func (s *stubCredentialStore) set(creds map[string]credentials.Credential, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.creds, s.err = creds, err
}

func (s *stubCredentialStore) loadCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loads
}

func v2cStore() *stubCredentialStore {
	return &stubCredentialStore{creds: map[string]credentials.Credential{
		"cred-1": {ID: "cred-1", Name: "one", SNMPVersion: "2c", CommunityString: "public"},
		"cred-2": {ID: "cred-2", Name: "two", SNMPVersion: "2c", CommunityString: "other"},
	}}
}

func raw(t *testing.T, kinds map[string]string) map[string]json.RawMessage {
	t.Helper()
	out := map[string]json.RawMessage{}
	for kind, body := range kinds {
		out[kind] = json.RawMessage(body)
	}
	return out
}

func TestParseProbesReadsBothKinds(t *testing.T) {
	params := parseProbes("r1", raw(t, map[string]string{
		"ping": `{"count":3,"interval_ms":200,"timeout_ms":1500}`,
		"snmp": `{"cred_ids":["cred-1"],"port":1161,"timeout_sec":3,"retries":0}`,
	}), logmock.New(t))

	require.NotNil(t, params.Ping)
	assert.Equal(t, 3, params.Ping.Count)
	assert.Equal(t, 200*time.Millisecond, params.Ping.Interval)
	assert.Equal(t, 1500*time.Millisecond, params.Ping.Timeout)

	require.NotNil(t, params.SNMP)
	assert.Equal(t, uint16(1161), params.SNMP.Port)
	assert.Equal(t, 3*time.Second, params.SNMP.Timeout)
	assert.Equal(t, 0, params.SNMP.Retries)
	assert.Equal(t, []string{"cred-1"}, params.SNMP.CredIDs)
}

func TestParseProbesAppliesTheDefaults(t *testing.T) {
	params := parseProbes("r1", raw(t, map[string]string{
		"ping": `{}`,
		"snmp": `{"cred_ids":["cred-1"]}`,
	}), logmock.New(t))

	require.NotNil(t, params.Ping)
	assert.Equal(t, defaultPingCount, params.Ping.Count)
	assert.Equal(t, time.Duration(defaultPingIntervalMs)*time.Millisecond, params.Ping.Interval)
	assert.Equal(t, time.Duration(defaultPingTimeoutMs)*time.Millisecond, params.Ping.Timeout)

	require.NotNil(t, params.SNMP)
	assert.Equal(t, uint16(defaultSNMPPort), params.SNMP.Port)
	assert.Equal(t, time.Duration(defaultSNMPTimeoutSec)*time.Second, params.SNMP.Timeout)
	assert.Equal(t, defaultSNMPRetries, params.SNMP.Retries)
}

func TestParseProbesFallsBackOnAnOutOfBoundsKnob(t *testing.T) {
	params := parseProbes("r1", raw(t, map[string]string{
		"ping": `{"count":9000,"interval_ms":-1,"timeout_ms":4000000}`,
		"snmp": `{"cred_ids":["cred-1"],"port":70000,"timeout_sec":4000,"retries":999}`,
	}), logmock.New(t))

	require.NotNil(t, params.Ping)
	assert.Equal(t, defaultPingCount, params.Ping.Count)
	assert.Equal(t, time.Duration(defaultPingIntervalMs)*time.Millisecond, params.Ping.Interval)
	assert.Equal(t, time.Duration(defaultPingTimeoutMs)*time.Millisecond, params.Ping.Timeout)

	require.NotNil(t, params.SNMP)
	assert.Equal(t, uint16(defaultSNMPPort), params.SNMP.Port)
	assert.Equal(t, time.Duration(defaultSNMPTimeoutSec)*time.Second, params.SNMP.Timeout)
	assert.Equal(t, defaultSNMPRetries, params.SNMP.Retries)
}

func TestParseProbesUsesThePlatformSocketType(t *testing.T) {
	params := parseProbes("r1", raw(t, map[string]string{"ping": `{}`}), logmock.New(t))

	require.NotNil(t, params.Ping)
	assert.Equal(t, pingprobe.DefaultRawSocket(runtime.GOOS), params.Ping.UseRawSocket)
}

func TestParseProbesDropsWhatItCannotUse(t *testing.T) {
	tests := map[string]map[string]string{
		"a malformed ping block":  {"ping": `"not-an-object"`},
		"a malformed snmp block":  {"snmp": `[]`},
		"snmp with no credential": {"snmp": `{"cred_ids":[]}`},
		"a blank credential id":   {"snmp": `{"cred_ids":[""]}`},
		"an unknown kind":         {"ssh": `{}`},
	}

	for name, kinds := range tests {
		t.Run(name, func(t *testing.T) {
			params := parseProbes("r1", raw(t, kinds), logmock.New(t))

			assert.Nil(t, params.Ping)
			assert.Nil(t, params.SNMP)
		})
	}
}

func TestResolveBuildsTheProbeOptionsInProbeOrder(t *testing.T) {
	params := parseProbes("r1", raw(t, map[string]string{
		"ping": `{}`,
		"snmp": `{"cred_ids":["cred-2","cred-1"]}`,
	}), logmock.New(t))

	opts, dropped, err := params.resolve(v2cStore())

	require.NoError(t, err)
	assert.Empty(t, dropped)
	require.NotNil(t, opts.Ping)
	require.NotNil(t, opts.SNMP)
	require.Len(t, opts.SNMP.Credentials, 2)
	assert.Equal(t, "cred-2", opts.SNMP.Credentials[0].ID)
	assert.Equal(t, "cred-1", opts.SNMP.Credentials[1].ID)
	assert.Equal(t, "other", opts.SNMP.Credentials[0].Community)

	fps := opts.Fingerprints()
	require.Len(t, fps, 2)
	assert.Equal(t, opts.Ping.Fingerprint(), fps[0])
}

func TestResolveFailsWhenNoSNMPCredentialResolves(t *testing.T) {
	params := parseProbes("r1", raw(t, map[string]string{
		"ping": `{}`,
		"snmp": `{"cred_ids":["cred-9"]}`,
	}), logmock.New(t))

	_, dropped, err := params.resolve(v2cStore())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "cred-9")
	assert.Empty(t, dropped)
}

func TestResolveFailsWhenTheCredentialFileHasNoCredentials(t *testing.T) {
	params := parseProbes("r1", raw(t, map[string]string{
		"ping": `{}`,
		"snmp": `{"cred_ids":["cred-1"]}`,
	}), logmock.New(t))

	_, _, err := params.resolve(&stubCredentialStore{creds: map[string]credentials.Credential{}})

	require.Error(t, err)
}

func TestResolvePingOnlyNeedsNoCredentials(t *testing.T) {
	params := parseProbes("r1", raw(t, map[string]string{"ping": `{}`}), logmock.New(t))

	opts, dropped, err := params.resolve(&stubCredentialStore{err: errors.New("the secret backend is down")})

	require.NoError(t, err)
	assert.Empty(t, dropped)
	assert.NotNil(t, opts.Ping)
}

func TestResolveProbesWithTheCredentialsThatResolve(t *testing.T) {
	params := parseProbes("r1", raw(t, map[string]string{
		"snmp": `{"cred_ids":["cred-9","cred-1"]}`,
	}), logmock.New(t))

	opts, dropped, err := params.resolve(v2cStore())

	require.NoError(t, err)
	require.NotNil(t, opts.SNMP)
	require.Len(t, opts.SNMP.Credentials, 1)
	assert.Equal(t, "cred-1", opts.SNMP.Credentials[0].ID)
	require.Len(t, dropped, 1)
	assert.Contains(t, dropped[0], "cred-9")
}

func TestResolveCarriesTheContextEngineID(t *testing.T) {
	params := parseProbes("r1", raw(t, map[string]string{
		"snmp": `{"cred_ids":["cred-v3"]}`,
	}), logmock.New(t))

	store := &stubCredentialStore{creds: map[string]credentials.Credential{
		"cred-v3": {
			ID: "cred-v3", Name: "v3", SNMPVersion: "3", User: "test-user",
			ContextName: "test-context", ContextEngineID: "test-engine-id",
		},
	}}

	opts, dropped, err := params.resolve(store)

	require.NoError(t, err)
	require.Empty(t, dropped)
	require.NotNil(t, opts.SNMP)
	require.Len(t, opts.SNMP.Credentials, 1)
	assert.Equal(t, "test-engine-id", opts.SNMP.Credentials[0].ContextEngineID)
}

func TestResolveSurfacesALoadFailureWithoutTheCredentialMaterial(t *testing.T) {
	params := parseProbes("r1", raw(t, map[string]string{
		"snmp": `{"cred_ids":["cred-1"]}`,
	}), logmock.New(t))

	_, _, err := params.resolve(&stubCredentialStore{err: errors.New("the secret backend is down")})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "the secret backend is down")
	assert.NotContains(t, err.Error(), "public")
}

func TestResolveRejectsAnInvalidCredential(t *testing.T) {
	params := parseProbes("r1", raw(t, map[string]string{
		"snmp": `{"cred_ids":["cred-bad"]}`,
	}), logmock.New(t))

	store := &stubCredentialStore{creds: map[string]credentials.Credential{
		"cred-bad": {ID: "cred-bad", Name: "cred-bad", SNMPVersion: "9", CommunityString: "s3cret-community"},
	}}

	_, _, err := params.resolve(store)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "cred-bad")
	assert.NotContains(t, err.Error(), "s3cret-community")
}

func TestResolveReadsTheStoreOnEveryCall(t *testing.T) {
	params := parseProbes("r1", raw(t, map[string]string{
		"snmp": `{"cred_ids":["cred-1"]}`,
	}), logmock.New(t))
	store := v2cStore()

	params.resolve(store)
	params.resolve(store)

	assert.Equal(t, 2, store.loadCount())
}

func TestParseProbesPassesTheLinuxSocketOverride(t *testing.T) {
	raw2 := func(on bool) *bool { return &on }
	tests := map[string]struct {
		body     string
		override *bool
	}{
		"raw on":  {body: `{"linux":{"use_raw_socket":true}}`, override: raw2(true)},
		"raw off": {body: `{"linux":{"use_raw_socket":false}}`, override: raw2(false)},
		"unset":   {body: `{}`},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			params := parseProbes("r1", raw(t, map[string]string{"ping": tc.body}), logmock.New(t))

			require.NotNil(t, params.Ping)
			assert.Equal(t, pingprobe.ResolveRawSocket(runtime.GOOS, tc.override), params.Ping.UseRawSocket)
		})
	}
}
