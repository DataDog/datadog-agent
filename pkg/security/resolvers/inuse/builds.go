// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package inuse

import (
	"bufio"
	"bytes"
	"cmp"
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
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/DataDog/datadog-agent/pkg/sbom/usage"
	"github.com/DataDog/datadog-agent/pkg/security/probe/procfs/procmaps"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/seclog"
	"github.com/DataDog/datadog-agent/pkg/util/kernel"
)

const (
	// hostCheckInterval is how often the recorder reads the package databases
	// of the host, and whether processes still run the replaced builds.
	hostCheckInterval = time.Minute
	// maxBuildPIDs bounds the processes kept for a build, and maxBuildInodes
	// the inodes of the builds a replaced record merges.
	maxBuildPIDs   = 4
	maxBuildInodes = 4
	// maxReplaced bounds the replaced builds of the host.
	maxReplaced = 4096
	// replacedTTL is how long a replaced build that no process runs stays
	// reported, for the host scans that follow its replacement.
	replacedTTL = 6 * time.Hour
	// checkSpacing is how many times as long as a check of the replaced
	// builds took the next one waits. A user can grow the mappings that a
	// check reads, and ask for a check every second by replacing and running
	// files of their own.
	checkSpacing = 10
)

// hostBuild is the build of a host file that ran: its path, its identity, the
// inode that a package changes as it renames a new file over the path, its
// change time, in unix seconds, the owner of the file, and the processes that
// ran it.
type hostBuild struct {
	path  string
	ino   uint64
	ctime int64
	uid   uint32
	pids  []uint32
}

// replacedBuild is the usage of the builds of a host file that packages
// replaced, with their inodes and the processes that ran them. replacedAt, in
// unix seconds, is the replacement of the first build, or of the earliest one
// that a process ran at the last check. running reports that a process still
// ran one then, checked that a check read them, reported that a report of the
// host carried them, and reportedRunning what the last one told of running.
// userOwned reports that users other than root own the files of all its
// builds.
type replacedBuild struct {
	replacedAt      int64
	lastSeen        int64
	flags           uint8
	inos            []replacedInode
	pids            []uint32
	userOwned       bool
	running         bool
	checked         bool
	reported        bool
	reportedRunning bool
}

// replacedInode is the inode of a replaced build, its replacement time, in
// unix seconds, the path and the owner of its file, and the device of that
// file, 0 until a check reads it.
type replacedInode struct {
	ino        uint64
	replacedAt int64
	path       string
	uid        uint32
	dev        uint64
}

// identified reports whether the identity of the host file of an event is
// known. An overlayfs file carries the inode of its layer.
func identified(file *model.FileEvent) bool {
	return file.Inode != 0 && !file.IsInLowerLayer() && !file.IsInUpperLayer()
}

// changedAt returns the change time of file, in unix seconds, now at most, as
// a step back of the clock leaves files of the future.
func changedAt(file *model.FileEvent, now int64) int64 {
	return min(cmp.Or(int64(file.CTime)/int64(time.Second), now), now)
}

// runBuild records that the process pid ran file, a build of the host file at
// p, whose own key is key. The run of a newer build than the one p last ran
// ends the usage of that one, which a package replaced as it renamed another
// file over p, at the change time of the new file. The run of an older build,
// as a replay gives of a process that started before an upgrade, is the run
// of a replaced build, which runBuild returns, with the time the build p last
// ran replaced it. r.mu must be held.
func (r *Recorder) runBuild(w *workload, key uint64, p string, file *model.FileEvent, pid uint32) (replacedAt int64, older bool) {
	ctime := changedAt(file, r.now().Unix())
	b, ok := w.builds[key]
	switch {
	case !ok:
		if len(w.builds) < r.cfg.HostKeys {
			w.builds[key] = &hostBuild{path: p, ino: file.Inode, ctime: ctime, uid: file.UID, pids: []uint32{pid}}
		}
	case b.ino == file.Inode:
		b.pids = addPID(b.pids, pid)
	case ctime < b.ctime:
		return b.ctime, true
	default:
		r.split(w, b, ctime)
		*b = hostBuild{path: p, ino: file.Inode, ctime: ctime, uid: file.UID, pids: []uint32{pid}}
	}
	return 0, false
}

