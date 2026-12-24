// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && test

// Package probe holds probe related files
package probe

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DataDog/datadog-go/v5/statsd"
	manager "github.com/DataDog/ebpf-manager"
	"github.com/google/gopacket/layers"
	gopsutilprocess "github.com/shirou/gopsutil/v4/process"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/DataDog/datadog-agent/comp/core/tagger/types"
	ddebpf "github.com/DataDog/datadog-agent/pkg/ebpf"
	"github.com/DataDog/datadog-agent/pkg/security/config"
	"github.com/DataDog/datadog-agent/pkg/security/ebpf"
	"github.com/DataDog/datadog-agent/pkg/security/ebpf/kernel"
	"github.com/DataDog/datadog-agent/pkg/security/events"
	pconfig "github.com/DataDog/datadog-agent/pkg/security/probe/config"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/cgroup"
	cgroupModel "github.com/DataDog/datadog-agent/pkg/security/resolvers/cgroup/model"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/dentry"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/hash"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/inuse"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/mount"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/path"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/process"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/tags"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/tc"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/usergroup"
	"github.com/DataDog/datadog-agent/pkg/security/secl/containerutils"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	securityprofile "github.com/DataDog/datadog-agent/pkg/security/security_profile"
	"github.com/DataDog/datadog-agent/pkg/security/serializers"
	"github.com/DataDog/datadog-agent/pkg/security/utils"
	"github.com/DataDog/datadog-agent/pkg/util/ktime"
	ddsync "github.com/DataDog/datadog-agent/pkg/util/sync"
)

// selfExeInode returns the inode of the running test binary.
func selfExeInode(t *testing.T) uint64 {
	t.Helper()
	var st unix.Stat_t
	require.NoError(t, unix.Stat("/proc/self/exe", &st), "stat /proc/self/exe")
	return st.Ino
}

// selfStartTime returns the running test process's start time via gopsutil.
func selfStartTime(t *testing.T) time.Time {
	t.Helper()
	proc, err := gopsutilprocess.NewProcess(int32(os.Getpid()))
	require.NoError(t, err, "gopsutil.NewProcess(self)")
	ms, err := proc.CreateTime()
	require.NoError(t, err, "proc.CreateTime")
	return time.UnixMilli(ms)
}

func newTestEBPFProbe() *EBPFProbe {
	fieldHandlers := &EBPFFieldHandlers{}
	p := &EBPFProbe{
		fieldHandlers: fieldHandlers,
	}
	p.eventPool = ddsync.NewTypedPool(func() *model.Event {
		return &model.Event{}
	})
	return p
}

func TestDNSAnswerIPNet(t *testing.T) {
	t.Run("accept IPv4-mapped IPv6 AAAA answer", func(t *testing.T) {
		ipNet, ok := dnsAnswerIPNet(layers.DNSResourceRecord{
			Type: layers.DNSTypeAAAA,
			IP:   net.ParseIP("::ffff:192.0.2.1"),
		})

		assert.True(t, ok)
		assert.Equal(t, net.ParseIP("::ffff:192.0.2.1").To16(), ipNet.IP)
		assert.Equal(t, net.CIDRMask(128, 128), ipNet.Mask)
	})
}

func TestGetPoolEvent(t *testing.T) {
	p := newTestEBPFProbe()

	t.Run("get event from pool assigns field handlers", func(t *testing.T) {
		event := p.getPoolEvent()

		assert.NotNil(t, event)
		assert.Equal(t, p.fieldHandlers, event.FieldHandlers)
	})

	t.Run("get multiple events from pool", func(t *testing.T) {
		event1 := p.getPoolEvent()
		event2 := p.getPoolEvent()

		assert.NotNil(t, event1)
		assert.NotNil(t, event2)
		assert.Equal(t, p.fieldHandlers, event1.FieldHandlers)
		assert.Equal(t, p.fieldHandlers, event2.FieldHandlers)
	})
}

func TestPutBackPoolEvent(t *testing.T) {
	p := newTestEBPFProbe()

	t.Run("put back event with nil ProcessCacheEntry", func(t *testing.T) {
		event := p.getPoolEvent()
		event.ProcessCacheEntry = nil
		// Set some fields to verify they get reset
		event.Type = uint32(model.ExecEventType)
		event.TimestampRaw = 12345

		p.putBackPoolEvent(event)

		// Get a new event from the pool (should be the one we just put back)
		newEvent := p.getPoolEvent()

		// Verify that the event was reset (Type should be 0)
		assert.Equal(t, uint32(0), newEvent.Type)
		assert.Equal(t, uint64(0), newEvent.TimestampRaw)
	})

	t.Run("put back event preserves Os field after reset", func(t *testing.T) {
		event := p.getPoolEvent()
		event.ProcessCacheEntry = nil
		event.Type = uint32(model.ExecEventType)
		event.Os = "linux"

		p.putBackPoolEvent(event)

		// Get a new event from the pool (should be the one we just put back)
		newEvent := p.getPoolEvent()

		// Verify that the Os field is preserved after reset (should be "linux")
		assert.Equal(t, "linux", newEvent.Os)
	})
}

func TestGetAndPutBackPoolEventRoundTrip(t *testing.T) {
	p := newTestEBPFProbe()

	t.Run("round trip get and put back event", func(t *testing.T) {
		// Get an event
		event := p.getPoolEvent()
		assert.NotNil(t, event)
		assert.Equal(t, p.fieldHandlers, event.FieldHandlers)

		// Modify the event
		event.Type = uint32(model.ExecEventType)
		event.TimestampRaw = 99999

		// Put it back
		p.putBackPoolEvent(event)

		// Get another event (should be the same one, reset)
		event2 := p.getPoolEvent()
		assert.Equal(t, uint32(0), event2.Type)
		assert.Equal(t, uint64(0), event2.TimestampRaw)
		assert.Equal(t, p.fieldHandlers, event2.FieldHandlers)
	})
}

func TestNewLoadModuleEventFromProcFSSnapshotTimes(t *testing.T) {
	modulePath := filepath.Join(t.TempDir(), "mod.ko")
	require.NoError(t, os.WriteFile(modulePath, nil, 0o644))
	mtime := time.Date(2024, 5, 6, 7, 8, 9, 123456789, time.UTC)
	require.NoError(t, os.Chtimes(modulePath, mtime, mtime))
	var st unix.Stat_t
	require.NoError(t, unix.Stat(modulePath, &st))

	timeResolver, err := ktime.NewResolver()
	require.NoError(t, err)
	p := newTestEBPFProbe()
	p.Resolvers = &resolvers.EBPFResolvers{TimeResolver: timeResolver}

	event := p.newLoadModuleEventFromProcFSSnapshot(utils.ProcFSModule{Name: "mod"}, modulePath, newSyntheticUnknownLoaderEntry())
	assert.Equal(t, uint64(st.Ctim.Nano()), event.LoadModule.File.CTime)
	assert.Equal(t, uint64(st.Mtim.Nano()), event.LoadModule.File.MTime)
}

type coldBasenamePathResolver struct {
	path.NoOpResolver
	dentryPath string
	dentryErr  error
}

func (r *coldBasenamePathResolver) ResolveDentryFilePath(_ *model.FileFields) (string, error) {
	return r.dentryPath, r.dentryErr
}

func (r *coldBasenamePathResolver) ResolveFullFilePath(_ *model.FileFields, _ *model.PIDContext) (string, string, model.MountSource, model.MountOrigin, error) {
	return r.dentryPath, "", model.MountSourceUnknown, model.MountOriginEvent, r.dentryErr
}

func marshalLoadModuleEventPayload(ino uint64, mountID uint32, name string, loadedFromMemory bool) []byte {
	buf := make([]byte, 272)
	binary.NativeEndian.PutUint64(buf[8:16], ino)
	binary.NativeEndian.PutUint32(buf[16:20], mountID)
	copy(buf[80:136], name)
	if loadedFromMemory {
		binary.NativeEndian.PutUint32(buf[268:272], 1)
	}
	return buf
}

