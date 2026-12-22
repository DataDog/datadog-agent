// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package main

import (
	"debug/elf"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "elfrpath: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 4 && args[0] == "rewrite-file" {
		return rewriteFile(args[1], args[2], args[3])
	}
	if len(args) == 4 && args[0] == "rewrite-tree" {
		return rewriteTree(args[1], args[2], args[3])
	}
	if len(args) == 3 && !strings.HasPrefix(args[0], "-") && !strings.HasPrefix(args[1], "-") && !strings.HasPrefix(args[2], "-") {
		if fi, err := os.Stat(args[0]); err == nil && fi.IsDir() {
			return rewriteTree(args[0], args[1], args[2])
		}
		return rewriteFile(args[0], args[1], args[2])
	}

	var printRpath, printNeeded bool
	var outputPath string
	var opts patchOptions
	var files []string
	for i := 0; i < len(args); i++ {
		name, val, hasEq := strings.Cut(args[i], "=")
		switch name {
		case "--print-rpath":
			printRpath = true
		case "--print-needed":
			printNeeded = true
		case "--force-rpath":
			opts.forceRpath = true
		case "--set-rpath", "--add-needed", "--set-soname", "--output":
			if !hasEq {
				if i+1 >= len(args) {
					return fmt.Errorf("missing value for %s", name)
				}
				i++
				val = args[i]
			}
			v := val
			switch name {
			case "--set-rpath":
				opts.setRpath = &v
			case "--add-needed":
				opts.addNeeded = append(opts.addNeeded, v)
			case "--set-soname":
				opts.setSoname = &v
			case "--output":
				outputPath = v
			}
		default:
			if strings.HasPrefix(args[i], "-") {
				return fmt.Errorf("unknown flag: %s", args[i])
			}
			files = append(files, args[i])
		}
	}

	if len(files) != 1 {
		return fmt.Errorf("expected exactly 1 ELF file, got %d", len(files))
	}
	if printRpath || printNeeded {
		return printInfo(files[0], printRpath, printNeeded)
	}
	if opts.setRpath == nil && len(opts.addNeeded) == 0 && opts.setSoname == nil {
		return fmt.Errorf("no operation specified")
	}
	data, err := os.ReadFile(files[0])
	if err != nil {
		return err
	}
	fi, err := os.Stat(files[0])
	if err != nil {
		return err
	}
	out, err := patchELF(data, opts)
	if err != nil {
		return err
	}
	if outputPath == "" {
		outputPath = files[0]
	}
	return writeFileAtomic(outputPath, out, fi.Mode().Perm())
}

func printInfo(path string, rpath, needed bool) error {
	f, err := elf.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	if rpath {
		if vals, _ := f.DynString(elf.DT_RUNPATH); len(vals) > 0 {
			fmt.Println(vals[0])
		} else if vals, _ := f.DynString(elf.DT_RPATH); len(vals) > 0 {
			fmt.Println(vals[0])
		}
	}
	if needed {
		vals, err := f.DynString(elf.DT_NEEDED)
		if err != nil {
			return err
		}
		for _, v := range vals {
			fmt.Println(v)
		}
	}
	return nil
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) (err error) {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".elfrpath-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() {
		if err != nil {
			os.Remove(tmpName)
		}
	}()
	if _, err = tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	if err = os.Chmod(tmpName, perm); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}
