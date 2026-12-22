// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && cgo

package collectorv2

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/binary"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCopyRpmdbFoldsWAL checks that the copy of a SQLite rpm database holds the
// transactions its write-ahead log commits, up to the first invalid frame.
func TestCopyRpmdbFoldsWAL(t *testing.T) {
	const pageSize = 4096
	inserts := []string{
		"INSERT INTO Packages (blob) VALUES (x'02')",
		"INSERT INTO Packages (blob) VALUES (x'03')",
	}
	for _, tc := range []struct {
		name   string
		commit []string // transactions the log keeps
		damage func(wal []byte) []byte
		rows   int
	}{
		{name: "intact", commit: inserts, rows: 4},
		{
			name:   "torn last transaction",
			commit: []string{inserts[0], "INSERT INTO Packages (blob) VALUES (zeroblob(65536))"},
			damage: func(wal []byte) []byte { return wal[:len(wal)-1] },
			rows:   3,
		},
		{
			name:   "corrupt last frame",
			commit: inserts,
			damage: func(wal []byte) []byte { wal[len(wal)-1] ^= 1; return wal },
			rows:   3,
		},
		{
			name:   "last frame from an earlier log",
			commit: inserts,
			damage: func(wal []byte) []byte { wal[len(wal)-pageSize-16] ^= 1; return wal },
			rows:   3,
		},
		{
			name:   "corrupt header",
			commit: inserts,
			damage: func(wal []byte) []byte { wal[24] ^= 1; return wal },
			rows:   2,
		},
		{
			name: "grown then shrunk",
			commit: []string{
				"INSERT INTO Packages (blob) VALUES (zeroblob(65536))",
				"DELETE FROM Packages WHERE length(blob) > 1",
			},
			rows: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "var/lib/rpm/rpmdb.sqlite")
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))

			writer, err := sql.Open("sqlite3", path)
			require.NoError(t, err)
			_, err = writer.Exec(`PRAGMA page_size=4096;
				PRAGMA auto_vacuum=FULL;
				PRAGMA journal_mode=WAL;
				PRAGMA wal_autocheckpoint=0;
				CREATE TABLE Packages (hnum INTEGER PRIMARY KEY, blob BLOB);
				INSERT INTO Packages (blob) VALUES (x'01'), (zeroblob(65536));
				PRAGMA wal_checkpoint(TRUNCATE);`)
			require.NoError(t, err)

			// A reader keeps the writer from folding the log in when it closes.
			reader, err := sql.Open("sqlite3", path)
			require.NoError(t, err)
			conn, err := reader.Conn(context.Background())
			require.NoError(t, err)
			t.Cleanup(func() { conn.Close(); reader.Close() })
			var n int
			require.NoError(t, conn.QueryRowContext(context.Background(), "SELECT count(*) FROM Packages").Scan(&n))

			for _, stmt := range tc.commit {
				_, err = writer.Exec(stmt)
				require.NoError(t, err)
			}
			require.NoError(t, writer.Close())
			if tc.damage != nil {
				wal, err := os.ReadFile(path + "-wal")
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(path+"-wal", tc.damage(wal), 0o644))
			}

			root, err := os.OpenRoot(dir)
			require.NoError(t, err)
			defer root.Close()
			tempDir, db, err := copyRpmdb(t.Context(), root, "var/lib/rpm/rpmdb.sqlite")
			require.NoError(t, err)
			defer os.RemoveAll(tempDir)

			// immutable=1 reads the copy without a log, as go-rpmdb does.
			copied, err := sql.Open("sqlite3", "file:"+db+"?mode=ro&immutable=1")
			require.NoError(t, err)
			defer copied.Close()
			var check string
			require.NoError(t, copied.QueryRow("PRAGMA integrity_check").Scan(&check))
			assert.Equal(t, "ok", check)
			require.NoError(t, copied.QueryRow("SELECT count(*) FROM Packages").Scan(&n))
			assert.Equal(t, tc.rows, n, "the copy holds other transactions than the log commits")
			var pages int64
			require.NoError(t, copied.QueryRow("PRAGMA page_count").Scan(&pages))
			info, err := os.Stat(db)
			require.NoError(t, err)
			assert.Equal(t, pages*pageSize, info.Size(), "the copy holds pages past the end of the database")

			_, err = os.Stat(path + "-wal")
			assert.NoError(t, err, "the copy changed the source database")
		})
	}
}