func TestLoadModuleNameFallbackFromFilename(t *testing.T) {
	t.Run("handleRegularEvent derives module name from file basename when kernel name is empty", func(t *testing.T) {
		p := newTestEBPFProbe()
		p.fieldHandlers.resolvers = &resolvers.EBPFResolvers{
			PathResolver: &coldBasenamePathResolver{
				dentryPath: "/lib/modules/6.8.0/kernel/net/netfilter/nf-conntrack-netlink.ko.zst",
			},
		}

		ev := p.getPoolEvent()
		ev.Type = uint32(model.LoadModuleEventType)
		payload := marshalLoadModuleEventPayload(4242, 12, "", false)

		require.True(t, p.handleRegularEvent(ev, 0, uint64(len(payload)), payload))
		assert.Equal(t, "nf_conntrack_netlink", ev.LoadModule.Name)
		assert.Equal(t, "nf-conntrack-netlink.ko.zst", p.fieldHandlers.ResolveFileBasename(ev, &ev.LoadModule.File))
	})

	t.Run("handleRegularEvent preserves kernel module name when present", func(t *testing.T) {
		p := newTestEBPFProbe()
		p.fieldHandlers.resolvers = &resolvers.EBPFResolvers{
			PathResolver: &coldBasenamePathResolver{
				dentryPath: "/lib/modules/6.8.0/kernel/net/netfilter/other-name.ko",
			},
		}

		ev := p.getPoolEvent()
		ev.Type = uint32(model.LoadModuleEventType)
		payload := marshalLoadModuleEventPayload(4242, 12, "explicit_mod", false)

		require.True(t, p.handleRegularEvent(ev, 0, uint64(len(payload)), payload))
		assert.Equal(t, "explicit_mod", ev.LoadModule.Name)
	})

	t.Run("cold basename miss does not finalize empty basename while path can still resolve", func(t *testing.T) {
		p := newTestEBPFProbe()
		pr := &coldBasenamePathResolver{
			dentryErr: assert.AnError,
		}
		p.fieldHandlers.resolvers = &resolvers.EBPFResolvers{
			PathResolver: pr,
		}

		ev := p.getPoolEvent()
		ev.Type = uint32(model.LoadModuleEventType)
		payload := marshalLoadModuleEventPayload(4242, 12, "", false)

		require.True(t, p.handleRegularEvent(ev, 0, uint64(len(payload)), payload))
		assert.Empty(t, ev.LoadModule.Name)
		assert.False(t, ev.LoadModule.File.IsBasenameStrResolved)
		assert.False(t, ev.LoadModule.File.IsPathnameStrResolved)

		pr.dentryErr = nil
		pr.dentryPath = "/tmp/late-resolved-mod.ko"
		assert.Equal(t, "late-resolved-mod.ko", p.fieldHandlers.ResolveFileBasename(ev, &ev.LoadModule.File))
		assert.Equal(t, "/tmp/late-resolved-mod.ko", p.fieldHandlers.ResolveFilePath(ev, &ev.LoadModule.File))
	})
}

func TestSameProcessAsCached(t *testing.T) {
	selfInode := selfExeInode(t)
	selfStart := selfStartTime(t)
	selfPid := uint32(os.Getpid())

	t.Run("self pid with matching cached inode and forktime returns true", func(t *testing.T) {
		pr := &model.Process{PIDContext: model.PIDContext{Pid: selfPid}}
		pr.FileEvent.Inode = selfInode
		pr.ForkTime = selfStart
		assert.True(t, sameProcessAsCached(pr))
	})

	t.Run("zero forktime degrades to inode-only and returns true", func(t *testing.T) {
		pr := &model.Process{PIDContext: model.PIDContext{Pid: selfPid}}
		pr.FileEvent.Inode = selfInode
		assert.True(t, sameProcessAsCached(pr))
	})

	t.Run("self pid with mismatching cached inode returns false", func(t *testing.T) {
		pr := &model.Process{PIDContext: model.PIDContext{Pid: selfPid}}
		pr.FileEvent.Inode = 0xdeadbeef
		pr.ForkTime = selfStart
		assert.False(t, sameProcessAsCached(pr))
	})

	t.Run("self pid with mismatching cached forktime returns false", func(t *testing.T) {
		pr := &model.Process{PIDContext: model.PIDContext{Pid: selfPid}}
		pr.FileEvent.Inode = selfInode
		pr.ForkTime = selfStart.Add(-time.Hour)
		assert.False(t, sameProcessAsCached(pr))
	})

	t.Run("self pid with forktime just outside tolerance returns false", func(t *testing.T) {
		pr := &model.Process{PIDContext: model.PIDContext{Pid: selfPid}}
		pr.FileEvent.Inode = selfInode
		pr.ForkTime = selfStart.Add(startTimeTolerance + time.Second)
		assert.False(t, sameProcessAsCached(pr))
	})

	t.Run("zero cached inode returns false", func(t *testing.T) {
		pr := &model.Process{PIDContext: model.PIDContext{Pid: selfPid}}
		pr.ForkTime = selfStart
		assert.False(t, sameProcessAsCached(pr))
	})

	t.Run("nonexistent pid returns false", func(t *testing.T) {
		pr := &model.Process{PIDContext: model.PIDContext{Pid: uint32(math.MaxInt32)}}
		pr.FileEvent.Inode = selfInode
		pr.ForkTime = selfStart
		assert.False(t, sameProcessAsCached(pr))
	})
}

func TestApplyFullProcessValuesArgs(t *testing.T) {
	pr := &model.Process{
		Argv0:         "/usr/bin/ls",
		Args:          "stale-args-cache",
		Argv:          []string{"stale", "argv", "cache"},
		ArgsTruncated: true,
		ArgsEntry: &model.ArgsEntry{
			Values:           []string{"/usr/bin/ls", "old"},
			Truncated:        true,
			ScrubbedResolved: true,
		},
	}
	originalEntry := pr.ArgsEntry

	full := []string{"/usr/bin/ls", "-al", "/very/long/path"}
	applyFullProcessValues(pr, full, enrichArgs)

	require.NotNil(t, pr.ArgsEntry)
	// fresh allocation so the entry's unexported scrubber cache doesn't leak.
	assert.NotSame(t, originalEntry, pr.ArgsEntry)
	assert.Equal(t, full, pr.ArgsEntry.Values)
	assert.False(t, pr.ArgsEntry.Truncated)
	assert.False(t, pr.ArgsEntry.ScrubbedResolved)
	assert.False(t, pr.ArgsTruncated)
	assert.Empty(t, pr.Args)
	assert.Nil(t, pr.Argv)
	assert.Equal(t, "/usr/bin/ls", pr.Argv0)
}

func TestApplyFullProcessValuesEnvs(t *testing.T) {
	pr := &model.Process{
		Envs:          []string{"stale-envs-cache"},
		Envp:          []string{"stale-envp-cache"},
		EnvsTruncated: true,
		EnvsEntry: &model.EnvsEntry{
			Values:    []string{"PATH=/old"},
			Truncated: true,
		},
	}
	originalEntry := pr.EnvsEntry

	full := []string{"PATH=/usr/bin", "HOME=/root", "LANG=C.UTF-8"}
	applyFullProcessValues(pr, full, enrichEnvs)

	require.NotNil(t, pr.EnvsEntry)
	assert.NotSame(t, originalEntry, pr.EnvsEntry)
	assert.Equal(t, full, pr.EnvsEntry.Values)
	assert.False(t, pr.EnvsEntry.Truncated)
	assert.False(t, pr.EnvsTruncated)
	assert.Nil(t, pr.Envs)
	assert.Nil(t, pr.Envp)
}

// TestEnrichRuleEventSelfPID is the happy path: cached inode matches
// /proc/self/exe, so both argv and envp are backfilled from /proc.
func TestEnrichRuleEventSelfPID(t *testing.T) {
	p := newTestEBPFProbe()

	require.NotEmpty(t, os.Args)
	selfInode := selfExeInode(t)
	selfStart := selfStartTime(t)

	ev := &model.Event{}
	ev.ProcessContext = &model.ProcessContext{
		Process: model.Process{
			PIDContext:    model.PIDContext{Pid: uint32(os.Getpid())},
			Argv0:         os.Args[0],
			ForkTime:      selfStart,
			ArgsTruncated: true,
			ArgsEntry: &model.ArgsEntry{
				Values:    []string{os.Args[0], "fake-truncat..."},
				Truncated: true,
			},
			EnvsTruncated: true,
			EnvsEntry: &model.EnvsEntry{
				Values:    []string{"FAKE_TRUNCATED_ENV=..."},
				Truncated: true,
			},
		},
	}
	ev.ProcessContext.Process.FileEvent.Inode = selfInode

	p.EnrichRuleEvent(ev)

	pr := &ev.ProcessContext.Process

	assert.False(t, pr.ArgsTruncated)
	require.NotNil(t, pr.ArgsEntry)
	assert.False(t, pr.ArgsEntry.Truncated)
	assert.Equal(t, os.Args, pr.ArgsEntry.Values)

	// envp: assert non-empty + a stable key rather than full equality to
	// avoid flakes from env mutation around the call.
	assert.False(t, pr.EnvsTruncated)
	require.NotNil(t, pr.EnvsEntry)
	assert.False(t, pr.EnvsEntry.Truncated)
	require.NotEmpty(t, pr.EnvsEntry.Values)

	hasPATH := false
	for _, e := range pr.EnvsEntry.Values {
		if strings.HasPrefix(e, "PATH=") {
			hasPATH = true
			break
		}
	}
	assert.True(t, hasPATH, "expected PATH= in enriched envp; got %d entries", len(pr.EnvsEntry.Values))
}

