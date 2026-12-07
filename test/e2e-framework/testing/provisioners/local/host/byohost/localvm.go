// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package byohost

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/fakeintake"
	oscomp "github.com/DataDog/datadog-agent/test/e2e-framework/components/os"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners"
	sshutils "github.com/DataDog/datadog-agent/test/e2e-framework/testing/utils/ssh"
	fakeintakeversion "github.com/DataDog/datadog-agent/test/fakeintake/version"
)

// localVMFakeIntakeContainer names the fakeintake Docker container started on a LOCAL_VM host, so
// a leftover from a previous, aborted run can be removed before starting a fresh one. Suites that
// share a host never run concurrently, so they share the name.
const localVMFakeIntakeContainer = "e2e-fakeintake"

// brewEnv puts Homebrew's tools (docker, colima) on PATH for a non-login ssh command. Homebrew
// lives in /opt/homebrew on Apple Silicon and /usr/local on Intel.
const brewEnv = `eval "$( (/opt/homebrew/bin/brew shellenv || /usr/local/bin/brew shellenv) 2>/dev/null)"; `

// LocalVMOption configures LocalVMProvisioner.
type LocalVMOption func(*localVMParams)

type localVMParams struct {
	remoteConfig   bool
	descriptorName string
	descriptor     oscomp.Descriptor
	sshPort        int
	// bridgedFakeintake runs the fakeintake on the host running the test instead of on the VM.
	bridgedFakeintake bool
}

// WithRemoteConfig starts the fakeintake with Remote Config enabled, signed with the same fixed
// key every other provisioner's fakeintake uses (fakeintake.DefaultRCSigningKeySeed). The Agent's
// remote_configuration roots are computed from that seed at install time, before the container
// starts, so the TUF root has to match deterministically: without the pinned key the container
// generates a random one, and every Remote Config refresh fails with "tuf: valid signatures did
// not meet threshold".
func WithRemoteConfig() LocalVMOption {
	return func(p *localVMParams) { p.remoteConfig = true }
}

// WithDescriptorName names the host descriptor file written in the test's temporary directory.
func WithDescriptorName(name string) LocalVMOption {
	return func(p *localVMParams) { p.descriptorName = name }
}

// WithDescriptor describes the host: OS family/flavor/version and architecture. Defaults to a
// macOS host, with the architecture from LOCAL_ARCH (arm64 when unset).
func WithDescriptor(d oscomp.Descriptor) LocalVMOption {
	return func(p *localVMParams) { p.descriptor = d }
}

// WithSSHPort overrides the host's SSH port: LOCAL_PORT when set, 22 otherwise.
func WithSSHPort(port int) LocalVMOption {
	return func(p *localVMParams) { p.sshPort = port }
}

// WithLocalBridgedFakeintake runs the fakeintake on the host running the test instead of on the
// VM, for NATed hosts and hosts without Docker.
func WithLocalBridgedFakeintake() LocalVMOption {
	return func(p *localVMParams) { p.bridgedFakeintake = true }
}

// LocalVMProvisioner returns a provisioner for the pre-existing host named by the LOCAL_VM
// environment variable (a local machine or another box reachable over SSH), with a fakeintake
// started on it, or nil, false when LOCAL_VM is unset. No Pulumi and no cloud provider are
// involved. LOCAL_ARCH (default arm64, the default descriptor's architecture), LOCAL_USER
// (default $USER) and LOCAL_PORT (default 22) describe the host; the SSH key comes from
// E2E_LOCAL_PRIVATE_KEY_PATH, else the local ssh-agent.
func LocalVMProvisioner(t *testing.T, opts ...LocalVMOption) (provisioners.Provisioner, bool) {
	t.Helper()

	localVM := os.Getenv("LOCAL_VM")
	if localVM == "" {
		return nil, false
	}
	params := localVMParams{
		descriptorName: "byo-host.json",
		sshPort:        envIntDefault("LOCAL_PORT", 22),
	}
	for _, opt := range opts {
		opt(&params)
	}
	if params.descriptor.Flavor == oscomp.Unknown && params.descriptor.Family() == oscomp.UnknownFamily {
		arch := os.Getenv("LOCAL_ARCH")
		if arch == "" {
			arch = "arm64"
		}
		params.descriptor = oscomp.NewDescriptorWithArch(oscomp.MacosOS, "sonoma", oscomp.ArchitectureFromString(arch))
	}

	user := os.Getenv("LOCAL_USER")
	if user == "" {
		user = os.Getenv("USER")
	}
	vm := remoteVM{addr: localVM, port: params.sshPort, user: user}

	var fi fakeintakeStarter = fakeintakeOnVM{}
	if params.bridgedFakeintake {
		fi = fakeintakeBridged{}
	}
	fiHost, fiPort := fi.start(t, vm, params.remoteConfig)

	descriptorPath := filepath.Join(t.TempDir(), params.descriptorName)
	require.NoError(t, WriteHostDescriptorWithFakeIntake(descriptorPath, vm.addr, vm.port, vm.user, params.descriptor, fiHost, fiPort))
	return provisioners.NewStaticStackProvisioner[environments.Host]("", descriptorPath), true
}

func envIntDefault(name string, def int) int {
	if v := os.Getenv(name); v != "" {
		if i, err := strconv.Atoi(v); err == nil {
			return i
		}
	}
	return def
}

// remoteVM is the BYO host.
type remoteVM struct {
	addr string
	port int
	user string
}