// A walReader generates a write-ahead log of 512-byte pages: a transaction of
// pages pages, then as many of one page. It is read in sequence. The database has
// npage pages, or pages for 0.
type walReader struct {
	pages  uint32
	npage  uint32
	frame  uint32
	s0, s1 uint32
}

func (r *walReader) ReadAt(p []byte, off int64) (int, error) {
	be := binary.BigEndian
	if off == 0 {
		copy(p, make([]byte, walHeaderSize))
		be.PutUint32(p, walMagic|1)
		be.PutUint32(p[4:], walVersion)
		be.PutUint32(p[8:], 512)
		r.s0, r.s1 = walChecksum(be, 0, 0, p[:24])
		be.PutUint32(p[24:], r.s0)
		be.PutUint32(p[28:], r.s1)
		return len(p), nil
	}
	if r.frame == 2*r.pages {
		return 0, io.EOF
	}
	clear(p)
	be.PutUint32(p, r.frame%r.pages+1)
	r.frame++
	if r.frame >= r.pages {
		be.PutUint32(p[4:], cmp.Or(r.npage, r.pages))
	}
	r.s0, r.s1 = walChecksum(be, r.s0, r.s1, p[:8])
	r.s0, r.s1 = walChecksum(be, r.s0, r.s1, p[walFrameHeaderSize:])
	be.PutUint32(p[16:], r.s0)
	be.PutUint32(p[20:], r.s1)
	return len(p), nil
}

// TestReadWALIndex checks that the index of a log holds the last version of each
// page of the database, and that a read stops once its context is done.
func TestReadWALIndex(t *testing.T) {
	const pages = 100_000
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	idx, err := readWALIndex(ctx, &walReader{pages: pages})
	require.NoError(t, err)
	assert.Equal(t, uint32(pages), idx.npage)
	assert.Len(t, idx.frames, pages)
	const frame = walFrameHeaderSize + 512
	assert.Equal(t, int64(walHeaderSize+pages*frame+walFrameHeaderSize), idx.frames[1])
	assert.Equal(t, int64(walHeaderSize+(2*pages-2)*frame+walFrameHeaderSize), idx.frames[pages-1])

	cancel()
	_, err = readWALIndex(ctx, &walReader{pages: pages})
	assert.ErrorIs(t, err, context.Canceled)

	idx, err = readWALIndex(t.Context(), &walReader{pages: 3, npage: 2})
	require.NoError(t, err)
	assert.Equal(t, []uint32{1, 2}, slices.Sorted(maps.Keys(idx.frames)), "the index holds a page past the end of the database")
}

// TestReadWALIndexTime checks that a log of one long transaction and many short
// ones takes the CPU time of 100 logs with as many frames in all.
func TestReadWALIndexTime(t *testing.T) {
	read := func(logs int, pages uint32) time.Duration {
		cpu := func() time.Duration {
			var u syscall.Rusage
			require.NoError(t, syscall.Getrusage(syscall.RUSAGE_SELF, &u))
			return time.Duration(u.Utime.Nano() + u.Stime.Nano())
		}
		start := cpu()
		for range logs {
			_, err := readWALIndex(t.Context(), &walReader{pages: pages})
			require.NoError(t, err)
		}
		return cpu() - start
	}
	short, long := read(100, 1000), read(1, 100_000)
	assert.Less(t, long, 8*short)
}

