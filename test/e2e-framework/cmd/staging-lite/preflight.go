// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/sts"

	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner/parameters"
)

// checkSSHKey fails fast when Pulumi couldn't open an SSH session on the VM: without a usable key, its remote
// commands retry the connection for many minutes without a word. The key is a private key file of the runner
// profile (aws.privateKeyPath), or else one of the SSH agent, e.g. 1Password's, which must hold the key of the
// profile's key pair (aws.publicKeyPath).
func checkSSHKey() error {
	store := runner.GetProfile().ParamStore()
	if privateKey, _ := store.GetWithDefault(parameters.AWSPrivateKeyPath, ""); privateKey != "" {
		if _, err := os.Stat(privateKey); err != nil {
			return fmt.Errorf("the SSH private key of the runner profile (aws.privateKeyPath in ~/.test_infra_config.yaml): %w", err)
		}
		return nil
	}
	if os.Getenv("SSH_AUTH_SOCK") == "" {
		return fmt.Errorf("no SSH key to reach the VM: SSH_AUTH_SOCK is unset and the runner profile has no aws.privateKeyPath (see `dda inv e2e.setup`)")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	listed, err := exec.CommandContext(ctx, "ssh-add", "-L").Output()
	if err != nil {
		return fmt.Errorf("the SSH agent (SSH_AUTH_SOCK) holds no key, or didn't answer: load or unlock your key, e.g. in 1Password, and retry (ssh-add -L: %w)", err)
	}
	publicKeyPath, _ := store.GetWithDefault(parameters.AWSPublicKeyPath, "")
	if publicKeyPath == "" {
		return nil
	}
	publicKey, err := os.ReadFile(publicKeyPath)
	if err != nil {
		return fmt.Errorf("the SSH public key of the runner profile (aws.publicKeyPath): %w", err)
	}
	if !agentHoldsKey(string(listed), string(publicKey)) {
		return fmt.Errorf("the SSH agent doesn't hold the key of %s, the key pair of the VM: load it, e.g. in 1Password, and retry", publicKeyPath)
	}
	return nil
}

// agentHoldsKey returns whether the keys `ssh-add -L` listed include publicKey, an OpenSSH public key
// ("<type> <base64> [comment]"), compared on its type and data.
func agentHoldsKey(listed, publicKey string) bool {
	want := strings.Fields(publicKey)
	if len(want) < 2 {
		return false
	}
	for _, line := range strings.Split(listed, "\n") {
		if got := strings.Fields(line); len(got) >= 2 && got[0] == want[0] && got[1] == want[1] {
			return true
		}
	}
	return false
}

// checkAWSCredentials fails fast when the agent-sandbox credentials Pulumi uses can't be had, e.g. once
// the SSO session expired. awsConfig resolves them as the framework does for staging-lite's stacks, which
// set no aws:profile: AWS keys or AWS_PROFILE when set, the sandbox profile otherwise. Pulumi would otherwise wait on the credential process, then retry, for many
// minutes, printing only progress dots.
func checkAWSCredentials() error {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	cfg, err := awsConfig(ctx, agentSandboxProfile)
	if err != nil {
		return err
	}
	if _, err := sts.NewFromConfig(cfg).GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{}); err != nil {
		return fmt.Errorf("no AWS credentials for agent-sandbox (profile %s): sign in again, e.g. with `aws-vault exec sso-agent-sandbox-account-admin-8h -- true`, and retry: %w", agentSandboxProfile, err)
	}
	return nil
}

// showPulumiProgress makes Pulumi print its progress, as `pulumi up` does, rather than only its errors: a
// provisioning takes minutes, and its progress tells where it is.
func showPulumiProgress() error {
	if _, ok := os.LookupEnv("E2E_PULUMI_VERBOSE_PROGRESS_STREAMS"); ok {
		return nil
	}
	return os.Setenv("E2E_PULUMI_VERBOSE_PROGRESS_STREAMS", "true")
}

// checkLocalDocker reports an actionable prerequisite error before a local build or transfer.
func checkLocalDocker() error {
	if _, err := exec.LookPath("docker"); err != nil {
		return fmt.Errorf("Docker CLI is required to build or transfer a local image; install Docker using https://docs.docker.com/engine/install/ (or https://docs.docker.com/desktop/ on macOS/Windows), start it, and retry: %w", err)
	}
	return nil
}

func runLocalImageBuild(name string, args ...string) error {
	if err := checkLocalDocker(); err != nil {
		return err
	}
	return run(name, args...)
}
