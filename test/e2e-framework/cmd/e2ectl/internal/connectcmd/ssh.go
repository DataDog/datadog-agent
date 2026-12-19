// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package connectcmd

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/DataDog/datadog-agent/test/e2e-framework/cmd/e2ectl/internal/envstore"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioner"
)

// hostResource mirrors the remoteHost snapshot resource: the JSON shape the
// framework's host components export (address, port, username). It is defined
// here rather than importing the component, so the core CLI stays
// Pulumi-free.
type hostResource struct {
	Address  string `json:"address"`
	Port     int    `json:"port"`
	Username string `json:"username"`
}

// sshPrivateKeyPathMeta is the snapshot metadata key the Pulumi executor
// writes the host's private key path under (resolved from the runner profile
// at provision time — the profile store links Pulumi, so the core reads the
// resolved value instead of resolving it again).
const sshPrivateKeyPathMeta = "_sshPrivateKeyPath"

// Host bases (ec2-host) get a managed entry in ~/.ssh/config.d/e2ectl,
// included from ~/.ssh/config, so `ssh <env>` works after a one-time setup.
// Each environment owns exactly one marked block; re-running connect
// replaces that block in place and never touches others.
const (
	sshIncludeLine = "Include ~/.ssh/config.d/*"
	sshManagedFile = "e2ectl"
)

// readHost loads the connection facts of a host environment from its
// snapshot. The returned key path is empty when the profile stored none.
func readHost(entry envstore.Entry) (host hostResource, keyPath string, err error) {
	if err := provisioner.ReadSnapshotResource(entry.SnapshotPath(), "remoteHost", &host); err != nil {
		return hostResource{}, "", fmt.Errorf("reading the host snapshot: %w", err)
	}
	found, err := provisioner.ReadSnapshotMeta(entry.SnapshotPath(), sshPrivateKeyPathMeta, &keyPath)
	if err != nil {
		return host, "", err
	}
	if !found {
		keyPath = ""
	}
	return host, keyPath, nil
}

// connectHost configures shell access to a host environment.
func connectHost(entry envstore.Entry, printOnly bool) error {
	host, keyPath, err := readHost(entry)
	if err != nil {
		return err
	}
	if keyPath == "" {
		fmt.Println("warning: no private key path was recorded for this environment (the runner profile had none at provision time)")
		fmt.Printf("connect once with:\n  ssh -p %d %s@%s\n", host.Port, host.Username, host.Address)
		fmt.Printf("(run dda inv e2e.setup or set the key path in ~/.test_infra_config.yaml, then re-provision to record it)\n")
		return nil
	}
	return writeSSHConfig(entry.Name, host, keyPath, printOnly)
}

// sshHostBlock renders the managed config entry for one environment.
func sshHostBlock(env string, host hostResource, keyPath string) string {
	return fmt.Sprintf(`# e2ectl:%s begin
Host %s
    HostName %s
    Port %d
    User %s
    IdentityFile %s
    IdentitiesOnly yes
    StrictHostKeyChecking accept-new
# e2ectl:%s end`, env, env, host.Address, host.Port, host.Username, keyPath, env)
}

// sshMarkers returns the begin/end markers of env's managed block.
func sshMarkers(env string) (begin, end string) {
	return "# e2ectl:" + env + " begin", "# e2ectl:" + env + " end"
}

// upsertSSHBlock replaces env's managed block in content in place, or appends
// the block when absent. Other content is never rewritten.
func upsertSSHBlock(content, env, block string) (string, error) {
	begin, end := sshMarkers(env)
	start := strings.Index(content, begin)
	if start < 0 {
		sep := ""
		if content != "" && !strings.HasSuffix(content, "\n") {
			sep = "\n"
		}
		return content + sep + block + "\n", nil
	}
	rel := strings.Index(content[start:], end)
	if rel < 0 {
		return "", fmt.Errorf("the managed ssh entry for %q has no end marker; fix %s by hand and re-run connect", env, sshManagedFile)
	}
	stop := start + rel + len(end)
	return content[:start] + block + content[stop:], nil
}

