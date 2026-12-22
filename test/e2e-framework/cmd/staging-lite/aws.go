// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials/processcreds"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
)

// The AWS profiles `dda inv e2e.setup` writes, whose credential_process runs aws-vault: the SDK gets
// credentials on demand, without an outer `aws-vault exec`.
const (
	// agentSandboxProfile is the framework's profile for the agent-sandbox account, which Pulumi uses too.
	agentSandboxProfile = "exec-sso-agent-sandbox-account-admin-8h"
	// agentQAProfile reads the agent-qa ECR, where pipelines publish their images.
	agentQAProfile = "exec-sso-agent-qa-agent-dev"
	// agentQAReadOnlyProfile is the aws-vault profile of agent-qa's read-only permission set, which reads its
	// ECR too, for those whose SSO access lacks agent-dev (403 on agentQAProfile).
	agentQAReadOnlyProfile = "sso-agent-qa-read-only"
)

// The internal ECRs an image of the agent-qa or agent-sandbox account comes from.
const (
	agentQAECR      = "669783387624.dkr.ecr.us-east-1.amazonaws.com"
	agentSandboxECR = "376334461865.dkr.ecr.us-east-1.amazonaws.com"
)

// awsConfig loads the credentials of profile, unless AWS_PROFILE or AWS keys say otherwise (see Profile in
// resources/aws/environment.go).
func awsConfig(ctx context.Context, profile string) (aws.Config, error) {
	opts := []func(*awsconfig.LoadOptions) error{awsconfig.WithRegion("us-east-1")}
	if os.Getenv("AWS_PROFILE") == "" && os.Getenv("AWS_ACCESS_KEY_ID") == "" {
		opts = append(opts, awsconfig.WithSharedConfigProfile(profile))
	}
	cfg, err := awsconfig.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return cfg, fmt.Errorf("loading the AWS credentials of %s (see `dda inv e2e.setup`): %w", profile, err)
	}
	return cfg, nil
}

// setImagePullCredentials mints a token for each internal ECR one of images comes from, and adds them to
// the runner profile's registry credentials (E2E_IMAGE_PULL_*, comma-separated lists, as
// `new-e2e-tests.run` passes them): the installers turn them into an image pull Secret, and the VM logs in
// with them to pull an --overlay-base. Credentials of other registries are kept; those of these ECRs are
// replaced, as tokens expire after 12 hours, unless a new token fails. It must run before anything reads them.
func setImagePullCredentials(ctx context.Context, images ...string) error {
	creds := pullCredentialsFromEnv()
	added := false
	for _, ecrReg := range []struct {
		registry string
		sources  []credentialSource
	}{
		{agentQAECR, []credentialSource{sharedProfile(agentQAProfile), awsVaultProfile(agentQAReadOnlyProfile)}},
		{agentSandboxECR, []credentialSource{sharedProfile(agentSandboxProfile)}},
	} {
		if !usesRegistry(images, ecrReg.registry) {
			continue
		}
		username, password, err := ecrTokenFrom(ctx, ecrReg.registry, ecrReg.sources)
		if err != nil && slices.ContainsFunc(creds, func(c pullCredential) bool { return c.registry == ecrReg.registry }) {
			fmt.Fprintf(os.Stderr, "warning: keeping the given credentials of %s, as a new token failed: %v\n", ecrReg.registry, err)
			continue
		} else if err != nil {
			return fmt.Errorf("getting a token for %s: %w", ecrReg.registry, err)
		}
		creds = slices.DeleteFunc(creds, func(c pullCredential) bool { return c.registry == ecrReg.registry })
		creds, added = append(creds, pullCredential{ecrReg.registry, username, password}), true
	}
	if !added {
		return nil
	}
	var registries, usernames, passwords []string
	for _, c := range creds {
		registries, usernames, passwords = append(registries, c.registry), append(usernames, c.username), append(passwords, c.password)
	}
	for k, v := range map[string][]string{"E2E_IMAGE_PULL_REGISTRY": registries, "E2E_IMAGE_PULL_USERNAME": usernames, "E2E_IMAGE_PULL_PASSWORD": passwords} {
		if err := os.Setenv(k, strings.Join(v, ",")); err != nil {
			return err
		}
	}
	return nil
}

