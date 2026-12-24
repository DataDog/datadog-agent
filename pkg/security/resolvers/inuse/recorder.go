// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package inuse

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/DataDog/datadog-go/v5/statsd"
	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/hashicorp/golang-lru/v2/simplelru"
	"github.com/moby/sys/mountinfo"
	"golang.org/x/sys/unix"

	"github.com/DataDog/datadog-agent/pkg/sbom/usage"
	"github.com/DataDog/datadog-agent/pkg/security/metrics"
	"github.com/DataDog/datadog-agent/pkg/security/probe/procfs"
	"github.com/DataDog/datadog-agent/pkg/security/probe/procfs/procmaps"
	cgroupModel "github.com/DataDog/datadog-agent/pkg/security/resolvers/cgroup/model"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/sbom/collectorv2"
	"github.com/DataDog/datadog-agent/pkg/security/secl/containerutils"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/seclog"
	"github.com/DataDog/datadog-agent/pkg/security/utils"
	"github.com/DataDog/datadog-agent/pkg/util/kernel"
)

const (
	// settleDelay is how long the open of a host file waits before it counts,
	// so that a file an installer writes and renames over its path counts
	// for the package that holds it then.
	settleDelay = 3 * time.Second
	// settleInterval is how often the settle loop records the opens of host
	// files that waited settleDelay, looks up the images of the containers whose
	// records wait, and takes the stats that wait.
	settleInterval = time.Second
	// releaseDelay is the shortest hold after Release: the settle tick it
	// ends on records the opens of host files queued before Release.
	releaseDelay = settleDelay + settleInterval
	// maxWaiting bounds the opens of host files, and the runs of scripts, that
	// wait for the settle loop. Config.HostKeys bounds the runs of host files,
	// as the keys that they become.
	maxWaiting = 4096
	// rootReadInterval is how often the root mount of a container is read
	// while unknown.
	rootReadInterval = 10 * time.Second
	// driftCheckInterval is how long after the start of a read of the package
	// databases of a container its runs wait for the settle tick, so that a
	// container that keeps running files of its upper layer has them read about
	// once a second.
	driftCheckInterval = time.Second
	// maxForwardedAge is the age past which the usage the core agent holds is
	// reported again, so that it learns of a key that keeps running.
	maxForwardedAge = time.Hour
	// maxPendingRecords bounds the records of a container that wait for its
	// workload or its root mount, and maxContainers the containers. ContainerKeys
	// bounds the records of a container that wait for the settle loop, and NodeKeys
	// those of all, with the records that a pass holds.
	maxPendingRecords = 2048
	maxContainers     = 1024
	// maxSettling is how many containers can wait for the settle loop before one
	// that ends, or goes at maxContainers, drops its runs that wait.
	maxSettling = 2 * maxContainers
	// stallDelay is how long a run can wait for the settle loop, as while a
	// stat holds it, before the reports that leave the run out tell so.
	stallDelay = time.Minute
	// missInterval is how long a mount that the mount resolver missed stays
	// unknown, as each miss has it read the mounts of a process again, and
	// maxMissed bounds these mounts.
	missInterval = 10 * time.Second
	maxMissed    = 1024
	// kernelInterval is how often the files of the running kernel count as
	// run again.
	kernelInterval = time.Hour
)

// Config holds the bounds and the intervals of a Recorder.
type Config struct {
	// ContainerKeys and HostKeys bound the keys of a workload of containers
	// and of the host. A workload that reaches its bound reports itself
	// truncated.
	ContainerKeys int
	HostKeys      int
	// Workloads bounds the workloads, and NodeKeys their keys together.
	Workloads int
	NodeKeys  int
	// ForwardInterval is how often the workloads that changed are reported.
	ForwardInterval time.Duration
	// RunGap is the time after which a key that runs again is reported
	// again.
	RunGap time.Duration
	// Host records the usage of the host as well.
	Host bool
}

// DefaultConfig returns the bounds of the usage records: 16384 keys for a
// workload of containers, 32768 for the host, 1024 workloads and 262144 keys
// in all, about 15 MB with the builds of the host files. A stat that holds the
// settle loop can leave twice as many runs of a container or of the host waiting,
// 262144 of containers in all, about 100 MB more with paths of 50 bytes.
func DefaultConfig() Config {
	return Config{
		ContainerKeys:   16384,
		HostKeys:        32768,
		Workloads:       1024,
		NodeKeys:        262144,
		ForwardInterval: time.Minute,
		RunGap:          30 * time.Minute,
	}
}

// workloadID names a workload: an image whose containers share their usage,
// a container whose image is unknown, or the host.
type workloadID struct {
	kind usage.KeyKind
	id   string
}

// record is the usage of a key, and the usage of the key last reported.
type record struct {
	lastSeen      int64 // unix seconds
	reportedSeen  int64
	flags         uint8
	reportedFlags uint8
}

// workload holds the usage of a workload.
type workload struct {
	id            workloadID
	keys          map[uint64]record
	containers    map[string]struct{}
	observedSince int64
	truncated     bool
	dirty         bool
	forwardedAt   time.Time
	activeAt      time.Time
	// reportedLate reports that the last report left out runs waiting for the
	// settle loop, as late tells.
	reportedLate bool

	// builds and replaced hold, by key, the builds of the host files that
	// ran, for the host workload alone.
	builds   map[uint64]*hostBuild
	replaced map[uint64]*replacedBuild
}

// pendingKey is a key run on the mount mount, from the upper layer of the
// root when upper is set.
type pendingKey struct {
	key   uint64
	mount uint32
	upper bool
	path  string // the file, while its layer is unknown, as a replay leaves it
}

// pendingRun is the runs of a pendingKey that wait, from first, in unix
// nanoseconds, to last, in unix seconds, with the flags of all. since is when they
// began to wait for the settle loop.
type pendingRun struct {
	first, last int64
	since       time.Time
	flags       uint8
}

// containerRoot is the root mount of a container, the mounts of its mount
// namespace, and the upper layer of an overlayfs root, as a path of the host.
type containerRoot struct {
	mountID uint32
	mounts  []uint32
	upper   string
}

// onRoot reports whether a file on mountID may be on the root: on any mount
// but the other ones of its namespace, as another namespace copies the root
// under a new ID, and on mount 0, which statx leaves on kernels before 5.8.
func (c containerRoot) onRoot(mountID uint32) bool {
	return mountID == 0 || mountID == c.mountID || !slices.Contains(c.mounts, mountID)
}

// container is what the recorder knows of a container: its workload, its root
// mount, and the records waiting for both or for the upper layer of the root.
type container struct {
	id       string
	workload workloadID
	known    bool
	root     containerRoot
	rootRead time.Time
	pending  map[pendingKey]pendingRun
	// truncated reports that a run of the container went while its workload or
	// its root mount was unknown.
	truncated bool
	// evicted reports that the container went at maxContainers while it runs.
	evicted bool
	// drifted reports that the package databases of the container changed,
	// as they lie in the upper layer of its root. The last read of them began
	// at checkedAt and ended at readAt.
	checkedAt time.Time
	readAt    time.Time
	drifted   bool
	// layered reports that records in pending wait for statLayer, and scripts
	// counts the scripts of the container that wait for their stats.
	layered bool
	scripts int
}

// ready reports whether the workload and the root mount of c are known.
func (c *container) ready() bool {
	return c.known && c.root.mountID != 0
}

// waits reports whether the run of pk waits: for the workload and the root mount
// of c, or for the stats of its upper layer, which tell where a file of unknown
// layer lies, and whether c drifted.
func (c *container) waits(pk pendingKey) bool {
	switch {
	case !c.ready():
		return true
	case c.root.upper == "" || !c.root.onRoot(pk.mount):
		return false
	}
	return pk.path != "" || pk.upper && !c.drifted
}

// scriptKey names a run of the script at path, a path in the root of the
// process pid, in the container c, or on the host when c is nil.
type scriptKey struct {
	c    *container
	pid  uint32
	path string
}

// scriptRun is a run of a script that waits, by the process of pc.
type scriptRun struct {
	scriptKey
	pc model.ProcessContext
	at time.Time
}

// fileKey names a waiting host file by its path, device, inode and owner, with
// the view of its process when the process reached the file elsewhere than at a
// host path, as hostPath tells, so that a process of another namespace, which
// can open or run a file of its own at a host path, leaves the opens and runs of
// the host as they are.
type fileKey struct {
	path     string
	dev      uint32
	ino      uint64
	uid      uint32
	hostPath bool
	view     fileView
}

