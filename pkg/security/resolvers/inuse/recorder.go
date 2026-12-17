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
	"github.com/hashicorp/golang-lru/v2/simplelru"
	"github.com/moby/sys/mountinfo"
	"golang.org/x/sys/unix"

	"github.com/DataDog/datadog-agent/pkg/sbom/usage"
	"github.com/DataDog/datadog-agent/pkg/security/metrics"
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
	// maxOpened bounds the opens of host files that wait settleDelay.
	maxOpened = 4096
	// rootReadInterval is how often the root mount of a container is read
	// while unknown.
	rootReadInterval = 10 * time.Second
	// driftCheckInterval is how often the package databases of a container
	// are read again, at runs of the files of its upper layer.
	driftCheckInterval = time.Second
	// maxForwardedAge is the age past which the usage the core agent holds is
	// reported again, so that it learns of a key that keeps running.
	maxForwardedAge = time.Hour
	// maxPendingRecords bounds the records of a container that wait for its
	// workload and its root mount, and maxContainers the containers.
	maxPendingRecords = 2048
	maxContainers     = 1024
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
// in all, about 15 MB with the builds of the host files.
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
// mount, and the records waiting for both.
type container struct {
	id       string
	workload workloadID
	known    bool
	root     containerRoot
	rootRead time.Time
	pending  map[pendingKey]record
	// truncated reports that a record waiting went for the bound.
	truncated bool
	// drifted reports that the package databases of the container changed,
	// as they lie in the upper layer of its root, checkedAt when that was
	// last read.
	checkedAt time.Time
	drifted   bool
}

// openedKey names the host file of an open.
type openedKey struct {
	path string
	ino  uint64
}

// openedFile is the open of a host file, waiting settleDelay.
type openedFile struct {
	pid   uint32
	cred  model.Credentials
	comm  string
	file  model.FileEvent
	at    time.Time
	flags uint8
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
	// mappedInodes returns the inodes of the files that a process maps, and
	// processes lists the processes of the host.
	mappedInodes func(pid uint32) map[uint64]bool
	processes    func() []uint32

	mu         sync.Mutex
	containers *simplelru.LRU[string, *container]
	workloads  map[workloadID]*workload
	nodeKeys   int
	// hostDatabases is the fingerprint of the package databases of the host
	// at its last check.
	hostDatabases string
	// checkSoon asks the next tick to read whether processes run the replaced
	// builds that came since the last check.
	checkSoon atomic.Bool

	openedMu sync.Mutex
	opened   []openedFile
	openedAt map[openedKey]int // index in opened of the open of each file

	droppedOpens   atomic.Int64
	forwarded      atomic.Int64
	forwardDropped atomic.Int64

	// held holds the reports of Forward and Replay until the probe replays the
	// processes that ran before it started, so that the first ones carry
	// their files. The last report of a workload that goes, at its eviction or
	// at the end of its container, goes at once.
	held atomic.Bool
}

// New returns a Recorder that names the image of a container with image, and
// sends its stats to statsdClient.
func New(cfg Config, statsdClient statsd.ClientInterface, image func(id string) (string, bool)) (*Recorder, error) {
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
	r.statsdClient = statsdClient
	r.held.Store(true)
	return r, nil
}

// Replayed lets the reports go, once the probe replayed the processes that
// ran before it started.
func (r *Recorder) Replayed() {
	r.held.Store(false)
}

// newRecorder returns a Recorder of the host whose root is at hostRoot, on the
// device dev with the inode ino, of an overlayfs when overlay is set.
func newRecorder(cfg Config, image imageResolver, send func(*usage.Report) bool, hostRoot string, dev, ino uint64, overlay bool) *Recorder {
	containers, _ := simplelru.NewLRU[string, *container](maxContainers, nil)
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
		mappedInodes:    readMappedInodes,
		processes:       listProcesses,
		containers:      containers,
		workloads:       make(map[workloadID]*workload),
		openedAt:        make(map[openedKey]int),
	}
	r.readRoot = r.readContainerRoot
	r.upperDatabases = r.databasesInLayer
	return r
}

