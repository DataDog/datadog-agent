// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build unix

package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestSigquitWrapperHelper(t *testing.T) {
	if os.Getenv("TEST2JSON_SIGQUIT_WRAPPER") == "" {
		return
	}
	os.Exit(run(
		[]string{"-p", "example/sigquit", os.Args[0], "-test.run=^TestSigquitChildHelper$"},
		strings.NewReader(""),
		os.Stdout,
		os.Stderr,
	))
}

func TestSigquitChildHelper(t *testing.T) {
	if os.Getenv("TEST2JSON_SIGQUIT_CHILD") == "" {
		return
	}
	parentPID := os.Getppid()
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGTERM)
	defer signal.Stop(ch)
	_, _ = os.Stdout.WriteString("READY\n")

	// Self-terminate if the wrapper exits early (preventing an orphaned child
	// after wrapper.Wait() reaps the wrapper) or after a bounded safety timeout.
	// SIGQUIT remains unhandled so the Go runtime dumps stacks and exits.
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	deadline := time.NewTimer(15 * time.Second)
	defer deadline.Stop()
	for {
		select {
		case <-ch:
			return
		case <-deadline.C:
			return
		case <-ticker.C:
			if os.Getppid() != parentPID {
				return
			}
		}
	}
}

func TestCommandModeIgnoresSigquit(t *testing.T) {
	wrapper := exec.Command(os.Args[0], "-test.run=^TestSigquitWrapperHelper$")
	wrapper.Env = append(os.Environ(), "TEST2JSON_SIGQUIT_WRAPPER=1", "TEST2JSON_SIGQUIT_CHILD=1")
	wrapper.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	stdoutPipe, err := wrapper.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe failed: %v", err)
	}
	var stderr bytes.Buffer
	wrapper.Stderr = &stderr

	if err := wrapper.Start(); err != nil {
		t.Fatalf("failed to start wrapper helper: %v", err)
	}

	pgid := wrapper.Process.Pid
	var (
		mu       sync.Mutex
		reaping  bool
		timedOut bool
		reapOnce sync.Once
		waitErr  error
	)
	killGroup := func() {
		mu.Lock()
		defer mu.Unlock()
		if !reaping {
			_ = syscall.Kill(-pgid, syscall.SIGKILL)
		}
	}
	watchdog := time.AfterFunc(10*time.Second, func() {
		mu.Lock()
		defer mu.Unlock()
		if !reaping {
			timedOut = true
			_ = syscall.Kill(-pgid, syscall.SIGKILL)
		}
	})
	reap := func() error {
		reapOnce.Do(func() {
			watchdog.Stop()
			mu.Lock()
			reaping = true
			mu.Unlock()
			waitErr = wrapper.Wait()
		})
		return waitErr
	}
	defer func() {
		killGroup()
		_ = reap()
	}()

	var events []testEvent
	sentQuit := false
	scanner := bufio.NewScanner(stdoutPipe)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			continue
		}
		var e testEvent
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("failed to decode JSON line %q: %v", line, err)
		}
		events = append(events, e)
		if !sentQuit && e.Action == "output" && strings.Contains(e.Output, "READY") {
			sentQuit = true
			if err := syscall.Kill(-pgid, syscall.SIGQUIT); err != nil {
				t.Fatalf("failed to send SIGQUIT to process group: %v", err)
			}
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("error reading wrapper stdout: %v", err)
	}

	waitErr = reap()
	mu.Lock()
	didTimeout := timedOut
	mu.Unlock()
	if didTimeout {
		t.Fatalf("timed out waiting for wrapper process group to exit after SIGQUIT (sentQuit=%v, stderr=%q, events=%+v)", sentQuit, stderr.String(), events)
	}
	if !sentQuit {
		t.Fatalf("wrapper never emitted READY output before exiting (waitErr=%v, stderr=%q, events=%+v)", waitErr, stderr.String(), events)
	}
	var exitErr *exec.ExitError
	if !errors.As(waitErr, &exitErr) || exitErr.ExitCode() != 1 {
		t.Fatalf("expected wrapper to exit with code 1 (not killed by SIGQUIT), got waitErr=%v (stderr=%q)", waitErr, stderr.String())
	}
	if stderr.Len() != 0 {
		t.Fatalf("expected empty wrapper stderr, got %q", stderr.String())
	}

	var sawReady, sawSigquitDump, sawFailPkg bool
	for _, e := range events {
		if e.Package != "example/sigquit" {
			t.Errorf("expected package example/sigquit, got %q", e.Package)
		}
		if e.Action == "output" && strings.Contains(e.Output, "READY") {
			sawReady = true
		}
		if e.Action == "output" && strings.Contains(e.Output, "SIGQUIT:") {
			sawSigquitDump = true
		}
		if e.Action == "fail" && e.Test == "" {
			sawFailPkg = true
		}
	}
	if !sawReady || !sawSigquitDump || !sawFailPkg {
		t.Fatalf(
			"missing expected events (ready=%v sigquitDump=%v failPkg=%v) in %+v",
			sawReady, sawSigquitDump, sawFailPkg, events,
		)
	}
}
