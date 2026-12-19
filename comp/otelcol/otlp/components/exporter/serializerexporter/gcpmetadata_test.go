// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package serializerexporter

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setGCPMetadataBaseURL(t *testing.T, url string) {
	prev := gcpMetadataBaseURL
	gcpMetadataBaseURL = url
	t.Cleanup(func() { gcpMetadataBaseURL = prev })
}

// newGCPMetadataServer starts a fake GCP metadata server that, like the real
// one, rejects requests without the Metadata-Flavor: Google header, and points
// gcpMetadataBaseURL at it for the duration of the test.
func newGCPMetadataServer(t *testing.T, instanceID, projectID, region string) {
	values := map[string]string{
		"/instance/id":        instanceID,
		"/project/project-id": projectID,
		"/instance/region":    region,
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Metadata-Flavor") != "Google" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		value, ok := values[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Write([]byte(value))
	}))
	t.Cleanup(server.Close)
	setGCPMetadataBaseURL(t, server.URL)
}

func TestFetchGCPServerlessMetadata(t *testing.T) {
	newGCPMetadataServer(t, "instance-abc\n", "my-project", "projects/123/regions/europe-west1")

	md, err := fetchGCPServerlessMetadata(context.Background())

	require.NoError(t, err)
	assert.Equal(t, gcpServerlessMetadata{
		instanceID: "instance-abc",
		projectID:  "my-project",
		region:     "europe-west1",
	}, md)
}

// A bare region name, without the projects/<n>/regions/ prefix, is used as is.
func TestFetchGCPServerlessMetadata_BareRegion(t *testing.T) {
	newGCPMetadataServer(t, "instance-abc", "my-project", "us-central1")

	md, err := fetchGCPServerlessMetadata(context.Background())

	require.NoError(t, err)
	assert.Equal(t, "us-central1", md.region)
}

func TestFetchGCPServerlessMetadata_EmptyValue(t *testing.T) {
	newGCPMetadataServer(t, "instance-abc", "", "us-central1")

	_, err := fetchGCPServerlessMetadata(context.Background())

	require.ErrorContains(t, err, "empty value for /project/project-id")
}

func TestFetchGCPServerlessMetadata_RegionWithoutName(t *testing.T) {
	newGCPMetadataServer(t, "instance-abc", "my-project", "projects/123/regions/")

	_, err := fetchGCPServerlessMetadata(context.Background())

	require.ErrorContains(t, err, "region without a name")
}

func TestFetchGCPServerlessMetadata_Non200(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()
	setGCPMetadataBaseURL(t, server.URL)

	_, err := fetchGCPServerlessMetadata(context.Background())

	require.ErrorContains(t, err, "status 500")
}

func TestFetchGCPServerlessMetadata_Unreachable(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	addr := server.URL
	server.Close()
	setGCPMetadataBaseURL(t, addr)

	_, err := fetchGCPServerlessMetadata(context.Background())

	require.Error(t, err)
}