// waitingFile is an open or a run of a host file, first at the time at and last
// at the time last, with the view of its first process read as the event came.
type waitingFile struct {
	pid   uint32
	view  fileView
	file  model.FileEvent
	at    time.Time
	last  time.Time
	flags uint8
}

// join adds an event at at, with flags, to f. A script joins at the time of its
// call, which can be ahead of the events of f.
func (f *waitingFile) join(at time.Time, flags uint8) {
	if at.Before(f.at) {
		f.at = at
	}
	if at.After(f.last) {
		f.last = at
	}
	f.flags |= flags
}

// key returns the fileKey of f.
func (f *waitingFile) key() fileKey {
	key := fileKey{path: f.file.PathnameStr, dev: f.file.Device, ino: f.file.Inode, uid: f.file.UID, hostPath: true}
	if !f.view.hostPath() {
		key.hostPath, key.view = false, f.view
	}
	return key
}

// fileQueue holds the opens or the runs of host files that wait for the settle
// loop, one for each fileKey with the flags and the first and last times of all,
// size at most.
type fileQueue struct {
	size int

	mu    sync.Mutex
	files []waitingFile
	taken int             // number of files that take let go of
	index map[fileKey]int // index in files of the file of each key, plus taken
}

func newFileQueue(size int) *fileQueue {
	return &fileQueue{size: size, index: make(map[fileKey]int)}
}

// join adds an event at at, with flags, to the waiting file of key, and reports
// whether one waits. q.mu must be held.
func (q *fileQueue) join(key fileKey, at time.Time, flags uint8) bool {
	i, ok := q.index[key]
	if ok {
		q.files[i-q.taken].join(at, flags)
	}
	return ok
}

// merge adds an event of file at at, with flags, to the waiting file of its key at
// a host path. It reports whether one waits, and whether q is full, which spares
// the caller the view of a file that add would turn away.
func (q *fileQueue) merge(file *model.FileEvent, at time.Time, flags uint8) (merged, full bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	merged = q.join(fileKey{path: file.PathnameStr, dev: file.Device, ino: file.Inode, uid: file.UID, hostPath: true}, at, flags)
	return merged, len(q.files) >= q.size
}

// add keeps f, whose first event is its last, or adds it to the waiting file of
// its key, and reports false when q is full.
func (q *fileQueue) add(f waitingFile) bool {
	key := f.key()
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.join(key, f.at, f.flags) {
		return true
	}
	if len(q.files) >= q.size {
		return false
	}
	f.last = f.at
	q.index[key] = q.taken + len(q.files)
	q.files = append(q.files, f)
	return true
}

// take returns the first files of q for which ready is true, and lets go of
// them.
func (q *fileQueue) take(ready func(*waitingFile) bool) []waitingFile {
	q.mu.Lock()
	defer q.mu.Unlock()
	n := 0
	for n < len(q.files) && ready(&q.files[n]) {
		delete(q.index, q.files[n].key())
		n++
	}
	files := q.files[:n]
	q.files, q.taken = q.files[n:], q.taken+n
	if len(q.files) == 0 {
		q.files = nil
	}
	return files
}

func (q *fileQueue) len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.files)
}

// imageResolver returns the image of the container id, "" while unknown, and
// whether the container is known, as workloadmeta or the tags of the
// container tell.
type imageResolver func(id string) (image string, known bool)

// Recorder records the files that processes run in each workload: the keys of
// pkg/sbom/usage, with the time each last ran and its flags. It reports the
// workloads that change to the function SetSend gives. Its methods are safe
// for concurrent use.
type Recorder struct {
	cfg          Config
	statsdClient statsd.ClientInterface
	image        imageResolver
	// send queues a report for the core agent, and reports whether it did.
	send func(*usage.Report) bool
	now  func() time.Time

	hostRoot        string
	hostRootDevice  uint64
	hostRootInode   uint64
	hostRootOverlay bool

	kernelRelease func() (string, error)
	loadedModules func() ([]string, error)
	// readRoot returns the root mount of a container, as its process pid,
	// or the thread tid of a leader gone, sees it.
	readRoot func(id string, pid, tid uint32) containerRoot
	// upperDatabases reports whether a package database lies in the upper
	// layer of a root at upper, a path of the host.
	upperDatabases func(upper string) bool
	// fingerprint digests the package databases under a root.
	fingerprint func(root string) string
	// statScript returns the file of the script at path in the root of the
	// process pid.
	statScript func(pid uint32, path string) model.FileEvent
	// mappedFiles returns the files of wanted that a process maps as removed
	// files, and processes lists the processes of the host.
	mappedFiles func(pid uint32, wanted fileSet) map[fileID]mappedFile
	processes   func() []uint32
	// userNS returns the user namespace of the process pid, read through its
	// thread tid when the leader is gone. hostUserNS is the user namespace
	// of the host, and hostMntNS the inode of its mount namespace. mounts
	// resolves the mounts of events as the probe does.
	userNS     func(pid, tid uint32) (fileID, error)
	hostUserNS fileID
	hostMntNS  uint32
	mounts     MountResolver
	// missed holds when mounts last missed a mount for a process.
	missed *lru.Cache[missedMount, time.Time]

	mu         sync.Mutex
	containers *simplelru.LRU[string, *container]
	workloads  map[workloadID]*workload
	nodeKeys   int
	// nodePending counts the records of containers that wait for the settle loop
	// to stat an upper layer.
	nodePending int
	// hostDatabases is the fingerprint of the package databases of the host
	// at its last check.
	hostDatabases string
	// settling holds the containers with a run that waits for the settle loop,
	// those that ended since included, scripts the scripts that do, and
	// scriptKeys their keys. wake has the loop take the stats that are due ahead of
	// its next tick.
	settling   map[*container]struct{}
	scripts    []scriptRun
	scriptKeys map[scriptKey]struct{}
	wake       chan struct{}
	// settledAt is when the last pass that the settle loop ended began: the runs
	// that wait came since, those of a container driftCheckInterval before it at
	// most, and the opens settleDelay before it at most. stalled is what stuck
	// reported at the last Forward.
	settledAt atomic.Pointer[time.Time]
	stalled   bool
	// checkSoon asks the first settle tick from nextCheck on, or the one that
	// ends the hold, to read whether processes run the replaced builds, for
	// those that came since the last check or for a check of the host. The
	// settle loop alone reads and writes nextCheck.
	checkSoon atomic.Bool
	nextCheck time.Time

	// opened holds the opens of host files, which wait settleDelay, and ran
	// the runs of host files that wait for a stat, for which wake wakes the
	// settle loop too.
	opened *fileQueue
	ran    *fileQueue

	droppedOpens   atomic.Int64
	forwarded      atomic.Int64
	forwardDropped atomic.Int64

	// held holds the reports of Forward and Replay until the settle loop passes
	// releaseAt and reads at once the replaced builds then pending, so that the
	// first ones carry the startup's processes. The last report of a workload
	// that goes, at its eviction or at the end of its container, skips it.
	held      atomic.Bool
	releaseAt atomic.Pointer[time.Time]
}

// New returns a Recorder that names the image of a container with image,
// resolves the mounts of events with mounts, and sends its stats to
// statsdClient.
func New(cfg Config, statsdClient statsd.ClientInterface, image func(id string) (string, bool), mounts MountResolver) (*Recorder, error) {
	hostRoot := utils.ProcRootPath(1)
	stat, err := utils.UnixStat(hostRoot)
	if err != nil {
		return nil, err
	}
	var fsStat unix.Statfs_t
	if err := unix.Statfs(hostRoot, &fsStat); err != nil {
		return nil, err
	}
	r := newRecorder(cfg, image, nil, hostRoot, stat.Dev, stat.Ino, fsStat.Type == unix.OVERLAYFS_SUPER_MAGIC)
	r.mounts = mounts
	if r.hostUserNS, err = namespace("user", 1, 0); err != nil {
		seclog.Warnf("usage recorder: the recorder skips the mappings of removed files, the runs of files other than those at their host paths, and the runs of files of unknown inode while their processes live, as reading the user namespace of the host failed: %v", err)
	}
	if mnt, err := namespace("mnt", 1, 0); err != nil {
		seclog.Warnf("usage recorder: the recorder skips the runs of files of unknown inode of processes gone, as reading the mount namespace of the host failed: %v", err)
	} else {
		r.hostMntNS = uint32(mnt.ino)
	}
	r.statsdClient = statsdClient
	r.held.Store(true)
	return r, nil
}

