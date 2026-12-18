// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package azure

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/util/dmi"
)

var expectedAPIVersion = GetMetadataAPIVersion()

func TestGetAlias(t *testing.T) {
	ctx := context.Background()
	expected := "5d33a910-a7a0-4443-9f01-6a807801b29b"

	var lastRequest *http.Request
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		io.WriteString(w, expected)
		lastRequest = r
	}))
	defer ts.Close()
	metadataURL = ts.URL

	aliases, err := GetHostAliases(ctx)
	assert.NoError(t, err)
	require.Len(t, aliases, 1)
	assert.Equal(t, expected, aliases[0])
	assert.Equal(t, lastRequest.URL.Path, "/metadata/instance/compute/vmId")
	assert.Equal(t, lastRequest.URL.RawQuery, expectedAPIVersion+"&format=text")
}

func TestGetClusterName(t *testing.T) {
	tests := []struct {
		name    string
		rgName  string
		want    string
		wantErr bool
	}{
		{
			name:    "uppercase prefix",
			rgName:  "MC_aks-kenafeh_aks-kenafeh-eu_westeurope",
			want:    "aks-kenafeh-eu",
			wantErr: false,
		},
		{
			name:    "lowercase prefix",
			rgName:  "mc_foo-bar-aks-k8s-rg_foo-bar-aks-k8s_westeurope",
			want:    "foo-bar-aks-k8s",
			wantErr: false,
		},
		{
			name:    "invalid",
			rgName:  "unexpected-resource-group-name-format",
			want:    "",
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			var lastRequest *http.Request
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/plain")
				io.WriteString(w, tt.rgName)
				lastRequest = r
			}))
			defer ts.Close()
			metadataURL = ts.URL
			got, err := GetClusterName(ctx)
			assert.Equal(t, tt.wantErr, (err != nil))
			assert.Equal(t, tt.want, got)
			assert.Equal(t, lastRequest.URL.Path, "/metadata/instance/compute/resourceGroupName")
			assert.Equal(t, lastRequest.URL.RawQuery, expectedAPIVersion+"&format=text")
		})
	}
}

func TestParseClusterNameFromResourceGroup(t *testing.T) {
	tests := []struct {
		name    string
		rgName  string
		want    string
		wantErr bool
	}{
		{
			name:    "uppercase prefix",
			rgName:  "MC_aks-kenafeh_aks-kenafeh-eu_westeurope",
			want:    "aks-kenafeh-eu",
			wantErr: false,
		},
		{
			name:    "lowercase prefix",
			rgName:  "mc_foo-bar-aks-k8s-rg_foo-bar-aks-k8s_westeurope",
			want:    "foo-bar-aks-k8s",
			wantErr: false,
		},
		{
			name:    "invalid",
			rgName:  "unexpected-resource-group-name-format",
			want:    "",
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseClusterNameFromResourceGroup(tt.rgName)
			assert.Equal(t, tt.wantErr, (err != nil))
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestGetNTPHosts(t *testing.T) {
	ctx := context.Background()
	expectedHosts := []string{"time.windows.com"}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		io.WriteString(w, "5d33a910-a7a0-4443-9f01-6a807801b29b")
	}))
	defer ts.Close()

	mockConfig := configmock.New(t)

	metadataURL = ts.URL
	mockConfig.SetInTest("cloud_provider_metadata", []string{"azure"})
	actualHosts := GetNTPHosts(ctx)

	assert.Equal(t, expectedHosts, actualHosts)
}