// runReplaced records the run of file, a build of the host file at p that a
// package replaced at replacedAt, in unix seconds, by the process pid: a
// mapping of the removed file, as procfs names it, or the run of a build older
// than the one p last ran. The build at p, when it is the one p last ran, ends
// there. A build of unknown inode is never read running. r.mu must be held.
func (r *Recorder) runReplaced(w *workload, p string, file *model.FileEvent, replacedAt, at int64, flags uint8, pid uint32) {
	identity := identified(file)
	if identity {
		key := usage.Key(p)
		if b, ok := w.builds[key]; ok && b.ino == file.Inode {
			r.split(w, b, replacedAt)
			delete(w.builds, key)
		}
	}
	for _, key := range usage.AppendKeys(nil, p) {
		rb := replacedBuild{replacedAt: replacedAt, lastSeen: at, flags: flags, pids: []uint32{pid}, userOwned: file.UID != 0}
		if identity {
			rb.inos = []replacedInode{{ino: file.Inode, replacedAt: replacedAt, path: p, uid: file.UID}}
		}
		r.addReplaced(w, key, rb)
	}
}

// split moves the usage of the keys that the host file of b credits, its own
// and those of its source or its package, to the replaced builds of w, as
// replaced at replacedAt, in unix seconds. r.mu must be held.
func (r *Recorder) split(w *workload, b *hostBuild, replacedAt int64) {
	for _, key := range usage.AppendKeys(nil, b.path) {
		rec, ok := w.keys[key]
		if !ok {
			continue
		}
		delete(w.keys, key)
		r.nodeKeys--
		w.dirty = true
		r.addReplaced(w, key, replacedBuild{replacedAt: replacedAt, lastSeen: rec.lastSeen, flags: rec.flags, inos: []replacedInode{{ino: b.ino, replacedAt: replacedAt, path: b.path, uid: b.uid}}, pids: slices.Clone(b.pids), userOwned: b.uid != 0})
	}
}

// addReplaced adds rb, a replaced build of the host file of key, to w. A file
// replaced again keeps the record of the build that a process may still run,
// as it awaits its first check or a check read it running, with the usage of
// both, and else takes the latest replacement. At the bound, the build that
// goesBefore puts first goes, rb included. The first settle tick from
// nextCheck on, or the one that ends the hold, checks the processes of the
// build. r.mu must be held.
func (r *Recorder) addReplaced(w *workload, key uint64, rb replacedBuild) {
	if rb.replacedAt <= 0 || rb.lastSeen <= 0 {
		return
	}
	prev, ok := w.replaced[key]
	if ok && (prev.running || !prev.checked) {
		prev.lastSeen = max(prev.lastSeen, rb.lastSeen)
		prev.flags |= rb.flags
		prev.userOwned = prev.userOwned && rb.userOwned
		for _, ri := range rb.inos {
			prev.inos = addInode(prev.inos, ri)
		}
		for _, pid := range rb.pids {
			prev.pids = addPID(prev.pids, pid)
		}
		w.dirty = true
		r.checkSoon.Store(true)
		return
	}
	rb.running, rb.checked = false, false
	if !ok && len(w.replaced) >= maxReplaced {
		first, firstBuild := key, &rb
		for k, b := range w.replaced {
			if b.goesBefore(firstBuild) {
				first, firstBuild = k, b
			}
		}
		if firstBuild == &rb {
			return
		}
		delete(w.replaced, first)
	}
	w.dirty = true
	r.checkSoon.Store(true)
	w.replaced[key] = &rb
}

// goesBefore reports whether the recorder lets a go before b at the bound. A
// build whose file a user owns goes before one of root, as a user can replace
// and run files of their own at will. Then a build stopped at the last check
// goes first, and one that awaits its first check goes before one that a
// check read running, which a burst of replaced files leaves in place. The
// one replaced first goes first.
func (a *replacedBuild) goesBefore(b *replacedBuild) bool {
	if a.userOwned != b.userOwned {
		return a.userOwned
	}
	if ra, rb := a.rank(), b.rank(); ra != rb {
		return ra < rb
	}
	return a.replacedAt < b.replacedAt
}