// Start records the files of the running kernel on the host, again every
// kernelInterval, and until ctx is done reports the workloads that change
// every ForwardInterval and checks the builds of the host files every
// hostCheckInterval. The reads of host files and of the mappings of
// processes go on a goroutine apart from the reports, as a read can block,
// as on a hung network mount.
func (r *Recorder) Start(ctx context.Context) {
	seclog.Infof("usage recorder started (host: %t)", r.cfg.Host)
	if r.cfg.Host {
		databases := r.fingerprint(r.hostRoot)
		r.mu.Lock()
		r.hostDatabases = databases
		r.mu.Unlock()
	}
	r.recordKernel()

	go func() {
		forward := time.NewTicker(r.cfg.ForwardInterval)
		defer forward.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-forward.C:
				r.retryPending(now)
				r.Forward(now)
			}
		}
	}()

	go func() {
		settle := time.NewTicker(time.Second)
		defer settle.Stop()
		kernel := time.NewTicker(kernelInterval)
		defer kernel.Stop()
		var checkHost <-chan time.Time
		if r.cfg.Host {
			check := time.NewTicker(hostCheckInterval)
			defer check.Stop()
			checkHost = check.C
		}
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-settle.C:
				r.recordSettled(now)
				r.checkNewReplaced(now)
			case now := <-checkHost:
				r.checkHost(now)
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
	r.record(pc, file, false)
}

// RecordOpen records the open of file by the process of pc, when file can
// hold code and the process may run it. The open of a host file counts once
// it has waited settleDelay, and only if the file is still at its path then
// and holds code.
func (r *Recorder) RecordOpen(pc *model.ProcessContext, file *model.FileEvent) {
	if !HoldsCode(file) || ReadsCode(pc) || IsDir(file.Mode) {
		return
	}
	r.record(pc, file, true)
}

func (r *Recorder) record(pc *model.ProcessContext, file *model.FileEvent, open bool) {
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

	id := string(pc.ContainerContext.ContainerID)
	if id == "" {
		if !r.cfg.Host || !r.onHostRoot(pc.Pid, pc.Tid) {
			return
		}
		if open {
			r.queueOpen(pc, file, flags)
			return
		}
		r.recordHost(pc.Pid, file, r.now().Unix(), flags)
		return
	}

	path := usage.Clean(strings.TrimSuffix(file.PathnameStr, DeletedSuffix))
	keys := usage.AppendKeys(nil, path)
	source, hasSource := usage.SourceKey(path)
	upper := file.IsInUpperLayer()
	// A replayed mapping or script carries no layer, which the upper layer of
	// the root of the container tells once known.
	layerKnown := upper || file.IsInLowerLayer()
	now := r.now()
	r.readRootOf(id, pc.Pid, pc.Tid, now)

	r.mu.Lock()
	defer r.mu.Unlock()
	c := r.container(id)
	r.resolve(c, now)
	if !c.known || c.root.mountID == 0 {
		for _, key := range keys {
			pk := pendingKey{key: key, mount: file.MountID, upper: upper && (!hasSource || key != source)}
			if !layerKnown {
				pk.path = path
			}
			rec, ok := c.pending[pk]
			if !ok && len(c.pending) >= maxPendingRecords {
				c.truncated = true
				continue
			}
			rec.lastSeen = max(rec.lastSeen, now.Unix())
			rec.flags |= flags
			c.pending[pk] = rec
		}
		return
	}
	w := r.workload(c.workload)
	w.containers[id] = struct{}{}
	// The image holds the files of the root mount of its containers, which a
	// bind mount or a volume at a path of a package is apart from.
	if !c.root.onRoot(file.MountID) {
		return
	}
	if !layerKnown {
		upper = r.inUpperLayer(c.root.upper, path)
	}
	// A file the container wrote, as an install in the container writes it,
	// drifts from the image. A file of the image copied up as it changed mode
	// or owner still runs the build of the image, so the upper layer drifts
	// only once the package databases changed. The first import of a module
	// writes its bytecode in the upper layer, which still credits its source.
	if upper && r.drifted(c, now) {
		if !hasSource {
			return
		}
		keys = []uint64{source}
	}
	r.recordKeys(w, keys, now.Unix(), flags)
}

