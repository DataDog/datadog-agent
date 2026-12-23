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
	// settleInterval is how often the opens of host files that waited
	// settleDelay are recorded.
	settleInterval = time.Second
	// releaseDelay is the shortest hold after Release: the settle tick it
	// ends on records the opens of host files queued before Release.
	releaseDelay = settleDelay + settleInterval
	// maxOpened bounds the opens of host files that wait settleDelay, and
	// maxRuns their runs, so that the opens of a user leave room for runs.
	maxOpened = 4096
	maxRuns   = 4096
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

// openedKey names the host file of an open or a run by its path, device,
// inode and owner, with the view of its process when the process reached the
// file elsewhere than at a host path, as hostPath tells, so that a process of
// another namespace, which can open or run a file of its own at a host path,
// leaves the opens and runs of the host as they are. An open merges first with
// a waiting open of the file at a host path.
type openedKey struct {
	path     string
	dev      uint32
	ino      uint64
	uid      uint32
	hostPath bool
	view     fileView
}

// openedFile is the open of a host file, or its run when run is set, waiting
// settleDelay with the view of its process read as the event came.
type openedFile struct {
	pid   uint32
	view  fileView
	cred  model.Credentials
	comm  string
	file  model.FileEvent
	at    time.Time
	flags uint8
	run   bool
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

	mu         sync.Mutex
	containers *simplelru.LRU[string, *container]
	workloads  map[workloadID]*workload
	nodeKeys   int
	// hostDatabases is the fingerprint of the package databases of the host
	// at its last check.
	hostDatabases string
	// checkSoon asks the first settle tick from nextCheck on, or the one that
	// ends the hold, to read whether processes run the replaced builds, for
	// those that came since the last check or for a check of the host. The
	// settle loop alone reads and writes nextCheck.
	checkSoon atomic.Bool
	nextCheck time.Time

	openedMu sync.Mutex
	opened   []openedFile
	openedAt map[openedKey]int // index in opened of the open of each file
	runs     int               // entries of opened that are runs

	droppedOpens   atomic.Int64
	forwarded      atomic.Int64
	forwardDropped atomic.Int64

	// held holds the reports of Forward and Replay until the settle loop passes
	// releaseAt and reads at once the replaced builds then pending, so that the
	// first ones carry the startup's processes. The last report of a workload
	// that goes, at its eviction or at the end of its container, goes at once.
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

// settle records the opens of host files that settled at now, and reads
// whether processes run the replaced builds once checkNewReplaced allows. The
// first tick from releaseAt on reads at once the builds that came, as the
// replay gave them, so that the first reports tell, and ends the hold.
func (r *Recorder) settle(now time.Time) {
	r.recordSettled(now)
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
		mappedFiles:     readMappedFiles,
		processes:       listProcesses,
		userNS:          func(pid, tid uint32) (fileID, error) { return namespace("user", pid, tid) },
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
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-settle.C:
				r.settle(now)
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

// RecordOpen records the open of file by the process of pc when file can hold
// code, unless ReadsCode or AgentScans reports true. The open of a host file
// counts after settleDelay, if the file is still at its path and holds code.
func (r *Recorder) RecordOpen(pc *model.ProcessContext, file *model.FileEvent) {
	if !HoldsCode(file) || ReadsCode(pc) || AgentScans(pc, file) || IsDir(file.Mode) {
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
		r.recordHost(pc.Pid, pc, fileView{}, file, r.now().Unix(), flags)
		return
	}

	path := usage.Clean(strings.TrimSuffix(file.PathnameStr, procmaps.DeletedSuffix))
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

// MountResolver resolves the mount of an event as the probe does, for the
// process pid.
type MountResolver interface {
	ResolveMount(mountID uint32, pid uint32) (*model.Mount, model.MountSource, model.MountOrigin, error)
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
// of 0 counts as foreign to every namespace.
func (r *Recorder) mountView(pc *model.ProcessContext, file *model.FileEvent) fileView {
	var v fileView
	if file.MountID == 0 || r.mounts == nil {
		return v
	}
	if m, _, _, err := r.mounts.ResolveMount(file.MountID, pc.Pid); err == nil && m != nil {
		v.fstype = m.FSType
		v.own = pc.MntNS != 0 && m.NamespaceInode == pc.MntNS
		v.host = r.hostMntNS != 0 && m.NamespaceInode == r.hostMntNS
	}
	return v
}

// walkedHostMounts reports whether a process of the user namespace of the host
// that reached its file as v tells, through the mount mountID, walked the
// mounts of the mount namespace of the host, which the stat of the file at its
// path walks again: a mount of that namespace, or of the namespace of the
// process while that of the host is unknown. A mount of ID 0, which the replay
// gives on Linux 4.11 to 5.7, counts as one of the host. A setuid sandbox or a
// service of a mount namespace of its own walked other mounts.
func (r *Recorder) walkedHostMounts(v fileView, mountID uint32) bool {
	switch {
	case !v.hostUser:
		return false
	case mountID == 0:
		return true
	case r.hostMntNS == 0:
		return v.own
	}
	return v.host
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

// recordHost records the run of the host file of file by the process pid,
// which reached it as view tells, unless hostFilePath rejects its path. For a
// run that RecordRun gives, pc gives the process, whose view recordHost reads
// itself, the user namespace for a removed file, a file of unknown inode or of
// FUSE, and a file other than the build its path last ran. Such a run of a
// removed file waits to settle, and so does the run of a file other than the
// build its path last ran, but for a file of root reached through the mounts
// of the host, as walkedHostMounts tells, which recordHost stats as the event
// comes. The stats of the others run on the settle goroutine, as a process can
// choose or change the host path that they walk. r.mu must not be held.
//
// A file procfs names as deleted is a build that a package replaced, which the
// process still runs, and which the file at its path replaced at its change
// time. It counts at a host path, off FUSE, as a regular file of the device
// that pathDevice gives its path, owned by the owner of the file at its path,
// root once the path is gone. A file other than the build that its path last
// ran and than the file at its path on the host, with its owner, as a process
// of a mount namespace of its own runs, counts at a host path, as an older
// build of the same owner, or as the build of a path gone from the host.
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
func (r *Recorder) recordHost(pid uint32, pc *model.ProcessContext, view fileView, file *model.FileEvent, at int64, flags uint8) {
	p, deleted := strings.CutSuffix(file.PathnameStr, procmaps.DeletedSuffix)
	if !hostFilePath(p) {
		return
	}
	if pc != nil {
		view = r.mountView(pc, file)
	}
	// withUser returns view, with the user namespace of the process of pc
	// read once.
	userRead := pc == nil
	withUser := func() fileView {
		if !userRead {
			r.readUser(pc, &view)
			userRead = true
		}
		return view
	}
	if deleted {
		if file.Mode&syscall.S_IFMT != syscall.S_IFREG || userFileSystem(view.fstype) || !withUser().hostPath() {
			return
		}
		if pc != nil {
			r.queue(openedFile{pid: pid, view: view, file: *file, at: r.now(), flags: flags, run: true})
			return
		}
		if dev := pathDevice(r.hostRoot, p); dev == 0 || dev != statDevice(file.Device) {
			return
		}
		replacedAt, owner := at, uint32(0)
		var stat syscall.Stat_t
		if err := syscall.Lstat(r.hostRoot+p, &stat); err == nil {
			replacedAt, owner = min(at, stat.Ctim.Sec), stat.Uid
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
	foreign, build := false, identified(file)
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
			if r.mergeWaiting(file, flags, true) {
				return
			}
			if v := withUser(); file.UID != 0 || !r.walkedHostMounts(v, file.MountID) {
				r.queue(openedFile{pid: pid, view: v, file: *file, at: r.now(), flags: flags, run: true})
				return
			}
		}
		// On the goroutine of the events, the stat walks the path of a file
		// of root that the process reached through the mounts of the host,
		// as its event or a replay of mount 0 tells, and takes the cached
		// attributes of the file. The walk can still reach the server of
		// NFS, a FUSE file of such a replay, or the mounts of another
		// namespace through a link that a user put since the event in place
		// of a directory of the path that the user owns.
		st, err := statFile(r.hostRoot+p, unix.AT_SYMLINK_NOFOLLOW)
		inPlace := err == nil && st.id.ino == file.Inode && st.uid == file.UID
		if !inPlace && !withUser().hostPath() {
			return
		}
		foreign = err == nil && !inPlace
		build = err == nil || errors.Is(err, fs.ErrNotExist)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if foreign && !r.olderBuild(key, file, at) {
		return
	}
	w := r.workload(workloadID{kind: usage.KeyHost})
	if build {
		if replacedAt, older := r.runBuild(w, key, p, file, pid); older {
			r.runReplaced(w, p, file, replacedAt, at, flags, pid)
			return
		}
	}
	r.recordKeys(w, keys, at, flags)
}

// queueOpen keeps the open of the host file of an event for settleDelay, with
// the view of its process, one open of each openedKey with the flags of all
// its opens until then.
func (r *Recorder) queueOpen(pc *model.ProcessContext, file *model.FileEvent, flags uint8) {
	if r.mergeWaiting(file, flags, false) {
		return
	}
	r.openedMu.Lock()
	full := len(r.opened)-r.runs >= maxOpened
	r.openedMu.Unlock()
	if full {
		r.droppedOpens.Add(1)
		return
	}
	r.queue(openedFile{pid: pc.Pid, view: r.openView(pc, file), cred: pc.Credentials, comm: pc.Comm, file: *file, at: r.now(), flags: flags})
}

// mergeWaiting merges flags, and run, into a waiting open or run of file at a
// host path, and reports whether one waits, so that a repeated open of a
// waiting file reads no view, and a repeated run no user namespace.
func (r *Recorder) mergeWaiting(file *model.FileEvent, flags uint8, run bool) bool {
	key := openedKey{path: file.PathnameStr, dev: file.Device, ino: file.Inode, uid: file.UID, hostPath: true}
	r.openedMu.Lock()
	defer r.openedMu.Unlock()
	i, ok := r.openedAt[key]
	if ok {
		r.merge(i, flags, run)
	}
	return ok
}

// merge merges flags, and run, into the entry i of opened. A run that joins a
// waiting open counts at the bound of runs. r.openedMu must be held.
func (r *Recorder) merge(i int, flags uint8, run bool) {
	if run && !r.opened[i].run {
		if r.runs >= maxRuns {
			r.droppedOpens.Add(1)
			return
		}
		r.opened[i].run = true
		r.runs++
	}
	r.opened[i].flags |= flags
}

// queue keeps o for settleDelay, merged with a waiting open or run of the
// same openedKey.
func (r *Recorder) queue(o openedFile) {
	key := openedKey{path: o.file.PathnameStr, dev: o.file.Device, ino: o.file.Inode, uid: o.file.UID, hostPath: true}
	if !o.view.hostPath() {
		key.hostPath, key.view = false, o.view
	}
	r.openedMu.Lock()
	defer r.openedMu.Unlock()
	if i, ok := r.openedAt[key]; ok {
		r.merge(i, o.flags, o.run)
		return
	}
	if o.run && r.runs >= maxRuns || !o.run && len(r.opened)-r.runs >= maxOpened {
		r.droppedOpens.Add(1)
		return
	}
	if o.run {
		r.runs++
	}
	r.openedAt[key] = len(r.opened)
	r.opened = append(r.opened, o)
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
// by now, those whose files are still at their paths and hold code, and the
// runs that waited with them.
func (r *Recorder) recordSettled(now time.Time) {
	r.openedMu.Lock()
	n := 0
	for n < len(r.opened) && now.Sub(r.opened[n].at) >= settleDelay {
		n++
	}
	settled := slices.Clone(r.opened[:n])
	for _, o := range settled {
		if o.run {
			r.runs--
		}
	}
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
		if !o.run && (r.replaced(&o.file) || !r.holdsHostCode(&o.file)) {
			continue
		}
		r.recordHost(o.pid, nil, o.view, &o.file, o.at.Unix(), o.flags)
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
// report, once the hold ended. A workload whose report send could not queue
// goes at the next forward.
func (r *Recorder) Forward(now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.send == nil || r.holding(now) {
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
		rb.reported, rb.reportedRunning = true, rb.running
	}
	w.dirty = false
	w.forwardedAt = now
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