// rank orders a replaced build by what the last check read of it: 0 stopped,
// 1 awaiting its first check, 2 running.
func (a *replacedBuild) rank() int {
	switch {
	case !a.checked:
		return 1
	case a.running:
		return 2
	}
	return 0
}

// addInode returns inos with ri unless inos holds its inode at its path. At
// maxBuildInodes, the first inode stays, as the one a daemon most likely runs,
// and ri takes the place of the oldest of the others.
func addInode(inos []replacedInode, ri replacedInode) []replacedInode {
	if slices.ContainsFunc(inos, func(o replacedInode) bool { return o.ino == ri.ino && o.path == ri.path }) {
		return inos
	}
	if len(inos) >= maxBuildInodes {
		inos = slices.Delete(inos, 1, 2)
	}
	return append(inos, ri)
}

// addPID returns pids with pid. At maxBuildPIDs, the first process stays, as a
// process that keeps running a build, a daemon, runs it first, and pid takes
// the place of the oldest of the others.
func addPID(pids []uint32, pid uint32) []uint32 {
	if slices.Contains(pids, pid) {
		return pids
	}
	if len(pids) >= maxBuildPIDs {
		pids = slices.Delete(pids, 1, 2)
	}
	return append(pids, pid)
}

// pathState is the inode, the change time, in unix seconds, and the owner of
// a file, or gone once the file left its path.
type pathState struct {
	ino   uint64
	ctime int64
	uid   uint32
	gone  bool
}

// checkHost reads the package databases of the host and, once they changed,
// the identity of the host files that keys ran: a file another build replaced
// ends the usage of the build that ran, and the usage of a file a package
// removed stays at its path. It reads as well whether processes still run the
// replaced builds, as soon as checkNewReplaced allows.
func (r *Recorder) checkHost(now time.Time) {
	r.checkDatabases(now)
	r.checkSoon.Store(true)
	r.checkNewReplaced(now)
}

// checkNewReplaced reads whether processes run the replaced builds, once
// some came or checkHost asked since the last check, so that the first report
// of a build tells, and once nextCheck passed.
func (r *Recorder) checkNewReplaced(now time.Time) {
	if now.Before(r.nextCheck) || !r.checkSoon.Swap(false) {
		return
	}
	r.check(now)
}

// check reads whether processes run the replaced builds, and has the next
// check wait checkSpacing times as long as this one took.
func (r *Recorder) check(now time.Time) {
	start := r.now()
	r.checkRunning(now)
	r.nextCheck = now.Add(checkSpacing * r.now().Sub(start))
}

