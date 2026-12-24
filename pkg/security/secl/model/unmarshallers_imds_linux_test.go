// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package model holds model related files
package model

import (
	"encoding/binary"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// imdsBodyEventData builds the kernel's EVENT_IMDS layout: source u32, body_len u16, body_truncated u8, padding u8, body
func imdsBodyEventData(source CredentialSource, body string, truncated bool) []byte {
	data := make([]byte, 8, 8+len(body))
	binary.NativeEndian.PutUint32(data, uint32(source))
	binary.NativeEndian.PutUint16(data[4:], uint16(len(body)))
	if truncated {
		data[6] = 1
	}
	return append(data, body...)
}

// imdsEventData returns the event of a payload that fits in the kernel buffer
func imdsEventData(source CredentialSource, payload string) []byte {
	return imdsBodyEventData(source, payload, false)
}

// EKS Pod Identity /v1/credentials response shape
const podIdentityResponse = "HTTP/1.1 200 OK\r\n" +
	"Content-Type: application/json\r\n" +
	"\r\n" +
	`{"AccessKeyId":"ASIAIOSFODNN7EXAMPLE","SecretAccessKey":"wJalrXUtnFEMI/K7MDENG","Token":"FQoDYXdzEL3EXAMPLETOKEN","AccountId":"123456789012","Expiration":"2324-05-01T12:00:00Z"}`

const imdsCredentialsResponse = "HTTP/1.1 200 OK\r\n" +
	"Content-Type: application/json\r\n" +
	"Server: EC2ws\r\n" +
	"\r\n" +
	`{"Code":"Success","LastUpdated":"2012-04-26T16:39:16Z","Type":"AWS-HMAC","AccessKeyId":"ASIAIOSFODNN7EXAMPLE","SecretAccessKey":"wJalrXUtnFEMI/K7MDENG","Token":"FQoDYXdzEL3EXAMPLETOKEN","Expiration":"2324-05-01T12:00:00Z"}`

func TestIMDSEventUnmarshalCredentialSource(t *testing.T) {
	for _, tc := range []struct {
		name   string
		source CredentialSource
	}{
		{"imds", CredentialSourceIMDS},
		{"eks pod identity", CredentialSourceEKSPodIdentity},
		{"ecs", CredentialSourceECS},
		{"unknown", CredentialSourceUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := &IMDSEvent{}
			data := imdsEventData(tc.source, podIdentityResponse)

			read, err := e.UnmarshalBinary(data)
			require.NoError(t, err)
			assert.Equal(t, len(data), read, "the whole buffer should be consumed")
			assert.Equal(t, uint32(tc.source), e.CredentialSource)
		})
	}
}

func TestIMDSEventUnmarshalPodIdentityResponse(t *testing.T) {
	e := &IMDSEvent{}
	data := imdsEventData(CredentialSourceEKSPodIdentity, podIdentityResponse)

	_, err := e.UnmarshalBinary(data)
	require.NoError(t, err)

	assert.Equal(t, IMDSResponseType, e.Type)
	assert.Equal(t, uint32(CredentialSourceEKSPodIdentity), e.CredentialSource)
	assert.Equal(t, IMDSAWSCloudProvider, e.CloudProvider)
	assert.Equal(t, "ASIAIOSFODNN7EXAMPLE", e.AWS.SecurityCredentials.AccessKeyID)
	assert.Equal(t, "2324-05-01T12:00:00Z", e.AWS.SecurityCredentials.ExpirationRaw)
	assert.False(t, e.AWS.SecurityCredentials.Expiration.IsZero(), "expiration should be parsed")
	assert.False(t, e.AWS.IsIMDSv2)
}

func TestIMDSEventUnmarshalIMDSv2NotReportedForPodIdentity(t *testing.T) {
	withV2Header := "HTTP/1.1 200 OK\r\n" +
		"Content-Type: application/json\r\n" +
		"x-aws-ec2-metadata-token-ttl-seconds: 21600\r\n" +
		"\r\n" +
		`{"AccessKeyId":"ASIAIOSFODNN7EXAMPLE"}`

	podIdentity := &IMDSEvent{}
	_, err := podIdentity.UnmarshalBinary(imdsEventData(CredentialSourceEKSPodIdentity, withV2Header))
	require.NoError(t, err)
	assert.False(t, podIdentity.AWS.IsIMDSv2, "is_imds_v2 must not be set for a non-IMDS source")

	// the same payload from the instance metadata service is IMDSv2
	imds := &IMDSEvent{}
	_, err = imds.UnmarshalBinary(imdsEventData(CredentialSourceIMDS, withV2Header))
	require.NoError(t, err)
	assert.True(t, imds.AWS.IsIMDSv2)
}

