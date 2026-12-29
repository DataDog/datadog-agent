// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package byohost

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	dockerclient "github.com/moby/moby/client"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/test/e2e-framework/components"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/fakeintake"
	oscomp "github.com/DataDog/datadog-agent/test/e2e-framework/components/os"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner/parameters"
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
// started on it, or false when LOCAL_VM is unset. No Pulumi and no cloud provider are
// involved. LOCAL_ARCH (default arm64), LOCAL_USER (default $USER) and LOCAL_PORT (default 22)
// describe the host; with the default fakeintake, Docker must already be installed and running
// there, e.g. through colima.
func LocalVMProvisioner(t *testing.T, opts ...LocalVMOption) (provisioners.Provisioner, bool) {
	t.Helper()

	localVM := os.Getenv("LOCAL_VM")
	if localVM == "" {
		return nil, false
	}
	params := localVMParams{descriptorName: "macos-byo-host.json", sshPort: envIntDefault("LOCAL_PORT", 22)}
	for _, opt := range opts {
		opt(&params)
	}

	user := os.Getenv("LOCAL_USER")
	if user == "" {
		user = os.Getenv("USER")
	}

	descriptor := params.descriptor
	if descriptor.Flavor == oscomp.Unknown {
		arch := os.Getenv("LOCAL_ARCH")
		if arch == "" {
			arch = "arm64"
		}
		// MacosOS is the only macOS Flavor value; the actual OS version is carried by the descriptor's
		// Version string, and "sonoma" is the only one with a descriptor entry today
		// (components/os/macos_descriptors.go).
		descriptor = oscomp.NewDescriptorWithArch(oscomp.MacosOS, "sonoma", oscomp.ArchitectureFromString(arch))
	}

	var fakeIntakeHost string
	var fakeIntakePort uint32
	if params.bridgedFakeintake {
		fakeIntakeHost, fakeIntakePort = startBridgedFakeIntake(t, user, localVM, params.sshPort, params.remoteConfig)
	} else {
		fakeIntakePort = startLocalVMFakeIntake(t, user, localVM, params.sshPort, params.remoteConfig)
		fakeIntakeHost = localVM
	}

	descriptorPath := filepath.Join(t.TempDir(), params.descriptorName)
	require.NoError(t, WriteHostDescriptorWithFakeIntake(descriptorPath, localVM, params.sshPort, user, descriptor, fakeIntakeHost, fakeIntakePort))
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

// startBridgedFakeIntake runs the fakeintake in a container on the host running the test and
// forwards it to the VM's loopback over SSH, same port on both sides: one URL for the test and
// the agent. For NATed hosts and hosts without Docker. The host running the test needs a Docker
// daemon, but not the docker CLI.
func startBridgedFakeIntake(t *testing.T, user, addr string, port int, remoteConfig bool) (string, uint32) {
	t.Helper()

	// created first, so that its cleanup, closing it, runs after the container removals below
	docker := newLocalDockerClient(t)
	fiPort := startLocalFakeintakeContainer(t, docker, remoteConfig)

	// same port on the VM: the reverse forward binds 127.0.0.1:fiPort there
	client, err := sshutils.SshConnectToInstance(addr, strconv.Itoa(port), user)
	require.NoError(t, err, "connecting to the LOCAL_VM host")
	// closed here when the forward request fails, and again by the cleanup below at teardown
	t.Cleanup(func() { _ = client.Close() })

	listener, err := client.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", fiPort))
	require.NoError(t, err, "requesting the fakeintake remote forward on the VM")
	bridges := &sync.WaitGroup{}
	// remove the container first: it unblocks the bridges still relaying its connections.
	// The removal and closes repeat the cleanups above: they are idempotent.
	t.Cleanup(func() {
		_ = removeLocalFakeintakeContainer(docker)
		_ = listener.Close()
		_ = client.Close()
		bridges.Wait()
	})

	bridges.Go(func() { bridgeListener(t, listener, fiPort, bridges) })
	return "127.0.0.1", fiPort
}

// localFakeintakeContainer names the fakeintake container started on the host running the test,
// so a leftover from a previous, aborted run can be removed before starting a fresh one.
const localFakeintakeContainer = "e2e-fakeintake-local"

// localFakeintakeImage is the fakeintake image started on the host running the test.
var localFakeintakeImage = "public.ecr.aws/datadog/fakeintake:" + fakeintakeversion.Tag

// newLocalDockerClient returns a client for the Docker daemon of the host running the test,
// configured from the environment like the docker CLI: DOCKER_HOST (the local socket when unset,
// the docker-in-docker daemon in CI), DOCKER_TLS_VERIFY, DOCKER_CERT_PATH and DOCKER_API_VERSION.
// The API version is negotiated with the daemon unless DOCKER_API_VERSION pins it. Talking to the
// daemon's API spares the docker CLI, which the CI image running the AIX suites does not ship.
// It registers a t.Cleanup that closes the client.
func newLocalDockerClient(t *testing.T) *dockerclient.Client {
	t.Helper()

	docker, err := dockerclient.New(dockerclient.FromEnv)
	require.NoError(t, err, "creating the Docker client")
	t.Cleanup(func() { _ = docker.Close() })
	return docker
}

// startLocalFakeintakeContainer starts the fakeintake container on the host running the test,
// on a random port, and returns that port. It registers a t.Cleanup that removes the container.
func startLocalFakeintakeContainer(t *testing.T, docker *dockerclient.Client, remoteConfig bool) uint32 {
	t.Helper()
	ctx := t.Context()

	// best-effort: a container from a previous, aborted run may still be around
	_ = removeLocalFakeintakeContainer(docker)

	var cmd []string
	if remoteConfig {
		cmd = []string{"--remoteconfig", "--rc-key-data=" + fakeintake.DefaultRCSigningKeySeed}
	}
	fiPort := network.MustParsePort("80/tcp")
	createOpts := dockerclient.ContainerCreateOptions{
		Name: localFakeintakeContainer,
		Config: &container.Config{
			Image:        localFakeintakeImage,
			Cmd:          cmd,
			ExposedPorts: network.PortSet{fiPort: {}},
		},
		// `-p 0:80`: published on every address, on a port the daemon picks
		HostConfig: &container.HostConfig{
			PortBindings: network.PortMap{fiPort: {{HostPort: "0"}}},
		},
	}
	created, err := docker.ContainerCreate(ctx, createOpts)
	if cerrdefs.IsNotFound(err) {
		// like `docker run`: pull the image when the daemon does not have it, then create again
		require.NoError(t, pullImage(ctx, docker, localFakeintakeImage), "pulling the fakeintake image %s", localFakeintakeImage)
		created, err = docker.ContainerCreate(ctx, createOpts)
	}
	require.NoError(t, err, "creating the fakeintake container")
	t.Cleanup(func() { _ = removeLocalFakeintakeContainer(docker) })

	_, err = docker.ContainerStart(ctx, created.ID, dockerclient.ContainerStartOptions{})
	require.NoError(t, err, "starting the fakeintake container")

	inspect, err := docker.ContainerInspect(ctx, created.ID, dockerclient.ContainerInspectOptions{})
	require.NoError(t, err, "resolving the fakeintake port")
	require.NotNil(t, inspect.Container.NetworkSettings, "resolving the fakeintake port: no network settings")
	// one binding per address family (0.0.0.0, ::), all carrying the same port
	bindings := inspect.Container.NetworkSettings.Ports[fiPort]
	idx := slices.IndexFunc(bindings, func(b network.PortBinding) bool { return b.HostPort != "" })
	require.NotEqual(t, -1, idx, "fakeintake port %s is not published: %v", fiPort, bindings)
	port, err := strconv.ParseUint(bindings[idx].HostPort, 10, 32)
	require.NoError(t, err, "parsing fakeintake port from %q", bindings[idx].HostPort)
	return uint32(port)
}

// pullImage pulls image into the Docker daemon. It waits for the pull to complete, draining the
// progress stream, and returns the error the daemon reported in that stream, if any.
func pullImage(ctx context.Context, docker *dockerclient.Client, image string) error {
	pull, err := docker.ImagePull(ctx, image, dockerclient.ImagePullOptions{})
	if err != nil {
		return err
	}
	return pull.Wait(ctx)
}

// removeLocalFakeintakeContainer force-removes the fakeintake container, like `docker rm -f`: a
// missing container is not an error. It doesn't use the test's context, canceled before cleanups.
func removeLocalFakeintakeContainer(docker *dockerclient.Client) error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	_, err := docker.ContainerRemove(ctx, localFakeintakeContainer, dockerclient.ContainerRemoveOptions{Force: true})
	if err != nil && !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("removing the fakeintake container: %w", err)
	}
	return nil
}