// writeWAL writes the write-ahead log that r generates to the file at path.
func writeWAL(t *testing.T, path string, r *walReader) {
	t.Helper()
	log := make([]byte, walHeaderSize+2*int(r.pages)*(walFrameHeaderSize+512))
	_, err := r.ReadAt(log[:walHeaderSize], 0)
	require.NoError(t, err)
	for frame := range slices.Chunk(log[walHeaderSize:], walFrameHeaderSize+512) {
		_, err := r.ReadAt(frame, 1)
		require.NoError(t, err)
	}
	require.NoError(t, os.WriteFile(path, log, 0o644))
}

// TestFoldWALSize checks that a log leaves a database of maxRpmdbSize at most.
func TestFoldWALSize(t *testing.T) {
	dir := t.TempDir()
	db, wal := filepath.Join(dir, "db"), filepath.Join(dir, "db-wal")
	require.NoError(t, os.WriteFile(db, nil, 0o644))
	for npage, want := range map[uint32]error{maxRpmdbSize / 512: nil, maxRpmdbSize/512 + 1: errFileSize} {
		writeWAL(t, wal, &walReader{pages: 1, npage: npage})
		assert.ErrorIs(t, foldWAL(t.Context(), db, wal), want)
	}
}

// TestFoldWALPastDeadline checks that the fold of a log stops at the deadline.
func TestFoldWALPastDeadline(t *testing.T) {
	const pages = 3
	const reads = 2*pages + 1 // of the context, by readWALIndex
	dir := t.TempDir()
	db, wal := filepath.Join(dir, "db"), filepath.Join(dir, "db-wal")
	require.NoError(t, os.WriteFile(db, nil, 0o644))
	writeWAL(t, wal, &walReader{pages: pages})

	assert.ErrorIs(t, foldWAL(&countdown{t.Context(), reads + pages - 1}, db, wal), context.DeadlineExceeded)
	require.NoError(t, foldWAL(&countdown{t.Context(), reads + pages}, db, wal))
	info, err := os.Stat(db)
	require.NoError(t, err)
	assert.Equal(t, int64(pages*512), info.Size())
}

// TestCopyRpmdbCopiesAgainWhileWritten checks that an rpm database written
// during its copy is copied again, and given up on when written at every copy.
func TestCopyRpmdbCopiesAgainWhileWritten(t *testing.T) {
	for _, tc := range []struct {
		name   string
		writes int // writes to the database, one after each copy
		copied bool
	}{
		{name: "written once", writes: 1, copied: true},
		{name: "written at every copy", writes: maxRpmdbCopies},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "var/lib/rpm/Packages")
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
			require.NoError(t, os.WriteFile(path, []byte("rpmdb"), 0o644))

			content := "rpmdb"
			writes := 0
			testHookRpmdbCopied = func() {
				if writes < tc.writes {
					writes++
					content += "+"
					require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
				}
			}
			t.Cleanup(func() { testHookRpmdbCopied = func() {} })

			root, err := os.OpenRoot(dir)
			require.NoError(t, err)
			defer root.Close()
			tempDir, db, err := copyRpmdb(t.Context(), root, "var/lib/rpm/Packages")
			if !tc.copied {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			defer os.RemoveAll(tempDir)

			got, err := os.ReadFile(db)
			require.NoError(t, err)
			assert.Equal(t, content, string(got), "the copy holds a state the database left")
		})
	}
}

// TestFingerprintFollowsRpmdbWAL checks that a transaction rpm commits to the
// write-ahead log of its database changes the fingerprint.
func TestFingerprintFollowsRpmdbWAL(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "var/lib/rpm/rpmdb.sqlite")
	require.NoError(t, os.MkdirAll(filepath.Dir(db), 0o755))
	require.NoError(t, os.WriteFile(db, []byte("rpmdb"), 0o644))
	require.NoError(t, os.WriteFile(db+"-wal", []byte("frame"), 0o644))
	scanner := NewOSScanner()

	before := scanner.Fingerprint(dir)
	require.NoError(t, os.WriteFile(db+"-wal", []byte("frame frame"), 0o644))
	assert.NotEqual(t, before, scanner.Fingerprint(dir), "a commit to the log kept the fingerprint")
}
