// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package byohost

import (
	"bufio"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/fakeintake"
	oscomp "github.com/DataDog/datadog-agent/test/e2e-framework/components/os"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner/parameters"
	fakeintakeversion "github.com/DataDog/datadog-agent/test/fakeintake/version"
)

// localVMFakeIntakeContainer names the fakeintake Docker container started on a LOCAL_VM host, so
// a leftover from a previous, aborted run can be removed before starting a fresh one. Suites that
// share a host never run concurrently, so they share the name.
const localVMFakeIntakeContainer = "e2e-fakeintake"

// brewEnv puts Homebrew's tools (docker, colima) on PATH for a non-login ssh command. Homebrew
// lives in /opt/homebrew on Apple Silicon and /usr/local on Intel.
const brewEnv = `eval "$( (/opt/homebrew/bin/brew shellenv || /usr/local/bin/brew shellenv) 2>/dev/null)"; `

// LocalVM is the environment LocalVMProvisioner sets up on a LOCAL_VM host.
type LocalVM struct {
	// Provisioner runs the suite against the host: a StaticStackProvisioner reading the
	// descriptor LocalVMProvisioner writes.
	Provisioner provisioners.Provisioner

	// FakeIntakeURL is where the test reaches fakeintake from where the test runs.
	FakeIntakeURL string

	// AgentDDURL is what the agent's dd_url on the host must be set to: the fakeintake as
	// reachable from the host itself. Differs from FakeIntakeURL with WithLocalBridgedFakeintake
	// (e.g. NATed hosts, where the agent reaches fakeintake through an ssh remote forward).
	AgentDDURL string
}

// LocalVMOption configures LocalVMProvisioner.
type LocalVMOption func(*localVMParams)