// bridgeListener bridges connections accepted on the remote forward to the fakeintake.
// bridges tracks the bridge goroutines so the cleanup can wait for them: t.Log panics when
// called after the test completed.
func bridgeListener(t testing.TB, listener net.Listener, port uint32, bridges *sync.WaitGroup) {
	for {
		conn, err := listener.Accept()
		if err != nil {
			// ErrClosed or EOF is the teardown closing the forward
			if !errors.Is(err, net.ErrClosed) && !errors.Is(err, io.EOF) {
				t.Logf("byohost: accepting on the fakeintake forward: %v", err)
			}
			return
		}
		bridges.Go(func() {
			defer conn.Close()
			local, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
			if err != nil {
				t.Logf("byohost: dialing the fakeintake: %v", err)
				return
			}
			defer local.Close()
			relay := func(from, to net.Conn) {
				// io.Copy swallows the EOF ending a direction; ErrClosed is the teardown closing
				// the connections under us, not a relay failure
				if _, err := io.Copy(to, from); err != nil && !errors.Is(err, net.ErrClosed) {
					t.Logf("byohost: relaying %s -> %s: %v", from.RemoteAddr(), to.RemoteAddr(), err)
				}
			}
			relays := &sync.WaitGroup{}
			relays.Go(func() { relay(conn, local) })
			relays.Go(func() { relay(local, conn) })
			relays.Wait()
		})
	}
}