// TestEnrichRuleEventGonePID covers the "process has exited" path: stat
// on /proc/<pid>/exe fails, so the cached truncated values are kept.
func TestEnrichRuleEventGonePID(t *testing.T) {
	p := newTestEBPFProbe()

	const fakeArg = "fake-truncated-arg..."
	const fakeEnv = "FAKE_ENV=truncated..."

	ev := &model.Event{}
	ev.ProcessContext = &model.ProcessContext{
		Process: model.Process{
			PIDContext:    model.PIDContext{Pid: uint32(math.MaxInt32)},
			Comm:          "definitely-not-a-real-process",
			Argv0:         "/no/such/binary",
			ArgsTruncated: true,
			ArgsEntry:     &model.ArgsEntry{Values: []string{fakeArg}, Truncated: true},
			EnvsTruncated: true,
			EnvsEntry:     &model.EnvsEntry{Values: []string{fakeEnv}, Truncated: true},
		},
	}
	ev.ProcessContext.Process.FileEvent.Inode = 0xdeadbeef
	origArgsEntry := ev.ProcessContext.Process.ArgsEntry
	origEnvsEntry := ev.ProcessContext.Process.EnvsEntry

	p.EnrichRuleEvent(ev)

	pr := &ev.ProcessContext.Process
	assert.True(t, pr.ArgsTruncated)
	assert.True(t, pr.EnvsTruncated)
	assert.Same(t, origArgsEntry, pr.ArgsEntry)
	assert.Same(t, origEnvsEntry, pr.EnvsEntry)
	assert.Equal(t, []string{fakeArg}, pr.ArgsEntry.Values)
	assert.Equal(t, []string{fakeEnv}, pr.EnvsEntry.Values)
}

// TestEnrichRuleEventExeMismatch covers the PID-reuse path: /proc/<pid>/exe
// is readable but its inode no longer matches the cached one, so we refuse
// to enrich.
func TestEnrichRuleEventExeMismatch(t *testing.T) {
	p := newTestEBPFProbe()

	const fakeArg = "fake-truncated-arg..."
	const fakeEnv = "FAKE_ENV=truncated..."

	ev := &model.Event{}
	ev.ProcessContext = &model.ProcessContext{
		Process: model.Process{
			PIDContext:    model.PIDContext{Pid: uint32(os.Getpid())},
			Comm:          "totally-different-binary",
			Argv0:         "/nope/binary",
			ForkTime:      selfStartTime(t),
			ArgsTruncated: true,
			ArgsEntry:     &model.ArgsEntry{Values: []string{fakeArg}, Truncated: true},
			EnvsTruncated: true,
			EnvsEntry:     &model.EnvsEntry{Values: []string{fakeEnv}, Truncated: true},
		},
	}
	ev.ProcessContext.Process.FileEvent.Inode = 0xdeadbeef
	origArgsEntry := ev.ProcessContext.Process.ArgsEntry
	origEnvsEntry := ev.ProcessContext.Process.EnvsEntry

	p.EnrichRuleEvent(ev)

	pr := &ev.ProcessContext.Process
	assert.True(t, pr.ArgsTruncated)
	assert.True(t, pr.EnvsTruncated)
	assert.Same(t, origArgsEntry, pr.ArgsEntry)
	assert.Same(t, origEnvsEntry, pr.EnvsEntry)
	assert.Equal(t, []string{fakeArg}, pr.ArgsEntry.Values)
	assert.Equal(t, []string{fakeEnv}, pr.EnvsEntry.Values)
}

// TestEnrichRuleEventForkTimeMismatch covers PID reuse where the inode
// coincides (recycled PID re-execed the same binary): the forktime check
// rejects and we keep the cached truncated values.
func TestEnrichRuleEventForkTimeMismatch(t *testing.T) {
	p := newTestEBPFProbe()

	const fakeArg = "fake-truncated-arg..."
	const fakeEnv = "FAKE_ENV=truncated..."

	selfInode := selfExeInode(t)
	staleStart := selfStartTime(t).Add(-time.Hour)

	ev := &model.Event{}
	ev.ProcessContext = &model.ProcessContext{
		Process: model.Process{
			PIDContext:    model.PIDContext{Pid: uint32(os.Getpid())},
			Comm:          "stale-incarnation",
			Argv0:         os.Args[0],
			ForkTime:      staleStart,
			ArgsTruncated: true,
			ArgsEntry:     &model.ArgsEntry{Values: []string{fakeArg}, Truncated: true},
			EnvsTruncated: true,
			EnvsEntry:     &model.EnvsEntry{Values: []string{fakeEnv}, Truncated: true},
		},
	}
	ev.ProcessContext.Process.FileEvent.Inode = selfInode
	origArgsEntry := ev.ProcessContext.Process.ArgsEntry
	origEnvsEntry := ev.ProcessContext.Process.EnvsEntry

	p.EnrichRuleEvent(ev)

	pr := &ev.ProcessContext.Process
	assert.True(t, pr.ArgsTruncated)
	assert.True(t, pr.EnvsTruncated)
	assert.Same(t, origArgsEntry, pr.ArgsEntry)
	assert.Same(t, origEnvsEntry, pr.EnvsEntry)
	assert.Equal(t, []string{fakeArg}, pr.ArgsEntry.Values)
	assert.Equal(t, []string{fakeEnv}, pr.EnvsEntry.Values)
}

func TestCredentialEndpointKey(t *testing.T) {
	// matches how parser.h fills flow_t: IPv4 in the first word only
	nativeU64 := func(b ...byte) uint64 {
		var raw [8]byte
		copy(raw[:], b)
		return binary.NativeEndian.Uint64(raw[:])
	}

	for _, tc := range []struct {
		name     string
		addr     string
		expected [2]uint64
	}{
		{
			name:     "imds ipv4",
			addr:     "169.254.169.254",
			expected: [2]uint64{nativeU64(169, 254, 169, 254), 0},
		},
		{
			name:     "eks pod identity ipv4",
			addr:     "169.254.170.23",
			expected: [2]uint64{nativeU64(169, 254, 170, 23), 0},
		},
		{
			name: "eks pod identity ipv6",
			addr: "fd00:ec2::23",
			expected: [2]uint64{
				nativeU64(0xfd, 0x00, 0x0e, 0xc2, 0x00, 0x00, 0x00, 0x00),
				nativeU64(0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x23),
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			addr, err := netip.ParseAddr(tc.addr)
			require.NoError(t, err)
			assert.Equal(t, tc.expected, credentialEndpointKey(addr))
		})
	}
}

func TestCredentialEndpointKeyIPv4MappedIsNotIPv6(t *testing.T) {
	// a 4-in-6 address must not produce the same key as plain IPv4
	mapped := netip.MustParseAddr("::ffff:169.254.169.254")
	plain := netip.MustParseAddr("169.254.169.254")

	assert.NotEqual(t, credentialEndpointKey(plain), credentialEndpointKey(mapped))
}

func newTestProcessResolver(t *testing.T) *process.EBPFResolver {
	t.Helper()

	timeResolver, err := ktime.NewResolver()
	require.NoError(t, err)

	cgroupResolver, err := cgroup.NewResolver(nil, nil, nil)
	require.NoError(t, err)

	userGroupResolver, err := usergroup.NewResolver(cgroupResolver)
	require.NoError(t, err)

	resolver, err := process.NewEBPFResolver(nil, &pconfig.Config{}, &statsd.NoOpClient{}, nil, nil, nil, userGroupResolver, timeResolver, &path.NoOpResolver{}, nil, nil, process.NewResolverOpts())
	require.NoError(t, err)

	return resolver
}

