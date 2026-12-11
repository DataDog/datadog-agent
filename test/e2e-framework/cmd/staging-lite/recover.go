// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"
	"github.com/pulumi/pulumi/sdk/v3/go/auto"
	"github.com/pulumi/pulumi/sdk/v3/go/auto/optrefresh"
	"github.com/pulumi/pulumi/sdk/v3/go/common/apitype"

	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/utils/infra"
)

// Recovery of a stack whose VM is gone.
//
// test-infra-cleaner deletes idle instances of the agent-sandbox account, and an environment left alone
// for a weekend is one. Its Pulumi state still holds the remote commands that ran on the VM, with the VM's
// private IP, which AWS gives to someone else's instance soon after. Replacing or destroying those commands
// runs their delete scripts (e.g. `kind delete cluster`) over SSH against that address. So when the VM is
// gone, its remote commands are dropped from the state first, as their effects died with the VM, and a
// refresh then drops the VM itself.

func cmdRecover(args []string) error {
	fs := flag.NewFlagSet("recover", flag.ContinueOnError)
	var c commonFlags
	c.register(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := setPulumiPassphrase(); err != nil {
		return err
	}
	repaired, err := forgetDeadVM(context.Background(), c.name)
	if err != nil {
		return err
	}
	return report(map[string]any{"step": "recover", "environment": c.name, "repaired": repaired})
}

// forgetDeadVM removes from the state of the environment's stack, if its VM is gone, the remote commands
// that ran on it and what depends on them (e.g. the Kubernetes resources of the kind cluster), and returns
// whether it did. Only the environment's own stack is ever repaired.
func forgetDeadVM(ctx context.Context, name string) (bool, error) {
	stack, err := infra.SelectStack(ctx, name)
	if auto.IsSelectStack404Error(err) {
		return false, nil
	} else if err != nil {
		return false, fmt.Errorf("opening the stack of %s: %w", name, err)
	}
	exported, err := exportEncrypted(ctx, stack)
	if err != nil {
		return false, err
	}
	var deployment map[string]any
	if err := json.Unmarshal(exported.Deployment, &deployment); err != nil {
		return false, err
	}
	resources := objects(deployment["resources"])
	pending := objects(deployment["pending_operations"])

	var instances []string
	locations := map[arnLocation]bool{}
	remote := map[string]bool{}
	for _, r := range resources {
		typ, _ := r["type"].(string)
		if id, _ := r["id"].(string); typ == "aws:ec2/instance:Instance" && id != "" {
			instances = append(instances, id)
			outputs, _ := r["outputs"].(map[string]any)
			locations[parseARN(str(outputs["arn"]))] = true
		}
		if strings.HasPrefix(typ, "command:remote:") {
			remote[str(r["urn"])] = true
		}
	}
	for _, op := range pending {
		res, _ := op["resource"].(map[string]any)
		if strings.HasPrefix(str(res["type"]), "command:remote:") {
			remote[str(res["urn"])] = true
		}
	}
	if len(remote) == 0 {
		return false, nil
	}
	alive, err := aliveInstances(ctx, instances, locations)
	if err != nil {
		return false, err
	}
	fmt.Fprintf(os.Stderr, "recover: %s: %d resources, instances %v (alive: %v), %d remote commands\n", stack.Name(), len(resources), instances, alive, len(remote))
	// Remote commands without a live instance are orphans too, e.g. after a destroy that failed halfway.
	if len(instances) > 0 && len(alive) == len(instances) {
		return false, nil
	}

	fmt.Fprintf(os.Stderr, "The VM of %s is gone (test-infra-cleaner deletes idle instances): dropping its remote commands from the state, so that nothing runs against its old IP, now someone else's.\n", stack.Name())
	dropped := dependents(resources, remote)
	deployment["resources"] = keep(resources, func(r map[string]any) bool { return !dropped[str(r["urn"])] })
	deployment["pending_operations"] = keep(pending, func(op map[string]any) bool {
		res, _ := op["resource"].(map[string]any)
		return !dropped[str(res["urn"])]
	})
	repairedJSON, err := json.Marshal(deployment)
	if err != nil {
		return false, err
	}
	if err := importEncrypted(ctx, stack, apitype.UntypedDeployment{Version: exported.Version, Deployment: repairedJSON}); err != nil {
		return false, err
	}
	// Drops the instance and whatever else the cleaner took; the other resources stay to be updated or destroyed.
	// Without the history's secrets, which the SDK reads after a refresh and would put in an error.
	if _, err := stack.Refresh(ctx, optrefresh.ClearPendingCreates(), optrefresh.ShowSecrets(false)); err != nil {
		return false, fmt.Errorf("refreshing the state of %s: %w", stack.Name(), err)
	}
	fmt.Fprintf(os.Stderr, "Dropped %d remote commands and %d resources depending on them; the next `up` recreates the VM and the kind cluster.\n", len(remote), len(dropped)-len(remote))
	return true, nil
}

// aliveInstances returns the instances that still run. It fails when it can't tell, e.g. on expired
// credentials, or when the instances (at locations, from their ARNs) aren't all in one account and region
// the credentials can look in, where every instance would look gone: only a VM confirmed gone is repaired.
func aliveInstances(ctx context.Context, ids []string, locations map[arnLocation]bool) ([]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	location, err := singleLocation(locations)
	if err != nil {
		return nil, err
	}
	cfg, err := awsConfig(ctx, agentSandboxProfile)
	if err != nil {
		return nil, err
	}
	cfg.Region = location.region
	identity, err := sts.NewFromConfig(cfg).GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		return nil, fmt.Errorf("checking the AWS account of the credentials, so the state is left as is: %w", err)
	}
	if account := aws.ToString(identity.Account); account != location.account {
		return nil, fmt.Errorf("the AWS credentials are of the account %s, not of the VM's (%s): set AWS_PROFILE to the profile Pulumi used, or unset it; the state is left as is", account, location.account)
	}
	client := ec2.NewFromConfig(cfg)
	var alive []string
	for _, id := range ids {
		out, err := client.DescribeInstances(ctx, &ec2.DescribeInstancesInput{InstanceIds: []string{id}})
		var apiErr smithy.APIError
		if errors.As(err, &apiErr) && apiErr.ErrorCode() == "InvalidInstanceID.NotFound" {
			continue
		} else if err != nil {
			return nil, fmt.Errorf("checking whether the VM %s still exists, so the state is left as is: %w", id, err)
		}
		for _, r := range out.Reservations {
			for _, i := range r.Instances {
				if state := string(i.State.Name); state != "" && state != "terminated" && state != "shutting-down" && aws.ToString(i.InstanceId) == id {
					alive = append(alive, id)
				}
			}
		}
	}
	return alive, nil
}

