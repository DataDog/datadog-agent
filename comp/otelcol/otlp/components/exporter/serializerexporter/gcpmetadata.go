// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package serializerexporter

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// gcpMetadataBaseURL is the GCP metadata server, as used by
// cmd/serverless-init/cloudservice/cloudrun.go. It's a variable so tests can
// point it at a local server.
var gcpMetadataBaseURL = "http://metadata.google.internal/computeMetadata/v1"

// gcpMetadataRequestTimeout bounds all metadata requests together. Off GCP
// (e.g. on a Knative cluster that also sets K_SERVICE) metadata.google.internal
// doesn't resolve, so detection fails fast and falls back to the host metric.
const gcpMetadataRequestTimeout = 2 * time.Second

// gcpServerlessMetadata is the subset of the GCP metadata server this package
// needs to identify a Cloud Run instance.
type gcpServerlessMetadata struct {
	instanceID string
	projectID  string
	region     string
}

// fetchGCPServerlessMetadata retrieves the instance ID, project ID and region
// from the GCP metadata server. It returns an error unless all three are
// non-empty, so callers never build a partial identity.
func fetchGCPServerlessMetadata(ctx context.Context) (gcpServerlessMetadata, error) {
	ctx, cancel := context.WithTimeout(ctx, gcpMetadataRequestTimeout)
	defer cancel()

	instanceID, err := fetchGCPMetadataValue(ctx, "/instance/id")
	if err != nil {
		return gcpServerlessMetadata{}, err
	}
	projectID, err := fetchGCPMetadataValue(ctx, "/project/project-id")
	if err != nil {
		return gcpServerlessMetadata{}, err
	}
	// The region is returned as "projects/<project-number>/regions/<region>".
	region, err := fetchGCPMetadataValue(ctx, "/instance/region")
	if err != nil {
		return gcpServerlessMetadata{}, err
	}
	region = region[strings.LastIndex(region, "/")+1:]
	if region == "" {
		return gcpServerlessMetadata{}, errors.New("GCP metadata server returned a region without a name")
	}

	return gcpServerlessMetadata{instanceID: instanceID, projectID: projectID, region: region}, nil
}

func fetchGCPMetadataValue(ctx context.Context, path string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, gcpMetadataBaseURL+path, nil)
	if err != nil {
		return "", fmt.Errorf("failed to build GCP metadata request for %s: %w", path, err)
	}
	req.Header.Set("Metadata-Flavor", "Google")

	resp, err := metadataHTTPClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("failed to fetch GCP metadata %s: %w", path, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("GCP metadata server returned status %d for %s", resp.StatusCode, path)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err != nil {
		return "", fmt.Errorf("failed to read GCP metadata %s: %w", path, err)
	}
	value := strings.TrimSpace(string(body))
	if value == "" {
		return "", fmt.Errorf("GCP metadata server returned an empty value for %s", path)
	}
	return value, nil
}
