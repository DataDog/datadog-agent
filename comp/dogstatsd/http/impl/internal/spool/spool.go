// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package spool stores accepted DogStatsD HTTP payloads on disk, per aggregation window, until
// they are aggregated.
//
// The spool is organized in areas, with these paths relative to its root:
//
//	tmp/<client>.<rand>                 payload being uploaded
//	new/<ts>/<client>.<seq>             open window and its committed payloads
//	cur/<ts>.<attempt>/<client>.<seq>   closed window being aggregated
//	old/<ts>.<rand>                     window being removed
//
// <ts> is the window timestamp in unix seconds, and <attempt> counts the calls to Retry for the
// window. <rand> is random and long enough that names never collide.
//
// The file system is the only window state. A window is open while new/<ts> exists, and a commit
// is a rename into that directory. A lock keeps commits from overlapping with CloseWindow, so a
// commit lands in the window before CloseWindow moves the directory to cur, or fails with
// ErrNotOpen. Every transition is a single rename, mkdir or rmdir, so a crash leaves each window
// and each committed payload in exactly one place. New recovers from that state.
//
// All areas must be on one file system. The spool must be the only writer of its root, both while
// a process uses it and between processes. The spool recovers from its own crashes, but it does
// not defend against other changes to the root, such as replacing an area with a file or a
// symbolic link. Such changes can lose payloads or make operations fail. Every operation goes
// through an os.Root, so even then the spool never acts outside of the root.
//
// # Concurrency
//
// OpenWindow, CloseWindow, Retry, Finish, Windows and the methods of a Window drive the windows
// and must be called from one goroutine. Readers returned by Window.Open may be used anywhere.
// Uploads (CreateTmp and the methods of a Tmp), Exists and Used may run concurrently with
// everything but Close. A Tmp must not be used concurrently.
//
// The spool does not detect duplicate payloads. Callers must check Exists before uploading a
// payload, and must not upload the same (ts, client, seq) twice at the same time.
//
// # Window handles
//
// A Window is a handle to a closed window. CloseWindow returns a new handle, and every call to
// Windows returns new handles for all closed windows. The spool cannot tell handles to the same
// window apart, nor a window from a later one with the same timestamp. Callers must drive each
// closed window through a single handle: once a window is retried or finished, other handles to it
// must not be used. A stale handle may act on a later window with the same timestamp, and Finish
// would remove that window's payloads.
package spool

