// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package localinfra holds the helpers shared by the Pulumi-free local
// drivers: the local docker fakeintake and the routable-IP resolution.
package localinfra

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"github.com/DataDog/datadog-agent/test/e2e-framework/common/fakeintakeconfig"
)


// fakeintakeImageRef resolves the same pinned image and override as the
// cloud fixtures (see test/e2e-framework/AGENTS.md, "Fakeintake image
// version"). The runner parameter store cannot be used here — it links
// Pulumi, and the core CLI must stay Pulumi-free — so the override is read
// from the same E2E_ variable the store would resolve it from.
func fakeintakeImageRef() string {
	return fakeintakeconfig.ImageURL("public.ecr.aws/datadog/fakeintake", os.Getenv("E2E_FAKEINTAKE_IMAGE_OVERRIDE"))
}

// FakeintakeContainer returns the deterministic container name for env's
// local fakeintake, so teardown never needs bookkeeping: if a start
// half-failed, `stop` can still name and remove what may exist.
func FakeintakeContainer(env string) string { return env + "-fakeintake" }

// RunFakeintake starts the local fakeintake docker container and returns the
// published host port. Docker picks the port (a pre-picked free port has a
// bind race between the check and the run), and the container binds every
// interface: pods must reach the fakeintake through the host IP, so binding
// loopback only would hide it from the cluster.
func RunFakeintake(container string) (int, error) {
	cmd := exec.Command("docker", "run", "-d", "--name", container,
		"-p", "80",
		fakeintakeImageRef(),
		"--remoteconfig=true",
		"--rc-key-data="+fakeintakeconfig.DefaultRCSigningKeySeed,
	)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return 0, fmt.Errorf("starting fakeintake: %w", err)
	}
	portOut, err := exec.Command("docker", "port", container, "80").Output()
	if err != nil {
		return 0, fmt.Errorf("reading the fakeintake's published port: %w", err)
	}
	port, err := parsePublishedPort(string(portOut))
	if err != nil {
		return 0, fmt.Errorf("reading the fakeintake's published port (%q): %w", strings.TrimSpace(string(portOut)), err)
	}
	return port, nil
}

// parsePublishedPort reads `docker port <container> 80` output, e.g.
// "80/tcp -> 0.0.0.0:32768" or "80/tcp -> [::]:32768" (one line per bound
// address; the first with a host port wins).
func parsePublishedPort(out string) (int, error) {
	for _, line := range strings.Split(out, "\n") {
		_, host, found := strings.Cut(line, "->")
		if !found {
			continue
		}
		host = strings.TrimSpace(host)
		i := strings.LastIndex(host, ":")
		if i < 0 {
			continue
		}
		if p, err := strconv.Atoi(host[i+1:]); err == nil && p > 0 {
			return p, nil
		}
	}
	return 0, errors.New("no published host port")
}

// StopFakeintake removes the local fakeintake container (no error when absent).
func StopFakeintake(container string) error {
	_ = exec.Command("docker", "rm", "-f", container).Run()
	return nil
}

// OutboundIP returns an IP routable from containers on this host (the
// "UDP dial" trick used by the e2e-framework local fakeintake component).
func OutboundIP() (net.IP, error) {
	conn, err := net.Dial("udp", "8.8.8.8:80")
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	return conn.LocalAddr().(*net.UDPAddr).IP, nil
}
