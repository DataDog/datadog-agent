// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Command macos-pool-release reverts and releases macOS EC2 pool leases.
// It is invoked by the `dda inv new-e2e-tests.release-macos-pool-leases` task
// so CI after_script and operators share the exact same Go implementation as
// the e2e suite teardown.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/DataDog/datadog-agent/test/e2e-framework/resources/aws/ec2/pool"
)

func main() {
	var (
		region       = flag.String("region", "us-east-1", "AWS region for the macOS pool")
		profile      = flag.String("profile", "", "AWS profile (empty uses default credential chain)")
		bucket       = flag.String("bucket", "datadog-agent-qa-e2e-pools", "S3 bucket holding macOS pool leases")
		holderPrefix = flag.String("holder-prefix", "", "Release all non-persistent in-use leases whose holder starts with this prefix")
		instanceID   = flag.String("instance-id", "", "Release a specific macOS pool instance ID")
		leaseToken   = flag.String("lease-token", "", "Lease ETag token for --instance-id (if empty, reads current token)")
		devMode      = flag.Bool("dev-mode", false, "Skip root volume revert when releasing")
		timeout      = flag.Duration("timeout", 15*time.Minute, "Overall timeout for revert and release")
	)
	flag.Parse()

	if *holderPrefix == "" && *instanceID == "" {
		fmt.Fprintln(os.Stderr, "error: either --holder-prefix or --instance-id must be set")
		os.Exit(2)
	}

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()

	if *instanceID != "" {
		token := *leaseToken
		if token == "" {
			var err error
			token, err = pool.CurrentLeaseToken(ctx, *region, *profile, *bucket, *instanceID)
			if err != nil {
				fmt.Fprintf(os.Stderr, "error reading lease token for %s: %v\n", *instanceID, err)
				os.Exit(1)
			}
		}
		if err := pool.RevertAndRelease(ctx, *region, *profile, *bucket, *instanceID, token, *devMode); err != nil {
			fmt.Fprintf(os.Stderr, "error releasing instance %s: %v\n", *instanceID, err)
			os.Exit(1)
		}
		fmt.Printf("Reverted and released macOS pool instance %s\n", *instanceID)
		return
	}

	released, err := pool.ReleaseByHolderPrefix(ctx, *region, *profile, *bucket, *holderPrefix, *devMode)
	if len(released) == 0 && err == nil {
		fmt.Printf("No active macOS pool leases matching holder prefix %q\n", *holderPrefix)
		return
	}
	for _, id := range released {
		fmt.Printf("Reverted and released macOS pool instance %s\n", id)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "error releasing macOS pool leases: %v\n", err)
		os.Exit(1)
	}
}
