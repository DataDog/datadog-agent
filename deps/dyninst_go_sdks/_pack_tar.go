// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build ignore

// Packs a GOMODCACHE directory into a byte-for-byte deterministic gzipped
// POSIX tar archive (sorted paths, zeroed timestamps/ownership, normalized
// permissions).
package main

import (
	"archive/tar"
	"compress/gzip"
	"fmt"
	"io"
	"io/fs"
	"os"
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

	err = filepath.WalkDir(srcDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(srcDir, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		slashRel := filepath.ToSlash(rel)
		// Extracted module trees and .ziphash files are already present; skip
		// raw download zips so the archive stays small under GOPROXY=off.
		if strings.HasPrefix(slashRel, "cache/download/") && strings.HasSuffix(slashRel, ".zip") {
			return nil
		}

		info, err := d.Info()
		if err != nil {
			return err
		}
		mode := info.Mode()

		hdr := &tar.Header{
			Name:    slashRel,
			ModTime: epoch,
			Format:  tar.FormatPAX,
		}

		switch {
		case mode.IsDir():
			hdr.Typeflag = tar.TypeDir
			hdr.Name = slashRel + "/"
			hdr.Mode = 0o755
			return tw.WriteHeader(hdr)
		case mode&os.ModeSymlink != 0:
			target, err := os.Readlink(path)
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
			f, err := os.Open(path)
			if err != nil {
				return err
			}
			defer f.Close()
			_, err = io.Copy(tw, f)
			return err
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