import (
	"cmp"
	"crypto/rand"
	"errors"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

const (
	areaTmp = "tmp"
	areaNew = "new"
	areaCur = "cur"
	areaOld = "old"

	dirPerm  = 0o700
	filePerm = 0o600

	maxClientLen = 64
)

// Timestamp identifies a window by its start time in unix seconds.
type Timestamp uint64

// Options configures a Spool.
type Options struct {
	// Capacity is the maximum number of bytes of committed payloads. Zero means no limit.
	Capacity uint64
}

// Spool is the aggregation queue.
type Spool struct {
	root     *os.Root
	capacity uint64
	used     atomic.Uint64
	// mu is held for reading by commits and for writing by CloseWindow. A commit's Root.Rename
	// into new/<ts> can still succeed after a concurrent Root.Rename moved new/<ts> to cur, and
	// then puts the payload in cur, so the two must not overlap.
	mu sync.RWMutex
}

// New returns the spool rooted at dir, creating the directory if needed. It removes uploads in
// progress and windows being removed, and payloads and windows with names it did not create. The
// spool must be closed with Close.
func New(dir string, opts Options) (*Spool, error) {
	if err := os.MkdirAll(dir, dirPerm); err != nil {
		return nil, ioErr("create root", err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, ioErr("open root", err)
	}
	s := &Spool{root: root, capacity: opts.Capacity}
	if s.capacity == 0 {
		s.capacity = math.MaxUint64
	}
	if err := s.recover(); err != nil {
		_ = root.Close()
		return nil, err
	}
	return s, nil
}

// recover prepares the areas, and removes uploads, removed windows and everything in new and cur
// that the spool did not create. It counts the bytes of the remaining payloads.
func (s *Spool) recover() error {
	for _, area := range []string{areaTmp, areaNew, areaCur, areaOld} {
		if err := s.root.MkdirAll(area, dirPerm); err != nil {
			return ioErr("create area", err)
		}
	}
	for _, area := range []string{areaTmp, areaOld} {
		if err := s.empty(area); err != nil {
			return err
		}
	}
	var used uint64
	closed := make(map[Timestamp]bool)
	for _, area := range []string{areaCur, areaNew} {
		entries, err := s.readDir(area)
		if err != nil {
			return ioErr("recover", err)
		}
		for _, e := range entries {
			path := filepath.Join(area, e.Name())
			var ts Timestamp
			var ok bool
			if area == areaNew {
				ts, ok = parseTS(e.Name())
			} else {
				ts, _, ok = parseCur(e.Name())
			}
			if !ok || !e.IsDir() || closed[ts] {
				err = s.root.RemoveAll(path)
			} else {
				closed[ts] = area == areaCur
				var n uint64
				_, n, err = s.listPayloads(path, true)
				used += n
			}
			if err != nil {
				return ioErr("recover", err)
			}
		}
	}
	s.used.Store(used)
	return nil
}

// Close releases the spool directory. The spool and its windows must not be used afterwards.
func (s *Spool) Close() error { return s.root.Close() }

// Used returns the number of bytes of committed payloads in open and closed windows.
func (s *Spool) Used() uint64 { return s.used.Load() }

// Tmp is a payload being uploaded. It is written to tmp, then either committed to a window or
// aborted. Its bytes count against the capacity only once committed. A Tmp must not be used
// concurrently.
type Tmp struct {
	s      *Spool
	client string
	path   string
	f      *os.File
	size   uint64
	err    error
	done   bool
}

// CreateTmp starts the upload of a payload from client. It returns ErrInvalidName unless client
// is lowercase hex digits and dashes, and an ErrIO matching fs.ErrExist if its name is taken.
func (s *Spool) CreateTmp(client string) (*Tmp, error) {
	if !validClient(client) {
		return nil, ErrInvalidName
	}
	path := filepath.Join(areaTmp, client+"."+rand.Text())
	f, err := s.root.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, filePerm)
	if err != nil {
		return nil, ioErr("create upload", err)
	}
	return &Tmp{s: s, client: client, path: path, f: f}, nil
}

// Write appends p to the payload. After an error, Commit fails with the same error. Write returns
// os.ErrClosed after Commit or Abort.
func (t *Tmp) Write(p []byte) (int, error) {
	if t.done {
		return 0, os.ErrClosed
	}
	n, err := t.f.Write(p)
	t.size += uint64(n)
	if err != nil && t.err == nil {
		t.err = ioErr("write upload", err)
	}
	return n, t.err
}

// Commit adds the payload to the open window ts under sequence number seq. The window must not
// hold the payload yet, and no other upload of it may be in progress. Commit returns ErrTooLarge
// if the payload is larger than the capacity, ErrNotOpen if the window is not open, and ErrFull
// if the spool has no room for it. On any error the window is unchanged and the upload is
// discarded. Commit returns os.ErrClosed after Commit or Abort.
func (t *Tmp) Commit(ts Timestamp, seq uint64) error {
	if t.done {
		return os.ErrClosed
	}
	t.done = true
	err := t.commit(ts, seq)
	if err != nil {
		_ = t.s.root.Remove(t.path)
	}
	return err
}

func (t *Tmp) commit(ts Timestamp, seq uint64) error {
	// Windows cannot rename a file that is still open.
	if err := t.f.Close(); err != nil {
		return ioErr("commit", err)
	}
	if t.err != nil {
		return t.err
	}
	if t.size > t.s.capacity {
		return ErrTooLarge
	}
	dir := t.s.newDir(ts)
	if !t.s.reserve(t.size) {
		// A payload for a window that is not open gets ErrNotOpen even on a full spool, since
		// retrying it cannot succeed.
		if _, err := t.s.root.Lstat(dir); errors.Is(err, fs.ErrNotExist) {
			return ErrNotOpen
		}
		return ErrFull
	}
	t.s.mu.RLock()
	err := t.s.root.Rename(t.path, filepath.Join(dir, payloadName(t.client, seq)))
	t.s.mu.RUnlock()
	if err != nil {
		t.s.used.Add(-t.size)
		if errors.Is(err, fs.ErrNotExist) {
			return ErrNotOpen
		}
		return ioErr("commit", err)
	}
	return nil
}

// Abort discards the upload. The file is removed even if closing it fails. Abort does nothing
// after Commit or a previous Abort.
func (t *Tmp) Abort() error {
	if t.done {
		return nil
	}
	t.done = true
	err := t.f.Close()
	_ = t.s.root.Remove(t.path)
	if err != nil {
		return ioErr("abort upload", err)
	}
	return nil
}

// reserve adds n bytes to the used bytes unless that would exceed the capacity.
func (s *Spool) reserve(n uint64) bool {
	for {
		u := s.used.Load()
		if u > s.capacity || n > s.capacity-u {
			return false
		}
		if s.used.CompareAndSwap(u, u+n) {
			return true
		}
	}
}

// Exists reports whether the open window ts holds the payload (client, seq).
func (s *Spool) Exists(ts Timestamp, client string, seq uint64) (bool, error) {
	if !validClient(client) {
		return false, ErrInvalidName
	}
	_, err := s.root.Lstat(filepath.Join(s.newDir(ts), payloadName(client, seq)))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, ioErr("check payload", err)
	}
	return err == nil, nil
}