type localVMParams struct {
	remoteConfig   bool
	descriptorName string
	descriptor     oscomp.Descriptor
	sshPort        int
	// bridgedFakeintake runs fakeintake on the host running the test (a bare process) and
	// reaches it from the VM through an ssh remote forward, instead of a container on the VM.
	// Needed for VMs whose ports are not directly reachable (e.g. NATed hosts), and for hosts
	// without Docker.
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

// WithLocalBridgedFakeintake runs fakeintake as a bare process on the host running the test and
// forwards it to the VM over SSH, instead of a container on the VM (the default). Use it for
// hosts whose ports are not directly reachable (NATed hosts) or without Docker.
func WithLocalBridgedFakeintake() LocalVMOption {
	return func(p *localVMParams) { p.bridgedFakeintake = true }
}

// LocalVMProvisioner returns an environment for the pre-existing host named by the LOCAL_VM
// environment variable (a local machine or another box reachable over SSH), or LocalVM{}, false
// when LOCAL_VM is unset. No Pulumi and no cloud provider are involved.
//
// LOCAL_USER (default $USER) and LOCAL_PORT (default 22) describe the host. The SSH key is read
// from the local_private_key_path param (e.g. E2E_LOCAL_PRIVATE_KEY_PATH), falling back to the
// local ssh-agent for both the test's own SSH connections and the commands LocalVMProvisioner
// runs.
//
// The fakeintake is a container on the VM by default; WithLocalBridgedFakeintake runs it on the
// host running the test instead.
func LocalVMProvisioner(t *testing.T, opts ...LocalVMOption) (LocalVM, bool) {
	t.Helper()

	localVM := os.Getenv("LOCAL_VM")
	if localVM == "" {
		return LocalVM{}, false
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

	var fakeIntakeHost string
	var fakeIntakePort uint32
	agentDDURL := ""
	if params.bridgedFakeintake {
		fakeIntakeHost, fakeIntakePort, agentDDURL = startBridgedFakeIntake(t, user, localVM, params.sshPort, params.remoteConfig)
	} else {
		fakeIntakePort = startLocalVMFakeIntake(t, user, localVM, params.remoteConfig)
		fakeIntakeHost = localVM
		agentDDURL = fmt.Sprintf("http://%s:%d", fakeIntakeHost, fakeIntakePort)
	}

	descriptorPath := filepath.Join(t.TempDir(), params.descriptorName)
	require.NoError(t, WriteHostDescriptorWithFakeIntake(descriptorPath, localVM, params.sshPort, user, params.descriptor, fakeIntakeHost, fakeIntakePort))
	return LocalVM{
		Provisioner:   provisioners.NewStaticStackProvisioner[environments.Host]("", descriptorPath),
		FakeIntakeURL: fmt.Sprintf("http://%s:%d", fakeIntakeHost, fakeIntakePort),
		AgentDDURL:    agentDDURL,
	}, true
}

func envIntDefault(name string, def int) int {
	if v := os.Getenv(name); v != "" {
		if i, err := strconv.Atoi(v); err == nil {
			return i
		}
	}
	return def
}

// localVMSSHArgs returns the ssh flags that reach a LOCAL_VM host non-interactively. The identity
// file is the one the framework's own SSH client reads for a local host
// (local_private_key_path, e.g. E2E_LOCAL_PRIVATE_KEY_PATH), else E2E_AWS_PRIVATE_KEY_PATH. The
// framework falls back to the ssh-agent when neither is set, so the key also has to be loaded
// there. IdentitiesOnly stops ssh from first offering every key the agent holds and being
// disconnected once sshd's MaxAuthTries is reached.
func localVMSSHArgs(t *testing.T) []string {
	t.Helper()

	keyPath, err := runner.GetProfile().ParamStore().GetWithDefault(parameters.LocalPrivateKeyPath, "")
	require.NoError(t, err, "reading the local host's private key path")
	if keyPath == "" {
		keyPath = os.Getenv("E2E_AWS_PRIVATE_KEY_PATH")
	}
	if keyPath == "" {
		return nil
	}
	return []string{"-i", keyPath, "-o", "IdentitiesOnly=yes"}
}

// startLocalVMFakeIntake starts a fakeintake container on the LOCAL_VM host at addr over SSH and
// returns the host port it published. It registers a t.Cleanup that removes the container.
func startLocalVMFakeIntake(t *testing.T, user, addr string, remoteConfig bool) uint32 {
	t.Helper()

	sshTarget := user + "@" + addr
	sshArgs := localVMSSHArgs(t)
	sshCommand := func(remoteCmd string) *exec.Cmd {
		return exec.Command("ssh", append(append([]string{}, sshArgs...), sshTarget, brewEnv+remoteCmd)...)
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

var (
	fakeintakeBinOnce sync.Once
	fakeintakeBinPath string
	fakeintakeBinErr  error
)

// fakeintakeBinary returns a fakeintake server binary for the host running the test:
// E2E_FAKEINTAKE_BIN when set, else a `go build` of test/fakeintake/cmd/server, built once per
// process. Only used with WithLocalBridgedFakeintake.
func fakeintakeBinary(t *testing.T) string {
	t.Helper()

	fakeintakeBinOnce.Do(func() {
		fakeintakeBinPath = os.Getenv("E2E_FAKEINTAKE_BIN")
		if fakeintakeBinPath != "" {
			return
		}
		repoRoot, err := findRepoRoot()
		if err != nil {
			fakeintakeBinErr = err
			return
		}
		fakeintakeBinPath = filepath.Join(os.TempDir(), "byohost-fakeintake-server")
		cmd := exec.Command("go", "build", "-o", fakeintakeBinPath, "./cmd/server")
		cmd.Dir = filepath.Join(repoRoot, "test", "fakeintake")
		if out, err := cmd.CombinedOutput(); err != nil {
			fakeintakeBinErr = fmt.Errorf("building fakeintake server: %w: %s", err, out)
		}
	})
	require.NoError(t, fakeintakeBinErr)
	require.NotEmpty(t, fakeintakeBinPath, "no fakeintake binary (set E2E_FAKEINTAKE_BIN)")
	_, err := os.Stat(fakeintakeBinPath)
	require.NoError(t, err, "fakeintake binary %s", fakeintakeBinPath)
	return fakeintakeBinPath
}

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

// allocatedPortRe matches the ssh client's report of an ephemeral remote-forward port, e.g.
// "Allocated port 41653 for remote forward to 127.0.0.1:38859".
var allocatedPortRe = regexp.MustCompile(`Allocated port (\d+) for remote forward`)

// fakeintakeRunningRe matches the server's startup line, whose URL carries the port it actually
// bound with --port 0, e.g. "🏃 Fake intake running at http://127.0.0.1:39111".
var fakeintakeRunningRe = regexp.MustCompile(`Fake intake running at (\S+)`)

// startBridgedFakeIntake runs the fakeintake server as a bare process on the host running the
// test (a random port, so concurrent suites and leftovers cannot conflict), and forwards it to
// 127.0.0.1 on the VM through an ssh remote forward (also a random port). It returns the
// fakeintake address as reachable from the test, its port, and the dd_url the agent on the VM
// must be configured with. Everything is torn down through t.Cleanup.
func startBridgedFakeIntake(t *testing.T, user, addr string, sshPort int, remoteConfig bool) (string, uint32, string) {
	t.Helper()

	args := []string{"--port", "0"}
	if remoteConfig {
		args = append(args, "--rc-key-data="+fakeintake.DefaultRCSigningKeySeed)
	}
	fiCmd := exec.Command(fakeintakeBinary(t), args...)
	stderr, err := fiCmd.StderrPipe()
	require.NoError(t, err)
	require.NoError(t, fiCmd.Start(), "starting fakeintake server")
	t.Cleanup(func() { _ = fiCmd.Process.Kill() })

	fiPort := waitFakeintakePort(t, stderr)
	require.True(t, isReachable(t, fmt.Sprintf("http://127.0.0.1:%d", fiPort)), "fakeintake not reachable on 127.0.0.1:%d", fiPort)

	// ssh -N -R 0:...: the sshd on the VM picks a free port and the client reports it.
	sshArgs := append(append([]string{}, localVMSSHArgs(t)...),
		"-N", "-o", "ExitOnForwardFailure=yes",
		"-p", strconv.Itoa(sshPort),
		"-R", fmt.Sprintf("0:127.0.0.1:%d", fiPort),
		user+"@"+addr)
	tunnel := exec.Command("ssh", sshArgs...)
	tunnelStderr, err := tunnel.StderrPipe()
	require.NoError(t, err)
	require.NoError(t, tunnel.Start(), "starting the ssh remote forward")
	t.Cleanup(func() { _ = tunnel.Process.Kill() })

	remotePort := waitForMatch(t, tunnelStderr, allocatedPortRe, 30*time.Second, "ssh did not report the allocated remote-forward port")[1]
	ddURL := fmt.Sprintf("http://127.0.0.1:%s", remotePort)

	// fail fast when the forward does not pass traffic
	sshCheck := exec.Command("ssh", append(append([]string{}, localVMSSHArgs(t)...), "-p", strconv.Itoa(sshPort), user+"@"+addr, "curl -s -o /dev/null --max-time 5 "+ddURL)...)
	if out, err := sshCheck.CombinedOutput(); err != nil {
		require.NoError(t, err, "the ssh remote forward does not pass traffic to the fakeintake at %s: %s", ddURL, out)
	}

	return "127.0.0.1", fiPort, ddURL
}

// waitFakeintakePort reads the server's startup line to learn the port it bound with --port 0.
// Only the port is used: the server binds 0.0.0.0 and the logged URL reports [::], while the
// bridged path always talks to it on 127.0.0.1.
func waitFakeintakePort(t *testing.T, stderr io.Reader) uint32 {
	t.Helper()

	match := waitForMatch(t, stderr, fakeintakeRunningRe, 30*time.Second, "fakeintake server did not report its URL")
	u, err := url.Parse(match[1])
	require.NoError(t, err, "parsing the fakeintake URL")
	port, err := strconv.ParseUint(u.Port(), 10, 32)
	require.NoError(t, err, "parsing the fakeintake port from %q", match[1])
	return uint32(port)
}

func waitForMatch(t *testing.T, r io.Reader, re *regexp.Regexp, timeout time.Duration, msg string) []string {
	t.Helper()

	matches := make(chan []string, 1)
	go func() {
		scanner := bufio.NewScanner(r)
		for scanner.Scan() {
			if m := re.FindStringSubmatch(scanner.Text()); m != nil {
				matches <- m
				return
			}
		}
	}()
	select {
	case m := <-matches:
		return m
	case <-time.After(timeout):
		t.Fatalf("%s within %s", msg, timeout)
		return nil
	}
}

// isReachable reports whether the fakeintake answers at url.
func isReachable(t *testing.T, url string) bool {
	t.Helper()

	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get(url + "/fakeintake/payloads?endpoint=/api/v2/series")
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}