func TestGetHostname(t *testing.T) {
	ctx := context.Background()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{
			"name": "vm-name",
			"resourceGroupName": "my-resource-group",
			"subscriptionId": "2370ac56-5683-45f8-a2d4-d1054292facb",
			"vmId": "b33fa46-6aff-4dfa-be0a-9e922ca3ac6d"
		}`)
	}))
	defer ts.Close()
	metadataURL = ts.URL

	cases := []struct {
		style, value string
		err          bool
	}{
		{"os", "", true},
		{"vmid", "b33fa46-6aff-4dfa-be0a-9e922ca3ac6d", false},
		{"name", "vm-name", false},
		{"name_and_resource_group", "vm-name.my-resource-group", false},
		{"full", "vm-name.my-resource-group.2370ac56-5683-45f8-a2d4-d1054292facb", false},
		{"invalid", "", true},
	}

	mockConfig := configmock.New(t)

	for _, tt := range cases {
		mockConfig.SetInTest(hostnameStyleSetting, tt.style)
		hostname, err := getHostnameWithConfig(ctx, mockConfig)
		assert.Equal(t, tt.value, hostname)
		assert.Equal(t, tt.err, (err != nil))
	}
}

func TestGetHostnameSkipsRetryWhenProviderDisabled(t *testing.T) {
	ctx := context.Background()

	var calls atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		http.Error(w, "should not be called", http.StatusInternalServerError)
	}))
	defer ts.Close()

	metadataURL = ts.URL
	instanceMetaFetcher.Reset()
	t.Cleanup(func() { instanceMetaFetcher.Reset() })

	mockConfig := configmock.New(t)
	mockConfig.SetInTest("cloud_provider_metadata", []string{"aws"})
	mockConfig.SetInTest(hostnameStyleSetting, "name_and_resource_group")

	start := time.Now()
	_, err := getHostnameWithConfig(ctx, mockConfig)
	elapsed := time.Since(start)

	require.Error(t, err)
	require.Zero(t, calls.Load(), "IMDS should not be hit when Azure provider is disabled")
	require.Less(t, elapsed, hostnameFetchMaxElapsedTime, "must short-circuit instead of burning the full retry window")
}

func TestGetHostnameRetriesTransientIMDSFailure(t *testing.T) {
	ctx := context.Background()

	var calls atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) <= 2 {
			http.Error(w, "transient", http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{
			"name": "vm-name",
			"resourceGroupName": "my-resource-group",
			"subscriptionId": "2370ac56-5683-45f8-a2d4-d1054292facb",
			"vmId": "b33fa46-6aff-4dfa-be0a-9e922ca3ac6d"
		}`)
	}))
	defer ts.Close()

	metadataURL = ts.URL
	instanceMetaFetcher.Reset()
	t.Cleanup(func() { instanceMetaFetcher.Reset() })

	mockConfig := configmock.New(t)
	mockConfig.SetInTest("cloud_provider_metadata", []string{"azure"})
	mockConfig.SetInTest(hostnameStyleSetting, "name_and_resource_group")

	hostname, err := getHostnameWithConfig(ctx, mockConfig)
	require.NoError(t, err)
	require.Equal(t, "vm-name.my-resource-group", hostname)
	require.GreaterOrEqual(t, calls.Load(), int32(3),
		"expected IMDS to be retried past the initial failure")
}

func TestGetHostnameWithInvalidMetadata(t *testing.T) {
	ctx := context.Background()
	mockConfig := configmock.New(t)

	styles := []string{"vmid", "name", "name_and_resource_group", "full"}

	for _, response := range []string{"", "!"} {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, fmt.Sprintf(`{
				"name": "%s",
				"resourceGroupName": "%s",
				"subscriptionId": "%s",
				"vmId": "%s"
			}`, response, response, response, response))
		}))
		metadataURL = ts.URL

		t.Run(fmt.Sprintf("with response '%s'", response), func(t *testing.T) {
			for _, style := range styles {
				mockConfig.SetInTest(hostnameStyleSetting, style)
				hostname, err := getHostnameWithConfig(ctx, mockConfig)
				assert.Empty(t, hostname)
				assert.NotNil(t, err)
			}
		})

		ts.Close()
	}
}

func TestGetPublicIPv4(t *testing.T) {
	var lastRequest *http.Request

	ctx := context.Background()
	pathPrefix := "/metadata/instance/network/interface/0/ipv4/ipAddress/0/publicIpAddress"
	expected := "8.8.8.8"

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(pathPrefix, r.URL.Path) {
			io.WriteString(w, expected)
		} else {
			w.WriteHeader(http.StatusNotFound)
		}

		lastRequest = r
	}))

	defer ts.Close()

	metadataURL = ts.URL
	val, err := GetPublicIPv4(ctx)

	assert.NoError(t, err)
	assert.Equal(t, expected, val)
	assert.True(t, strings.HasPrefix(lastRequest.URL.Path, pathPrefix))
}

func TestGetCCRID(t *testing.T) {
	ctx := context.Background()
	fakeResponse := "/subscriptions/1234abcd-78ef-ab12-cd45-10abc2345def/resourceGroups/MYRESOURCES/providers/Microsoft.Compute/virtualMachines/my-vm-name"
	expected := strings.ToLower(fakeResponse)

	var lastRequest *http.Request
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		io.WriteString(w, fakeResponse)
		lastRequest = r
	}))
	defer ts.Close()
	metadataURL = ts.URL

	ccrid, err := GetHostCCRID(ctx)
	assert.NoError(t, err)
	assert.Equal(t, expected, ccrid)
	assert.Equal(t, "/metadata/instance/compute/resourceId", lastRequest.URL.Path)
	assert.Equal(t, expectedAPIVersion+"&format=text", lastRequest.URL.RawQuery)
}

