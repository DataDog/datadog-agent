// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build docker && trivy && containerd

package docker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	containerd "github.com/containerd/containerd/v2/client"
	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/sbom"
	cutil "github.com/DataDog/datadog-agent/pkg/util/containerd"
	"github.com/DataDog/datadog-agent/pkg/util/docker"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/trivy"
)

func TestContainerdSocketCandidates(t *testing.T) {
	assert.Equal(t, []string{
		"/host/run/containerd/containerd.sock",
		"/host/var/run/containerd/containerd.sock",
		"/run/containerd/containerd.sock",
	}, containerdSocketCandidates("/run/containerd/containerd.sock", "/host"))
	assert.Equal(t, []string{
		"/host/root/var/lib/docker/containerd.sock",
		"/var/lib/docker/containerd.sock",
	}, containerdSocketCandidates("/var/lib/docker/containerd.sock", "/host/root"))
	assert.Equal(t, []string{
		"/host/run/docker/containerd/containerd.sock",
		"/host/var/run/docker/containerd/containerd.sock",
		"/var/run/docker/containerd/containerd.sock",
	}, containerdSocketCandidates("/var/run/docker/containerd/containerd.sock", "/host"))
	assert.Equal(t, []string{"/run/containerd/containerd.sock"}, containerdSocketCandidates("/run/containerd/containerd.sock", ""))
}

func TestFindSocket(t *testing.T) {
	dir := t.TempDir()
	socket := filepath.Join(dir, "containerd.sock")
	l, err := net.Listen("unix", socket)
	require.NoError(t, err)
	defer l.Close()
	file := filepath.Join(dir, "file")
	require.NoError(t, os.WriteFile(file, nil, 0o644))

	// A socket left by a listener that has gone refuses connections.
	stale := filepath.Join(dir, "stale.sock")
	sl, err := net.Listen("unix", stale)
	require.NoError(t, err)
	sl.(*net.UnixListener).SetUnlinkOnClose(false)
	require.NoError(t, sl.Close())

	got, err := findSocket([]string{filepath.Join(dir, "missing"), file, stale, socket})
	require.NoError(t, err)
	assert.Equal(t, socket, got)

	_, err = findSocket([]string{filepath.Join(dir, "missing"), file, stale})
	require.Error(t, err)
	assert.ErrorIs(t, err, os.ErrNotExist)
	assert.ErrorContains(t, err, file+" is not a socket")
	assert.ErrorContains(t, err, stale)
	assert.NotContains(t, err.Error(), "\n")
}

// fakeContainerd is a client of the containerd image store for tests. It
// lists imgs, or fails with listErr.
type fakeContainerd struct {
	cutil.ContainerdItf
	imgs    []containerd.Image
	listErr error
	closed  bool
}

func (c *fakeContainerd) Close() error {
	c.closed = true
	return nil
}

func (c *fakeContainerd) ListImagesWithDigest(string, string) ([]containerd.Image, error) {
	return c.imgs, c.listErr
}

func TestContainerdStoreGet(t *testing.T) {
	errDial := errors.New("dial failed")
	var calls int
	var cl *fakeContainerd
	result := errDial
	s := containerdStore{lookup: func(context.Context) (cutil.ContainerdItf, string, error) {
		calls++
		if result != nil {
			return nil, "", result
		}
		cl = &fakeContainerd{}
		return cl, "moby", nil
	}}

	_, _, err := s.get(t.Context())
	assert.ErrorIs(t, err, errDial)
	assert.ErrorAs(t, err, new(storeError))
	_, _, err = s.get(t.Context())
	assert.ErrorIs(t, err, errDial)
	assert.Equal(t, 1, calls, "a failed lookup stands for storeRetryDelay")

	s.retryAt = time.Time{}
	result = nil
	for range 2 {
		got, ns, err := s.get(t.Context())
		require.NoError(t, err)
		assert.Same(t, cl, got)
		assert.Equal(t, "moby", ns)
	}
	assert.Equal(t, 2, calls, "a client stands")

	// The failure of a client that the store has dropped leaves the current one.
	old := &fakeContainerd{}
	assert.ErrorAs(t, s.fail(t.Context(), old, errors.New("old client")), new(storeError))
	assert.False(t, old.closed)
	got, _, err := s.get(t.Context())
	require.NoError(t, err)
	assert.Same(t, cl, got)

	// A read that fails drops the client until storeRetryDelay has passed.
	errUnreadable := errors.New("layers unreadable")
	failed := cl
	err = s.fail(t.Context(), failed, errUnreadable)
	assert.ErrorIs(t, err, errUnreadable)
	assert.ErrorAs(t, err, new(storeError))
	assert.True(t, failed.closed)
	_, _, err = s.get(t.Context())
	assert.ErrorIs(t, err, errUnreadable)
	assert.Equal(t, 2, calls)
	s.retryAt = time.Time{}
	_, _, err = s.get(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 3, calls, "the next lookup reads the store again")

	// A cancelled scan leaves the client.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	current := cl
	assert.ErrorIs(t, s.fail(ctx, current, ctx.Err()), context.Canceled)
	got, _, err = s.get(t.Context())
	require.NoError(t, err)
	assert.Same(t, current, got)
	assert.False(t, current.closed)

	// A lookup cut short by its context lets the next scan look again.
	calls = 0
	cut := containerdStore{lookup: func(ctx context.Context) (cutil.ContainerdItf, string, error) {
		calls++
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}
		return &fakeContainerd{}, "moby", nil
	}}
	_, _, err = cut.get(ctx)
	assert.ErrorIs(t, err, context.Canceled)
	_, _, err = cut.get(t.Context())
	assert.NoError(t, err)
	assert.Equal(t, 2, calls)

	calls = 0
	none := containerdStore{lookup: func(context.Context) (cutil.ContainerdItf, string, error) {
		calls++
		return nil, "", errNoContainerdStore
	}}
	_, _, err = none.get(t.Context())
	assert.ErrorIs(t, err, errNoContainerdStore)
	_, _, err = none.get(t.Context())
	assert.ErrorIs(t, err, errNoContainerdStore)
	assert.Equal(t, 1, calls, "a daemon with a graph driver stands for storeRetryDelay")
	none.retryAt = time.Time{}
	_, _, err = none.get(t.Context())
	assert.ErrorIs(t, err, errNoContainerdStore)
	assert.Equal(t, 2, calls, "the next lookup reads /info again")
}