// OpenWindow opens the window with timestamp ts for new payloads. Opening an open window does
// nothing. OpenWindow returns ErrAggregating if a window with timestamp ts was closed with
// payloads and is not finished yet. The spool keeps no other record of closed windows, so a
// timestamp closed earlier can be opened again.
func (s *Spool) OpenWindow(ts Timestamp) error {
	entries, err := s.readDir(areaCur)
	if err != nil {
		return ioErr("open window", err)
	}
	for _, e := range entries {
		if t, _, ok := parseCur(e.Name()); ok && t == ts {
			return ErrAggregating
		}
	}
	if err := s.root.Mkdir(s.newDir(ts), dirPerm); err != nil && !errors.Is(err, fs.ErrExist) {
		return ioErr("open window", err)
	}
	return nil
}

// CloseWindow stops accepting payloads for the window with timestamp ts and returns it for
// aggregation. It returns ErrNotOpen if the window is not open. After an ErrIO the window may
// still be open, and CloseWindow can be retried.
func (s *Spool) CloseWindow(ts Timestamp) (*Window, error) {
	dir := s.newDir(ts)
	s.mu.Lock()
	defer s.mu.Unlock()
	// Removing the directory only succeeds while it is empty, so cur never holds an empty
	// directory.
	err := s.root.Remove(dir)
	if err == nil {
		return &Window{s: s, ts: ts}, nil
	}
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotOpen
	}
	w := &Window{s: s, ts: ts, dir: s.curDir(ts, 0)}
	if err := s.root.Rename(dir, w.dir); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, ErrNotOpen
		}
		return nil, ioErr("close window", err)
	}
	return w, nil
}

// Retry starts the next aggregation attempt of a closed window. The attempt is kept on disk, so it
// survives restarts, except for a window without payloads. Readers opened from its payloads must
// be closed first. After an ErrIO the window is unchanged. Retry returns os.ErrClosed after
// Finish.
func (s *Spool) Retry(w *Window) error {
	if w.done {
		return os.ErrClosed
	}
	if w.dir != "" {
		next := s.curDir(w.ts, w.attempt+1)
		if err := s.root.Rename(w.dir, next); err != nil {
			return ioErr("retry window", err)
		}
		w.dir = next
	}
	w.attempt++
	return nil
}