// arnLocation is the account and region of a resource.
type arnLocation struct{ account, region string }

// parseARN returns the location in an ARN (arn:partition:service:region:account:resource), empty if it
// isn't one.
func parseARN(arn string) arnLocation {
	if parts := strings.SplitN(arn, ":", 6); len(parts) == 6 && parts[0] == "arn" {
		return arnLocation{account: parts[4], region: parts[3]}
	}
	return arnLocation{}
}

// singleLocation returns the one account and region of every instance, or an error when there are several,
// or an instance without them.
func singleLocation(locations map[arnLocation]bool) (arnLocation, error) {
	if len(locations) == 1 {
		for l := range locations {
			if l.account != "" && l.region != "" {
				return l, nil
			}
		}
	}
	var all []string
	for l := range locations {
		all = append(all, l.account+"/"+l.region)
	}
	slices.Sort(all)
	return arnLocation{}, fmt.Errorf("can't tell where to look for the VMs, from the ARNs in the state (%v): the state is left as is", all)
}

// exportEncrypted exports the state of stack with its secrets encrypted, unlike stack.Export, which passes
// --show-secrets to pulumi: the state is only edited, so no decrypted secret ever reaches an error or a file.
func exportEncrypted(ctx context.Context, stack auto.Stack) (apitype.UntypedDeployment, error) {
	var state apitype.UntypedDeployment
	stdout, err := runPulumi(ctx, stack, nil, "stack", "export", "--stack", stack.Name())
	if err != nil {
		return state, fmt.Errorf("exporting the state of %s: %w", stack.Name(), err)
	}
	if err := json.Unmarshal([]byte(stdout), &state); err != nil {
		return state, fmt.Errorf("decoding the state of %s: %w", stack.Name(), err)
	}
	return state, nil
}