// TestLookupContainerdStore checks that the lookup reads /info first, then
// requires the capability to read opaque directories before it looks for the
// socket.
func TestLookupContainerdStore(t *testing.T) {
	addr := docker.ContainerdStore{Address: filepath.Join(t.TempDir(), "missing.sock"), Namespace: "moby"}
	readInfo := func(context.Context) (docker.ContainerdStore, bool, error) { return addr, true, nil }
	cannot := func() (bool, error) { return false, nil }

	_, _, err := lookupContainerdStore(t.Context(), readInfo, cannot)
	assert.ErrorIs(t, err, errStoreNeedsSysAdmin)

	errCap := errors.New("capget failed")
	_, _, err = lookupContainerdStore(t.Context(), readInfo, func() (bool, error) { return false, errCap })
	assert.ErrorIs(t, err, errCap)

	_, _, err = lookupContainerdStore(t.Context(), readInfo, func() (bool, error) { return true, nil })
	assert.ErrorIs(t, err, os.ErrNotExist, "the lookup looks for the socket")

	errInfo := errors.New("info failed")
	_, _, err = lookupContainerdStore(t.Context(), func(context.Context) (docker.ContainerdStore, bool, error) {
		return docker.ContainerdStore{}, false, errInfo
	}, cannot)
	assert.ErrorIs(t, err, errInfo)
	assert.ErrorIs(t, err, errDaemonInfo)

	_, _, err = lookupContainerdStore(t.Context(), func(context.Context) (docker.ContainerdStore, bool, error) {
		return docker.ContainerdStore{}, false, nil
	}, cannot)
	assert.ErrorIs(t, err, errNoContainerdStore)
}

// TestContainerdStoreScan checks which failures of an in-place scan concern
// the whole store, and so drop the client and pause in-place scans.
func TestContainerdStoreScan(t *testing.T) {
	const ns = "moby-100000.100000"
	errScan := errors.New("scan failed")
	errInspect := errors.New("inspect failed")
	want := &fakeReport{}
	for _, tc := range []struct {
		name       string
		cl         *fakeContainerd
		daemonHas  bool
		inspectErr error
		scanErr    error
		want       error
		dropped    bool
		scanned    bool
	}{
		{name: "list error", cl: &fakeContainerd{listErr: errScan}, want: errScan, dropped: true},
		{name: "image missing from the store", cl: &fakeContainerd{}, daemonHas: true, want: errImageMissing, dropped: true},
		{name: "image removed from the daemon", cl: &fakeContainerd{}},
		{name: "inspect error", cl: &fakeContainerd{}, inspectErr: errInspect, want: errInspect},
		{name: "layers unreadable", cl: &fakeContainerd{imgs: make([]containerd.Image, 1)}, scanErr: fmt.Errorf("scan: %w", trivy.ErrLayerUnreadable), want: trivy.ErrLayerUnreadable, dropped: true},
		{name: "image unsupported", cl: &fakeContainerd{imgs: make([]containerd.Image, 1)}, scanErr: fmt.Errorf("%w: nydus", sbom.ErrScanNotSupported), want: sbom.ErrScanNotSupported},
		{name: "image scan error", cl: &fakeContainerd{imgs: make([]containerd.Image, 1)}, scanErr: errScan, want: errScan},
		{name: "scanned", cl: &fakeContainerd{imgs: make([]containerd.Image, 1)}, scanned: true},
		{name: "scanned with two names", cl: &fakeContainerd{imgs: make([]containerd.Image, 2)}, scanned: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			imgMeta := &workloadmeta.ContainerImageMetadata{
				EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainerImageMetadata, ID: "sha256:1111111111111111111111111111111111111111111111111111111111111111"},
			}
			s := &containerdStore{lookup: func(context.Context) (cutil.ContainerdItf, string, error) {
				return tc.cl, ns, nil
			}}
			daemonHas := func(context.Context, string) (bool, error) { return tc.daemonHas, tc.inspectErr }
			var scannedNS string
			scan := func(_ context.Context, meta *workloadmeta.ContainerImageMetadata, _ containerd.Image, _ cutil.ContainerdItf) (sbom.Report, error) {
				scannedNS = meta.Namespace
				if tc.scanErr != nil {
					return nil, tc.scanErr
				}
				return want, nil
			}

			report, err := s.scan(t.Context(), imgMeta, daemonHas, scan)
			switch {
			case tc.scanned:
				require.NoError(t, err)
				assert.Same(t, want, report)
				assert.Equal(t, ns, scannedNS)
			case tc.want != nil:
				assert.ErrorIs(t, err, tc.want)
			default:
				assert.Error(t, err)
			}
			assert.Empty(t, imgMeta.Namespace, "the scan leaves the workloadmeta entity alone")
			assert.Equal(t, tc.dropped, errors.As(err, new(storeError)), "store error")
			assert.Equal(t, tc.dropped, tc.cl.closed, "client closed")
			assert.Equal(t, tc.dropped, time.Now().Before(s.retryAt), "retry delay")
		})
	}
}