type pullCredential struct{ registry, username, password string }

// pullCredentialsFromEnv returns the registry credentials of E2E_IMAGE_PULL_*, whose lists go by position.
func pullCredentialsFromEnv() []pullCredential {
	split := func(k string) []string {
		if v := os.Getenv(k); v != "" {
			return strings.Split(v, ",")
		}
		return nil
	}
	registries, usernames, passwords := split("E2E_IMAGE_PULL_REGISTRY"), split("E2E_IMAGE_PULL_USERNAME"), split("E2E_IMAGE_PULL_PASSWORD")
	var creds []pullCredential
	for i, r := range registries {
		if i < len(usernames) && i < len(passwords) {
			creds = append(creds, pullCredential{r, usernames[i], passwords[i]})
		}
	}
	return creds
}

func usesRegistry(images []string, registry string) bool {
	return slices.ContainsFunc(images, func(image string) bool { return strings.HasPrefix(image, registry+"/") })
}

// credentialSource is a way to get the AWS credentials of an account.
type credentialSource struct {
	name string
	load func(context.Context) (aws.Config, error)
}

// sharedProfile loads a profile of ~/.aws/config, whatever AWS_PROFILE says: each registry needs the
// credentials of its own account.
func sharedProfile(profile string) credentialSource {
	return credentialSource{profile, func(ctx context.Context) (aws.Config, error) {
		return awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion("us-east-1"), awsconfig.WithSharedConfigProfile(profile))
	}}
}

// awsVaultProfile gets the credentials of an aws-vault profile, which needs no `exec-` twin in ~/.aws/config.
func awsVaultProfile(profile string) credentialSource {
	return credentialSource{"aws-vault " + profile, func(ctx context.Context) (aws.Config, error) {
		provider := processcreds.NewProviderCommand(processcreds.NewCommandBuilderFunc(func(ctx context.Context) (*exec.Cmd, error) {
			return exec.CommandContext(ctx, "aws-vault", "exec", profile, "--json"), nil
		}))
		return awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion("us-east-1"), awsconfig.WithCredentialsProvider(aws.NewCredentialsCache(provider)))
	}}
}

// ecrTokenFrom returns the token of registry from the first of sources that gives one, e.g. when a
// permission set is missing from someone's SSO access.
func ecrTokenFrom(ctx context.Context, registry string, sources []credentialSource) (string, string, error) {
	var errs []error
	for _, source := range sources {
		username, password, err := ecrToken(ctx, registry, source)
		if err == nil {
			return username, password, nil
		}
		errs = append(errs, fmt.Errorf("%s: %w", source.name, err))
	}
	return "", "", fmt.Errorf("no credentials gave a token (see `dda inv e2e.setup`): %w", errors.Join(errs...))
}

// ecrToken returns the username and password of a 12-hour token of registry, minted with the credentials
// of source.
func ecrToken(ctx context.Context, registry string, source credentialSource) (string, string, error) {
	cfg, err := source.load(ctx)
	if err != nil {
		return "", "", fmt.Errorf("loading the AWS credentials: %w", err)
	}
	out, err := ecr.NewFromConfig(cfg).GetAuthorizationToken(ctx, &ecr.GetAuthorizationTokenInput{})
	if err != nil {
		return "", "", err
	}
	if len(out.AuthorizationData) == 0 {
		return "", "", fmt.Errorf("no authorization data")
	}
	data := out.AuthorizationData[0]
	if endpoint := strings.TrimPrefix(aws.ToString(data.ProxyEndpoint), "https://"); endpoint != registry {
		return "", "", fmt.Errorf("the token is for %s, not %s", endpoint, registry)
	}
	return decodeECRToken(aws.ToString(data.AuthorizationToken))
}

// decodeECRToken splits an ECR authorization token, base64 of "user:password".
func decodeECRToken(token string) (string, string, error) {
	b, err := base64.StdEncoding.DecodeString(token)
	if err != nil {
		return "", "", fmt.Errorf("decoding the ECR token: %w", err)
	}
	user, password, ok := strings.Cut(string(b), ":")
	if !ok {
		return "", "", fmt.Errorf("unexpected ECR token format")
	}
	return user, password, nil
}