// importEncrypted imports state into stack through stdin, unlike stack.Import, which writes it to a
// temporary file.
func importEncrypted(ctx context.Context, stack auto.Stack, state apitype.UntypedDeployment) error {
	b, err := json.Marshal(state)
	if err != nil {
		return err
	}
	if _, err := runPulumi(ctx, stack, bytes.NewReader(b), "stack", "import", "--stack", stack.Name()); err != nil {
		return fmt.Errorf("importing the repaired state of %s: %w", stack.Name(), err)
	}
	return nil
}

// runPulumi runs the pulumi CLI in the stack's workspace, with the environment the workspace gives its own
// commands, and returns its stdout. The error carries stderr only, as stdout can be the state.
func runPulumi(ctx context.Context, stack auto.Stack, stdin io.Reader, args ...string) (string, error) {
	ws, ok := stack.Workspace().(*auto.LocalWorkspace)
	if !ok {
		return "", fmt.Errorf("unexpected Pulumi workspace %T", stack.Workspace())
	}
	var env []string
	if home := ws.PulumiHome(); home != "" {
		env = append(env, "PULUMI_HOME="+home)
	}
	for k, v := range ws.GetEnvVars() {
		env = append(env, k+"="+v)
	}
	stdout, stderr, code, err := ws.PulumiCommand().Run(ctx, ws.WorkDir(), stdin, nil, nil, env, args...)
	if err != nil {
		return "", fmt.Errorf("pulumi %s exited with %d: %w: %.500s", strings.Join(args, " "), code, err, strings.TrimSpace(stderr))
	}
	return stdout, nil
}

// dependents returns the URNs of roots and of every resource that depends on them: a dependency, a
// property dependency, its parent or its provider. Removing a resource without them would leave a state
// Pulumi rejects.
func dependents(resources []map[string]any, roots map[string]bool) map[string]bool {
	dropped := map[string]bool{}
	for urn := range roots {
		dropped[urn] = true
	}
	for changed := true; changed; {
		changed = false
		for _, r := range resources {
			urn := str(r["urn"])
			if dropped[urn] {
				continue
			}
			refs := stringList(r["dependencies"])
			if props, ok := r["propertyDependencies"].(map[string]any); ok {
				for _, deps := range props {
					refs = append(refs, stringList(deps)...)
				}
			}
			if parent := str(r["parent"]); parent != "" {
				refs = append(refs, parent)
			}
			if provider := str(r["provider"]); provider != "" {
				// A provider reference is "<provider URN>::<provider ID>".
				if i := strings.LastIndex(provider, "::"); i >= 0 {
					provider = provider[:i]
				}
				refs = append(refs, provider)
			}
			for _, ref := range refs {
				if dropped[ref] {
					dropped[urn] = true
					changed = true
					break
				}
			}
		}
	}
	return dropped
}

func objects(v any) []map[string]any {
	list, _ := v.([]any)
	out := make([]map[string]any, 0, len(list))
	for _, item := range list {
		if m, ok := item.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

func stringList(v any) []string {
	list, _ := v.([]any)
	out := make([]string, 0, len(list))
	for _, item := range list {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

func keep(items []map[string]any, f func(map[string]any) bool) []any {
	out := make([]any, 0, len(items))
	for _, item := range items {
		if f(item) {
			out = append(out, item)
		}
	}
	return out
}
