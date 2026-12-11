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
	"io"
	"io/fs"
	"os"
	"slices"
	"strconv"
	"syscall"
	"time"

	"github.com/DataDog/datadog-agent/pkg/sbom/usage"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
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
)

// hostBuild is the build of a host file that ran: its path, its identity, the
// inode that a package changes as it renames a new file over the path, and the
// processes that ran it.
type hostBuild struct {
	path string
	ino  uint64
	pids []uint32
}

// replacedBuild is the usage of the builds of a host file that packages
// replaced, with their inodes and the processes that ran them. replacedAt, in
// unix seconds, is the replacement of the first build, or of the earliest one
// that a process ran at the last check. running reports that a process still
// ran one then, and checked that a check read them.
type replacedBuild struct {
	replacedAt int64
	lastSeen   int64
	flags      uint8
	inos       []replacedInode
	pids       []uint32
	running    bool
	checked    bool
}

// replacedInode is the inode of a replaced build and its replacement time, in
// unix seconds.
type replacedInode struct {
	ino        uint64
	replacedAt int64
}

// identified reports whether the identity of the host file of an event is
// known. An overlayfs file carries the inode of its layer.
func identified(file *model.FileEvent) bool {
	return file.Inode != 0 && !file.IsInLowerLayer() && !file.IsInUpperLayer()
}

// runBuild records that the process pid ran file, a build of the host file at
// p, whose own key is key. The run of another build than the one p last ran
// ends the usage of that one, which a package replaced as it renamed another
// file over p, at the change time of the new file. r.mu must be held.
func (r *Recorder) runBuild(w *workload, key uint64, p string, file *model.FileEvent, pid uint32) {
	b, ok := w.builds[key]
	switch {
	case !ok:
		if len(w.builds) < r.cfg.HostKeys {
			w.builds[key] = &hostBuild{path: p, ino: file.Inode, pids: []uint32{pid}}
		}
	case b.ino == file.Inode:
		b.pids = addPID(b.pids, pid)
	default:
		r.split(w, b, cmp.Or(int64(file.CTime)/int64(time.Second), r.now().Unix()))
		*b = hostBuild{path: p, ino: file.Inode, pids: []uint32{pid}}
	}
}

// runReplaced records the run of file, a build of the host file at p that a
// package replaced at replacedAt, in unix seconds, by the process pid, which
// still runs it, as procfs names its mapping of the removed file. The build at
// p, when it is the one p last ran, ends there. A build of unknown inode is
// never read running. r.mu must be held.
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
		rb := replacedBuild{replacedAt: replacedAt, lastSeen: at, flags: flags, pids: []uint32{pid}}
		if identity {
			rb.inos = []replacedInode{{file.Inode, replacedAt}}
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
		r.addReplaced(w, key, replacedBuild{replacedAt: replacedAt, lastSeen: rec.lastSeen, flags: rec.flags, inos: []replacedInode{{b.ino, replacedAt}}, pids: slices.Clone(b.pids)})
	}
}

// addReplaced adds rb, a replaced build of the host file of key, to w. A file
// replaced again keeps the record of the build that a process may still run,
// as no check has read it yet or one read it running, with the usage of both,
// and else takes the latest replacement. At the bound, a build that no
// process runs goes first, the one replaced first among them. The next tick
// checks the processes of the build. r.mu must be held.
func (r *Recorder) addReplaced(w *workload, key uint64, rb replacedBuild) {
	if rb.replacedAt <= 0 || rb.lastSeen <= 0 {
		return
	}
	w.dirty = true
	r.checkSoon.Store(true)
	if prev, ok := w.replaced[key]; ok {
		if prev.running || !prev.checked {
			prev.lastSeen = max(prev.lastSeen, rb.lastSeen)
			prev.flags |= rb.flags
			for _, ri := range rb.inos {
				prev.inos = addInode(prev.inos, ri)
			}
			for _, pid := range rb.pids {
				prev.pids = addPID(prev.pids, pid)
			}
			return
		}
	} else if len(w.replaced) >= maxReplaced {
		var first uint64
		var firstBuild *replacedBuild
		for k, b := range w.replaced {
			if firstBuild == nil || b.goesBefore(firstBuild) {
				first, firstBuild = k, b
			}
		}
		delete(w.replaced, first)
	}
	rb.running, rb.checked = false, false
	w.replaced[key] = &rb
}

// goesBefore reports whether the recorder lets a go before b at the bound: a
// build that no process ran at the last check before one that runs, then the
// one replaced first.
func (a *replacedBuild) goesBefore(b *replacedBuild) bool {
	if a.running != b.running {
		return !a.running
	}
	return a.replacedAt < b.replacedAt
}

