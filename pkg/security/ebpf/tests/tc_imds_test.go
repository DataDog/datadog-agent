// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && ebpf_bindata && pcap && cgo

// Package tests holds tests related files
package tests

import (
	"encoding/binary"
	"strconv"
	"strings"
	"testing"

	"github.com/cilium/ebpf"
	"github.com/google/gopacket"
	"github.com/google/gopacket/layers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
)

const (
	// IMDS_MAX_LENGTH, the size of the body of the IMDS event
	tcTestIMDSBodySize = 2048
	// offset of the type in struct kevent_t
	keventTypeOffset = 8
)

// tcTestIMDSGet returns a GET request of size bytes, padded by a header after Host
func tcTestIMDSGet(t *testing.T, size int) string {
	head := "GET /latest/meta-data/iam/security-credentials/ HTTP/1.1\r\nHost: 169.254.169.254\r\nX-Padding: "
	pad := size - len(head) - len("\r\n\r\n")
	require.Positive(t, pad)
	return head + strings.Repeat("a", pad) + "\r\n\r\n"
}

// tcTestIMDSLongTarget returns a GET request of size bytes, padded by its query
func tcTestIMDSLongTarget(t *testing.T, size int) string {
	head, tail := "GET /latest/meta-data/iam/security-credentials/?q=", " HTTP/1.1\r\nHost: 169.254.169.254\r\n\r\n"
	pad := size - len(head) - len(tail)
	require.Positive(t, pad)
	return head + strings.Repeat("a", pad) + tail
}

// tcTestIMDSPut returns a PUT request of size bytes, padded by its body
func tcTestIMDSPut(t *testing.T, size int) string {
	head := "PUT /latest/api/token HTTP/1.1\r\nHost: 169.254.169.254\r\nX-aws-ec2-metadata-token-ttl-seconds: 21600\r\nContent-Length: "
	headers := func(length int) string { return head + strconv.Itoa(length) + "\r\n\r\n" }
	length := size - len(headers(size))
	require.Positive(t, length)
	require.Equal(t, size, len(headers(length))+length)
	return headers(length) + strings.Repeat("a", length)
}

// runIMDSRequest runs the egress classifier on a TCP packet to the IMDS carrying payload, and returns the IMDS events
func runIMDSRequest(t *testing.T, tcSpec *ebpf.CollectionSpec, env tcTestEnv, payload string) [][]byte {
	t.Helper()

	r := newTCTestRun(t, tcSpec, env, -1)
	records, err := r.loadMap("events").Read()
	require.NoError(t, err)

	packet := tcTestTCPPacket(t, tcTestIMDSIP, 80, &layers.TCP{PSH: true, ACK: true}, gopacket.Payload(payload))
	r.check(r.run("classifier_egress", packet, false))

	var events [][]byte
	for {
		select {
		case record := <-records:
			if len(record) >= keventTypeOffset+4 && binary.NativeEndian.Uint32(record[keventTypeOffset:]) == uint32(model.IMDSEventType) {
				events = append(events, record)
			}
		default:
			return events
		}
	}
}

func TestTCIMDSPayloadLength(t *testing.T) {
	env := tcTestEnv{name: "cookie-pid", features: true, cookiePid: true}
	tcSpec := tcTestSpec(t, loadColSpec(t), env)

	small := "GET /latest/meta-data/ HTTP/1.1\r\nHost: 169.254.169.254\r\n\r\n"
	events := runIMDSRequest(t, tcSpec, env, small)
	require.Len(t, events, 1, "no IMDS event for a small request")
	bodyOffset := len(events[0]) - len(small)
	require.Equal(t, small, string(events[0][bodyOffset:]), "unexpected body layout")

	longTarget := tcTestIMDSLongTarget(t, 4096)

	for _, tc := range []struct {
		name    string
		payload string
		url     string
		host    string
	}{
		{name: "get-2047", payload: tcTestIMDSGet(t, 2047), url: "/latest/meta-data/iam/security-credentials/", host: "169.254.169.254"},
		{name: "get-2048", payload: tcTestIMDSGet(t, 2048), url: "/latest/meta-data/iam/security-credentials/", host: "169.254.169.254"},
		// the end of the header block is cut
		{name: "get-2049", payload: tcTestIMDSGet(t, 2049), url: "/latest/meta-data/iam/security-credentials/", host: "169.254.169.254"},
		{name: "get-4096", payload: tcTestIMDSGet(t, 4096), url: "/latest/meta-data/iam/security-credentials/", host: "169.254.169.254"},
		// only the request body is cut
		{name: "put-4096", payload: tcTestIMDSPut(t, 4096), url: "/latest/api/token", host: "169.254.169.254"},
		{name: "put-4097", payload: tcTestIMDSPut(t, 4097), url: "/latest/api/token", host: "169.254.169.254"},
		// the request line is cut
		{name: "get-long-target-4096", payload: longTarget, url: strings.TrimPrefix(longTarget[:tcTestIMDSBodySize], "GET "), host: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			events := runIMDSRequest(t, tcSpec, env, tc.payload)
			require.Len(t, events, 1, "wrong number of IMDS events")
			event := events[0]

			captured := tc.payload[:min(len(tc.payload), tcTestIMDSBodySize)]
			require.Equal(t, bodyOffset+len(captured), len(event), "wrong event size")
			assert.Equal(t, captured, string(event[bodyOffset:]), "wrong body")
			// credential_source u32, body_len u16, body_truncated u8 and padding u8 precede the body
			assert.Equal(t, uint16(len(captured)), binary.NativeEndian.Uint16(event[bodyOffset-4:]), "wrong body_len")
			assert.Equal(t, len(tc.payload) > tcTestIMDSBodySize, event[bodyOffset-2] != 0, "wrong body_truncated")

			var imds model.IMDSEvent
			read, err := imds.UnmarshalBinary(event[bodyOffset-8:])
			require.NoError(t, err, "decode")
			assert.Equal(t, len(event)-bodyOffset+8, read, "wrong decoded size")
			assert.Equal(t, uint32(model.CredentialSourceIMDS), imds.CredentialSource, "wrong credential source")
			assert.Equal(t, model.IMDSRequestType, imds.Type, "wrong type")
			assert.Equal(t, tc.url, imds.URL, "wrong URL")
			assert.Equal(t, tc.host, imds.Host, "wrong host")
		})
	}
}