// fakeintakeStarter starts the fakeintake, reachable identically from the test host and the VM.
type fakeintakeStarter interface {
	start(t *testing.T, vm remoteVM, remoteConfig bool) (string, uint32)
}

// fakeintakeOnVM runs the fakeintake as a Docker container on the VM.
type fakeintakeOnVM struct{}

func (fakeintakeOnVM) start(t *testing.T, vm remoteVM, remoteConfig bool) (string, uint32) {
	t.Helper()

	client := vm.sshClient(t)
	run := func(cmd string) string {
		out, err := sshutils.SshRunCommand(client, brewEnv+cmd, io.Discard)
		require.NoError(t, err, cmd)
		return string(out)
	}

	// best-effort: a container from an aborted run may still be around
	_, _ = sshutils.SshRunCommand(client, brewEnv+"docker rm -f "+localVMFakeIntakeContainer, io.Discard)

	args := "-d --name " + localVMFakeIntakeContainer + " -p 0:80 public.ecr.aws/datadog/fakeintake:" + fakeintakeversion.Tag
	if remoteConfig {
		args += " --remoteconfig --rc-key-data=" + fakeintake.DefaultRCSigningKeySeed
	}
	run("docker run " + args)

	portOut := run("docker port " + localVMFakeIntakeContainer + " 80/tcp")
	idx := strings.LastIndex(strings.TrimSpace(portOut), ":")
	require.NotEqual(t, -1, idx, "unexpected `docker port` output: %q", portOut)
	port, err := strconv.ParseUint(portOut[idx+1:], 10, 32)
	require.NoError(t, err, "parsing fakeintake port from %q", portOut)
	return vm.addr, uint32(port)
}

// fakeintakeBridged runs the fakeintake binary on the host running the test and forwards it to
// the VM's loopback over SSH, same port on both sides: one URL for the test and the agent.
type fakeintakeBridged struct{}

func (fakeintakeBridged) start(t *testing.T, vm remoteVM, remoteConfig bool) (string, uint32) {
	t.Helper()

	args := []string{"--port", "0"}
	if remoteConfig {
		args = append(args, "--remoteconfig", "--rc-key-data="+fakeintake.DefaultRCSigningKeySeed)
	}
	fi := exec.Command(buildFakeintake(t), args...)
	fiStderr, err := fi.StderrPipe()
	require.NoError(t, err)
	require.NoError(t, fi.Start(), "starting fakeintake")
	t.Cleanup(func() { _ = fi.Process.Kill() })

	fiPort := urlPort(t, waitForLine(t, fiStderr, "Fake intake running at "))

	// same port on the VM: the reverse forward's listener binds 127.0.0.1:fiPort there
	client := vm.sshClient(t)
	listener, err := client.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", fiPort))
	require.NoError(t, err, "requesting the fakeintake remote forward on the VM")
	t.Cleanup(func() { _ = listener.Close(); _ = client.Close() })

	go bridgeListener(listener, fiPort)
	return "127.0.0.1", fiPort
}

// bridgeListener bridges connections accepted on the remote forward to the fakeintake.
func bridgeListener(listener net.Listener, port uint32) {
	for {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		go func(conn net.Conn) {
			defer conn.Close()
			local, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
			if err != nil {
				return
			}
			defer local.Close()
			done := make(chan struct{}, 2)
			go func() { io.Copy(local, conn); done <- struct{}{} }()
			go func() { io.Copy(conn, local); done <- struct{}{} }()
			<-done
		}(conn)
	}
}

func (vm remoteVM) sshClient(t *testing.T) *gossh.Client {
	t.Helper()

	client, err := sshutils.SshConnectToInstance(vm.addr, strconv.Itoa(vm.port), vm.user)
	require.NoError(t, err, "connecting to the LOCAL_VM host")
	return client
}

// buildFakeintake builds the fakeintake server binary from the repository's copy.
func buildFakeintake(t *testing.T) string {
	t.Helper()

	repoRoot, err := findRepoRoot()
	require.NoError(t, err)
	bin := filepath.Join(t.TempDir(), "fakeintake-server")
	build := exec.Command("go", "build", "-o", bin, "./cmd/server")
	build.Dir = filepath.Join(repoRoot, "test", "fakeintake")
	out, err := build.CombinedOutput()
	require.NoError(t, err, "building fakeintake: %s", out)
	return bin
}

// findRepoRoot walks up from the working directory to the repository root.
func findRepoRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "test", "fakeintake", "cmd", "server")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("could not find the repository root from %s", dir)
		}
		dir = parent
	}
}

// waitForLine returns the part of the first log line carrying the given prefix.
func waitForLine(t *testing.T, r io.Reader, prefix string) string {
	t.Helper()

	scanner := bufio.NewScanner(r)
	found := make(chan string, 1)
	go func() {
		for scanner.Scan() {
			if line, ok := strings.CutPrefix(scanner.Text(), prefix); ok {
				found <- line
				return
			}
		}
	}()
	select {
	case line := <-found:
		return line
	case <-time.After(30 * time.Second):
		t.Fatalf("fakeintake did not report its URL within 30s")
		return ""
	}
}

func urlPort(t *testing.T, rawURL string) uint32 {
	t.Helper()

	u, err := url.Parse(rawURL)
	require.NoError(t, err, "parsing %q", rawURL)
	port, err := strconv.ParseUint(u.Port(), 10, 32)
	require.NoError(t, err, "parsing the port of %q", rawURL)
	return uint32(port)
}