// fakeReport is an sbom.Report for tests.
type fakeReport struct {
	sbom.Report
}

// fakeDaemon is a Docker client whose image inspect fails with err.
type fakeDaemon struct {
	client.ImageAPIClient
	err error
}

func (d fakeDaemon) ImageInspect(context.Context, string, ...client.ImageInspectOption) (client.ImageInspectResult, error) {
	return client.ImageInspectResult{}, d.err
}

func TestDaemonHas(t *testing.T) {
	errDaemon := errors.New("daemon failed")
	for _, tc := range []struct {
		name    string
		err     error
		has     bool
		wantErr error
	}{
		{name: "present", has: true},
		{name: "absent", err: fmt.Errorf("no such image: %w", cerrdefs.ErrNotFound)},
		{name: "daemon error", err: errDaemon, wantErr: errDaemon},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &Collector{cl: fakeDaemon{err: tc.err}}
			has, err := c.daemonHas(t.Context(), "sha256:1111")
			assert.Equal(t, tc.has, has)
			if tc.wantErr != nil {
				assert.ErrorIs(t, err, tc.wantErr)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// TestLogStoreError checks which errors of in-place scans use up the warning
// and the SYS_ADMIN info line, and the level of each line.
func TestLogStoreError(t *testing.T) {
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	// used reports whether once has run, and runs it.
	used := func(once *sync.Once) bool {
		ran := true
		once.Do(func() { ran = false })
		return ran
	}
	for _, tc := range []struct {
		name       string
		ctx        context.Context
		err        error
		warn, info bool
		lines      []string
	}{
		{name: "success", ctx: t.Context()},
		{name: "cancelled scan", ctx: cancelled, err: storeError{context.Canceled}},
		{name: "graph driver", ctx: t.Context(), err: storeError{errNoContainerdStore}, lines: []string{"[DEBUG]"}},
		{name: "daemon info", ctx: t.Context(), err: storeError{fmt.Errorf("%w: timeout", errDaemonInfo)}, lines: []string{"[DEBUG]"}},
		{name: "image error", ctx: t.Context(), err: errors.New("image scan failed"), lines: []string{"[DEBUG]"}},
		{name: "store error", ctx: t.Context(), err: storeError{errors.New("socket unreachable")}, warn: true, lines: []string{"[DEBUG]", "[WARN]"}},
		{name: "without SYS_ADMIN", ctx: t.Context(), err: storeError{errStoreNeedsSysAdmin}, info: true, lines: []string{"[DEBUG]", "[INFO]"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			logger, err := log.LoggerFromWriterWithMinLevelAndLvlMsgFormat(&out, log.DebugLvl)
			require.NoError(t, err)
			log.SetupLogger(logger, "debug")
			t.Cleanup(func() { log.SetupLogger(log.Disabled(), "off") })
			c := &Collector{}

			c.logStoreError(tc.ctx, "sha256:1111", tc.err)
			log.Flush()
			var levels []string
			for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
				if level, _, ok := strings.Cut(line, " "); ok {
					levels = append(levels, level)
				}
			}
			assert.Equal(t, tc.lines, levels, "log levels")
			assert.Equal(t, tc.warn, used(&c.warnContainerdStore), "warning")
			assert.Equal(t, tc.info, used(&c.infoStoreSysAdmin), "info line")
		})
	}
}
