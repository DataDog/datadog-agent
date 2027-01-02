// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Command test2json converts go test output to a machine-readable JSON stream
// using rules_go's bzltestutil converter so it can be built and cross-compiled
// as a normal Bazel go_binary.
package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"

	"github.com/bazelbuild/rules_go/go/tools/bzltestutil"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("test2json", flag.ContinueOnError)
	fs.SetOutput(stderr)
	flagP := fs.String("p", "", "report `pkg` as the package being tested in each event")
	flagT := fs.Bool("t", false, "include timestamps in events")
	fs.Usage = func() {
		fmt.Fprintf(stderr, "usage: test2json [-p pkg] [-t] [./pkg.test -test.v]\n")
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}

	var mode bzltestutil.Mode
	if *flagT {
		mode |= bzltestutil.Timestamp
	}
	c := bzltestutil.NewConverter(stdout, *flagP, mode)

	if fs.NArg() == 0 {
		if _, err := io.Copy(c, stdin); err != nil {
			_ = c.Close()
			fmt.Fprintf(stderr, "test2json: %v\n", err)
			return 1
		}
		if err := c.Close(); err != nil {
			fmt.Fprintf(stderr, "test2json: %v\n", err)
			return 1
		}
		return 0
	}

	cmdArgs := fs.Args()
	cmd := exec.Command(cmdArgs[0], cmdArgs[1:]...)
	w := &countWriter{w: c}
	cmd.Stdout = w
	cmd.Stderr = w

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, signalsToIgnore...)
	defer signal.Stop(sigCh)

	err := cmd.Run()
	if err != nil && w.n == 0 {
		fmt.Fprintf(c, "test2json: %v\n", err)
	}
	c.Exited(err)
	if closeErr := c.Close(); closeErr != nil {
		fmt.Fprintf(stderr, "test2json: %v\n", closeErr)
		return 1
	}
	if err != nil {
		return 1
	}
	return 0
}

type countWriter struct {
	n int64
	w io.Writer
}

func (w *countWriter) Write(b []byte) (int, error) {
	w.n += int64(len(b))
	return w.w.Write(b)
}