func TestIMDSEventUnmarshalIMDSResponse(t *testing.T) {
	e := &IMDSEvent{}
	_, err := e.UnmarshalBinary(imdsEventData(CredentialSourceIMDS, imdsCredentialsResponse))
	require.NoError(t, err)

	assert.Equal(t, IMDSResponseType, e.Type)
	assert.Equal(t, uint32(CredentialSourceIMDS), e.CredentialSource)
	assert.Equal(t, "EC2ws", e.Server)
	assert.Equal(t, "ASIAIOSFODNN7EXAMPLE", e.AWS.SecurityCredentials.AccessKeyID)
	assert.Equal(t, "Success", e.AWS.SecurityCredentials.Code)
	assert.Equal(t, "AWS-HMAC", e.AWS.SecurityCredentials.Type)
}

func TestIMDSEventUnmarshalPodIdentityRequest(t *testing.T) {
	request := "GET /v1/credentials HTTP/1.1\r\n" +
		"Host: 169.254.170.23\r\n" +
		"Authorization: Bearer some-service-account-token\r\n" +
		"User-Agent: aws-sdk-go-v2\r\n" +
		"\r\n"

	e := &IMDSEvent{}
	_, err := e.UnmarshalBinary(imdsEventData(CredentialSourceEKSPodIdentity, request))
	require.NoError(t, err)

	assert.Equal(t, IMDSRequestType, e.Type)
	assert.Equal(t, uint32(CredentialSourceEKSPodIdentity), e.CredentialSource)
	assert.Equal(t, "/v1/credentials", e.URL)
	assert.Equal(t, "169.254.170.23", e.Host)
	assert.Equal(t, "aws-sdk-go-v2", e.UserAgent)
}

func TestIMDSEventUnmarshalNotEnoughData(t *testing.T) {
	// shorter than the credential source itself
	e := &IMDSEvent{}
	_, err := e.UnmarshalBinary([]byte{0, 0, 0})
	assert.ErrorIs(t, err, ErrNotEnoughData)

	// a credential source but no usable payload
	e = &IMDSEvent{}
	_, err = e.UnmarshalBinary(imdsEventData(CredentialSourceIMDS, "GET /"))
	assert.ErrorIs(t, err, ErrNotEnoughData)

	// a body length past the end of the record
	e = &IMDSEvent{}
	data := imdsEventData(CredentialSourceIMDS, "GET /latest/meta-data/ HTTP/1.1\r\n\r\n")
	_, err = e.UnmarshalBinary(data[:len(data)-1])
	assert.ErrorIs(t, err, ErrNotEnoughData)
}

func TestIMDSEventUnmarshalNonOKResponse(t *testing.T) {
	e := &IMDSEvent{}
	data := imdsEventData(CredentialSourceEKSPodIdentity, "HTTP/1.1 404 Not Found\r\nContent-Length: 0\r\n\r\n")

	read, err := e.UnmarshalBinary(data)
	assert.ErrorIs(t, err, ErrNoUsefulData)
	assert.Equal(t, len(data), read, "the whole buffer should be reported as consumed")
}

// IMDS_MAX_LENGTH, the size of the kernel buffer
const imdsCaptureSize = 2048

// imdsCutEventData returns the event of a message longer than the kernel buffer, cut to its size
func imdsCutEventData(t *testing.T, message string) []byte {
	require.Greater(t, len(message), imdsCaptureSize)
	return imdsBodyEventData(CredentialSourceIMDS, message[:imdsCaptureSize], true)
}

// imdsPadded returns head followed by a header padded so that the capture ends tail bytes before its end, then rest
func imdsPadded(head string, tail int, rest string) string {
	pad := imdsCaptureSize - len(head) - len("X-Padding: ") + tail
	return head + "X-Padding: " + strings.Repeat("a", pad) + rest
}

