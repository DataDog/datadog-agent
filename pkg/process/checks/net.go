// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package checks

import (
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/DataDog/datadog-agent/pkg/util/cloudproviders/network"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// RetryGetNetworkID attempts to fetch the network_id maxRetries times before failing
// as the endpoint is sometimes unavailable during host startup
func RetryGetNetworkID(sysProbeClient *http.Client) (string, error) {
	const maxRetries = 4
	var err error
	var networkID string
	for attempt := 1; attempt <= maxRetries; attempt++ {
		networkID, err = getNetworkID(sysProbeClient)
		if err == nil {
			return networkID, nil
		}
		if errors.Is(err, network.ErrCloudProviderUnsupported) {
			// the host's cloud provider is known and doesn't support network ID
			// resolution: retrying won't produce a different result
			return "", err
		}
		log.Debugf(
			"failed to fetch network ID (attempt %d/%d): %s",
			attempt,
			maxRetries,
			err,
		)
		if attempt < maxRetries {
			time.Sleep(time.Duration(250*attempt) * time.Millisecond)
		}
	}
	return "", fmt.Errorf("failed to get network ID after %d attempts: %w", maxRetries, err)
}