// addInode returns inos with ri unless inos holds its inode, the oldest inode
// going at maxBuildInodes.
func addInode(inos []replacedInode, ri replacedInode) []replacedInode {
	if slices.ContainsFunc(inos, func(o replacedInode) bool { return o.ino == ri.ino }) {
		return inos
	}
	if len(inos) >= maxBuildInodes {
		inos = slices.Delete(inos, 0, 1)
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

// fileIdentity is the inode and the change time, in unix seconds, of a file,
// or none for a file gone.
type fileIdentity struct {
	ino   uint64
	ctime int64
	gone  bool
}

// checkHost reads the package databases of the host and, once they changed,
// the identity of the host files that keys ran: a file another build
// replaced, or that a package removed, ends the usage of the build that ran.
// It reads as well whether processes still run the replaced builds.
func (r *Recorder) checkHost(now time.Time) {
	r.checkDatabases(now)
	r.checkSoon.Store(false)
	r.checkRunning(now)
}

// checkNewReplaced reads whether processes run the replaced builds that came
// since the last check, so that their first report tells.
func (r *Recorder) checkNewReplaced(now time.Time) {
	if r.checkSoon.Swap(false) {
		r.checkRunning(now)
	}
}

// checkDatabases splits the usage of the host files that a change of the
// package databases of the host replaced or removed.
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

	identities := make(map[uint64]fileIdentity, len(builds))
	for key, b := range builds {
		var stat syscall.Stat_t
		err := syscall.Lstat(r.hostRoot+b.path, &stat)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			identities[key] = fileIdentity{gone: true}
		case err == nil:
			identities[key] = fileIdentity{ino: stat.Ino, ctime: stat.Ctim.Sec}
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	for key, id := range identities {
		b, ok := w.builds[key]
		if !ok || b.ino != builds[key].ino {
			continue
		}
		switch {
		case id.gone:
			r.split(w, b, now.Unix())
			delete(w.builds, key)
		case id.ino != b.ino:
			r.split(w, b, id.ctime)
			*b = hostBuild{path: b.path, ino: id.ino}
		}
	}
}

// checkRunning reads whether processes still run the replaced builds of the
// host, and forgets those that no process has run for replacedTTL since their
// replacement. A replaced record that a process runs takes the replacement
// time of the earliest build still running, whose purls the core agent names.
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

	mapped := make(map[uint32]map[uint64]bool)
	maps := func(pid uint32, ino uint64) bool {
		inodes, ok := mapped[pid]
		if !ok {
			inodes = r.mappedInodes(pid)
			mapped[pid] = inodes
		}
		return inodes[ino]
	}
	// runningSince holds the replacement time of the earliest build still
	// running, by key, 0 for none.
	runningSince := make(map[uint64]int64, len(replaced))
	for key, rb := range replaced {
		for _, ri := range rb.inos {
			if since := runningSince[key]; since != 0 && since <= ri.replacedAt {
				continue
			}
			if slices.ContainsFunc(rb.pids, func(pid uint32) bool { return maps(pid, ri.ino) }) {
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
		rb.checked = true
		if !rb.running && now.Unix()-rb.replacedAt > int64(replacedTTL/time.Second) {
			delete(w.replaced, key)
			w.dirty = true
		}
	}
}

// readMappedInodes returns the inodes of the removed files that the process
// pid maps, as procfs names the mapping of a replaced build deleted, nil once
// it exited. A file in place may reuse the inode of a removed one. The inodes
// identify the files alone: on btrfs, the device that procfs gives a mapping
// differs from the one stat gives its file.
func readMappedInodes(pid uint32) map[uint64]bool {
	f, err := os.Open(kernel.HostProc(strconv.FormatUint(uint64(pid), 10), "maps"))
	if err != nil {
		return nil
	}
	defer f.Close()
	return deletedInodes(f)
}

// deletedInodes returns the inodes of the removed files that maps, a
// /proc/<pid>/maps file, names.
func deletedInodes(maps io.Reader) map[uint64]bool {
	inodes := make(map[uint64]bool)
	scanner := bufio.NewScanner(maps)
	for scanner.Scan() {
		line := scanner.Bytes()
		if !bytes.HasSuffix(line, []byte(DeletedSuffix)) {
			continue
		}
		fields := bytes.Fields(line)
		if len(fields) < 5 {
			continue
		}
		if ino, err := strconv.ParseUint(string(fields[4]), 10, 64); err == nil && ino != 0 {
			inodes[ino] = true
		}
	}
	return inodes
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
