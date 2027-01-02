// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Command go_e2e runs a Go test binary like `go tool test2json -p <package> -t`, masking API and
// APP keys in its output:
//
//	go_e2e -p <package> <test binary> [<args>...]
package main

import (
	"bufio"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"strings"
	"syscall"

	"github.com/bazelbuild/rules_go/go/tools/bzltestutil"
)

// keys matches API and APP keys, of 32 and 40 hexadecimal digits.
var keys = regexp.MustCompile(`\b(?:[a-fA-F0-9]{32}|[a-fA-F0-9]{40})\b`)

func main() {
	pkg := flag.String("p", "", "package reported in the events")
	flag.Parse()
	if flag.NArg() == 0 {
		fmt.Fprintln(os.Stderr, "usage: go_e2e -p <package> <test binary> [<args>...]")
		os.Exit(2)
	}
	converter := bzltestutil.NewConverter(os.Stdout, *pkg, bzltestutil.Timestamp)
	cmd := exec.Command(flag.Arg(0), append(flag.Args()[1:], "-test.v=test2json")...)
	output, err := cmd.StdoutPipe()
	if err != nil {
		fail(err)
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		fail(err)
	}

	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	go func() {
		for sig := range signals {
			_ = cmd.Process.Signal(sig)
		}
	}()

	copied := scrub(output, converter) // before cmd.Wait, which closes the pipe
	waitErr := cmd.Wait()
	if waitErr != nil && !copied {
		fmt.Fprintf(converter, "go_e2e: %v\n", waitErr) // as test2json does
	}
	converter.Exited(waitErr)
	if err := converter.Close(); err != nil {
		fail(err)
	}
	if waitErr != nil {
		os.Exit(1) // as test2json does
	}
}

// scrub copies in to out, masking keys line by line, and returns whether it copied anything.
func scrub(in io.Reader, out io.Writer) bool {
	copied := false
	reader := bufio.NewReader(in) // unlike bufio.Scanner, not limited in line length
	for {
		line, err := reader.ReadString('\n')
		if line != "" {
			copied = true
			line = keys.ReplaceAllStringFunc(line, func(k string) string {
				return strings.Repeat("*", len(k)-5) + k[len(k)-5:] // keeping the last 5 characters
			})
			if _, err := io.WriteString(out, line); err != nil {
				fail(err)
			}
		}
		if err != nil {
			return copied
		}
	}
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "go_e2e:", err)
	os.Exit(1)
}
