// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build ignore

// Packs a GOMODCACHE directory into a byte-for-byte deterministic gzipped
// POSIX tar archive (sorted paths, zeroed timestamps/ownership, normalized
// permissions), keeping only unpacked module trees and
// cache/download/**/@v/*.{mod,ziphash} needed for offline GOPROXY=off builds.
package main

import (
	"archive/tar"
	"compress/gzip"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintf(os.Stderr, "usage: %s <src-dir> <out-tar-gz>\n", os.Args[0])
		os.Exit(2)
	}
	if err := pack(os.Args[1], os.Args[2]); err != nil {
		fmt.Fprintf(os.Stderr, "pack tar.gz: %v\n", err)
		os.Exit(1)
	}
}

func isNeededCacheFile(slashRel string) bool {
	if !strings.HasPrefix(slashRel, "cache/download/") {
		return false
	}
	if strings.HasPrefix(slashRel, "cache/download/sumdb/") {
		return false
	}
	if path.Base(path.Dir(slashRel)) != "@v" {
		return false
	}
	return strings.HasSuffix(slashRel, ".mod") || strings.HasSuffix(slashRel, ".ziphash")
}

func pack(srcDir, outPath string) error {
	out, err := os.Create(outPath)
	if err != nil {
		return err
	}
	defer out.Close()

	epoch := time.Unix(0, 0).UTC()
	gw := gzip.NewWriter(out)
	gw.ModTime = epoch
	gw.OS = 255
	tw := tar.NewWriter(gw)

	emittedDirs := map[string]bool{}
	emitDir := func(dir string) error {
		if dir == "." || dir == "" || emittedDirs[dir] {
			return nil
		}
		// Emit ancestors parent-first so tar entries stay ordered and self-contained.
		var chain []string
		for cur := dir; cur != "." && cur != "" && !emittedDirs[cur]; cur = path.Dir(cur) {
			chain = append(chain, cur)
		}
		for i := len(chain) - 1; i >= 0; i-- {
			d := chain[i]
			hdr := &tar.Header{
				Typeflag: tar.TypeDir,
				Name:     d + "/",
				Mode:     0o755,
				ModTime:  epoch,
				Format:   tar.FormatPAX,
			}
			if err := tw.WriteHeader(hdr); err != nil {
				return err
			}
			emittedDirs[d] = true
		}
		return nil
	}

	err = filepath.WalkDir(srcDir, func(fsPath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(srcDir, fsPath)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		slashRel := filepath.ToSlash(rel)

		inCache := slashRel == "cache" || strings.HasPrefix(slashRel, "cache/")
		if inCache {
			if d.IsDir() {
				if slashRel == "cache/vcs" || slashRel == "cache/download/sumdb" {
					return filepath.SkipDir
				}
				return nil
			}
			if !isNeededCacheFile(slashRel) {
				return nil
			}
		}

		info, err := d.Info()
		if err != nil {
			return err
		}
		mode := info.Mode()

		if inCache {
			if !mode.IsRegular() {
				return nil
			}
			if err := emitDir(path.Dir(slashRel)); err != nil {
				return err
			}
		}

		hdr := &tar.Header{
			Name:    slashRel,
			ModTime: epoch,
			Format:  tar.FormatPAX,
		}

		switch {
		case mode.IsDir():
			return emitDir(slashRel)
		case mode&os.ModeSymlink != 0:
			target, err := os.Readlink(fsPath)
			if err != nil {
				return err
			}
			hdr.Typeflag = tar.TypeSymlink
			hdr.Linkname = target
			hdr.Mode = 0o777
			return tw.WriteHeader(hdr)
		case mode.IsRegular():
			hdr.Typeflag = tar.TypeReg
			hdr.Size = info.Size()
			if mode&0o111 != 0 {
				hdr.Mode = 0o755
			} else {
				hdr.Mode = 0o644
			}
			if err := tw.WriteHeader(hdr); err != nil {
				return err
			}
			f, err := os.Open(fsPath)
			if err != nil {
				return err
			}
			_, copyErr := io.Copy(tw, f)
			closeErr := f.Close()
			if copyErr != nil {
				return copyErr
			}
			return closeErr
		default:
			return fmt.Errorf("unsupported file mode %v for %s", mode, slashRel)
		}
	})
	if err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	if err := gw.Close(); err != nil {
		return err
	}
	return out.Close()
}
