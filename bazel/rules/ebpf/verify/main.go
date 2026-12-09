// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package main validates eBPF object files for required dd_metadata sections
// and checks eBPF C sources for invalid bare `inline` usage.
package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/DataDog/datadog-agent/pkg/util/safeelf"
)

var (
	metadataRe = regexp.MustCompile(`<[^:\x00]+:[^>\x00]+>`)
	inlineRe   = regexp.MustCompile(`^[^/]*\binline\b`)
)

type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ",") }
func (s *stringList) Set(v string) error {
	*s = append(*s, v)
	return nil
}

func expandParamFiles(raw []string) ([]string, error) {
	out := make([]string, 0, len(raw))
	for _, arg := range raw {
		if !strings.HasPrefix(arg, "@") {
			out = append(out, arg)
			continue
		}
		data, err := os.ReadFile(arg[1:])
		if err != nil {
			return nil, fmt.Errorf("read params file %s: %w", arg[1:], err)
		}
		for line := range strings.SplitSeq(string(data), "\n") {
			line = strings.TrimRight(line, "\r")
			if line != "" {
				out = append(out, line)
			}
		}
	}
	return out, nil
}

func checkObjects(paths []string) error {
	var failures []string
	for _, path := range paths {
		f, err := safeelf.Open(path)
		if err != nil {
			failures = append(failures, fmt.Sprintf("- %s: failed to open ELF: %v", path, err))
			continue
		}
		sec := f.Section("dd_metadata")
		if sec == nil {
			_ = f.Close()
			failures = append(failures, fmt.Sprintf("- %s: missing dd_metadata section", path))
			continue
		}
		data, err := sec.Data()
		_ = f.Close()
		if err != nil {
			failures = append(failures, fmt.Sprintf("- %s: failed to read dd_metadata section: %v", path, err))
			continue
		}
		if !metadataRe.Match(data) {
			failures = append(failures, fmt.Sprintf("- %s: invalid dd_metadata section", path))
		}
	}
	if len(failures) > 0 {
		return fmt.Errorf(
			"%d object file(s) missing or invalid dd_metadata (include bpf_metadata.h in all eBPF programs):\n%s",
			len(failures),
			strings.Join(failures, "\n"),
		)
	}
	return nil
}

func checkInline(paths []string) error {
	var violations []string
	for _, path := range paths {
		if filepath.Base(path) == "bpf_helpers.h" {
			continue
		}
		f, err := os.Open(path)
		if err != nil {
			return fmt.Errorf("open %s: %w", path, err)
		}
		r := bufio.NewReader(f)
		lineNum := 0
		for {
			line, readErr := r.ReadString('\n')
			if readErr != nil && !errors.Is(readErr, io.EOF) {
				_ = f.Close()
				return fmt.Errorf("read %s: %w", path, readErr)
			}
			if line != "" || readErr == nil {
				lineNum++
				trimmed := strings.TrimRight(line, "\r\n")
				if inlineRe.MatchString(trimmed) {
					violations = append(violations, fmt.Sprintf("%s:%d:%s", path, lineNum, trimmed))
				}
			}
			if errors.Is(readErr, io.EOF) {
				break
			}
		}
		_ = f.Close()
	}
	if len(violations) > 0 {
		return fmt.Errorf("Use __always_inline instead of inline:\n%s", strings.Join(violations, "\n"))
	}
	return nil
}

func run(rawArgs []string) error {
	args, err := expandParamFiles(rawArgs)
	if err != nil {
		return err
	}

	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	var (
		stampPath  string
		objects    stringList
		inlineSrcs stringList
	)
	fs.StringVar(&stampPath, "stamp", "", "output stamp file path")
	fs.Var(&objects, "object", "eBPF ELF object file to check for dd_metadata")
	fs.Var(&inlineSrcs, "inline-src", "eBPF C source or header file to check for bare inline usage")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected positional arguments: %v", fs.Args())
	}
	if stampPath == "" {
		return errors.New("--stamp is required")
	}
	if len(objects) == 0 && len(inlineSrcs) == 0 {
		return errors.New("at least one --object or --inline-src is required")
	}

	var errs []error
	if len(inlineSrcs) > 0 {
		if err := checkInline(inlineSrcs); err != nil {
			errs = append(errs, err)
		}
	}
	if len(objects) > 0 {
		if err := checkObjects(objects); err != nil {
			errs = append(errs, err)
		}
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	return os.WriteFile(stampPath, nil, 0o644)
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "ebpf verify: %v\n", err)
		os.Exit(1)
	}
}