// Release ends the hold at the first settle tick from releaseDelay on, which
// records the opens of host files queued before Release and reads at once
// whether processes run the replaced builds then pending.
func (r *Recorder) Release() {
	at := r.now().Add(releaseDelay)
	r.releaseAt.Store(&at)
	seclog.Infof("usage recorder: holding the reports until %s at least", at.Format(time.RFC3339))
}

// holding reports whether the reports wait at now. A hold the settle loop
// leaves in place, as on a hung mount, lapses a ForwardInterval after releaseAt.
func (r *Recorder) holding(now time.Time) bool {
	if !r.held.Load() {
		return false
	}
	at := r.releaseAt.Load()
	return at == nil || now.Before(at.Add(r.cfg.ForwardInterval))
}

// settle records the opens of host files that settled at now, and what waits
// for the image of a container or for the stats of statWaiting, and reads
// whether processes run the replaced builds once checkNewReplaced allows. The
// first tick from releaseAt on reads at once the builds that came, as the
// replay gave them, so that the first reports tell, and ends the hold.
func (r *Recorder) settle(now time.Time) {
	r.recordSettled(now)
	r.retryPending()
	r.statWaiting()
	if at := r.releaseAt.Load(); at != nil && !now.Before(*at) && r.held.Load() {
		if r.checkSoon.Swap(false) {
			r.check(now)
		}
		r.held.Store(false)
		return
	}
	r.checkNewReplaced(now)
}

// newRecorder returns a Recorder of the host whose root is at hostRoot, on the
// device dev with the inode ino, of an overlayfs when overlay is set.
func newRecorder(cfg Config, image imageResolver, send func(*usage.Report) bool, hostRoot string, dev, ino uint64, overlay bool) *Recorder {
	r := &Recorder{
		cfg:             cfg,
		image:           image,
		send:            send,
		now:             time.Now,
		hostRoot:        hostRoot,
		hostRootDevice:  dev,
		hostRootInode:   ino,
		hostRootOverlay: overlay,
		kernelRelease:   kernel.Release,
		loadedModules:   LiveModules,
		fingerprint:     collectorv2.NewOSScanner().Fingerprint,
		mappedFiles:     readMappedFiles,
		statScript:      procfs.StatScript,
		processes:       listProcesses,
		userNS:          func(pid, tid uint32) (fileID, error) { return namespace("user", pid, tid) },
		workloads:       make(map[workloadID]*workload),
		settling:        make(map[*container]struct{}),
		scriptKeys:      make(map[scriptKey]struct{}),
		wake:            make(chan struct{}, 1),
		opened:          newFileQueue(maxWaiting),
		ran:             newFileQueue(cfg.HostKeys),
	}
	r.containers, _ = simplelru.NewLRU[string, *container](maxContainers, nil)
	r.missed, _ = lru.New[missedMount, time.Time](maxMissed)
	r.readRoot = r.readContainerRoot
	r.upperDatabases = r.databasesInLayer
	return r
}

// Start records the files of the running kernel on the host, again every
// kernelInterval, and until ctx is done reports the workloads that change
// every ForwardInterval and checks the builds of the host files every
// hostCheckInterval. The reads of files at paths that processes choose and of
// the mappings of processes go on a goroutine apart from the reports, as a
// read can block, as on a hung network mount.
func (r *Recorder) Start(ctx context.Context) {
	seclog.Infof("usage recorder started (host: %t)", r.cfg.Host)
	if r.cfg.Host {
		databases := r.fingerprint(r.hostRoot)
		r.mu.Lock()
		r.hostDatabases = databases
		r.mu.Unlock()
	}
	r.recordKernel()
	started := r.now()
	r.settledAt.Store(&started)

	go func() {
		forward := time.NewTicker(r.cfg.ForwardInterval)
		defer forward.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-forward.C:
				// The settle loop retries too, unless a stat holds it.
				r.retryPending()
				r.Forward(now)
			}
		}
	}()

	go func() {
		settle := time.NewTicker(settleInterval)
		defer settle.Stop()
		kernel := time.NewTicker(kernelInterval)
		defer kernel.Stop()
		var checkHost <-chan time.Time
		if r.cfg.Host {
			check := time.NewTicker(hostCheckInterval)
			defer check.Stop()
			checkHost = check.C
		}
		// A tick can be an old one, which its ticker kept while a stat held the
		// loop, so the loop reads the clock.
		for {
			select {
			case <-ctx.Done():
				return
			case <-settle.C:
				now := r.now()
				r.settle(now)
				r.settledAt.Store(&now)
			case <-r.wake:
				now := r.now()
				r.recordSettled(now)
				r.statRuns()
				r.statLayers(r.layerDue)
				r.settledAt.Store(&now)
			case <-checkHost:
				r.checkHost(r.now())
			case <-kernel.C:
				r.recordKernel()
			}
		}
	}()
}

// recordKernel records the files of the running kernel and of its loaded
// modules as run by root on the host.
func (r *Recorder) recordKernel() {
	if !r.cfg.Host {
		return
	}
	files := KernelFiles(r.hostRoot, r.kernelRelease, r.loadedModules)
	now := r.now().Unix()
	r.mu.Lock()
	defer r.mu.Unlock()
	w := r.workload(workloadID{kind: usage.KeyHost})
	for _, p := range files {
		r.recordKeys(w, usage.AppendKeys(nil, usage.Clean(p)), now, usage.FlagRoot)
	}
}

// RecordRun records that the process of pc runs file: its executable, its
// interpreter, or a mapping it holds.
func (r *Recorder) RecordRun(pc *model.ProcessContext, file *model.FileEvent) {
	r.record(pc, nil, file, false, r.now())
}

// RecordOpen records the open of file by the process of pc when file can hold
// code, unless ReadsCode or AgentScans reports true. The open of a host file
// counts after settleDelay, if the file is still at its path and holds code.
func (r *Recorder) RecordOpen(pc *model.ProcessContext, file *model.FileEvent) {
	if !HoldsCode(file) || ReadsCode(pc) || AgentScans(pc, file) || IsDir(file.Mode) {
		return
	}
	r.record(pc, nil, file, true, r.now())
}

// RecordScript records that the process of pc runs the script at path, a path
// in the root of the process, once the settle loop took the stats of the
// path, which the process chose. A script that waits already, as when a reload
// replays it again, waits once.
func (r *Recorder) RecordScript(pc *model.ProcessContext, path string) {
	id := string(pc.ContainerContext.ContainerID)
	if id == "" && !r.cfg.Host {
		return
	}
	run := scriptRun{scriptKey: scriptKey{pid: pc.Pid, path: path}, at: r.now()}
	run.pc.PIDContext, run.pc.Credentials, run.pc.Source = pc.PIDContext, pc.Credentials, pc.Source

	r.mu.Lock()
	defer r.mu.Unlock()
	if id != "" {
		run.c = r.container(id)
	}
	if _, ok := r.scriptKeys[run.scriptKey]; ok {
		return
	}
	if len(r.scripts) >= maxWaiting {
		r.droppedOpens.Add(1)
		r.lose(run.c)
		return
	}
	r.scripts = append(r.scripts, run)
	r.scriptKeys[run.scriptKey] = struct{}{}
	if run.c != nil {
		run.c.scripts++
		r.settling[run.c] = struct{}{}
	}
	r.wakeSettle()
}