// localVMSSHArgs returns the ssh flags that reach a LOCAL_VM host non-interactively. The identity
// file is the one the framework's own SSH client reads for a local host (local_private_key_path,
// from the config file), else E2E_LOCAL_PRIVATE_KEY_PATH or E2E_AWS_PRIVATE_KEY_PATH. The
// framework does not read either variable for a local host: it falls back to ssh-agent, so the
// key also has to be loaded there. IdentitiesOnly stops ssh from first offering every key the
// agent holds and being disconnected once sshd's MaxAuthTries is reached.
func localVMSSHArgs(t *testing.T) []string {
	t.Helper()

	keyPath, err := runner.GetProfile().ParamStore().GetWithDefault(parameters.StoreKey(components.CloudProviderLocal+parameters.PrivateKeyPathSuffix), "")
	require.NoError(t, err, "reading the local host's private key path")
	for _, env := range []string{"E2E_LOCAL_PRIVATE_KEY_PATH", "E2E_AWS_PRIVATE_KEY_PATH"} {
		if keyPath != "" {
			break
		}
		keyPath = os.Getenv(env)
	}
	if keyPath == "" {
		return nil
	}
	return []string{"-i", keyPath, "-o", "IdentitiesOnly=yes"}
}

// startLocalVMFakeIntake starts a fakeintake container on the LOCAL_VM host at addr over SSH and
// returns the host port it published. It registers a t.Cleanup that removes the container.
func startLocalVMFakeIntake(t *testing.T, user, addr string, sshPort int, remoteConfig bool) uint32 {
	t.Helper()

	sshTarget := user + "@" + addr
	sshArgs := localVMSSHArgs(t)
	sshCommand := func(remoteCmd string) *exec.Cmd {
		return exec.Command("ssh", append(append([]string{}, sshArgs...), "-p", strconv.Itoa(sshPort), sshTarget, brewEnv+remoteCmd)...)
	}

	// Best-effort: a container from a previous, aborted run may still be around.
	_ = sshCommand("docker rm -f " + localVMFakeIntakeContainer).Run()

	runArgs := "docker run -d --name " + localVMFakeIntakeContainer + " -p 0:80 public.ecr.aws/datadog/fakeintake:" + fakeintakeversion.Tag
	if remoteConfig {
		runArgs += " --remoteconfig --rc-key-data=" + fakeintake.DefaultRCSigningKeySeed
	}
	out, err := sshCommand(runArgs).CombinedOutput()
	require.NoError(t, err, "starting fakeintake container on %s: %s", addr, out)
	t.Cleanup(func() {
		_ = sshCommand("docker rm -f " + localVMFakeIntakeContainer).Run()
	})

	portOut, err := sshCommand("docker port " + localVMFakeIntakeContainer + " 80/tcp").Output()
	require.NoError(t, err, "resolving fakeintake port on %s", addr)
	portStr := strings.TrimSpace(string(portOut))
	idx := strings.LastIndex(portStr, ":")
	require.NotEqual(t, -1, idx, "unexpected `docker port` output: %q", portStr)
	port, err := strconv.ParseUint(portStr[idx+1:], 10, 32)
	require.NoError(t, err, "parsing fakeintake port from %q", portStr)
	return uint32(port)
}