func seedProcessCacheEntry(t *testing.T, resolver *process.EBPFResolver, pid uint32) *model.ProcessCacheEntry {
	t.Helper()

	pce := resolver.NewProcessCacheEntry(model.PIDContext{Pid: pid, Tid: pid})
	pce.ForkTime = time.Now()
	pce.PPid = 1
	pce.FileEvent.Inode = 4242

	forkEvent := model.NewFakeEvent()
	forkEvent.Type = uint32(model.ForkEventType)
	forkEvent.ProcessCacheEntry = pce
	forkEvent.PIDContext = pce.PIDContext
	forkEvent.ProcessContext = &pce.ProcessContext
	require.NoError(t, resolver.AddForkEntry(forkEvent, model.CGroupContext{}, nil))

	return pce
}

// TestApplyPostDispatchProcessUpdates checks that the process context changes carried by an
// event are applied by applyPostDispatchProcessUpdates, i.e. only after the event has been
// dispatched and evaluated, not before.
// This ensures that rules such as "imds.aws.security_credentials.access_key_id not in process.aws_security_credentials.access_key_id"
// can match
func TestApplyPostDispatchProcessUpdates(t *testing.T) {
	const pid = uint32(4242)
	const accessKeyID = "ASIAIOSFODNN7EXAMPLE"

	tests := []struct {
		name   string
		evType model.EventType
		setup  func(pce *model.ProcessCacheEntry, e *model.Event)
		before func(t *testing.T, pce *model.ProcessCacheEntry)
		after  func(t *testing.T, pce *model.ProcessCacheEntry)
	}{
		{
			name:   "setuid",
			evType: model.SetuidEventType,
			setup: func(pce *model.ProcessCacheEntry, e *model.Event) {
				pce.Credentials.UID = 1000
				e.SetUID.UID = 2000
			},
			before: func(t *testing.T, pce *model.ProcessCacheEntry) { assert.Equal(t, uint32(1000), pce.Credentials.UID) },
			after:  func(t *testing.T, pce *model.ProcessCacheEntry) { assert.Equal(t, uint32(2000), pce.Credentials.UID) },
		},
		{
			name:   "setgid",
			evType: model.SetgidEventType,
			setup: func(pce *model.ProcessCacheEntry, e *model.Event) {
				pce.Credentials.GID = 1000
				e.SetGID.GID = 2000
			},
			before: func(t *testing.T, pce *model.ProcessCacheEntry) { assert.Equal(t, uint32(1000), pce.Credentials.GID) },
			after:  func(t *testing.T, pce *model.ProcessCacheEntry) { assert.Equal(t, uint32(2000), pce.Credentials.GID) },
		},
		{
			name:   "capset",
			evType: model.CapsetEventType,
			setup: func(pce *model.ProcessCacheEntry, e *model.Event) {
				pce.Credentials.CapEffective = 0
				e.Capset.CapEffective = 42
			},
			before: func(t *testing.T, pce *model.ProcessCacheEntry) {
				assert.Equal(t, uint64(0), pce.Credentials.CapEffective)
			},
			after: func(t *testing.T, pce *model.ProcessCacheEntry) {
				assert.Equal(t, uint64(42), pce.Credentials.CapEffective)
			},
		},
		{
			name:   "imds received response",
			evType: model.IMDSEventType,
			setup: func(_ *model.ProcessCacheEntry, e *model.Event) {
				e.IMDS.Type = model.IMDSResponseType
				e.NetworkContext.NetworkDirection = uint32(model.Ingress)
				e.IMDS.AWS.SecurityCredentials.AccessKeyID = accessKeyID
			},
			before: func(t *testing.T, pce *model.ProcessCacheEntry) { assert.Empty(t, pce.AWSSecurityCredentials) },
			after: func(t *testing.T, pce *model.ProcessCacheEntry) {
				require.Len(t, pce.AWSSecurityCredentials, 1)
				assert.Equal(t, accessKeyID, pce.AWSSecurityCredentials[0].AccessKeyID)
			},
		},
		{
			name:   "imds sent response",
			evType: model.IMDSEventType,
			setup: func(_ *model.ProcessCacheEntry, e *model.Event) {
				e.IMDS.Type = model.IMDSResponseType
				e.NetworkContext.NetworkDirection = uint32(model.Egress)
				e.IMDS.AWS.SecurityCredentials.AccessKeyID = accessKeyID
			},
			before: func(t *testing.T, pce *model.ProcessCacheEntry) { assert.Empty(t, pce.AWSSecurityCredentials) },
			after:  func(t *testing.T, pce *model.ProcessCacheEntry) { assert.Empty(t, pce.AWSSecurityCredentials) },
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resolver := newTestProcessResolver(t)
			pce := seedProcessCacheEntry(t, resolver, pid)

			p := newTestEBPFProbe()
			p.Resolvers = &resolvers.EBPFResolvers{ProcessResolver: resolver}

			event := model.NewFakeEvent()
			event.Type = uint32(tc.evType)
			event.PIDContext = model.PIDContext{Pid: pid, Tid: pid}
			event.ProcessContext = &pce.ProcessContext
			tc.setup(pce, event)

			// pre-update: the value carried by the event is not yet on the process context
			tc.before(t, pce)

			p.applyPostDispatchProcessUpdates(event)

			// the post-dispatch step is what applies it
			tc.after(t, pce)
		})
	}
}