// track returns the container of the process of pc, which it adds when unknown,
// or nil for a process of the host.
func (r *Recorder) track(pc *model.ProcessContext) *container {
	id := string(pc.ContainerContext.ContainerID)
	if id == "" {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.container(id)
}

// record records that the process of pc ran file at the time at, or opened it
// when open is set. c is the container of a script that waited, whose run goes
// once c ended and left the settle loop, and nil for an event or for the host.
func (r *Recorder) record(pc *model.ProcessContext, c *container, file *model.FileEvent, open bool, at time.Time) {
	if IsPlaceholder(pc) || !file.IsPathnameStrResolved || file.PathResolutionError != nil || IsDir(file.Mode) {
		return
	}
	var flags uint8
	if fs.FileMode(file.Mode)&04000 != 0 {
		flags |= usage.FlagSetuid
	}
	if RunsAsRoot(pc) {
		flags |= usage.FlagRoot
	}

	if c == nil {
		c = r.track(pc)
	}
	if c == nil {
		if !r.cfg.Host || !r.onHostRoot(pc.Pid, pc.Tid) {
			return
		}
		if open {
			r.queueOpen(pc, file, flags)
			return
		}
		r.recordHost(pc.Pid, pc, fileView{}, file, at, at, flags)
		return
	}

	path := usage.Clean(strings.TrimSuffix(file.PathnameStr, procmaps.DeletedSuffix))
	source, hasSource := usage.SourceKey(path)
	upper := file.IsInUpperLayer()
	// A replayed mapping or script carries no layer, which the upper layer of
	// the root of the container tells once known.
	layerKnown := upper || file.IsInLowerLayer()
	r.readRootOf(c, pc.Pid, pc.Tid)

	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.settling[c]; !ok && !r.live(c) {
		return
	}
	r.resolve(c)
	for _, key := range usage.AppendKeys(nil, path) {
		pk := pendingKey{key: key, mount: file.MountID, upper: upper && (!hasSource || key != source)}
		if !layerKnown {
			pk.path = path
		}
		if c.waits(pk) {
			r.wait(c, pk, at, flags)
		} else {
			r.credit(c, pk, at.Unix(), flags)
		}
	}
}

// wait keeps the run of pk by c, at at with flags, until resolve or statLayer
// records it. r.mu must be held.
func (r *Recorder) wait(c *container, pk pendingKey, at time.Time, flags uint8) {
	run, ok := c.pending[pk]
	if !ok {
		if r.full(c) {
			r.lose(c)
			return
		}
		if c.ready() {
			r.nodePending++
		}
		run.first, run.since = at.UnixNano(), at
	}
	run.first, run.last = min(run.first, at.UnixNano()), max(run.last, at.Unix())
	if at.Before(run.since) {
		run.since = at
	}
	run.flags |= flags
	c.pending[pk] = run
	if c.ready() {
		r.waitLayer(c)
	}
}

// full reports whether the records of c that wait are at their bound. Once c is
// ready, they wait for the settle loop alone, and are bounded as the keys that
// they become. Those that statLayer holds count for the node alone, as the same
// files can run again meanwhile. r.mu must be held.
func (r *Recorder) full(c *container) bool {
	if !c.ready() {
		return len(c.pending) >= maxPendingRecords
	}
	return len(c.pending) >= r.cfg.ContainerKeys || r.nodePending >= r.cfg.NodeKeys
}

// waitLayer has the settle loop stat the upper layer of c for a record that waits
// for it: at once when layerDue, else at its next tick. r.mu must be held.
func (r *Recorder) waitLayer(c *container) {
	c.layered = true
	r.settling[c] = struct{}{}
	if r.layerDue(c) {
		r.wakeSettle()
	}
}

// layerDue reports whether the settle loop stats the upper layer of c ahead of its
// next tick: from driftCheckInterval after the last read of the package databases
// on, and once c ended, as its layer goes soon. r.mu must be held.
func (r *Recorder) layerDue(c *container) bool {
	return r.now().Sub(c.checkedAt) >= driftCheckInterval || !r.live(c)
}

// wakeSettle has the settle loop take the stats that are due, ahead of its next
// tick.
func (r *Recorder) wakeSettle() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// credit records the run of pk by c, at at with flags, for the workload of c,
// unless the image of c holds another file. c.ready must be true, the stats that
// pk waits for taken, and r.mu held.
func (r *Recorder) credit(c *container, pk pendingKey, at int64, flags uint8) {
	w := r.workload(c.workload)
	w.containers[c.id] = struct{}{}
	// The image holds the files of the root mount of its containers, which a
	// bind mount or a volume at a path of a package is apart from.
	if !c.root.onRoot(pk.mount) {
		return
	}
	// A file the container wrote, as an install in the container writes it,
	// drifts from the image. A file of the image copied up as it changed mode
	// or owner still runs the build of the image, so the upper layer drifts
	// only once the package databases changed. The first import of a module
	// writes its bytecode in the upper layer, which still credits its source.
	if pk.upper && c.drifted {
		return
	}
	r.recordKeys(w, []uint64{pk.key}, at, flags)
}

// statWaiting takes the stats that the runs of scripts and of host files and the
// records of containers wait for, and records them. Processes choose these
// paths, and a mount on their way can hold a stat, so the settle loop alone
// takes them, and holds r.mu between them only.
func (r *Recorder) statWaiting() {
	r.statRuns()
	r.statLayers(func(*container) bool { return true })
}

// statRuns is statWaiting for the runs of scripts and of host files.
func (r *Recorder) statRuns() {
	r.mu.Lock()
	scripts := r.scripts
	r.mu.Unlock()
	for i := range scripts {
		r.recordScript(&scripts[i])
		r.mu.Lock()
		if r.scripts = r.scripts[1:]; len(r.scripts) == 0 {
			r.scripts = nil
		}
		delete(r.scriptKeys, scripts[i].scriptKey)
		if c := scripts[i].c; c != nil {
			c.scripts--
			r.settled(c)
		}
		r.mu.Unlock()
	}

	for _, f := range r.ran.take(func(*waitingFile) bool { return true }) {
		r.recordHost(f.pid, nil, f.view, &f.file, f.at, f.last, f.flags)
	}
}

// statLayers is statWaiting for the records of the containers that due accepts,
// which it calls with r.mu held.
func (r *Recorder) statLayers(due func(*container) bool) {
	var layered []*container
	r.mu.Lock()
	for c := range r.settling {
		if c.layered && due(c) {
			layered = append(layered, c)
		}
	}
	r.mu.Unlock()
	for _, c := range layered {
		r.statLayer(c)
	}
}

// recordScript takes the stats of the script of run and records it, by its path
// as given once its process exited. On the host, where record leaves out such a
// path, as a process of another namespace can run a file of its own there, the
// usage is truncated if the script waited for stallDelay.
func (r *Recorder) recordScript(run *scriptRun) {
	file := r.statScript(run.pid, run.path)
	r.record(&run.pc, run.c, &file, false, run.at)
	if run.c != nil || file.Inode != 0 || r.now().Sub(run.at) <= stallDelay {
		return
	}
	if _, err := statFile(utils.ProcRootPath(run.pid), 0); err != nil {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.lose(nil)
	}
}

// statLayer reads which of the files of unknown layer that the records of c
// name lie in its upper layer, and whether c drifted, and records them. It takes
// the records out of c first: a run that comes meanwhile, of the same file too,
// waits for a later pass, as it can follow an install that these reads missed. A
// run can also be ahead of the install that they find, when it waited stallDelay
// for them or, for a file of unknown layer, when c wrote the file since, so the
// usage of c is truncated as the run goes.
func (r *Recorder) statLayer(c *container) {
	r.mu.Lock()
	if _, ok := r.settling[c]; !ok {
		// drop let go of the records of c ahead of the pass.
		r.mu.Unlock()
		return
	}
	upper, drifted, checkedAt, readAt := c.root.upper, c.drifted, c.checkedAt, c.readAt
	records := c.pending
	c.pending, c.layered = make(map[pendingKey]pendingRun), false
	r.mu.Unlock()

	files := make(map[string]fileStat) // of the upper layer, zero for one of another layer
	for pk := range records {
		if _, ok := files[pk.path]; !ok && pk.path != "" {
			files[pk.path], _ = statFile(path.Join(r.hostRoot, upper, pk.path), unix.AT_SYMLINK_NOFOLLOW)
		}
	}
	if !drifted {
		checkedAt = r.now()
		drifted = r.upperDatabases(upper)
		readAt = r.now()
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	r.nodePending -= len(records)
	if _, ok := r.settling[c]; !ok {
		// drop let go of c during the reads.
		return
	}
	c.drifted, c.checkedAt, c.readAt = drifted, checkedAt, readAt
	for pk, run := range records {
		file := files[pk.path]
		if pk.path != "" {
			source, hasSource := usage.SourceKey(pk.path)
			pk.path, pk.upper = "", file.id.ino != 0 && (!hasSource || pk.key != source)
		}
		late := readAt.Sub(run.since) > stallDelay
		if pk.upper && drifted && (late || time.Unix(file.ctime, file.ctimeNsec).UnixNano() > run.first) {
			r.lose(c)
		}
		r.credit(c, pk, run.last, run.flags)
	}
	r.settled(c)
}

// settled takes c out of settling once the settle loop recorded its runs, and
// finishes it if it ended since. r.mu must be held.
func (r *Recorder) settled(c *container) {
	if _, ok := r.settling[c]; ok && !c.layered && c.scripts == 0 {
		delete(r.settling, c)
		if !c.evicted {
			r.finish(c)
		}
	}
}

// drop lets go of the runs of c that wait for the settle loop, and marks its
// workload truncated for them. r.mu must be held.
func (r *Recorder) drop(c *container) {
	if _, ok := r.settling[c]; !ok {
		return
	}
	delete(r.settling, c)
	if c.layered {
		r.nodePending -= len(c.pending)
	}
	// r.scripts and statWaiting can still hold c, so free its records.
	c.pending = nil
	r.lose(c)
}

// lose marks the workload of the container c, or of the host when c is nil,
// truncated, as a run of it goes. A container that is not ready, such as one whose
// processes all run on the root of the host, has resolve mark its workload once it
// is. r.mu must be held.
func (r *Recorder) lose(c *container) {
	id := workloadID{kind: usage.KeyHost}
	if c != nil {
		if !c.ready() {
			c.truncated = true
			return
		}
		id = c.workload
	}
	w := r.workload(id)
	w.truncated, w.dirty = true, true
}

// databasesInLayer reports whether a package database lies in the layer at
// upper, a path of the host: the layer holds the databases a container wrote.
func (r *Recorder) databasesInLayer(upper string) bool {
	return slices.ContainsFunc(collectorv2.Databases(), func(db string) bool {
		_, err := os.Lstat(path.Join(r.hostRoot, upper, db))
		return err == nil
	})
}

// MountResolver resolves the mount of an event as the probe does, for the
// process pid.
type MountResolver interface {
	ResolveMount(mountID uint32, pid uint32) (*model.Mount, model.MountSource, model.MountOrigin, error)
}

// missedMount is a mount that the mount resolver missed for the process pid,
// whose mounts it read for it.
type missedMount struct {
	mount, pid uint32
}

// fileView is what the event of a host file tells of how its process reached
// the file: the type of the file system of the mount of the file, whether that
// mount belongs to the mount namespace of the process (own) and to that of the
// host (host), and whether the process runs in the user namespace of the host
// (hostUser) or was gone when the recorder read it (gone).
type fileView struct {
	fstype   string
	own      bool
	host     bool
	hostUser bool
	gone     bool
}

// mountView returns the fileView of the event of the process of pc for file,
// as the mount resolver of the probe gives the mount of the file: the type of
// its file system, and whether it belongs to the mount namespace of the
// process, as the event gives it, and to that of the host. A namespace inode
// of 0 counts as foreign to every namespace, and a mount that the resolver
// missed stays unknown for missInterval.
func (r *Recorder) mountView(pc *model.ProcessContext, file *model.FileEvent) fileView {
	var v fileView
	if file.MountID == 0 || r.mounts == nil {
		return v
	}
	key, now := missedMount{mount: file.MountID, pid: pc.Pid}, r.now()
	if at, ok := r.missed.Get(key); ok && now.Sub(at) < missInterval {
		return v
	}
	m, _, _, err := r.mounts.ResolveMount(file.MountID, pc.Pid)
	if err != nil || m == nil {
		r.missed.Add(key, now)
		return v
	}
	v.fstype = m.FSType
	v.own = pc.MntNS != 0 && m.NamespaceInode == pc.MntNS
	v.host = r.hostMntNS != 0 && m.NamespaceInode == r.hostMntNS
	return v
}

// readUser reads into v the user namespace of the process of pc, from procfs,
// while the event that names the process comes, as the process can exit, and
// its pid go to another, ahead of the record of its file.
func (r *Recorder) readUser(pc *model.ProcessContext, v *fileView) {
	ns, err := r.userNS(pc.Pid, pc.Tid)
	v.gone, v.hostUser = err != nil, err == nil && ns == r.hostUserNS
}

// hostPath reports whether the process reached the file at a host path as the
// process sees it: it runs in the user namespace of the host, whose mount
// namespaces root and the setuid sandboxes that root installs alone build,
// and reached the file through a mount of its own mount namespace. A process
// of another user namespace can mount files of its own over host paths, and a
// process can reach the files of another mount namespace, at the paths of that
// namespace, through /proc/<pid>/root or a descriptor passed over a socket.
func (v fileView) hostPath() bool {
	return v.hostUser && v.own
}

// userFileSystem reports whether a file system of type fstype, as the mount
// resolver gives it, lets a user choose the owners of its files: FUSE, whose
// daemon reports them.
func userFileSystem(fstype string) bool {
	return fstype == "fuse" || fstype == "fuseblk" || strings.HasPrefix(fstype, "fuse.")
}

// recordHost records the runs of the host file of file from first to last, by
// the process pid, which reached it as view tells, unless hostFilePath rejects
// its path. For a run that an event gives, pc gives the process, whose view
// recordHost reads itself, the user namespace for a removed file, a file of
// unknown inode or of FUSE, and a file other than the build its path last ran.
// A run that takes a stat of its path, which its process chose, then waits for
// the settle loop, which calls recordHost with that view. r.mu must not be held.
//
// A file procfs names as deleted is a build that a package replaced, which the
// process still runs, and which the file at its path replaced at its change
// time. It counts at a host path, off FUSE, as a regular file of the device
// that pathDevice gives its path, owned by the owner of the file at its path,
// root once the path is gone. A file other than the build that its path last
// ran and than the file at its path on the host, with its owner, as a process
// of a mount namespace of its own runs, counts at a host path, as an older
// build of the same owner, or as the build of a path gone from the host. So does
// a build that a file of the same owner replaced since first, at the change time
// of that file, also when the event leaves out the mount, as a replay does before
// Linux 5.8. The build that the path last ran stays in place when that file is
// this build, back as in a rollback.
//
// A file of unknown inode counts from a process of the user namespace of the
// host, through a mount of its own mount namespace where the event gives the
// mount. On an overlayfs host root, whose files all carry the inodes of their
// layers, it counts too from a process gone before its event, through a mount
// of the mount namespace of the host, so that the runs of short-lived
// processes count. A file of a FUSE file system, whose daemon chooses the
// owners of its files and answers the stats, credits only the keys of its
// path, and only at a host path, as does a file whose path a stat of root ends
// in an error other than ENOENT for.
func (r *Recorder) recordHost(pid uint32, pc *model.ProcessContext, view fileView, file *model.FileEvent, first, last time.Time, flags uint8) {
	p, deleted := strings.CutSuffix(file.PathnameStr, procmaps.DeletedSuffix)
	if !hostFilePath(p) {
		return
	}
	since, at := first.Unix(), last.Unix()
	if pc != nil {
		view = r.mountView(pc, file)
	}
	// withUser returns view, with the user namespace of the process of pc
	// read.
	withUser := func() fileView {
		if pc != nil {
			r.readUser(pc, &view)
		}
		return view
	}
	if deleted {
		if file.Mode&syscall.S_IFMT != syscall.S_IFREG || userFileSystem(view.fstype) || !withUser().hostPath() {
			return
		}
		if pc != nil {
			r.queueRun(waitingFile{pid: pid, view: view, file: *file, at: first, flags: flags})
			return
		}
		if dev := pathDevice(r.hostRoot, p); dev == 0 || dev != statDevice(file.Device) {
			return
		}
		replacedAt, owner := since, uint32(0)
		if st, err := statFile(r.hostRoot+p, unix.AT_SYMLINK_NOFOLLOW); err == nil {
			replacedAt, owner = min(since, st.ctime), st.uid
		}
		if file.UID != owner {
			return
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		r.runReplaced(r.workload(workloadID{kind: usage.KeyHost}), p, file, replacedAt, at, flags, pid)
		return
	}
	keys := usage.AppendKeys(nil, p)
	key := usage.Key(p)
	foreign, back, build := false, false, identified(file)
	replacedAt := int64(0)
	switch {
	case !build:
		v := withUser()
		switch {
		case v.gone:
			if !r.hostRootOverlay || !v.host {
				return
			}
		case !v.hostUser, file.MountID != 0 && !v.own:
			return
		}
	case userFileSystem(view.fstype):
		if !withUser().hostPath() {
			return
		}
		build = false
	case !r.knownBuild(key, file.Inode, file.UID):
		if pc != nil {
			if merged, _ := r.ran.merge(file, first, flags); !merged {
				r.queueRun(waitingFile{pid: pid, view: withUser(), file: *file, at: first, flags: flags})
			}
			return
		}
		st, err := statFile(r.hostRoot+p, unix.AT_SYMLINK_NOFOLLOW)
		inPlace := err == nil && st.id.ino == file.Inode && st.uid == file.UID
		replaced := err == nil && !inPlace && st.uid == file.UID && st.ctime >= since
		if !inPlace && !view.hostPath() && !(replaced && file.MountID == 0 && view.hostUser) {
			return
		}
		build = err == nil || errors.Is(err, fs.ErrNotExist)
		foreign = err == nil && !inPlace && !replaced
		if replaced {
			replacedAt = min(st.ctime, r.now().Unix())
			back = r.knownBuild(key, st.id.ino, st.uid)
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if foreign && !r.olderBuild(key, file, at) {
		return
	}
	w := r.workload(workloadID{kind: usage.KeyHost})
	if build && !back {
		if newerAt, older := r.runBuild(w, key, p, file, pid); older {
			replacedAt = newerAt
		}
	}
	if replacedAt != 0 {
		r.runReplaced(w, p, file, replacedAt, at, flags, pid)
		return
	}
	r.recordKeys(w, keys, at, flags)
}

// queueOpen keeps the open of the host file of an event for settleDelay, with
// the view of its process. An open past maxWaiting, as a burst gives, counts as
// dropped, and leaves the usage of the host truncated too while a stat holds the
// settle loop.
func (r *Recorder) queueOpen(pc *model.ProcessContext, file *model.FileEvent, flags uint8) {
	now := r.now()
	merged, full := r.opened.merge(file, now, flags)
	if merged {
		return
	}
	if !full && r.opened.add(waitingFile{pid: pc.Pid, view: r.openView(pc, file), file: *file, at: now, flags: flags}) {
		return
	}
	r.droppedOpens.Add(1)
	if r.stuck(now) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.lose(nil)
	}
}

// queueRun has the settle loop record f, a run that takes a stat, at once. A run
// past the bound of r.ran leaves the usage of the host truncated.
func (r *Recorder) queueRun(f waitingFile) {
	if r.ran.add(f) {
		r.wakeSettle()
		return
	}
	r.droppedOpens.Add(1)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lose(nil)
}

// openView reads the fileView of the open of file by the process of pc as the
// open comes, for recordHost once the open settled. A file whose path
// hostFilePath rejects gets the zero view, as recordHost skips it.
func (r *Recorder) openView(pc *model.ProcessContext, file *model.FileEvent) fileView {
	p, _ := strings.CutSuffix(file.PathnameStr, procmaps.DeletedSuffix)
	if !hostFilePath(p) {
		return fileView{}
	}
	v := r.mountView(pc, file)
	r.readUser(pc, &v)
	return v
}

// recordSettled records the opens of host files that have waited settleDelay
// by now, those whose files are still at their paths and hold code.
func (r *Recorder) recordSettled(now time.Time) {
	for _, f := range r.opened.take(func(f *waitingFile) bool { return now.Sub(f.at) >= settleDelay }) {
		if !r.replaced(&f.file) && r.holdsHostCode(&f.file) {
			r.recordHost(f.pid, nil, f.view, &f.file, f.at, f.last, f.flags)
		}
	}
}

// container returns the container id, which it adds when unknown. r.mu must
// be held.
func (r *Recorder) container(id string) *container {
	if c, ok := r.containers.Get(id); ok {
		return c
	}
	if r.containers.Len() >= maxContainers {
		if _, oldest, ok := r.containers.RemoveOldest(); ok {
			oldest.evicted = true
			if len(r.settling) > maxSettling {
				r.drop(oldest)
			}
		}
	}
	c := &container{id: id, pending: make(map[pendingKey]pendingRun)}
	r.containers.Add(id, c)
	return c
}

// live reports whether c still runs. One that ended, or that container let go of
// at the bound, is out of r.containers, where another can have its ID since. r.mu
// must be held.
func (r *Recorder) live(c *container) bool {
	c2, _ := r.containers.Peek(c.id)
	return c2 == c
}

// readRootOf reads the root mount of c, through its process pid or the thread tid
// of a leader gone, while unknown, at most every rootReadInterval. It releases
// r.mu while it reads procfs.
func (r *Recorder) readRootOf(c *container, pid, tid uint32) {
	now := r.now()
	r.mu.Lock()
	due := pid != 0 && c.root.mountID == 0 && now.Sub(c.rootRead) >= rootReadInterval
	if due {
		c.rootRead = now
	}
	r.mu.Unlock()
	if !due {
		return
	}
	root := r.readRoot(c.id, pid, tid)
	r.mu.Lock()
	defer r.mu.Unlock()
	if c.root.mountID == 0 {
		c.root = root
	}
}

// resolve finds the workload of c while unknown, and once its workload and its
// root mount are known records what waited for them, save what waits for its
// upper layer. r.mu must be held.
func (r *Recorder) resolve(c *container) {
	if !c.known && r.image != nil {
		if image, known := r.image(c.id); known {
			c.known = true
			c.workload = workloadID{kind: usage.KeyContainer, id: c.id}
			if image != "" {
				c.workload = workloadID{kind: usage.KeyImage, id: image}
			}
		}
	}
	if !c.ready() {
		return
	}
	if c.truncated {
		c.truncated = false
		r.lose(c)
	}
	if !c.layered && len(c.pending) > 0 {
		r.recordPending(c)
	}
}

// recordPending records what waited for the workload and the root mount of c,
// and leaves what waits for its upper layer to statLayer, as far as NodeKeys
// allows. c.ready must be true, and r.mu held.
func (r *Recorder) recordPending(c *container) {
	r.workload(c.workload).containers[c.id] = struct{}{}
	now := r.now()
	for pk, run := range c.pending {
		switch {
		case !c.waits(pk):
			r.credit(c, pk, run.last, run.flags)
		case r.nodePending >= r.cfg.NodeKeys:
			r.lose(c)
		default:
			run.since = now
			c.pending[pk] = run
			r.nodePending++
			r.waitLayer(c)
			continue
		}
		delete(c.pending, pk)
	}
}

// retryPending resolves again the containers of unknown workload and those
// whose records wait.
func (r *Recorder) retryPending() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, id := range r.containers.Keys() {
		if c, ok := r.containers.Peek(id); ok && (!c.known || len(c.pending) > 0) {
			r.resolve(c)
		}
	}
}

// readContainerRoot returns the root mount of the container id, as the
// process pid, or its thread tid, sees it, zero when pid runs elsewhere or on
// the root of the host.
func (r *Recorder) readContainerRoot(id string, pid, tid uint32) containerRoot {
	cfs := utils.DefaultCGroupFS()
	if computedID, _, _, err := cfs.FindCGroupContext(pid, cmp.Or(tid, pid)); err != nil || string(computedID) != id || r.onHostRoot(pid, tid) {
		return containerRoot{}
	}
	mounts, err := readMountInfo(pid, tid)
	if err != nil {
		return containerRoot{}
	}
	root := containerRoot{mounts: make([]uint32, 0, len(mounts))}
	for _, mnt := range mounts {
		root.mounts = append(root.mounts, uint32(mnt.ID))
		// the last mount on / hides the ones below it
		if mnt.Mountpoint == "/" {
			root.mountID, root.upper = uint32(mnt.ID), overlayUpper(mnt)
		}
	}
	return root
}

// readMountInfo returns the mounts the process pid sees, through its thread
// tid when the leader is gone.
func readMountInfo(pid, tid uint32) ([]*mountinfo.Info, error) {
	mounts, err := kernel.ParseMountInfoFile(int32(pid))
	if err == nil || tid == 0 || tid == pid {
		return mounts, err
	}
	f, err := os.Open(taskPath(pid, tid, "mountinfo"))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return mountinfo.GetMountsFromReader(f, nil)
}

// taskPath returns the path of the file name of the thread tid of the process
// pid in the procfs of the host.
func taskPath(pid, tid uint32, name string) string {
	return kernel.HostProc(strconv.FormatUint(uint64(pid), 10), "task", strconv.FormatUint(uint64(tid), 10), name)
}

// overlayUpper returns the upper layer of mnt, an overlayfs mount, and "" for
// other mounts.
func overlayUpper(mnt *mountinfo.Info) string {
	if mnt.FSType != "overlay" {
		return ""
	}
	for opt := range strings.SplitSeq(mnt.VFSOptions, ",") {
		if upper, ok := strings.CutPrefix(opt, "upperdir="); ok {
			return upper
		}
	}
	return ""
}

// workload returns the workload id, which it adds when unknown, letting go of
// the one active least recently at the bound. r.mu must be held.
func (r *Recorder) workload(id workloadID) *workload {
	if w, ok := r.workloads[id]; ok {
		return w
	}
	if len(r.workloads) >= r.cfg.Workloads {
		r.evictWorkload(nil)
	}
	now := r.now()
	w := &workload{
		id:            id,
		keys:          make(map[uint64]record),
		containers:    make(map[string]struct{}),
		observedSince: now.Unix(),
		dirty:         true,
		activeAt:      now,
	}
	if id.kind == usage.KeyHost {
		w.builds = make(map[uint64]*hostBuild)
		w.replaced = make(map[uint64]*replacedBuild)
	}
	r.workloads[id] = w
	return w
}

// evictWorkload reports and drops the workload of containers to let go first,
// one whose containers are gone before one that runs, the one active least
// recently among them, but never keep. It reports whether it dropped one.
// r.mu must be held.
func (r *Recorder) evictWorkload(keep *workload) bool {
	var first *workload
	for _, w := range r.workloads {
		if w != keep && w.id.kind != usage.KeyHost && (first == nil || evictsBefore(w, first)) {
			first = w
		}
	}
	if first == nil {
		return false
	}
	r.sendLast(first)
	r.nodeKeys -= len(first.keys)
	delete(r.workloads, first.id)
	return true
}

// evictsBefore reports whether the recorder lets a go before b: a workload
// whose containers are gone before one that runs, then the one active least
// recently.
func evictsBefore(a, b *workload) bool {
	if idleA, idleB := len(a.containers) == 0, len(b.containers) == 0; idleA != idleB {
		return idleA
	}
	return a.activeAt.Before(b.activeAt)
}

// recordKeys records keys as run at at with flags in w, and marks w to report
// when that is news to the core agent. r.mu must be held.
func (r *Recorder) recordKeys(w *workload, keys []uint64, at int64, flags uint8) {
	limit := r.cfg.ContainerKeys
	if w.id.kind == usage.KeyHost {
		limit = r.cfg.HostKeys
	}
	w.activeAt = r.now()
	for _, key := range keys {
		rec, ok := w.keys[key]
		if !ok {
			// At the bound of the node, another workload goes for the key.
			if len(w.keys) >= limit || r.nodeKeys >= r.cfg.NodeKeys && !r.evictWorkload(w) {
				if !w.truncated {
					w.truncated, w.dirty = true, true
				}
				continue
			}
			r.nodeKeys++
		}
		rec.lastSeen = max(rec.lastSeen, at)
		rec.flags |= flags
		w.keys[key] = rec
		if !ok || rec.flags != rec.reportedFlags || time.Duration(rec.lastSeen-rec.reportedSeen)*time.Second > r.cfg.RunGap {
			w.dirty = true
		}
		if rec.lastSeen > rec.reportedSeen && w.activeAt.Sub(w.forwardedAt) > maxForwardedAge {
			w.dirty = true
		}
	}
}

// SetSend makes r report to send, which reports whether it queued the report.
func (r *Recorder) SetSend(send func(*usage.Report) bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.send = send
}

// Forward sends the report of each workload that changed since its last
// report, once the hold ended. A workload whose report send could not queue
// goes at the next forward.
func (r *Recorder) Forward(now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.send == nil || r.holding(now) {
		return
	}
	late := r.late(now)
	if stalled := r.stuck(now); stalled != r.stalled {
		r.stalled = stalled
		if stalled {
			seclog.Warnf("usage recorder: a stat holds the settle loop since %s, and the reports of %d workloads leave runs out until it returns", r.settledAt.Load().Format(time.RFC3339), len(late))
		} else {
			seclog.Infof("usage recorder: the settle loop runs again")
		}
	}
	// The send happens under r.mu, so that the reports of a workload reach
	// its queue in the order they were taken.
	for _, w := range r.workloads {
		if r.changed(w, late) {
			r.sendReport(w, now, late)
		}
	}
}

// stuck reports whether the last pass that the settle loop ended began more than
// stallDelay before now, so that a run can have waited for the loop as long.
func (r *Recorder) stuck(now time.Time) bool {
	settled := r.settledAt.Load()
	return settled != nil && now.Sub(*settled) > stallDelay
}

// late returns the workloads whose reports at now leave out runs that wait for
// the settle loop while it is stuck: that of the host, whose runs of new files
// all go through the loop, and those of the containers whose records or scripts
// wait. It returns nil while the loop runs. r.mu must be held.
func (r *Recorder) late(now time.Time) map[workloadID]bool {
	if !r.stuck(now) {
		return nil
	}
	late := make(map[workloadID]bool)
	if r.cfg.Host {
		late[workloadID{kind: usage.KeyHost}] = true
	}
	for c := range r.settling {
		if c.known {
			late[c.workload] = true
		}
	}
	return late
}

// changed reports whether the report of w, with late as late returns it,
// changed since the last one sent. r.mu must be held.
func (r *Recorder) changed(w *workload, late map[workloadID]bool) bool {
	return w.dirty || late[w.id] != w.reportedLate
}

// sendReport sends the report of w, with late as late returns it, and once send
// queued it, marks it reported at now. r.mu must be held.
func (r *Recorder) sendReport(w *workload, now time.Time, late map[workloadID]bool) {
	report := r.report(w, late)
	if !r.send(report) {
		return
	}
	for i, key := range report.Keys {
		rec := w.keys[key]
		rec.reportedSeen, rec.reportedFlags = report.LastSeen[i], report.Flags[i]
		w.keys[key] = rec
	}
	for _, rb := range w.replaced {
		rb.reported, rb.reportedRunning = true, rb.running
	}
	w.dirty, w.reportedLate = false, late[w.id]
	w.forwardedAt = now
}

// sendLast sends the report of w, which goes, if it changed since the last one
// sent. r.mu must be held.
func (r *Recorder) sendLast(w *workload) {
	now := r.now()
	if late := r.late(now); r.changed(w, late) && r.send != nil {
		r.sendReport(w, now, late)
	}
}

// Replay hands a stream that opens the report of every workload, as it holds
// none of them. A workload whose report changed since its last report goes
// to every open stream, as a forward would send it, and the others go to
// push. While the reports wait it returns at once, and the forward at the end
// of the hold sends them all.
func (r *Recorder) Replay(push func(*usage.Report)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	if r.holding(now) {
		return
	}
	late := r.late(now)
	for _, w := range r.workloads {
		if r.changed(w, late) && r.send != nil {
			r.sendReport(w, now, late)
			continue
		}
		push(r.report(w, late))
	}
}

// report returns the report of w, with late as late returns it. r.mu must be
// held.
func (r *Recorder) report(w *workload, late map[workloadID]bool) *usage.Report {
	keys := make([]uint64, 0, len(w.keys))
	for key := range w.keys {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	report := &usage.Report{
		Keys:          keys,
		LastSeen:      make([]int64, len(keys)),
		Flags:         make([]uint8, len(keys)),
		ObservedSince: w.observedSince,
		Truncated:     w.truncated || late[w.id],
		KeyKind:       w.id.kind,
	}
	for i, key := range keys {
		rec := w.keys[key]
		report.LastSeen[i], report.Flags[i] = rec.lastSeen, rec.flags
	}
	switch w.id.kind {
	case usage.KeyHost:
		report.Replaced = replacedReport(w)
	case usage.KeyImage:
		report.ImageID = w.id.id
		for id := range w.containers {
			report.ContainerIDs = append(report.ContainerIDs, id)
		}
		slices.Sort(report.ContainerIDs)
	case usage.KeyContainer:
		report.ContainerIDs = []string{w.id.id}
	}
	return report
}

// OnCGroupDeleted forgets the container of cgroup once its last cgroup goes.
// The workload of an image keeps its usage, as other containers may run the
// image, and the usage of a container whose image is unknown goes with it,
// after its last report.
func (r *Recorder) OnCGroupDeleted(cgroup *cgroupModel.CacheEntry, remaining func(containerutils.ContainerID) bool) {
	if cgroup.IsContainerContextNull() {
		return
	}
	id := string(cgroup.GetContainerContext().ContainerID)
	if remaining != nil && remaining(containerutils.ContainerID(id)) {
		return
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	c, ok := r.containers.Peek(id)
	if !ok {
		return
	}
	// The last lookup of the image of c records what waited for it. The settle
	// loop records the runs that wait for it at once, as the upper layer of c
	// goes soon, then finishes c. A stat can hold the loop, so maxSettling bounds
	// the containers that wait.
	r.resolve(c)
	r.containers.Remove(id)
	if _, ok := r.settling[c]; ok && len(r.settling) <= maxSettling {
		r.wakeSettle()
		return
	}
	r.drop(c)
	r.finish(c)
}

// finish takes c out of its workload once it ended, and sends the last report of
// a workload of its own, unless a container of its ID that runs again has that
// workload too. r.mu must be held.
func (r *Recorder) finish(c *container) {
	if again, ok := r.containers.Peek(c.id); !c.known || ok && again.workload == c.workload {
		return
	}
	w, ok := r.workloads[c.workload]
	if !ok {
		return
	}
	delete(w.containers, c.id)
	if w.id.kind == usage.KeyContainer {
		r.sendLast(w)
		r.nodeKeys -= len(w.keys)
		delete(r.workloads, w.id)
	}
}

// CountForwarded counts a report sent to the core agent.
func (r *Recorder) CountForwarded() {
	r.forwarded.Add(1)
}

// CountForwardDropped counts n reports dropped before they reached the core
// agent.
func (r *Recorder) CountForwardDropped(n int) {
	r.forwardDropped.Add(int64(n))
}

// Stats holds the counts of a Recorder.
type Stats struct {
	Workloads      int
	Keys           int
	Truncated      int
	PendingRecords int
	SettlingOpens  int
	Drifted        int
}

// SendStats sends the counts of r.
func (r *Recorder) SendStats() error {
	if r.statsdClient == nil {
		return nil
	}
	s := r.Stats()
	for _, gauge := range []struct {
		name  string
		value int
	}{
		{metrics.MetricSBOMUsageWorkloads, s.Workloads},
		{metrics.MetricSBOMUsageKeys, s.Keys},
		{metrics.MetricSBOMUsageTruncatedWorkloads, s.Truncated},
		{metrics.MetricSBOMUsagePendingRecords, s.PendingRecords},
		{metrics.MetricSBOMUsageDriftedContainers, s.Drifted},
	} {
		if err := r.statsdClient.Gauge(gauge.name, float64(gauge.value), nil, 1.0); err != nil {
			return fmt.Errorf("couldn't send %s: %w", gauge.name, err)
		}
	}
	for _, count := range []struct {
		name  string
		value *atomic.Int64
	}{
		{metrics.MetricSBOMUsageDroppedOpens, &r.droppedOpens},
		{metrics.MetricSBOMResolverEnrichedSBOMForwarded, &r.forwarded},
		{metrics.MetricSBOMResolverEnrichedSBOMForwardDropped, &r.forwardDropped},
	} {
		if value := count.value.Swap(0); value > 0 {
			if err := r.statsdClient.Count(count.name, value, nil, 1.0); err != nil {
				return fmt.Errorf("couldn't send %s: %w", count.name, err)
			}
		}
	}
	return nil
}

// Stats returns the counts of r.
func (r *Recorder) Stats() Stats {
	r.mu.Lock()
	s := Stats{Workloads: len(r.workloads), Keys: r.nodeKeys, PendingRecords: r.nodePending}
	late := r.late(r.now())
	for id, w := range r.workloads {
		if w.truncated || late[id] {
			s.Truncated++
		}
	}
	for _, id := range r.containers.Keys() {
		c, ok := r.containers.Peek(id)
		if !ok {
			continue
		}
		// nodePending counts the records that wait for statLayer.
		if !c.layered {
			s.PendingRecords += len(c.pending)
		}
		if c.drifted {
			s.Drifted++
		}
	}
	r.mu.Unlock()
	s.SettlingOpens = r.opened.len() + r.ran.len()
	return s
}

// onHostRoot reports whether the root of the process pid, read through its
// thread tid when the leader is gone, is the root of the host. A process of a
// system container or a snap runs on a root of its own with an empty container
// ID. A process whose root cannot be read, most often one already gone, counts
// as a host process.
func (r *Recorder) onHostRoot(pid, tid uint32) bool {
	st, err := statFile(utils.ProcRootPath(pid), 0)
	if err != nil && tid != 0 && tid != pid {
		st, err = statFile(taskPath(pid, tid, "root"), 0)
	}
	if err != nil {
		return true
	}
	return st.id == fileID{dev: r.hostRootDevice, ino: r.hostRootInode}
}

// namespace returns the identity of the namespace of kind kind, as the names
// of /proc/<pid>/ns give it, of the process pid, read through its thread tid
// when the leader is gone.
func namespace(kind string, pid, tid uint32) (fileID, error) {
	stat, err := utils.UnixStat(kernel.HostProc(strconv.FormatUint(uint64(pid), 10), "ns", kind))
	if err != nil && tid != 0 && tid != pid {
		stat, err = utils.UnixStat(taskPath(pid, tid, "ns/"+kind))
	}
	if err != nil {
		return fileID{}, err
	}
	return fileID{dev: uint64(stat.Dev), ino: stat.Ino}, nil
}

// knownBuild reports whether a file of the inode ino owned by uid is the build
// that the host file of key last ran. A file of another file system can carry
// the inode number of that build, and a user namespace gives the files of its
// own an owner other than root.
func (r *Recorder) knownBuild(key, ino uint64, uid uint32) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	w := r.workloads[workloadID{kind: usage.KeyHost}]
	return w != nil && w.builds[key] != nil && w.builds[key].ino == ino && w.builds[key].uid == uid
}

// olderBuild reports whether file, run at at, in unix seconds, is the build
// that the host file of key last ran, or an older one that the same user
// owns. r.mu must be held.
func (r *Recorder) olderBuild(key uint64, file *model.FileEvent, at int64) bool {
	w := r.workloads[workloadID{kind: usage.KeyHost}]
	if w == nil {
		return false
	}
	b, ok := w.builds[key]
	return ok && file.UID == b.uid && (b.ino == file.Inode || changedAt(file, at) < b.ctime)
}

// replaced reports whether the file of an event is other than the host file at
// its path: gone from there, replaced there by another file, or a file of an
// overlayfs over a host root of another filesystem, as a host process sees the
// files of a container through /proc/<pid>/root. An overlayfs file carries the
// inode of its layer, which can differ from the inode stat reports, so on an
// overlayfs host root it counts as in place, as does a file of unknown path or
// inode.
func (r *Recorder) replaced(file *model.FileEvent) bool {
	if !file.IsPathnameStrResolved || file.Inode == 0 {
		return false
	}
	if file.IsInLowerLayer() || file.IsInUpperLayer() {
		return !r.hostRootOverlay
	}
	var stat syscall.Stat_t
	if err := syscall.Lstat(r.hostRoot+file.PathnameStr, &stat); err != nil {
		return errors.Is(err, fs.ErrNotExist)
	}
	return stat.Ino != file.Inode
}

// holdsHostCode reports whether the host file of an open holds code, as its
// name tells or its start as an ELF file or a script does. Some packages give
// data files the mode of an executable. For a file other than a regular one,
// and on a read error, the mode decides.
func (r *Recorder) holdsHostCode(file *model.FileEvent) bool {
	if CodeName(path.Base(file.PathnameStr)) {
		return true
	}
	f, err := os.OpenFile(r.hostRoot+file.PathnameStr, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return true
	}
	defer f.Close()
	// A read of a FIFO or a device waits for data in the runtime poller,
	// whatever O_NONBLOCK says.
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		return true
	}
	head := make([]byte, 4)
	n, err := io.ReadFull(f, head)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	return strings.HasPrefix(string(head[:n]), "\x7fELF") || strings.HasPrefix(string(head[:n]), "#!")
}