// Finish removes a closed window and frees its bytes. Readers opened from its payloads must be
// closed first. After an ErrIO the window is unchanged, and Finish can be retried. Finishing a
// finished window does nothing. Other handles to the window must not be used afterwards.
func (s *Spool) Finish(w *Window) error {
	if w.done || w.dir == "" {
		w.done = true
		return nil
	}
	_, bytes, err := s.listPayloads(w.dir, false)
	if err == nil {
		err = s.root.Rename(w.dir, filepath.Join(areaOld, formatTS(w.ts)+"."+rand.Text()))
	}
	if err != nil {
		return ioErr("finish window", err)
	}
	w.done = true
	s.used.Add(-bytes)
	// Removal is best effort: whatever is left in old is removed by later calls, or by New.
	_ = s.empty(areaOld)
	return nil
}

// Windows returns the open windows and new handles to the windows being aggregated, both sorted
// by timestamp. It is meant for resuming, at startup, the windows the previous process did not
// finish: the handles are distinct from any returned earlier (see Window handles).
func (s *Spool) Windows() (open []Timestamp, closed []*Window, err error) {
	entries, err := s.readDir(areaNew)
	if err != nil {
		return nil, nil, ioErr("list windows", err)
	}
	for _, e := range entries {
		if ts, ok := parseTS(e.Name()); ok {
			open = append(open, ts)
		}
	}
	if entries, err = s.readDir(areaCur); err != nil {
		return nil, nil, ioErr("list windows", err)
	}
	for _, e := range entries {
		if ts, attempt, ok := parseCur(e.Name()); ok {
			closed = append(closed, &Window{s: s, ts: ts, attempt: attempt, dir: s.curDir(ts, attempt)})
		}
	}
	slices.Sort(open)
	slices.SortFunc(closed, func(a, b *Window) int { return cmp.Compare(a.ts, b.ts) })
	return open, closed, nil
}

// Payload identifies a committed payload of a closed window. Payloads come only from
// Window.Payloads, so they always name a payload file of their window.
type Payload struct {
	client string
	seq    uint64
	size   uint64
}

// Client returns the id of the client that sent the payload.
func (p Payload) Client() string { return p.client }

// Seq returns the sequence number of the payload.
func (p Payload) Seq() uint64 { return p.seq }

// Size returns the size of the payload in bytes.
func (p Payload) Size() uint64 { return p.size }

// Window is a handle to a closed window being aggregated. Each closed window must be driven
// through a single handle (see Window handles).
type Window struct {
	s       *Spool
	ts      Timestamp
	attempt int
	// dir is empty for a window closed without payloads.
	dir  string
	done bool
}

// Timestamp returns the window timestamp.
func (w *Window) Timestamp() Timestamp { return w.ts }

// Attempt returns the number of times Retry was called for the window.
func (w *Window) Attempt() int { return w.attempt }

// Payloads returns the payloads of the window, sorted by file name. It returns os.ErrClosed after
// Finish.
func (w *Window) Payloads() ([]Payload, error) {
	if w.done {
		return nil, os.ErrClosed
	}
	if w.dir == "" {
		return nil, nil
	}
	payloads, _, err := w.s.listPayloads(w.dir, false)
	if err != nil {
		return nil, ioErr("list payloads", err)
	}
	return payloads, nil
}

// Open opens a payload of the window for reading. It returns os.ErrClosed after Finish.
func (w *Window) Open(p Payload) (io.ReadCloser, error) {
	if w.done {
		return nil, os.ErrClosed
	}
	if w.dir == "" {
		return nil, ioErr("open payload", fs.ErrNotExist)
	}
	f, err := w.s.root.Open(filepath.Join(w.dir, payloadName(p.client, p.seq)))
	if err != nil {
		return nil, ioErr("open payload", err)
	}
	return f, nil
}

// listPayloads returns the payloads in dir and their total size. With prune, it also removes the
// entries that are not payloads.
func (s *Spool) listPayloads(dir string, prune bool) (payloads []Payload, bytes uint64, err error) {
	entries, err := s.readDir(dir)
	if err != nil {
		return nil, 0, err
	}
	for _, e := range entries {
		client, seq, ok := parsePayload(e.Name())
		if !ok || !e.Type().IsRegular() {
			if prune {
				if err := s.root.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
					return nil, 0, err
				}
			}
			continue
		}
		info, err := e.Info()
		if err != nil {
			return nil, 0, err
		}
		size := uint64(info.Size())
		payloads = append(payloads, Payload{client: client, seq: seq, size: size})
		bytes += size
	}
	return payloads, bytes, nil
}

