// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package issues

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRemoteHealthIssueIDStableEncoding(t *testing.T) {
	const expected = "remote-health:v1:cHJvY2Vzcy1hZ2VudA:SXNzdWU:aG9zdC1h"
	assert.Equal(t, "remote-health:v1:", RemoteHealthIdentityPrefix)
	assert.Equal(t, expected, RemoteHealthIssueID("Issue", "process-agent", "host-a"))
	assert.Equal(t, "remote-health:v1:cHJvY2Vzcy1hZ2VudA:", RemoteHealthOwnerPrefix("process-agent"))
	assert.True(t, strings.HasPrefix(expected, RemoteHealthOwnerPrefix("process-agent")))
	assert.False(t, strings.HasPrefix(expected, RemoteHealthOwnerPrefix("process")))
}

func TestIsRemoteHealthIssueID(t *testing.T) {
	for _, test := range []struct {
		id     string
		remote bool
	}{
		{id: RemoteHealthIssueID("Invalid Config", "process-agent", "host-a"), remote: true},
		{id: "remote-health:v2:future-format", remote: true},
		{id: "remote-health:malformed", remote: true},
		{id: "remote-health:", remote: true},
		{id: "invalid-config:host-a"},
		{id: "remote-health-local:host-a"},
		{id: "remote-health"},
		{id: ""},
	} {
		t.Run(test.id, func(t *testing.T) {
			assert.Equal(t, test.remote, IsRemoteHealthIssueID(test.id))
		})
	}
}

func TestRemoteHealthIssueIDDistinctFieldsAndRoundTrip(t *testing.T) {
	tests := []struct {
		name          string
		issueName     string
		component     string
		discriminator string
	}{
		{name: "baseline", issueName: "Issue", component: "process-agent", discriminator: "host-a"},
		{name: "different issue", issueName: "Other Issue", component: "process-agent", discriminator: "host-a"},
		{name: "different component", issueName: "Issue", component: "trace-agent", discriminator: "host-a"},
		{name: "different discriminator", issueName: "Issue", component: "process-agent", discriminator: "daemonset-uid"},
		{name: "delimiter in issue", issueName: "b:c", component: "a", discriminator: "d"},
		{name: "delimiter in component", issueName: "c", component: "a:b", discriminator: "d"},
		{name: "delimiter in discriminator", issueName: "b", component: "a", discriminator: "c:d"},
		{name: "arbitrary bytes", issueName: "é:\x00", component: "a/b?c", discriminator: "\xff\xfe"},
		{name: "empty fields"},
	}
	seen := make(map[string]string)
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			id := RemoteHealthIssueID(test.issueName, test.component, test.discriminator)
			require.NotContains(t, seen, id, "identity collides with %s", seen[id])
			seen[id] = test.name
			assert.True(t, strings.HasPrefix(id, RemoteHealthOwnerPrefix(test.component)))
			issueName, component, discriminator, ok := ParseRemoteHealthIssueID(id)
			require.True(t, ok)
			assert.Equal(t, test.issueName, issueName)
			assert.Equal(t, test.component, component)
			assert.Equal(t, test.discriminator, discriminator)
		})
	}
}

func TestParseRemoteHealthIssueIDRejectsNoncanonicalIDs(t *testing.T) {
	for _, id := range []string{
		"",
		"other:v1:YQ:Yg:Yw",
		"remote-health:v2:YQ:Yg:Yw",
		"remote-health:v01:YQ:Yg:Yw",
		"remote-health:v1:YQ:Yg",
		"remote-health:v1:YQ:Yg:Yw:extra",
		"remote-health:v1:YQ==:Yg:Yw",
		"remote-health:v1:YQ:Yg=:Yw",
		"remote-health:v1:YQ:Yg:Yw==",
		"remote-health:v1:YR:Yg:Yw",
		"remote-health:v1:YQ:Yh:Yw",
		"remote-health:v1:YQ:Yg:Yx",
		"remote-health:v1:YQ\n:Yg:Yw",
		"remote-health:v1:YQ:Yg\r:Yw",
		"remote-health:v1:YQ:Yg:Yw\n",
		"remote-health:v1:/:Yg:Yw",
		"remote-health:v1:YQ:+:Yw",
		"remote-health:v1:YQ:Yg:!",
	} {
		t.Run(id, func(t *testing.T) {
			issueName, component, discriminator, ok := ParseRemoteHealthIssueID(id)
			assert.False(t, ok)
			assert.Empty(t, issueName)
			assert.Empty(t, component)
			assert.Empty(t, discriminator)
		})
	}
}
