// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package compliance

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestCRIRuntimeFromEndpoint(t *testing.T) {
	tests := []struct {
		endpoint string
		want     string
	}{
		{"unix:///run/containerd/containerd.sock", "containerd"},
		{"unix:///var/run/dockershim.sock", "docker"},
		{"unix:///run/cri-dockerd.sock", "docker"},
		{"unix:///var/run/docker.sock", "docker"},
		{"unix:///var/run/crio/crio.sock", "crio"},
		{"", ""},
		{"unix:///foo/bar.sock", ""},
		{"UNIX:///RUN/CONTAINERD/CONTAINERD.SOCK", "containerd"},
	}
	for _, tt := range tests {
		t.Run(tt.endpoint, func(t *testing.T) {
			if got := criRuntimeFromEndpoint(tt.endpoint); got != tt.want {
				t.Errorf("criRuntimeFromEndpoint(%q) = %q, want %q", tt.endpoint, got, tt.want)
			}
		})
	}
}

func TestReadCRIEndpointFromConfig(t *testing.T) {
	dir := t.TempDir()
	config := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(config, []byte("containerRuntimeEndpoint: unix:///run/containerd/containerd.sock\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o644); err != nil {
		t.Fatal(err)
	}

	if got := readCRIEndpointFromConfig(config); got != "unix:///run/containerd/containerd.sock" {
		t.Errorf("readCRIEndpointFromConfig(config) = %q", got)
	}
	done := make(chan string, 1)
	go func() { done <- readCRIEndpointFromConfig(fifo) }()
	select {
	case got := <-done:
		if got != "" {
			t.Errorf("readCRIEndpointFromConfig(fifo) = %q, want empty", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("readCRIEndpointFromConfig(fifo) did not return")
	}
}