func TestReadsFile(t *testing.T) {
	for _, tc := range []struct {
		name   string
		retval int64
		flags  uint32
		want   bool
	}{
		{"read", 3, unix.O_RDONLY, true},
		{"read and write", 3, unix.O_RDWR, true},
		{"write", 3, unix.O_WRONLY | unix.O_CREAT | unix.O_TRUNC, false},
		{"path", 3, unix.O_PATH, false},
		{"refused", -int64(unix.EACCES), unix.O_RDONLY, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			open := &model.OpenEvent{Flags: tc.flags}
			open.Retval = tc.retval
			if got := readsFile(open); got != tc.want {
				t.Errorf("readsFile = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestProcfsScript checks that the replay takes the script of a process read
// from procfs, and leaves the processes of exec events, which name their
// script, as they are.
func TestProcfsScript(t *testing.T) {
	args := &model.ArgsEntry{Values: []string{"/usr/bin/python3", "/opt/app/daemon.py"}}
	tests := []struct {
		name   string
		source uint64
		args   *model.ArgsEntry
		want   string
	}{
		{"snapshot", model.ProcessCacheEntryFromSnapshot, args, "/opt/app/daemon.py"},
		{"procfs", model.ProcessCacheEntryFromProcFS, args, "/opt/app/daemon.py"},
		{"exec event", model.ProcessCacheEntryFromEvent, args, ""},
		{"kernel map", model.ProcessCacheEntryFromKernelMap, args, ""},
		{"no arguments", model.ProcessCacheEntryFromSnapshot, nil, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			entry := &model.ProcessCacheEntry{}
			entry.Comm = "daemon.py"
			entry.FileEvent.SetPathnameStr("/usr/bin/python3.12")
			entry.Source = tt.source
			entry.ArgsEntry = tt.args
			assert.Equal(t, tt.want, procfsScript(entry))
		})
	}
}

// TestCreditScript checks that the replay leaves the stats of a script to the
// usage recorder, where one runs.
func TestCreditScript(t *testing.T) {
	p := &EBPFProbe{Resolvers: &resolvers.EBPFResolvers{}}
	entry := &model.ProcessCacheEntry{}
	entry.Pid, entry.ContainerContext.ContainerID = 42, "c1"
	p.creditScript(entry, "/opt/app/daemon.py")
	recorder := inuse.NewTestRecorder()
	p.Resolvers.UsageRecorder = recorder
	p.creditScript(entry, "/opt/app/daemon.py")
	assert.Equal(t, map[uint32]string{42: "/opt/app/daemon.py"}, recorder.WaitingScripts())
}

type fakeContainerTagger struct {
	tags []string
}

func (f *fakeContainerTagger) Tag(_ types.EntityID, _ types.TagCardinality) ([]string, error) {
	return f.tags, nil
}

func (f *fakeContainerTagger) GlobalTags(_ types.TagCardinality) ([]string, error) {
	return nil, nil
}

type failingMountFSFieldHandlers struct {
	*model.FakeFieldHandlers
	failingMountID uint32
}

func (fh *failingMountFSFieldHandlers) ResolveFileFilesystem(ev *model.Event, f *model.FileEvent) string {
	if f.MountID == fh.failingMountID {
		ev.SetPathResolutionError(f, assert.AnError)
		return ""
	}
	return fh.FakeFieldHandlers.ResolveFileFilesystem(ev, f)
}

// mountFSFieldHandlers resolves filesystems with the mount resolver
type mountFSFieldHandlers struct {
	*model.FakeFieldHandlers
	ebpf *EBPFFieldHandlers
}

func (fh *mountFSFieldHandlers) ResolveFileFilesystem(ev *model.Event, f *model.FileEvent) string {
	return fh.ebpf.ResolveFileFilesystem(ev, f)
}

type serializingWildcardHandler struct{}

func (serializingWildcardHandler) HandleEvent(ev *model.Event) {
	ev.Rules = append(ev.Rules, model.NewMatchedRule("rule_1", "1.0", nil, "pol", "1.0"))
	_ = serializers.NewEventSerializer(ev, nil, nil)
}

func TestNewContainerPlaceholder(t *testing.T) {
	const containerID = containerutils.ContainerID("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")

	cgr, err := cgroup.NewResolver(&statsd.NoOpClient{}, nil, nil)
	require.NoError(t, err)
	require.NotNil(t, cgr.Add(model.CGroupContext{
		CGroupID:      containerutils.CGroupID("/docker/" + string(containerID)),
		CGroupPathKey: model.PathKey{Inode: 4242, MountID: 1},
	}))
	require.NotNil(t, cgr.Add(model.CGroupContext{
		CGroupID:      "/system.slice/foo.service",
		CGroupPathKey: model.PathKey{Inode: 4343, MountID: 1},
	}))

	p := &EBPFProbe{Resolvers: &resolvers.EBPFResolvers{CGroupResolver: cgr}, kernelTracksCGroupID: true}
	pidContext := model.PIDContext{Pid: 42, Tid: 43, MntNS: 7}
	cgroupOf := func(inode uint64) model.CGroupContext {
		return model.CGroupContext{CGroupPathKey: model.PathKey{Inode: inode, MountID: 1}}
	}

	entry := p.newContainerPlaceholder(pidContext, cgroupOf(4242))
	require.NotNil(t, entry)
	cgroupEntry := cgr.GetCacheEntryByInode(4242)
	assert.Equal(t, containerID, entry.ContainerContext.ContainerID)
	assert.Equal(t, cgroupEntry.GetContainerContext(), entry.ContainerContext)
	assert.Equal(t, cgroupEntry.GetCGroupContext(), entry.CGroup)
	assert.Equal(t, pidContext, entry.PIDContext)
	assert.EqualValues(t, model.ProcessCacheEntryFromPlaceholder, entry.Source)
	assert.Nil(t, entry.Ancestor)
	assert.NotSame(t, entry, p.newContainerPlaceholder(pidContext, cgroupOf(4242)), "each event gets its own placeholder")
	assert.NotSame(t, model.GetPlaceholderProcessCacheEntry(pidContext), entry, "the shared placeholder must not be reused")

	assert.Nil(t, p.newContainerPlaceholder(pidContext, cgroupOf(4343)), "a host cgroup has no container")
	assert.Nil(t, p.newContainerPlaceholder(pidContext, cgroupOf(4444)), "the cgroup is unknown")
	assert.Nil(t, p.newContainerPlaceholder(pidContext, model.CGroupContext{}), "the kernel doesn't know the process")

	p.kernelTracksCGroupID = false
	assert.Nil(t, p.newContainerPlaceholder(pidContext, cgroupOf(4242)), "the cgroup reported by the kernel can be stale")
}

func TestSetProcessContextContainerPlaceholder(t *testing.T) {
	const containerID = containerutils.ContainerID("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")

	cgr, err := cgroup.NewResolver(&statsd.NoOpClient{}, nil, nil)
	require.NoError(t, err)
	require.NotNil(t, cgr.Add(model.CGroupContext{
		CGroupID:      containerutils.CGroupID("/docker/" + string(containerID)),
		CGroupPathKey: model.PathKey{Inode: 4242, MountID: 1},
	}))
	// the process resolver isn't snapshotted, so that no process can be resolved
	ebpfResolvers := &resolvers.EBPFResolvers{CGroupResolver: cgr, ProcessResolver: newTestProcessResolver(t)}
	p := &EBPFProbe{
		Resolvers:            ebpfResolvers,
		fieldHandlers:        &EBPFFieldHandlers{resolvers: ebpfResolvers},
		kernelTracksCGroupID: true,
	}
	cgroupContext := model.CGroupContext{CGroupPathKey: model.PathKey{Inode: 4242, MountID: 1}}

	tests := []struct {
		name        string
		eventType   model.EventType
		isKworker   bool
		containerID containerutils.ContainerID
		err         error
	}{
		{"unresolved process", model.FileOpenEventType, false, containerID, model.ErrNoProcessContext},
		{"DNS request of an unresolved process", model.DNSEventType, false, containerID, nil},
		{"kworker", model.FileOpenEventType, true, "", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			event := model.NewFakeEvent()
			event.PIDContext = model.PIDContext{Pid: 42, Tid: 42, IsKworker: tt.isKworker}

			require.True(t, p.setProcessContext(tt.eventType, event, cgroupContext))

			assert.Equal(t, tt.containerID, event.ProcessContext.ContainerContext.ContainerID)
			assert.Equal(t, tt.err, event.Error)
			assert.False(t, needsDNSRequestTracking(event))
			assert.True(t, model.GetPlaceholderProcessCacheEntry(event.PIDContext).ContainerContext.IsNull(), "the shared placeholder must not get the container")
		})
	}
}

// newV2DispatchTestProbe returns a probe dispatching events to v2 profiles, containerID running the my-app image
func newV2DispatchTestProbe(t *testing.T, containerID containerutils.ContainerID, sendAnomalyDetection func(*model.Event)) (*EBPFProbe, *securityprofile.ManagerV2) {
	cfg := &config.Config{
		RuntimeSecurity: &config.RuntimeSecurityConfig{
			RuntimeEnabled:                                  true,
			SecurityProfileEnabled:                          true,
			SecurityProfileV2Enabled:                        true,
			SecurityProfileMaxImageTags:                     20,
			AnomalyDetectionEnabled:                         true,
			SecurityProfileV2EventTypes:                     []model.EventType{model.ExecEventType, model.FileOpenEventType},
			SecurityProfileV2MaxDumpSize:                    func() int { return 1 << 20 },
			SecurityProfileV2ProfileReportingDelayTimeBased: true,
			SecurityProfileDNSMatchMaxDepth:                 3,
			SecurityProfileCleanupDelay:                     time.Minute,
			ActivityDumpLocalStorageDirectory:               t.TempDir(),
			ActivityDumpLocalStorageMaxDumpsCount:           10,
		},
	}

	cgr, err := cgroup.NewResolver(&statsd.NoOpClient{}, nil, nil)
	require.NoError(t, err)
	require.NotNil(t, cgr.Add(model.CGroupContext{
		CGroupID:      containerutils.CGroupID("/docker/" + string(containerID)),
		CGroupPathKey: model.PathKey{Inode: 4242, MountID: 1},
	}))

	timeResolver, err := ktime.NewResolver()
	require.NoError(t, err)

	ebpfResolvers := &resolvers.EBPFResolvers{
		CGroupResolver: cgr,
		TagsResolver:   tags.NewResolver(0, &fakeContainerTagger{tags: []string{"image_name:my-app", "image_tag:v1"}}, cgr, nil),
		TimeResolver:   timeResolver,
		HashResolver:   &hash.Resolver{},
	}

	pm, err := securityprofile.NewManagerV2(
		cfg,
		&statsd.NoOpClient{},
		nil,
		ebpfResolvers,
		&kernel.Version{},
		nil,
		sendAnomalyDetection,
		nil,
		"test-host",
		time.Now(),
		nil,
	)
	require.NoError(t, err)

	baseProbe := &Probe{Config: cfg}
	require.NoError(t, baseProbe.AddEventHandler(serializingWildcardHandler{}))

	p := &EBPFProbe{
		probe:          baseProbe,
		config:         cfg,
		Resolvers:      ebpfResolvers,
		profileManager: pm,
	}
	p.monitors = &EBPFMonitors{ebpfProbe: p}
	return p, pm
}

func TestDispatchEventV2SerializerAncestorError(t *testing.T) {
	const containerID = containerutils.ContainerID("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")

	var anomalies []*model.Event
	p, pm := newV2DispatchTestProbe(t, containerID, func(event *model.Event) {
		anomalies = append(anomalies, event)
	})

	fh := &failingMountFSFieldHandlers{
		FakeFieldHandlers: &model.FakeFieldHandlers{},
		failingMountID:    999,
	}

	child := model.NewPlaceholderProcessCacheEntry(42, 42, false)
	child.ContainerContext.ContainerID = containerID
	child.FileEvent.PathnameStr = "/usr/bin/app"
	child.FileEvent.BasenameStr = "app"
	child.FileEvent.Inode = 42
	child.FileEvent.MountID = 1

	parent := model.NewPlaceholderProcessCacheEntry(2, 2, false)
	parent.ContainerContext.ContainerID = containerID
	parent.FileEvent.PathnameStr = "/bin/sh"
	parent.FileEvent.BasenameStr = "sh"
	parent.FileEvent.Inode = 2
	parent.FileEvent.MountID = 1

	grandparent := model.NewPlaceholderProcessCacheEntry(1, 1, false)
	grandparent.FileEvent.PathnameStr = "/usr/bin/containerd-shim-runc-v2"
	grandparent.FileEvent.BasenameStr = "containerd-shim-runc-v2"
	grandparent.FileEvent.Inode = 1
	grandparent.FileEvent.MountID = 1
	grandparent.LinuxBinprm.FileEvent.PathnameStr = "/lib64/ld-linux.so.2"
	grandparent.LinuxBinprm.FileEvent.Inode = 99
	grandparent.LinuxBinprm.FileEvent.MountID = 999

	parent.Ancestor = grandparent
	parent.Parent = &grandparent.Process
	child.Ancestor = parent
	child.Parent = &parent.Process

	ev := model.NewFakeEvent()
	ev.Type = uint32(model.FileOpenEventType)
	ev.Timestamp = time.Now()
	ev.TimestampRaw = uint64(ev.Timestamp.UnixNano())
	ev.FieldHandlers = fh
	ev.ProcessCacheEntry = child
	ev.ProcessContext = &child.ProcessContext
	ev.Open.File.PathnameStr = "/tmp/ok"
	ev.Open.File.BasenameStr = "ok"
	ev.Open.File.Inode = 100
	ev.Open.File.MountID = 1

	p.DispatchEvent(ev, false)

	require.NoError(t, ev.Error)
	require.ErrorIs(t, grandparent.LinuxBinprm.FileEvent.PathResolutionError, assert.AnError)

	selector, err := cgroupModel.NewWorkloadSelector("my-app", "*")
	require.NoError(t, err)
	secprof := pm.GetProfile(selector)
	require.NotNil(t, secprof)
	require.Len(t, secprof.ActivityTree.ProcessNodes, 1)
	require.Len(t, secprof.ActivityTree.ProcessNodes[0].Children, 1)
	appNode := secprof.ActivityTree.ProcessNodes[0].Children[0]
	require.Contains(t, appNode.Files, "tmp")
	require.Contains(t, appNode.Files["tmp"].Children, "ok")
	okFileNode := appNode.Files["tmp"].Children["ok"]
	require.Len(t, okFileNode.MatchedRules, 1)
	assert.Equal(t, "rule_1", okFileNode.MatchedRules[0].RuleID)

	require.Len(t, anomalies, 1)
	assert.True(t, anomalies[0].IsAnomalyDetectionEvent())
	require.Len(t, anomalies[0].Rules, 1)
	assert.Equal(t, "rule_1", anomalies[0].Rules[0].RuleID)

	badEv := model.NewFakeEvent()
	badEv.Type = uint32(model.FileOpenEventType)
	badEv.Timestamp = time.Now()
	badEv.TimestampRaw = uint64(badEv.Timestamp.UnixNano())
	badEv.FieldHandlers = fh
	badEv.ProcessCacheEntry = child
	badEv.ProcessContext = &child.ProcessContext
	badEv.Open.File.PathnameStr = "/tmp/op-bad"
	badEv.Open.File.BasenameStr = "op-bad"
	badEv.Open.File.Inode = 101
	badEv.Open.File.MountID = 999

	p.DispatchEvent(badEv, false)

	require.ErrorIs(t, badEv.Error, assert.AnError)
	assert.NotContains(t, appNode.Files["tmp"].Children, "op-bad")
	assert.Len(t, anomalies, 1)

	parent.LinuxBinprm.FileEvent.PathnameStr = "/lib64/ld-linux.so.2"
	parent.LinuxBinprm.FileEvent.Inode = 98
	parent.LinuxBinprm.FileEvent.MountID = 999

	parentErrEv := model.NewFakeEvent()
	parentErrEv.Type = uint32(model.FileOpenEventType)
	parentErrEv.Timestamp = time.Now()
	parentErrEv.TimestampRaw = uint64(parentErrEv.Timestamp.UnixNano())
	parentErrEv.FieldHandlers = fh
	parentErrEv.ProcessCacheEntry = child
	parentErrEv.ProcessContext = &child.ProcessContext
	parentErrEv.Open.File.PathnameStr = "/tmp/parent-bad"
	parentErrEv.Open.File.BasenameStr = "parent-bad"
	parentErrEv.Open.File.Inode = 102
	parentErrEv.Open.File.MountID = 1

	p.DispatchEvent(parentErrEv, false)

	require.ErrorIs(t, parentErrEv.Error, assert.AnError)
	assert.NotContains(t, appNode.Files["tmp"].Children, "parent-bad")
	assert.Len(t, anomalies, 1)
}

func TestDispatchEventV2NoProcessContext(t *testing.T) {
	const containerID = containerutils.ContainerID("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")

	p, pm := newV2DispatchTestProbe(t, containerID, func(*model.Event) {})

	mr, err := mount.NewResolver(&statsd.NoOpClient{}, nil, mount.ResolverOpts{})
	require.NoError(t, err)
	require.NoError(t, mr.Insert(model.Mount{MountID: 1, MountPointStr: "/", Path: "/", RootStr: "/", FSType: "ext4"}))
	fh := &mountFSFieldHandlers{
		FakeFieldHandlers: &model.FakeFieldHandlers{},
		ebpf:              &EBPFFieldHandlers{resolvers: &resolvers.EBPFResolvers{MountResolver: mr}},
	}

	placeholder := model.NewPlaceholderProcessCacheEntry(42, 42, false)
	placeholder.ContainerContext.ContainerID = containerID

	ev := model.NewFakeEvent()
	ev.Type = uint32(model.FileOpenEventType)
	ev.Timestamp = time.Now()
	ev.TimestampRaw = uint64(ev.Timestamp.UnixNano())
	ev.FieldHandlers = fh
	ev.ProcessCacheEntry = placeholder
	ev.ProcessContext = &placeholder.ProcessContext
	ev.Error = model.ErrNoProcessContext
	ev.Open.File.PathnameStr = "/tmp/ok"
	ev.Open.File.BasenameStr = "ok"
	ev.Open.File.Inode = 100
	ev.Open.File.MountID = 1

	p.DispatchEvent(ev, false)

	assert.Equal(t, model.ErrNoProcessContext, ev.Error)
	assert.Equal(t, model.UnknownFS, placeholder.FileEvent.Filesystem)

	selector, err := cgroupModel.NewWorkloadSelector("my-app", "*")
	require.NoError(t, err)
	secprof := pm.GetProfile(selector)
	require.NotNil(t, secprof)
	require.NotNil(t, secprof.ActivityTree.UnattributedActivity)
	assert.Contains(t, secprof.ActivityTree.UnattributedActivity.Files, "tmp")
}

func TestFilesystemResolutionError(t *testing.T) {
	var notCritical *path.ErrPathResolutionNotCritical
	var critical *path.ErrPathResolution

	kernelMount := filesystemResolutionError(3, 42, fmt.Errorf("%w (mount_id=3 < min_mount_id=20)", mount.ErrMountKernelID))
	assert.ErrorAs(t, kernelMount, &notCritical)
	assert.ErrorIs(t, kernelMount, mount.ErrMountKernelID)

	// not a path error, which the probe monitor would report as an abnormal path
	undefined := filesystemResolutionError(0, 42, mount.ErrMountUndefined)
	assert.ErrorIs(t, undefined, mount.ErrMountUndefined)
	assert.False(t, errors.As(undefined, &notCritical))
	assert.False(t, errors.As(undefined, &critical))
}

func TestResolveMountSourcePath(t *testing.T) {
	mr, err := mount.NewResolver(&statsd.NoOpClient{}, nil, mount.ResolverOpts{})
	require.NoError(t, err)

	pr := path.NewResolver(nil, mr)
	fh := &EBPFFieldHandlers{
		resolvers: &resolvers.EBPFResolvers{
			MountResolver: mr,
			PathResolver:  pr,
		},
	}

	require.NoError(t, mr.Insert(model.Mount{
		MountID:       1,
		MountPointStr: "/",
		Path:          "/",
		RootStr:       "/",
	}))
	require.NoError(t, mr.Insert(model.Mount{
		MountID:       10,
		ParentPathKey: model.PathKey{MountID: 1},
		MountPointStr: "/mnt/base",
		RootStr:       "/",
	}))
	require.NoError(t, mr.Insert(model.Mount{
		MountID:       20,
		ParentPathKey: model.PathKey{MountID: 1},
		MountPointStr: "/target",
		RootStr:       "/a",
	}))
	require.NoError(t, mr.Insert(model.Mount{
		MountID:       30,
		MountPointStr: "/",
		Path:          "/",
		RootStr:       "/a/b",
	}))

	tests := []struct {
		name               string
		mountID            uint32
		parentMountID      uint32
		bindSrcMountID     uint32
		mountPointStr      string
		rootStr            string
		expectedSourcePath string
		expectedRootPath   string
	}{
		{
			name:               "bind from root-mounted source subdirectory",
			mountID:            11,
			parentMountID:      1,
			bindSrcMountID:     10,
			mountPointStr:      "/dst1",
			rootStr:            "/src",
			expectedSourcePath: "/mnt/base/src",
			expectedRootPath:   "/src",
		},
		{
			name:               "bind from root-mounted source root",
			mountID:            12,
			parentMountID:      1,
			bindSrcMountID:     10,
			mountPointStr:      "/dst2",
			rootStr:            "/",
			expectedSourcePath: "/mnt/base",
			expectedRootPath:   "/",
		},
		{
			name:               "bind of non-root source mount root",
			mountID:            21,
			parentMountID:      1,
			bindSrcMountID:     20,
			mountPointStr:      "/dst3",
			rootStr:            "/a",
			expectedSourcePath: "/target",
			expectedRootPath:   "/a",
		},
		{
			name:               "bind of nested directory under non-root source mount",
			mountID:            22,
			parentMountID:      1,
			bindSrcMountID:     20,
			mountPointStr:      "/dst4",
			rootStr:            "/a/b",
			expectedSourcePath: "/target/b",
			expectedRootPath:   "/a/b",
		},
		{
			name:               "bind of deeply nested directory under non-root source mount",
			mountID:            23,
			parentMountID:      1,
			bindSrcMountID:     20,
			mountPointStr:      "/dst5",
			rootStr:            "/a/b/c",
			expectedSourcePath: "/target/b/c",
			expectedRootPath:   "/a/b/c",
		},
		{
			name:               "bind of pivoted subdir root mount",
			mountID:            31,
			parentMountID:      30,
			bindSrcMountID:     30,
			mountPointStr:      "/host_root",
			rootStr:            "/a/b",
			expectedSourcePath: "/",
			expectedRootPath:   "/a/b",
		},
		{
			name:               "bind of nested directory under pivoted subdir root mount",
			mountID:            32,
			parentMountID:      30,
			bindSrcMountID:     30,
			mountPointStr:      "/sub",
			rootStr:            "/a/b/c",
			expectedSourcePath: "/c",
			expectedRootPath:   "/a/b/c",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ev := model.NewFakeEvent()
			ev.FieldHandlers = fh
			ev.Mount = model.MountEvent{
				Mount: model.Mount{
					MountID:        tc.mountID,
					ParentPathKey:  model.PathKey{MountID: tc.parentMountID},
					BindSrcMountID: tc.bindSrcMountID,
					MountPointStr:  tc.mountPointStr,
					RootStr:        tc.rootStr,
				},
			}
			require.NoError(t, mr.Insert(ev.Mount.Mount))

			assert.Equal(t, tc.expectedSourcePath, fh.ResolveMountSourcePath(ev, &ev.Mount))
			assert.NoError(t, ev.Mount.MountSourcePathResolutionError)
			assert.Equal(t, tc.expectedRootPath, fh.ResolveMountRootPath(ev, &ev.Mount))
			assert.NoError(t, ev.Mount.MountRootPathResolutionError)
		})
	}
}

func TestResolveMountPathsAfterFailedLookup(t *testing.T) {
	mr, err := mount.NewResolver(&statsd.NoOpClient{}, nil, mount.ResolverOpts{})
	require.NoError(t, err)
	fh := &EBPFFieldHandlers{
		resolvers: &resolvers.EBPFResolvers{
			MountResolver: mr,
			PathResolver:  path.NewResolver(nil, mr),
		},
	}

	ev := model.NewFakeEvent()
	ev.FieldHandlers = fh
	ev.Mount = model.MountEvent{
		Mount: model.Mount{
			MountID:        11,
			ParentPathKey:  model.PathKey{MountID: 1},
			BindSrcMountID: 10,
			MountPointStr:  "/dst",
			RootStr:        "/src",
		},
	}

	assert.Empty(t, fh.ResolveMountPointPath(ev, &ev.Mount))
	assert.Empty(t, fh.ResolveMountSourcePath(ev, &ev.Mount))
	assert.Empty(t, fh.ResolveMountRootPath(ev, &ev.Mount))
	require.Error(t, ev.Mount.MountPointPathResolutionError)
	require.Error(t, ev.Mount.MountSourcePathResolutionError)
	require.Error(t, ev.Mount.MountRootPathResolutionError)

	// as an event queued for tag resolution, resolved again once the mounts are known
	cpy := ev.DeepCopy()
	require.NoError(t, mr.Insert(model.Mount{MountID: 1, MountPointStr: "/", Path: "/", RootStr: "/"}))
	require.NoError(t, mr.Insert(model.Mount{MountID: 10, ParentPathKey: model.PathKey{MountID: 1}, MountPointStr: "/mnt/base", RootStr: "/"}))
	require.NoError(t, mr.Insert(cpy.Mount.Mount))

	assert.Equal(t, "/dst", fh.ResolveMountPointPath(cpy, &cpy.Mount))
	assert.Equal(t, "/mnt/base/src", fh.ResolveMountSourcePath(cpy, &cpy.Mount))
	assert.Equal(t, "/src", fh.ResolveMountRootPath(cpy, &cpy.Mount))
	assert.NoError(t, cpy.Mount.MountPointPathResolutionError)
	assert.NoError(t, cpy.Mount.MountSourcePathResolutionError)
	assert.NoError(t, cpy.Mount.MountRootPathResolutionError)
}

func TestUpdateEBPFCheckMappingKeepsTCPrograms(t *testing.T) {
	ddebpf.ResetAllMappings()
	t.Cleanup(ddebpf.ResetAllMappings)

	tcResolver := tc.NewResolver(&pconfig.Config{})
	tcResolver.AddTestProgram(tc.ProgramKey{FuncName: "classifier_egress", IfIndex: 2, NetNS: 1}, 100)
	tcResolver.AddTestProgram(tc.ProgramKey{FuncName: "classifier_egress", IfIndex: 3, NetNS: 2}, 101)
	ddebpf.AddProgramNameMapping(200, "unloaded_program", "cws")

	p := &EBPFProbe{
		Manager:   ebpf.NewRuntimeSecurityManager(false, false),
		Resolvers: &resolvers.EBPFResolvers{TCResolver: tcResolver},
	}
	tcResolver.CleanupNetworkNamespace(2, p.Manager.Get())
	p.updateEBPFCheckMapping()

	name, err := ddebpf.GetProgNameFromProgID(100)
	require.NoError(t, err)
	assert.Equal(t, "classifier_egress", name)
	module, err := ddebpf.GetModuleFromProgID(100)
	require.NoError(t, err)
	assert.Equal(t, "cws", module)

	_, err = ddebpf.GetModuleFromProgID(101)
	assert.Error(t, err, "program of a flushed network namespace")
	_, err = ddebpf.GetModuleFromProgID(200)
	assert.Error(t, err, "program that is no longer loaded")
}

func TestSelectTCAttachMode(t *testing.T) {
	for _, test := range []struct {
		name                string
		networkEnabled      bool
		tcxEnabled          bool
		kernelHasTCX        bool
		expectedTCX         bool
		expectedUnsupported bool
		expectedProbe       bool
	}{
		{name: "flag off, kernel without TCX", networkEnabled: true},
		{name: "flag off, kernel with TCX", networkEnabled: true, kernelHasTCX: true},
		{name: "flag on, kernel without TCX", networkEnabled: true, tcxEnabled: true, expectedUnsupported: true, expectedProbe: true},
		{name: "flag on, kernel with TCX", networkEnabled: true, tcxEnabled: true, kernelHasTCX: true, expectedTCX: true, expectedProbe: true},
		{name: "flag on, network disabled", tcxEnabled: true, kernelHasTCX: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := &pconfig.Config{NetworkEnabled: test.networkEnabled, NetworkTCXEnabled: test.tcxEnabled}

			var probed bool
			unsupported := selectTCAttachMode(cfg, func() bool {
				probed = true
				return test.kernelHasTCX
			})

			assert.Equal(t, test.expectedTCX, cfg.NetworkTCXEnabled)
			assert.Equal(t, test.expectedUnsupported, unsupported)
			assert.Equal(t, test.expectedProbe, probed, "the kernel must only be probed when TCX is enabled")

			expectedMode := manager.TCAttachModeLegacy
			if test.expectedTCX {
				expectedMode = manager.TCAttachModeTCX
			}
			assert.Equal(t, expectedMode, tc.NewResolver(cfg).AttachMode())
		})
	}
}

func TestResolveFailedSyscallNullFile(t *testing.T) {
	newTestFieldHandlers := func(t *testing.T) *EBPFFieldHandlers {
		t.Helper()
		mr, err := mount.NewResolver(&statsd.NoOpClient{}, nil, mount.ResolverOpts{})
		require.NoError(t, err)
		return &EBPFFieldHandlers{
			resolvers: &resolvers.EBPFResolvers{
				MountResolver: mr,
				PathResolver: &coldBasenamePathResolver{
					dentryErr: &path.ErrPathResolution{Err: assert.AnError},
				},
			},
		}
	}

	t.Run("failed mkdir with null path key does not set path resolution error", func(t *testing.T) {
		fh := newTestFieldHandlers(t)
		ev := model.NewFakeEvent()
		ev.FieldHandlers = fh
		ev.Type = uint32(model.FileMkdirEventType)
		ev.Mkdir.Retval = -int64(unix.EACCES)

		assert.Equal(t, "", fh.ResolveFilePath(ev, &ev.Mkdir.File))
		assert.True(t, ev.Mkdir.File.IsPathnameStrResolved)
		assert.Equal(t, "", fh.ResolveFileBasename(ev, &ev.Mkdir.File))
		assert.Equal(t, model.UnknownFS, fh.ResolveFileFilesystem(ev, &ev.Mkdir.File))
		assert.NoError(t, ev.Mkdir.File.PathResolutionError)
		assert.NoError(t, ev.Error)
	})

	t.Run("failed load_module with null path key does not set path resolution error", func(t *testing.T) {
		fh := newTestFieldHandlers(t)
		ev := model.NewFakeEvent()
		ev.FieldHandlers = fh
		ev.Type = uint32(model.LoadModuleEventType)
		ev.LoadModule.Retval = -int64(unix.EPERM)

		assert.Equal(t, "", fh.ResolveFilePath(ev, &ev.LoadModule.File))
		assert.True(t, ev.LoadModule.File.IsPathnameStrResolved)
		assert.Equal(t, "", fh.ResolveFileBasename(ev, &ev.LoadModule.File))
		assert.Equal(t, model.UnknownFS, fh.ResolveFileFilesystem(ev, &ev.LoadModule.File))
		assert.NoError(t, ev.LoadModule.File.PathResolutionError)
		assert.NoError(t, ev.Error)
	})

	t.Run("successful mkdir with null path key still reports path resolution error", func(t *testing.T) {
		fh := newTestFieldHandlers(t)
		ev := model.NewFakeEvent()
		ev.FieldHandlers = fh
		ev.Type = uint32(model.FileMkdirEventType)
		ev.Mkdir.Retval = 0

		assert.Equal(t, "", fh.ResolveFilePath(ev, &ev.Mkdir.File))
		var critical *path.ErrPathResolution
		assert.ErrorAs(t, ev.Mkdir.File.PathResolutionError, &critical)
		assert.ErrorAs(t, ev.Error, &critical)
	})

	t.Run("failed mkdir with non-null path key still reports path resolution error", func(t *testing.T) {
		fh := newTestFieldHandlers(t)
		ev := model.NewFakeEvent()
		ev.FieldHandlers = fh
		ev.Type = uint32(model.FileMkdirEventType)
		ev.Mkdir.Retval = -int64(unix.EEXIST)
		ev.Mkdir.File.PathKey = model.PathKey{Inode: 42, MountID: 25}

		assert.Equal(t, "", fh.ResolveFilePath(ev, &ev.Mkdir.File))
		var critical *path.ErrPathResolution
		assert.ErrorAs(t, ev.Mkdir.File.PathResolutionError, &critical)
		assert.ErrorAs(t, ev.Error, &critical)
	})

	t.Run("failed mkdir still reports path resolution error on process file", func(t *testing.T) {
		fh := newTestFieldHandlers(t)
		ev := model.NewFakeEvent()
		ev.FieldHandlers = fh
		ev.Type = uint32(model.FileMkdirEventType)
		ev.Mkdir.Retval = -int64(unix.EACCES)

		assert.Equal(t, "", fh.ResolveFilePath(ev, &ev.ProcessContext.Process.FileEvent))
		var critical *path.ErrPathResolution
		assert.ErrorAs(t, ev.ProcessContext.Process.FileEvent.PathResolutionError, &critical)
		assert.ErrorAs(t, ev.Error, &critical)
	})

	t.Run("failed unlink with mount id set and zero inode does not set path resolution error", func(t *testing.T) {
		fh := newTestFieldHandlers(t)
		require.NoError(t, fh.resolvers.MountResolver.Insert(model.Mount{
			MountID:       49,
			FSType:        "ext4",
			MountPointStr: "/",
			Path:          "/",
			RootStr:       "/",
			Origin:        model.MountOriginProcfs,
		}))

		ev := model.NewFakeEvent()
		ev.FieldHandlers = fh
		ev.Type = uint32(model.FileUnlinkEventType)
		ev.Unlink.Retval = -int64(unix.EACCES)
		ev.Unlink.File.PathKey = model.PathKey{MountID: 49, Inode: 0}

		assert.Equal(t, "", fh.ResolveFilePath(ev, &ev.Unlink.File))
		assert.True(t, ev.Unlink.File.IsPathnameStrResolved)
		assert.Equal(t, "", fh.ResolveFileBasename(ev, &ev.Unlink.File))
		assert.Equal(t, "ext4", fh.ResolveFileFilesystem(ev, &ev.Unlink.File))
		assert.NoError(t, ev.Unlink.File.PathResolutionError)
		assert.NoError(t, ev.Error)
	})
}

func TestProcessEventTransientMountError(t *testing.T) {
	cfg := &config.Config{
		Probe:           &pconfig.Config{},
		RuntimeSecurity: &config.RuntimeSecurityConfig{InternalMonitoringEnabled: true},
	}
	handler := &recordingCustomEventHandler{}
	baseProbe := &Probe{Config: cfg}
	require.NoError(t, baseProbe.AddCustomEventHandler(handler))

	ep := &EBPFProbe{
		probe:  baseProbe,
		config: cfg,
	}
	monitors := NewEBPFMonitors(ep)

	for _, tc := range []struct {
		name         string
		err          error
		wantAbnormal bool
	}{
		{
			name: "exited process during procfs sync",
			err: &path.ErrPathResolution{
				Err: fmt.Errorf("failed to resolve exec path: %w", &path.ErrPathResolution{
					Err: fmt.Errorf("mount path resolution failed: %w", os.ErrNotExist),
				}),
			},
			wantAbnormal: false,
		},
		{
			name: "already unmounted mount",
			err: &path.ErrPathResolution{
				Err: fmt.Errorf("mount path resolution failed: %w", &mount.ErrMountNotFound{MountID: 396}),
			},
			wantAbnormal: false,
		},
		{
			name: "missing dentry key",
			err: &path.ErrPathResolution{
				Err: fmt.Errorf("dentry resolution failed: %w", dentry.ErrDentryPathKeyNotFound{
					PathKey: model.PathKey{MountID: 25, Inode: 42},
				}),
			},
			wantAbnormal: true,
		},
		{
			name: "truncated parents",
			err: &path.ErrPathResolution{
				Err: fmt.Errorf("dentry resolution failed: %w", dentry.ErrTruncatedParents{
					PathKey: model.PathKey{MountID: 25, Inode: 42},
				}),
			},
			wantAbnormal: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler.ruleIDs = nil
			ev := model.NewFakeEvent()
			ev.Error = tc.err
			monitors.ProcessEvent(ev, nil)
			if tc.wantAbnormal {
				assert.Equal(t, []string{events.AbnormalPathRuleID}, handler.ruleIDs)
			} else {
				assert.Empty(t, handler.ruleIDs)
			}
		})
	}
}