// empty removes every entry of an area.
func (s *Spool) empty(area string) error {
	entries, err := s.readDir(area)
	if err != nil {
		return ioErr("empty "+area, err)
	}
	for _, e := range entries {
		if err := s.root.RemoveAll(filepath.Join(area, e.Name())); err != nil {
			return ioErr("empty "+area, err)
		}
	}
	return nil
}

// readDir returns the entries of a spool directory, sorted by name.
func (s *Spool) readDir(dir string) ([]fs.DirEntry, error) {
	return fs.ReadDir(s.root.FS(), filepath.ToSlash(dir))
}

func (s *Spool) newDir(ts Timestamp) string { return filepath.Join(areaNew, formatTS(ts)) }

func (s *Spool) curDir(ts Timestamp, attempt int) string {
	return filepath.Join(areaCur, formatTS(ts)+"."+strconv.Itoa(attempt))
}

func formatTS(ts Timestamp) string { return strconv.FormatUint(uint64(ts), 10) }

func payloadName(client string, seq uint64) string { return client + "." + strconv.FormatUint(seq, 10) }

// validClient accepts lowercase client ids made of hex digits and dashes, which covers lowercase
// UUIDs and is safe as a file name prefix on every supported file system.
func validClient(client string) bool {
	if len(client) == 0 || len(client) > maxClientLen {
		return false
	}
	for _, c := range []byte(client) {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && c != '-' {
			return false
		}
	}
	return true
}

// parseUint, parseTS and parseCur accept only the canonical decimal form, so that each number has
// one name.
func parseUint(s string) (uint64, bool) {
	n, err := strconv.ParseUint(s, 10, 64)
	return n, err == nil && strconv.FormatUint(n, 10) == s
}

func parseTS(name string) (Timestamp, bool) {
	n, ok := parseUint(name)
	return Timestamp(n), ok
}

func parseCur(name string) (Timestamp, int, bool) {
	tsPart, attemptPart, _ := strings.Cut(name, ".")
	ts, ok := parseTS(tsPart)
	attempt, err := strconv.Atoi(attemptPart)
	return ts, attempt, ok && err == nil && attempt >= 0 && strconv.Itoa(attempt) == attemptPart
}

func parsePayload(name string) (string, uint64, bool) {
	i := strings.LastIndexByte(name, '.')
	if i < 0 || !validClient(name[:i]) {
		return "", 0, false
	}
	seq, ok := parseUint(name[i+1:])
	return name[:i], seq, ok
}

// Error is the type of the named errors returned by the spool. Callers match them with errors.Is.
type Error string

func (e Error) Error() string { return string(e) }

const (
	// ErrNotOpen is returned when the window is not open for new payloads: it was never opened,
	// or it was already closed.
	ErrNotOpen Error = "spool: window not open"

	// ErrFull is returned by Commit when storing the payload would exceed the spool capacity.
	ErrFull Error = "spool: capacity exceeded"

	// ErrTooLarge is returned by Commit when the payload is larger than the spool capacity, so it
	// can never be stored.
	ErrTooLarge Error = "spool: payload larger than capacity"

	// ErrAggregating is returned by OpenWindow when a window with the same timestamp is still being
	// aggregated.
	ErrAggregating Error = "spool: window is being aggregated"

	// ErrInvalidName is returned when a client id cannot be used in a file name.
	ErrInvalidName Error = "spool: invalid client id"

	// ErrIO is matched by errors from the file system. They also match the underlying error.
	ErrIO Error = "spool: i/o error"
)

type ioError struct {
	op  string
	err error
}

func ioErr(op string, err error) error {
	return &ioError{op: op, err: err}
}

func (e *ioError) Error() string { return "spool: " + e.op + ": " + e.err.Error() }

func (e *ioError) Unwrap() []error { return []error{ErrIO, e.err} }