// checkDatabases splits the usage of the host files that a change of the
// package databases of the host replaced, and forgets the builds of those it
// removed, whose usage stays at their paths.
func (r *Recorder) checkDatabases(now time.Time) {
	databases := r.fingerprint(r.hostRoot)

	r.mu.Lock()
	w := r.workloads[workloadID{kind: usage.KeyHost}]
	if w == nil || databases == "" || databases == r.hostDatabases {
		r.mu.Unlock()
		return
	}
	r.hostDatabases = databases
	builds := make(map[uint64]hostBuild, len(w.builds))
	for key, b := range w.builds {
		builds[key] = *b
	}
	r.mu.Unlock()

	states := make(map[uint64]pathState, len(builds))
	for key, b := range builds {
		var stat syscall.Stat_t
		err := syscall.Lstat(r.hostRoot+b.path, &stat)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			states[key] = pathState{gone: true}
		case err == nil:
			states[key] = pathState{ino: stat.Ino, ctime: stat.Ctim.Sec, uid: stat.Uid}
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	for key, st := range states {
		b, ok := w.builds[key]
		if !ok || b.ino != builds[key].ino {
			continue
		}
		switch {
		case st.gone:
			// The usage of a file a package removed stays at its path, which
			// no package lists after.
			delete(w.builds, key)
		case st.ino != b.ino:
			ctime := min(st.ctime, now.Unix())
			r.split(w, b, ctime)
			*b = hostBuild{path: b.path, ino: st.ino, ctime: ctime, uid: st.uid}
		}
	}
}

// checkRunning reads whether processes still run the replaced builds of the
// host, and forgets those that no process has run for replacedTTL since their
// replacement, once a report told so. A replaced record that a process runs
// takes the replacement time of the earliest build still running, whose
// purls the core agent names. The processes of a build are a sample, so for a
// build that is new or ran at the last check, once its whole sample has left
// it, the same check reads every process, and tracks those it finds. A
// process runs a replaced build while it maps the removed file with the
// device, the inode and the owner of the build, born at the replacement at
// the latest where the file system keeps birth times.
func (r *Recorder) checkRunning(now time.Time) {
	r.mu.Lock()
	w := r.workloads[workloadID{kind: usage.KeyHost}]
	if w == nil {
		r.mu.Unlock()
		return
	}
	replaced := make(map[uint64]replacedBuild, len(w.replaced))
	for key, rb := range w.replaced {
		snapshot := *rb
		snapshot.inos, snapshot.pids = slices.Clone(rb.inos), slices.Clone(rb.pids)
		replaced[key] = snapshot
	}
	r.mu.Unlock()

	wanted := newFileSet()
	for _, rb := range replaced {
		for i := range rb.inos {
			ri := &rb.inos[i]
			if ri.dev == 0 {
				ri.dev = pathDevice(r.hostRoot, ri.path)
			}
			if ri.dev != 0 {
				wanted.add(fileID{dev: ri.dev, ino: ri.ino})
			}
		}
	}
	mapped := make(map[uint32]map[fileID]mappedFile)
	mappedOf := func(pid uint32) map[fileID]mappedFile {
		files, ok := mapped[pid]
		if !ok {
			files = r.mappedFiles(pid, wanted)
			mapped[pid] = files
		}
		return files
	}
	maps := func(pid uint32, ri replacedInode) bool {
		m, ok := mappedOf(pid)[fileID{dev: ri.dev, ino: ri.ino}]
		return ok && ri.matches(m)
	}
	// runningSince holds the replacement time of the earliest build still
	// running, by key, 0 for none.
	runningSince := make(map[uint64]int64, len(replaced))
	for key, rb := range replaced {
		for _, ri := range rb.inos {
			if since := runningSince[key]; since != 0 && since <= ri.replacedAt {
				continue
			}
			if slices.ContainsFunc(rb.pids, func(pid uint32) bool { return maps(pid, ri) }) {
				runningSince[key] = ri.replacedAt
			}
		}
	}
	var all map[fileID]*mappers
	found := make(map[uint64][]uint32)
	for key, rb := range replaced {
		if runningSince[key] != 0 || len(rb.inos) == 0 || rb.checked && !rb.running {
			continue
		}
		if all == nil {
			all = r.allMappedFiles(mappedOf)
		}
		for _, ri := range rb.inos {
			m := all[fileID{dev: ri.dev, ino: ri.ino}]
			if m == nil || !ri.matches(m.file) {
				continue
			}
			found[key] = append(found[key], m.pids...)
			if since := runningSince[key]; since == 0 || ri.replacedAt < since {
				runningSince[key] = ri.replacedAt
			}
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	for key, snapshot := range replaced {
		rb, ok := w.replaced[key]
		if !ok || rb.replacedAt != snapshot.replacedAt {
			continue
		}
		since := runningSince[key]
		if isRunning := since != 0; rb.running != isRunning {
			rb.running = isRunning
			w.dirty = true
		}
		if since != 0 && rb.replacedAt != since {
			rb.replacedAt = since
			w.dirty = true
		}
		for _, pid := range found[key] {
			rb.pids = addPID(rb.pids, pid)
		}
		for i := range rb.inos {
			if rb.inos[i].dev != 0 {
				continue
			}
			for _, ri := range snapshot.inos {
				if ri.ino == rb.inos[i].ino && ri.path == rb.inos[i].path {
					rb.inos[i].dev = ri.dev
				}
			}
		}
		rb.checked = true
		if rb.reported && !rb.running && !rb.reportedRunning && now.Unix()-rb.replacedAt > int64(replacedTTL/time.Second) {
			delete(w.replaced, key)
			w.dirty = true
		}
	}
}

// fileID is the identity of a file: its device and its inode, as stat gives
// them.
type fileID struct {
	dev, ino uint64
}

// fileSet is a set of files, indexed by inode too, so that a mapping of
// another inode skips the stat.
type fileSet struct {
	files map[fileID]bool
	inos  map[uint64]bool
}

func newFileSet() fileSet {
	return fileSet{files: make(map[fileID]bool), inos: make(map[uint64]bool)}
}

func (s fileSet) add(id fileID) {
	s.files[id] = true
	s.inos[id.ino] = true
}

// mappedFile is what a process maps of a removed file: its birth time, in
// unix seconds, where the file system keeps one, else 0, and its owner.
type mappedFile struct {
	btime int64
	uid   uint32
}

// matches reports whether m, a removed file that a process maps, is the build
// of ri: the owner of the file is that of the build, and where the file
// system keeps birth times, the file was born at the replacement at the
// latest, as a file born later took the inode of a freed one.
func (ri replacedInode) matches(m mappedFile) bool {
	return m.uid == ri.uid && (m.btime == 0 || m.btime <= ri.replacedAt)
}

// mappers is a removed file that processes map, and the processes.
type mappers struct {
	file mappedFile
	pids []uint32
}

// allMappedFiles returns, by file, the processes that map it, reading the
// mappings of every process through mappedOf.
func (r *Recorder) allMappedFiles(mappedOf func(pid uint32) map[fileID]mappedFile) map[fileID]*mappers {
	files := make(map[fileID]*mappers)
	for _, pid := range r.processes() {
		for id, m := range mappedOf(pid) {
			if files[id] == nil {
				files[id] = &mappers{file: m}
			}
			files[id].pids = append(files[id].pids, pid)
		}
	}
	return files
}

// listProcesses returns the processes of the host, as procfs lists them.
func listProcesses() []uint32 {
	entries, err := os.ReadDir(kernel.HostProc())
	if err != nil {
		return nil
	}
	var pids []uint32
	for _, entry := range entries {
		if pid, err := strconv.ParseUint(entry.Name(), 10, 32); err == nil {
			pids = append(pids, uint32(pid))
		}
	}
	return pids
}

// statDevice returns dev, a device as the kernel encodes it in the fields of an
// event, in the encoding of stat.
func statDevice(dev uint32) uint64 {
	return unix.Mkdev(dev>>20, dev&(1<<20-1))
}

// pathDevice returns the device of the file at p on the host whose root is at
// root, or of the nearest directory above p that exists, 0 on another error of
// the stat. The file that replaced a build at its path lies on the file system
// of that build.
func pathDevice(root, p string) uint64 {
	for {
		st, err := statFile(root+p, unix.AT_SYMLINK_NOFOLLOW)
		if err == nil {
			return st.id.dev
		}
		if !errors.Is(err, fs.ErrNotExist) || p == "/" || p == "" {
			return 0
		}
		p = path.Dir(p)
	}
}

// fileStat is the identity of a file, its birth time, in unix seconds, where
// the file system keeps one, else 0, its change time, in unix seconds and the
// nanoseconds past them, and its owner.
type fileStat struct {
	id        fileID
	btime     int64
	ctime     int64
	ctimeNsec int64
	uid       uint32
}

// statx is unix.Statx, which tests replace.
var statx = unix.Statx

// statFile returns the fileStat of the file at p, with the statx flags flags,
// and a zero one on an error.
// AT_STATX_DONT_SYNC reads from the attribute cache when the file system
// keeps one, sparing a file of NFS or FUSE the round trip of a getattr. statx
// came in Linux 4.11, and older kernels take stat or lstat, with a birth time
// of 0.
func statFile(p string, flags int) (fileStat, error) {
	var stx unix.Statx_t
	err := statx(unix.AT_FDCWD, p, flags|unix.AT_STATX_DONT_SYNC, unix.STATX_INO|unix.STATX_BTIME|unix.STATX_CTIME|unix.STATX_UID, &stx)
	if errors.Is(err, unix.ENOSYS) {
		var stat unix.Stat_t
		if flags&unix.AT_SYMLINK_NOFOLLOW != 0 {
			err = unix.Lstat(p, &stat)
		} else {
			err = unix.Stat(p, &stat)
		}
		return fileStat{id: fileID{dev: uint64(stat.Dev), ino: stat.Ino}, ctime: stat.Ctim.Sec, ctimeNsec: stat.Ctim.Nsec, uid: stat.Uid}, err
	}
	st := fileStat{id: fileID{dev: unix.Mkdev(stx.Dev_major, stx.Dev_minor), ino: stx.Ino}, ctime: stx.Ctime.Sec, ctimeNsec: int64(stx.Ctime.Nsec), uid: stx.Uid}
	if stx.Mask&unix.STATX_BTIME != 0 {
		st.btime = stx.Btime.Sec
	}
	return st, err
}

// readMappedFiles returns the files of wanted that the process pid maps as
// removed files, nil once it exited. The link that /proc/<pid>/map_files
// holds for a mapping gives the device and the inode of the mapped file,
// which tell it from a file of the same name or inode elsewhere. Following
// the link takes CAP_SYS_ADMIN, which system-probe holds.
func readMappedFiles(pid uint32, wanted fileSet) map[fileID]mappedFile {
	dir := kernel.HostProc(strconv.FormatUint(uint64(pid), 10))
	f, err := os.Open(dir + "/maps")
	if err != nil {
		return nil
	}
	defer f.Close()
	return deletedFiles(f, wanted, func(start, end uint64) (fileStat, error) {
		st, err := statFile(fmt.Sprintf("%s/map_files/%x-%x", dir, start, end), 0)
		if errors.Is(err, unix.EPERM) {
			warnMapFilesOnce.Do(func() {
				seclog.Warnf("usage recorder: replaced builds read as stopped, as reading %s/map_files takes CAP_SYS_ADMIN: %v", dir, err)
			})
		}
		return st, err
	})
}

// warnMapFilesOnce logs once that the recorder may not follow the links of
// /proc/<pid>/map_files.
var warnMapFilesOnce sync.Once

// deletedFiles returns the files of wanted that maps, a /proc/<pid>/maps file,
// names as removed files. stat reads the file of a mapping from its address
// range, and a file of another inode than that of the line is a mapping made
// since. A removed file can keep a link elsewhere, as the backup that dpkg
// links during an upgrade, or the file of the lower layer of an overlayfs.
func deletedFiles(maps io.Reader, wanted fileSet, stat func(start, end uint64) (fileStat, error)) map[fileID]mappedFile {
	files := make(map[fileID]mappedFile)
	scanner := bufio.NewScanner(maps)
	for scanner.Scan() {
		line := scanner.Bytes()
		if !bytes.HasSuffix(line, []byte(procmaps.DeletedSuffix)) {
			continue
		}
		entry, ok := procmaps.ParseMapsLine(line)
		if !ok || !wanted.inos[entry.Inode] {
			continue
		}
		st, err := stat(entry.StartAddr, entry.EndAddr)
		if err != nil || st.id.ino != entry.Inode || !wanted.files[st.id] {
			continue
		}
		files[st.id] = mappedFile{btime: st.btime, uid: st.uid}
	}
	return files
}

// hostFilePath reports whether p, the path of a host file that an event or
// procfs gives, can name a file of the host. A fileless exec carries an empty
// path, and procfs prints the name of a memfd as its creator gave it, after
// /memfd:.
func hostFilePath(p string) bool {
	return !strings.HasPrefix(p, "/memfd:") && p == usage.Clean(p)
}

// replacedReport returns the replaced builds of w, by key, for its report.
// r.mu must be held.
func replacedReport(w *workload) []usage.Replaced {
	if len(w.replaced) == 0 {
		return nil
	}
	report := make([]usage.Replaced, 0, len(w.replaced))
	for key, rb := range w.replaced {
		report = append(report, usage.Replaced{Key: key, ReplacedAt: rb.replacedAt, LastSeen: rb.lastSeen, Flags: rb.flags, StillRunning: rb.running})
	}
	slices.SortFunc(report, func(a, b usage.Replaced) int { return cmp.Compare(a.Key, b.Key) })
	return report
}