// ensureSSHInclude makes sure a global-scope Include covers the managed
// directory, and returns the updated content and whether it changed.
//
// ssh_config has no block end: a Host or Match line opens a section that runs
// until the next Host or Match line, so the lines before the first section
// are the only global scope. An Include inside a section does not cover other
// hosts, so it never counts here — and a new line is inserted before the
// first section, never appended after one. A narrower include
// (`~/.ssh/config.d/work/*`) does not cover `~/.ssh/config.d/e2ectl` either:
// only an argument resolving to the managed directory (with or without a
// trailing `/*` glob) counts.
func ensureSSHInclude(content string) (string, bool) {
	lines := strings.Split(content, "\n")
	covered := false
	firstSection := len(lines)
	for i, line := range lines {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		switch strings.ToLower(fields[0]) {
		case "host", "match":
			firstSection = min(firstSection, i)
		case "include":
			if i < firstSection { // global scope only
				for _, arg := range fields[1:] {
					if includeCoversManagedDir(arg) {
						covered = true
					}
				}
			}
		}
	}
	if covered {
		return content, false
	}
	sep := ""
	if content != "" && !strings.HasSuffix(content, "\n") {
		sep = "\n"
	}
	// No Host/Match section: the end of the file is still global scope.
	if firstSection == len(lines) {
		return content + sep + sshIncludeLine + "\n", true
	}
	prefix := strings.Join(lines[:firstSection], "\n")
	rest := strings.Join(lines[firstSection:], "\n")
	if prefix != "" {
		prefix += "\n"
	}
	return prefix + sshIncludeLine + "\n\n" + rest, true
}

// includeCoversManagedDir reports whether one Include argument covers the
// managed file ~/.ssh/config.d/e2ectl: the argument must resolve (with ~
// expansion) to the managed directory, optionally with a trailing /* glob.
func includeCoversManagedDir(arg string) bool {
	home, err := os.UserHomeDir()
	if err != nil {
		return false
	}
	managed := filepath.Clean(filepath.Join(home, ".ssh", "config.d"))
	if strings.HasPrefix(arg, "~/") || arg == "~" {
		arg = filepath.Join(home, strings.TrimPrefix(arg, "~"))
	}
	arg = filepath.Clean(arg)
	if strings.HasSuffix(arg, string(filepath.Separator)+"*") {
		arg = strings.TrimSuffix(arg, string(filepath.Separator)+"*")
	}
	return arg == managed
}

// writeSSHConfig writes (or prints, with printOnly) env's managed ssh entry
// and the Include line that makes ssh load it. A passphrase-protected key
// still needs a one-time `ssh-add`: an ssh config entry cannot carry a
// passphrase, and e2ectl never touches the user's ssh-agent.
func writeSSHConfig(env string, host hostResource, keyPath string, printOnly bool) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	dir := filepath.Join(home, ".ssh", "config.d")
	managed := filepath.Join(dir, sshManagedFile)
	mainConfig := filepath.Join(home, ".ssh", "config")

	content, err := readFileOrEmpty(managed)
	if err != nil {
		return err
	}
	updated, err := upsertSSHBlock(content, env, sshHostBlock(env, host, keyPath))
	if err != nil {
		return err
	}
	mainContent, err := readFileOrEmpty(mainConfig)
	if err != nil {
		return err
	}
	mainUpdated, includeAdded := ensureSSHInclude(mainContent)

	if printOnly {
		fmt.Printf("would write to %s:\n%s\n", managed, updated)
		if includeAdded {
			fmt.Printf("would append to %s:\n%s\n", mainConfig, sshIncludeLine)
		} else {
			fmt.Printf("%s already includes the managed entries\n", mainConfig)
		}
		fmt.Printf("then:\n  ssh %s\n", env)
		return nil
	}

	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(managed, []byte(updated), 0o600); err != nil {
		return err
	}
	fmt.Printf("wrote the %q ssh entry to %s\n", env, managed)
	if includeAdded {
		if err := os.MkdirAll(filepath.Dir(mainConfig), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(mainConfig, []byte(mainUpdated), 0o600); err != nil {
			return err
		}
		fmt.Printf("added %q to %s\n", sshIncludeLine, mainConfig)
	} else {
		fmt.Printf("%s already includes the managed entries\n", mainConfig)
	}
	fmt.Printf("connect with (run `ssh-add %s` once if the key is passphrase-protected):\n  ssh %s\n", keyPath, env)
	return nil
}

func readFileOrEmpty(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	return string(data), nil
}