// drifted reports whether the package databases of c changed, as they lie in
// the upper layer of its root, reading that at most every driftCheckInterval.
// r.mu must be held.
func (r *Recorder) drifted(c *container, now time.Time) bool {
	if c.drifted || c.root.upper == "" || now.Sub(c.checkedAt) < driftCheckInterval {
		return c.drifted
	}
	c.checkedAt = now
	c.drifted = r.upperDatabases(c.root.upper)
	return c.drifted
}

// databasesInLayer reports whether a package database lies in the layer at
// upper, a path of the host: the layer holds the databases a container wrote.
func (r *Recorder) databasesInLayer(upper string) bool {
	return slices.ContainsFunc(collectorv2.Databases(), func(db string) bool {
		_, err := os.Lstat(path.Join(r.hostRoot, upper, db))
		return err == nil
	})
}

// inUpperLayer reports whether the file at p of a container lies in upper, the
// upper layer of its root, a path of the host, as a file the container wrote
// does.
func (r *Recorder) inUpperLayer(upper, p string) bool {
	if upper == "" {
		return false
	}
	_, err := os.Lstat(path.Join(r.hostRoot, upper, p))
	return err == nil
}

// recordHost records the run of the host file of file by the process pid. A
// file procfs names as deleted is a build that a package replaced, which the
// process still runs, and which the file at its path replaced at its change
// time. r.mu must not be held.
func (r *Recorder) recordHost(pid uint32, file *model.FileEvent, at int64, flags uint8) {
	p, deleted := strings.CutSuffix(file.PathnameStr, DeletedSuffix)
	p = usage.Clean(p)
	if deleted {
		replacedAt := at
		var stat syscall.Stat_t
		if err := syscall.Lstat(r.hostRoot+p, &stat); err == nil {
			replacedAt = min(at, stat.Ctim.Sec)
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		r.runReplaced(r.workload(workloadID{kind: usage.KeyHost}), p, file, replacedAt, at, flags, pid)
		return
	}
	keys := usage.AppendKeys(nil, p)
	r.mu.Lock()
	defer r.mu.Unlock()
	w := r.workload(workloadID{kind: usage.KeyHost})
	if identified(file) {
		if replacedAt, older := r.runBuild(w, usage.Key(p), p, file, pid); older {
			r.runReplaced(w, p, file, replacedAt, at, flags, pid)
			return
		}
	}
	r.recordKeys(w, keys, at, flags)
}

// queueOpen keeps the open of the host file of an event for settleDelay, one
// open of each file with the flags of all its opens until then.
func (r *Recorder) queueOpen(pc *model.ProcessContext, file *model.FileEvent, flags uint8) {
	key := openedKey{path: file.PathnameStr, ino: file.Inode}
	r.openedMu.Lock()
	defer r.openedMu.Unlock()
	if i, ok := r.openedAt[key]; ok {
		r.opened[i].flags |= flags
		return
	}
	if len(r.opened) >= maxOpened {
		r.droppedOpens.Add(1)
		return
	}
	r.openedAt[key] = len(r.opened)
	r.opened = append(r.opened, openedFile{pid: pc.Pid, cred: pc.Credentials, comm: pc.Comm, file: *file, at: r.now(), flags: flags})
}

// recordSettled records the opens of host files that have waited settleDelay
// by now, those whose files are still at their paths and hold code.
func (r *Recorder) recordSettled(now time.Time) {
	r.openedMu.Lock()
	n := 0
	for n < len(r.opened) && now.Sub(r.opened[n].at) >= settleDelay {
		n++
	}
	settled := slices.Clone(r.opened[:n])
	r.opened = slices.Delete(r.opened, 0, n)
	for key, i := range r.openedAt {
		if i < n {
			delete(r.openedAt, key)
		} else {
			r.openedAt[key] = i - n
		}
	}
	r.openedMu.Unlock()

	for i := range settled {
		o := &settled[i]
		if r.replaced(&o.file) || !r.holdsHostCode(&o.file) {
			continue
		}
		r.recordHost(o.pid, &o.file, o.at.Unix(), o.flags)
	}
}

// container returns the container id, which it adds when unknown. r.mu must
// be held.
func (r *Recorder) container(id string) *container {
	if c, ok := r.containers.Get(id); ok {
		return c
	}
	c := &container{id: id, pending: make(map[pendingKey]record)}
	r.containers.Add(id, c)
	return c
}

// readRootOf reads the root mount of the container id, through its process
// pid or the thread tid of a leader gone, while unknown, at most every
// rootReadInterval, with whether its upper layer holds package databases. It
// reads procfs without r.mu.
func (r *Recorder) readRootOf(id string, pid, tid uint32, now time.Time) {
	if pid == 0 {
		return
	}
	r.mu.Lock()
	c := r.container(id)
	if c.root.mountID != 0 || now.Sub(c.rootRead) < rootReadInterval {
		r.mu.Unlock()
		return
	}
	c.rootRead = now
	r.mu.Unlock()

	root := r.readRoot(id, pid, tid)
	if root.mountID == 0 {
		return
	}
	drifted := root.upper != "" && r.upperDatabases(root.upper)

	r.mu.Lock()
	defer r.mu.Unlock()
	if c, ok := r.containers.Peek(id); ok && c.root.mountID == 0 {
		c.root, c.drifted, c.checkedAt = root, drifted, now
	}
}

// resolve finds the workload of c while unknown, and records what waited for
// the workload and the root mount of c once both are known. r.mu must be held.
func (r *Recorder) resolve(c *container, now time.Time) {
	if !c.known && r.image != nil {
		if image, known := r.image(c.id); known {
			c.known = true
			c.workload = workloadID{kind: usage.KeyContainer, id: c.id}
			if image != "" {
				c.workload = workloadID{kind: usage.KeyImage, id: image}
			}
		}
	}
	if !c.known || c.root.mountID == 0 || len(c.pending) == 0 && !c.truncated {
		return
	}
	w := r.workload(c.workload)
	w.containers[c.id] = struct{}{}
	if c.truncated && !w.truncated {
		w.truncated, w.dirty = true, true
	}
	c.truncated = false
	for pk, rec := range c.pending {
		upper := pk.upper
		if pk.path != "" {
			source, hasSource := usage.SourceKey(pk.path)
			upper = r.inUpperLayer(c.root.upper, pk.path) && (!hasSource || pk.key != source)
		}
		if !c.root.onRoot(pk.mount) || upper && r.drifted(c, now) {
			continue
		}
		r.recordKeys(w, []uint64{pk.key}, rec.lastSeen, rec.flags)
	}
	clear(c.pending)
}

// retryPending resolves again the containers whose records wait.
func (r *Recorder) retryPending(now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, id := range r.containers.Keys() {
		if c, ok := r.containers.Peek(id); ok && len(c.pending) > 0 {
			r.resolve(c, now)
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
	for _, opt := range strings.Split(mnt.VFSOptions, ",") {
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
	if first.dirty && r.send != nil {
		r.sendReport(first, r.now())
	}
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
// report. A workload whose report send could not queue goes at the next
// forward.
func (r *Recorder) Forward(now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.send == nil || r.held.Load() {
		return
	}
	// The send happens under r.mu, so that the reports of a workload reach
	// its queue in the order they were taken.
	for _, w := range r.workloads {
		if w.dirty {
			r.sendReport(w, now)
		}
	}
}

// sendReport sends the report of w, and once send queued it, marks it
// reported at now. r.mu must be held.
func (r *Recorder) sendReport(w *workload, now time.Time) {
	report := r.report(w)
	if !r.send(report) {
		return
	}
	for i, key := range report.Keys {
		rec := w.keys[key]
		rec.reportedSeen, rec.reportedFlags = report.LastSeen[i], report.Flags[i]
		w.keys[key] = rec
	}
	for _, rb := range w.replaced {
		rb.reportedRunning = rb.running
	}
	w.dirty = false
	w.forwardedAt = now
}

// Replay hands a stream that opens the report of every workload, as it holds
// none of them. A workload whose report changed since its last report goes
// to every open stream, as a forward would send it, and the others go to
// push. While the reports wait for the replay of the probe, it hands none,
// and the first forward after that replay sends them all.
func (r *Recorder) Replay(push func(*usage.Report)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.held.Load() {
		return
	}
	now := r.now()
	for _, w := range r.workloads {
		if w.dirty && r.send != nil {
			r.sendReport(w, now)
			continue
		}
		push(r.report(w))
	}
}

// report returns the report of w. r.mu must be held.
func (r *Recorder) report(w *workload) *usage.Report {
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
		Truncated:     w.truncated,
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
	// The last lookup of the image of c records what waited for it.
	r.resolve(c, r.now())
	r.containers.Remove(id)
	if !c.known {
		return
	}
	w, ok := r.workloads[c.workload]
	if !ok {
		return
	}
	delete(w.containers, id)
	if w.id.kind == usage.KeyContainer {
		if w.dirty && r.send != nil {
			r.sendReport(w, r.now())
		}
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
	Workloads        int
	Keys             int
	Truncated        int
	PendingRecords   int
	SettlingOpens    int
	PendingWorkloads int
	Drifted          int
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
	s := Stats{Workloads: len(r.workloads), Keys: r.nodeKeys}
	for _, w := range r.workloads {
		if w.truncated {
			s.Truncated++
		}
	}
	for _, id := range r.containers.Keys() {
		c, ok := r.containers.Peek(id)
		if !ok {
			continue
		}
		if len(c.pending) > 0 {
			s.PendingWorkloads++
			s.PendingRecords += len(c.pending)
		}
		if c.drifted {
			s.Drifted++
		}
	}
	r.mu.Unlock()
	r.openedMu.Lock()
	s.SettlingOpens = len(r.opened)
	r.openedMu.Unlock()
	return s
}

// onHostRoot reports whether the root of the process pid, read through its
// thread tid when the leader is gone, is the root of the host. A process of a system container or a snap runs on a root of its own
// with an empty container ID. A process whose root cannot be read, most often
// one already gone, counts as a host process.
func (r *Recorder) onHostRoot(pid, tid uint32) bool {
	stat, err := utils.UnixStat(utils.ProcRootPath(pid))
	if err != nil && tid != 0 && tid != pid {
		stat, err = utils.UnixStat(taskPath(pid, tid, "root"))
	}
	if err != nil {
		return true
	}
	return stat.Dev == r.hostRootDevice && stat.Ino == r.hostRootInode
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
// data files the mode of an executable. On a read error, the mode decides.
func (r *Recorder) holdsHostCode(file *model.FileEvent) bool {
	if CodeName(path.Base(file.PathnameStr)) {
		return true
	}
	f, err := os.OpenFile(r.hostRoot+file.PathnameStr, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return true
	}
	defer f.Close()
	head := make([]byte, 4)
	n, err := io.ReadFull(f, head)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	return strings.HasPrefix(string(head[:n]), "\x7fELF") || strings.HasPrefix(string(head[:n]), "#!")
}