func TestIMDSEventUnmarshalCutRequest(t *testing.T) {
	head := "GET /latest/meta-data/iam/security-credentials/ HTTP/1.1\r\n" +
		"Host: 169.254.169.254\r\n" +
		"User-Agent: curl/8.5.0\r\n"

	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"cut in a header value", imdsCutEventData(t, imdsPadded(head, 10, "\r\n\r\n"))},
		{"cut in a header name", imdsCutEventData(t, imdsPadded(head, -len("\r\nX-Ne"), "\r\nX-Next: b\r\n\r\n"))},
		{"cut between CR and LF", imdsCutEventData(t, imdsPadded(head, -len("\r"), "\r\nX-Next: b\r\n\r\n"))},
		// perf records end with up to 7 bytes of padding
		{"record padding", append(imdsCutEventData(t, imdsPadded(head, 10, "\r\n\r\n")), "\x00\n\x00\x00\x00"...)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := &IMDSEvent{}
			data := tc.data

			read, err := e.UnmarshalBinary(data)
			require.NoError(t, err)
			assert.Equal(t, len(data), read, "the whole buffer should be consumed")
			assert.Equal(t, IMDSRequestType, e.Type)
			assert.Equal(t, "/latest/meta-data/iam/security-credentials/", e.URL)
			assert.Equal(t, "169.254.169.254", e.Host)
			assert.Equal(t, "curl/8.5.0", e.UserAgent)
			assert.Equal(t, IMDSAWSCloudProvider, e.CloudProvider)
		})
	}
}

func TestIMDSEventUnmarshalCutResponse(t *testing.T) {
	head := "HTTP/1.1 200 OK\r\n" +
		"Content-Type: application/json\r\n" +
		"Server: EC2ws\r\n"

	e := &IMDSEvent{}
	_, err := e.UnmarshalBinary(imdsCutEventData(t, imdsPadded(head, 10, "\r\n\r\n{}")))
	require.NoError(t, err)
	assert.Equal(t, IMDSResponseType, e.Type)
	assert.Equal(t, "EC2ws", e.Server)
	assert.Empty(t, e.AWS.SecurityCredentials.AccessKeyID)
}

func TestIMDSEventUnmarshalIncompleteRequest(t *testing.T) {
	segment := imdsPadded("GET /latest/meta-data/ HTTP/1.1\r\n", 10, "\r\n\r\n")[:imdsCaptureSize-1]

	for _, tc := range []struct {
		name string
		data []byte
	}{
		// not cut by the kernel: the rest of the header block is in another segment
		{"unterminated segment", imdsEventData(CredentialSourceIMDS, "GET /latest/meta-data/ HTTP/1.1\r\nHost: 169.254.169.254\r\n")},
		// the perf record padding brings the record to the size of a cut message
		{"unterminated segment with record padding", append(imdsEventData(CredentialSourceIMDS, segment), "\n\x00\x00\x00\x00"...)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := &IMDSEvent{}
			_, err := e.UnmarshalBinary(tc.data)
			assert.ErrorContains(t, err, "failed to parse IMDS request")
		})
	}
}

func TestIMDSEventUnmarshalCutRequestLine(t *testing.T) {
	path := "/latest/meta-data/iam/security-credentials/role?q="
	// target returns the path followed by n bytes of query
	target := func(n int) string { return path + strings.Repeat("a", n) }
	rest := " HTTP/1.1\r\nHost: 169.254.169.254\r\n\r\n"
	fill := imdsCaptureSize - len("GET ") - len(path)

	for _, tc := range []struct {
		name    string
		message string
		url     string
	}{
		{"cut in the target", "GET " + target(fill+100) + rest, target(fill)},
		{"cut in an escape", "GET " + target(fill-2) + "%41" + rest, target(fill - 2)},
		{"cut after a percent sign", "GET " + target(fill-1) + "%41" + rest, target(fill - 1)},
		{"cut in the version", "GET " + target(fill-len(" HTTP/1.")) + rest, target(fill - len(" HTTP/1."))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := &IMDSEvent{}
			_, err := e.UnmarshalBinary(imdsCutEventData(t, tc.message))
			require.NoError(t, err)
			assert.Equal(t, IMDSRequestType, e.Type)
			assert.Equal(t, tc.url, e.URL)
			assert.Empty(t, e.Host)
		})
	}

	// a status line longer than the capture leaves nothing to decode
	e := &IMDSEvent{}
	_, err := e.UnmarshalBinary(imdsCutEventData(t, "HTTP/1.1 200 "+strings.Repeat("a", imdsCaptureSize)+"\r\n\r\n"))
	assert.ErrorContains(t, err, "failed to parse IMDS response")
}
