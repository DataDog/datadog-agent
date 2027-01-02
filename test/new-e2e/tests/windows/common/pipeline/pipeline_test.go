// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package pipeline

import (
	"math"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	msiKey = "pipelines/A7/123/datadog-agent-7.75.0-1-x86_64.msi"

	listObjectsResponse = `<?xml version="1.0" encoding="UTF-8"?>
<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">
  <Name>dd-agent-mstesting</Name>
  <Prefix>pipelines/A7/123</Prefix>
  <KeyCount>1</KeyCount>
  <IsTruncated>false</IsTruncated>
  <Contents><Key>` + msiKey + `</Key></Contents>
</ListBucketResult>`

	internalErrorResponse = `<?xml version="1.0" encoding="UTF-8"?>
<Error><Code>InternalError</Code><Message>We encountered an internal error. Please try again.</Message></Error>`
)

// fakeS3 answers 500 InternalError to the first failures requests, then lists a single MSI.
func fakeS3(t *testing.T, failures int32) (*httptest.Server, *atomic.Int32) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		if requests.Add(1) <= failures {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(internalErrorResponse))
			return
		}
		_, _ = w.Write([]byte(listObjectsResponse))
	}))
	t.Cleanup(srv.Close)
	return srv, &requests
}

func withFakeS3(url string) func(*s3.Options) {
	return func(o *s3.Options) {
		o.BaseEndpoint = aws.String(url)
		o.UsePathStyle = true
		o.Region = "us-east-1"
		// Retry without waiting. The S3 client still caps attempts at the
		// RetryMaxAttempts that getPipelineArtifact loads into its config.
		o.Retryer = retry.NewStandard(func(so *retry.StandardOptions) {
			so.Backoff = retry.BackoffDelayerFunc(func(int, error) (time.Duration, error) { return 0, nil })
		})
	}
}

func TestGetPipelineArtifactRetriesS3InternalErrors(t *testing.T) {
	srv, requests := fakeS3(t, 5)

	url, err := getPipelineArtifact("123", AgentS3BucketTesting, DefaultMajorVersion, func(string) bool { return true }, withFakeS3(srv.URL))

	require.NoError(t, err)
	assert.Equal(t, "https://s3.amazonaws.com/dd-agent-mstesting/"+msiKey, url)
	assert.EqualValues(t, 6, requests.Load())
}

func TestGetPipelineArtifactGivesUpOnPersistentS3Errors(t *testing.T) {
	srv, requests := fakeS3(t, math.MaxInt32)

	_, err := getPipelineArtifact("123", AgentS3BucketTesting, DefaultMajorVersion, func(string) bool { return true }, withFakeS3(srv.URL))

	require.ErrorContains(t, err, "InternalError")
	assert.EqualValues(t, s3MaxAttempts, requests.Load())
}
