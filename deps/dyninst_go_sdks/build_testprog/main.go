// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Builds one pkg/dyninst/testprogs/progs binary hermetically with a pinned Go
// SDK and optional pre-downloaded gomodcache.tar.gz, without invoking any host
// shell or PATH utilities.
package main

import (
	"archive/tar"
	"compress/gzip"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

func main() {
	goBin := flag.String("go-bin", "", "path to pinned SDK bin/go")
	outPath := flag.String("out", "", "output binary path")
	progsDir := flag.String("progs-dir", "", "path to pkg/dyninst/testprogs/progs")
	prog := flag.String("prog", "", "program subdirectory name")
	goarch := flag.String("goarch", "", "target GOARCH (amd64 or arm64)")
	modcacheTar := flag.String("gomodcache-tar", "", "optional path to gomodcache.tar.gz")
	flag.Parse()

	if *goBin == "" || *outPath == "" || *progsDir == "" || *prog == "" || *goarch == "" {
		fmt.Fprintln(os.Stderr, "build_testprog: -go-bin, -out, -progs-dir, -prog, and -goarch are required")
		os.Exit(2)
	}

	if err := run(*goBin, *outPath, *progsDir, *prog, *goarch, *modcacheTar); err != nil {
		fmt.Fprintf(os.Stderr, "build_testprog: %v\n", err)
		os.Exit(1)
	}
}

func run(goBin, outPath, progsDir, prog, goarch, modcacheTar string) error {
	absGoBin, err := filepath.Abs(goBin)
	if err != nil {
		return err
	}
	absOut, err := filepath.Abs(outPath)
	if err != nil {
		return err
	}
	absProgsDir, err := filepath.Abs(progsDir)
	if err != nil {
		return err
	}
	absGoroot := filepath.Dir(filepath.Dir(absGoBin))

	workDir, err := os.MkdirTemp("", "dyninst-testprog-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(workDir)

	gocache := filepath.Join(workDir, "gocache")
	gomodcache := filepath.Join(workDir, "gomodcache")
	gopath := filepath.Join(workDir, "gopath")
	home := filepath.Join(workDir, "home")
	tmpdir := filepath.Join(workDir, "tmp")
	for _, dir := range []string{gocache, gomodcache, gopath, home, tmpdir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}

	if modcacheTar != "" {
		if err := extractTarGz(modcacheTar, gomodcache); err != nil {
			return fmt.Errorf("extract %s: %w", modcacheTar, err)
		}
	}

	overlay, err := sdkOverlay(absGoroot, workDir)
	if err != nil {
		return fmt.Errorf("create SDK overlay: %w", err)
	}

	cmd := exec.Command(
		absGoBin,
		"build",
		"-C", absProgsDir,
		"-o", absOut,
		"-trimpath",
		"-overlay", overlay,
		"-buildvcs=false",
		"-mod=readonly",
		"-tags", "test,bpf",
		"-ldflags=-extldflags '-static'",
		"./"+prog,
	)
	cmd.Env = []string{
		"GOROOT=" + absGoroot,
		"GOCACHE=" + gocache,
		"GOMODCACHE=" + gomodcache,
		"GOPATH=" + gopath,
		"HOME=" + home,
		"TMPDIR=" + tmpdir,
		"CGO_ENABLED=0",
		"GOOS=linux",
		"GOARCH=" + goarch,
		"GOTOOLCHAIN=local",
		"GOWORK=off",
		"GOPROXY=off",
	}
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// sdkOverlay maps SDK source files to themselves. The Go overlay filesystem
// stats through symlinks, unlike the older go:embed loader: this lets SDKs such
// as Go 1.23 read embedded stdlib data staged as Bazel sandbox symlinks, without
// changing compiler bytes or escaping the declared sandbox inputs.
func sdkOverlay(goroot, workDir string) (string, error) {
	replacements := make(map[string]string)
	if err := filepath.WalkDir(filepath.Join(goroot, "src"), func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() {
			replacements[path] = path
		}
		return nil
	}); err != nil {
		return "", err
	}
	data, err := json.Marshal(struct{ Replace map[string]string }{Replace: replacements})
	if err != nil {
		return "", err
	}
	path := filepath.Join(workDir, "sdk-overlay.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return "", err
	}
	return path, nil
}

func extractTarGz(archivePath, destDir string) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer f.Close()

	gr, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gr.Close()

	tr := tar.NewReader(gr)
	cleanDest := filepath.Clean(destDir)
	prefix := cleanDest + string(filepath.Separator)

	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}

		target := filepath.Join(cleanDest, filepath.FromSlash(hdr.Name))
		if target != cleanDest && !strings.HasPrefix(target, prefix) {
			return fmt.Errorf("illegal archive path %q", hdr.Name)
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeSymlink:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			if err := os.Symlink(hdr.Linkname, target); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := writeExtractedFile(target, tr, os.FileMode(hdr.Mode)&0o777); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unsupported tar entry type %d for %q", hdr.Typeflag, hdr.Name)
		}
	}
}

func writeExtractedFile(path string, r io.Reader, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if mode == 0 {
		mode = 0o644
	}
	out, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, r)
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}