func TestInstanceType(t *testing.T) {
	ctx := context.Background()
	expected := "Standard_E2s_v3"

	var lastRequest *http.Request
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		io.WriteString(w, expected)
		lastRequest = r
	}))
	defer ts.Close()
	metadataURL = ts.URL

	instanceType, err := GetInstanceType(ctx)
	assert.NoError(t, err)
	assert.Equal(t, expected, instanceType)
	assert.Equal(t, "/metadata/instance/compute/vmSize", lastRequest.URL.Path)
	assert.Equal(t, expectedAPIVersion+"&format=text", lastRequest.URL.RawQuery)
}

func TestIsRunningOnFallsBackToDMI(t *testing.T) {
	vmIDFetcher.Reset()
	defer vmIDFetcher.Reset()
	ctx := context.Background()

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer ts.Close()
	metadataURL = ts.URL

	cfg := configmock.New(t)
	cfg.SetInTest("azure_use_dmi", true)

	dmi.SetupMockChassisAssetTag(t, "")
	assert.False(t, IsRunningOn(ctx))

	vmIDFetcher.Reset()
	dmi.SetupMockChassisAssetTag(t, DMIChassisAssetTag)
	assert.True(t, IsRunningOn(ctx))
}

// invalidVMIDBodies are 200 responses that must never be accepted as a vmId.
// The JSON error and the captive portal page are the shapes reported in AGENTRUN-1668.
var invalidVMIDBodies = map[string]string{
	"empty":               "",
	"whitespace only":     " \n",
	"IMDS JSON error":     `{"error":"Unable to find metadata value by provided key vmId"}`,
	"captive portal page": `<html><body><script language="JavaScript">window.location="http://192.0.2.1:1000/fgtauth?0123456789abcdef";</script></body></html>`,
}

// serveVMIDBody starts an IMDS stub that answers every request with a 200
// status and the body returned by body, and points metadataURL to it.
func serveVMIDBody(t *testing.T, body func() string) {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		io.WriteString(w, body())
	}))
	t.Cleanup(ts.Close)

	origURL := metadataURL
	metadataURL = ts.URL
	t.Cleanup(func() { metadataURL = origURL })
}

func TestVMIDPattern(t *testing.T) {
	const vmID = "5d33a910-a7a0-4443-9f01-6a807801b29b"
	assert.True(t, vmIDPattern.MatchString(vmID))
	assert.True(t, vmIDPattern.MatchString(strings.ToUpper(vmID)))

	for name, value := range map[string]string{
		"braces":         "{" + vmID + "}",
		"URN":            "urn:uuid:" + vmID,
		"trailing space": vmID + " ",
		"too short":      vmID[:35],
		"not hex":        "zd33a910-a7a0-4443-9f01-6a807801b29b",
		"no hyphens":     strings.ReplaceAll(vmID, "-", ""),
	} {
		assert.False(t, vmIDPattern.MatchString(value), name)
	}
	for name, body := range invalidVMIDBodies {
		assert.False(t, vmIDPattern.MatchString(body), name)
	}
}

func TestGetHostAliasesRejectsInvalidVMID(t *testing.T) {
	const vmID = "5d33a910-a7a0-4443-9f01-6a807801b29b"

	for name, invalidBody := range invalidVMIDBodies {
		t.Run(name, func(t *testing.T) {
			vmIDFetcher.Reset()
			t.Cleanup(vmIDFetcher.Reset)
			// The test updates the response while the stub's goroutine reads it.
			var body atomic.Value
			body.Store(invalidBody)
			serveVMIDBody(t, func() string { return body.Load().(string) })

			aliases, err := GetHostAliases(context.Background())
			require.ErrorIs(t, err, errInvalidVMID)
			assert.Empty(t, aliases)
			if invalidBody != "" {
				assert.NotContains(t, err.Error(), invalidBody, "the error must not echo the response")
			}

			// The rejected response wasn't cached: a later valid response is returned.
			body.Store(vmID)
			aliases, err = GetHostAliases(context.Background())
			require.NoError(t, err)
			assert.Equal(t, []string{vmID}, aliases)

			// A valid vmId survives a later invalid response.
			body.Store(invalidVMIDBodies["captive portal page"])
			aliases, err = GetHostAliases(context.Background())
			require.NoError(t, err)
			assert.Equal(t, []string{vmID}, aliases)
		})
	}
}

func TestIsRunningOnRejectsInvalidVMID(t *testing.T) {
	vmIDFetcher.Reset()
	t.Cleanup(vmIDFetcher.Reset)
	serveVMIDBody(t, func() string { return invalidVMIDBodies["IMDS JSON error"] })

	cfg := configmock.New(t)
	cfg.SetInTest("azure_use_dmi", true)
	dmi.SetupMockChassisAssetTag(t, "")

	assert.False(t, IsRunningOn(context.Background()))
}
