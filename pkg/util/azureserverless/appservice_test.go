// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package azureserverless

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSlotFromHostname(t *testing.T) {
	for _, tt := range []struct {
		name            string
		defaultHostname string
		siteName        string
		want            string
	}{
		{
			name:            "classic production",
			defaultHostname: "slotprobe-9888-lnx-code.azurewebsites.net",
			siteName:        "slotprobe-9888-lnx-code",
			want:            ProductionSlot,
		},
		{
			name:            "classic staging",
			defaultHostname: "slotprobe-9888-lnx-code-staging.azurewebsites.net",
			siteName:        "slotprobe-9888-lnx-code",
			want:            "staging",
		},
		{
			name:            "classic other slot name",
			defaultHostname: "slotprobe-9888-lnx-code-qa.azurewebsites.net",
			siteName:        "slotprobe-9888-lnx-code",
			want:            "qa",
		},
		{
			name:            "classic slot name with dashes",
			defaultHostname: "slotprobe-9888-lnx-code-staging-long-slot-x.azurewebsites.net",
			siteName:        "slotprobe-9888-lnx-code",
			want:            "staging-long-slot-x",
		},
		{
			name:            "classic long site name is not shortened",
			defaultHostname: "slotprobe-9888-long-classic-hostname-tst.azurewebsites.net",
			siteName:        "slotprobe-9888-long-classic-hostname-tst",
			want:            ProductionSlot,
		},
		{
			name:            "classic long site name staging",
			defaultHostname: "slotprobe-9888-long-classic-hostname-tst-staging.azurewebsites.net",
			siteName:        "slotprobe-9888-long-classic-hostname-tst",
			want:            "staging",
		},
		{
			name:            "unique production",
			defaultHostname: "slotprobe-9888-lnx-uniq-dkgqfdh8cyewagdn.canadacentral-01.azurewebsites.net",
			siteName:        "slotprobe-9888-lnx-uniq",
			want:            ProductionSlot,
		},
		{
			name:            "unique staging",
			defaultHostname: "slotprobe-9888-lnx-uniq-staging-bmg4ftbpbwgqgmdd.canadacentral-01.azurewebsites.net",
			siteName:        "slotprobe-9888-lnx-uniq",
			want:            "staging",
		},
		{
			name:            "unique production keeps a long site name",
			defaultHostname: "slotprobe-9888-long-unique-hostname-test-e4hxf7b2fgfhezbc.canadacentral-01.azurewebsites.net",
			siteName:        "slotprobe-9888-long-unique-hostname-test",
			want:            ProductionSlot,
		},
		{
			name:            "unique shortened site name staging",
			defaultHostname: "slotprobe-9888-long-uni-staging-cxg7hbh8hxghhphj.canadacentral-01.azurewebsites.net",
			siteName:        "slotprobe-9888-long-unique-hostname-test",
			want:            "staging",
		},
		{
			name:            "unique shortened site name and slot name with dashes",
			defaultHostname: "slotprobe-9888-long-uni-staging-long-slot-x-gahwf0exgcedc0b0.canadacentral-01.azurewebsites.net",
			siteName:        "slotprobe-9888-long-unique-hostname-test",
			want:            "staging-long-slot-x",
		},
		{
			name:            "classic mixed case input gives a lowercase slot",
			defaultHostname: "SlotProbe-9888-LNX-Code-Staging.AzureWebsites.net",
			siteName:        "SlotProbe-9888-LNX-Code",
			want:            "staging",
		},
		{
			name:            "unique mixed case input gives a lowercase slot",
			defaultHostname: "SlotProbe-9888-LNX-Uniq-Staging-BMG4FTBPBWGQGMDD.CanadaCentral-01.AzureWebsites.net",
			siteName:        "slotprobe-9888-lnx-uniq",
			want:            "staging",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			slot, err := slotFromHostname(tt.defaultHostname, tt.siteName)
			require.NoError(t, err)
			assert.Equal(t, tt.want, slot)
		})
	}
}

func TestSlotFromHostnameNoSlot(t *testing.T) {
	for _, tt := range []struct {
		name            string
		defaultHostname string
		siteName        string
		wantError       string
	}{
		{
			name:      "empty host name",
			siteName:  "slotprobe-9888-lnx-code",
			wantError: "the default host name is empty",
		},
		{
			name:            "empty site name",
			defaultHostname: "slotprobe-9888-lnx-code.azurewebsites.net",
			wantError:       "the site name is empty",
		},
		{
			name:            "unique domain with a label without hash",
			defaultHostname: "slotprobe-9888-lnx-uniq-staging.canadacentral-01.azurewebsites.net",
			siteName:        "slotprobe-9888-lnx-uniq",
			wantError:       "no hash suffix",
		},
		{
			name:            "unique label of another site",
			defaultHostname: "other-site-staging-bmg4ftbpbwgqgmdd.canadacentral-01.azurewebsites.net",
			siteName:        "slotprobe-9888-lnx-uniq",
			wantError:       "does not start with the site name",
		},
		{
			name:            "unique production label with a shortened site name",
			defaultHostname: "my-very-long-site-name-dkgqfdh8cyewagdn.canadacentral-01.azurewebsites.net",
			siteName:        "my-very-long-site-name-for-a-production-slot",
			wantError:       "shortened site name with no slot part",
		},
		{
			name:            "classic label of another site",
			defaultHostname: "other-site-staging.azurewebsites.net",
			siteName:        "slotprobe-9888-lnx-code",
			wantError:       "does not start with the site name",
		},
		{
			name:            "classic label with an empty slot part",
			defaultHostname: "slotprobe-9888-lnx-code-.azurewebsites.net",
			siteName:        "slotprobe-9888-lnx-code",
			wantError:       "does not start with the site name",
		},
		{
			name:            "unique host name on an unknown domain",
			defaultHostname: "slotprobe-9888-lnx-uniq-dkgqfdh8cyewagdn.usgovvirginia-01.azurewebsites.us",
			siteName:        "slotprobe-9888-lnx-uniq",
			wantError:       "unknown domain",
		},
		{
			name:            "classic host name on an unknown domain",
			defaultHostname: "slotprobe-9888-lnx-code-staging.azurewebsites.us",
			siteName:        "slotprobe-9888-lnx-code",
			wantError:       "unknown domain",
		},
		{
			name:            "custom domain",
			defaultHostname: "www.example.com",
			siteName:        "slotprobe-9888-lnx-code",
			wantError:       "unknown domain",
		},
		{
			name:            "host name without a domain",
			defaultHostname: "slotprobe-9888-lnx-code",
			siteName:        "slotprobe-9888-lnx-code",
			wantError:       "unknown domain",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			slot, err := slotFromHostname(tt.defaultHostname, tt.siteName)
			assert.ErrorContains(t, err, tt.wantError)
			assert.Empty(t, slot)
		})
	}
}

func TestSlot(t *testing.T) {
	t.Setenv("WEBSITE_DEFAULT_HOSTNAME", "slotprobe-9888-lnx-code-staging.azurewebsites.net")
	t.Setenv("WEBSITE_SITE_NAME", "slotprobe-9888-lnx-code")
	slot, err := Slot()
	require.NoError(t, err)
	assert.Equal(t, "staging", slot)

	t.Setenv("WEBSITE_DEFAULT_HOSTNAME", "www.example.com")
	slot, err = Slot()
	assert.EqualError(t, err, `no slot for WEBSITE_DEFAULT_HOSTNAME "www.example.com" and WEBSITE_SITE_NAME "slotprobe-9888-lnx-code": the host name has an unknown domain`)
	assert.Empty(t, slot)
}

func TestSubscriptionID(t *testing.T) {
	assert.Equal(t, "00000000-0000-0000-0000-000000000000",
		SubscriptionID("00000000-0000-0000-0000-000000000000+apm-dotnet-EastUSwebspace-Linux"))
	assert.Equal(t, "", SubscriptionID("no-separator"))
	assert.Equal(t, "", SubscriptionID(""))
}

func TestResourceID(t *testing.T) {
	const siteID = "/subscriptions/Sub/resourcegroups/My_RG/providers/microsoft.web/sites/MySite"
	for _, tt := range []struct {
		name          string
		subscription  string
		resourceGroup string
		siteName      string
		slot          string
		want          string
	}{
		{name: "no slot", subscription: "Sub", resourceGroup: "My_RG", siteName: "MySite", want: siteID},
		{name: "production slot", subscription: "Sub", resourceGroup: "My_RG", siteName: "MySite", slot: ProductionSlot, want: siteID},
		{name: "staging slot", subscription: "Sub", resourceGroup: "My_RG", siteName: "MySite", slot: "staging", want: siteID + "/slots/staging"},
		{name: "missing subscription", resourceGroup: "My_RG", siteName: "MySite", slot: "staging", want: ""},
		{name: "missing resource group", subscription: "Sub", siteName: "MySite", slot: "staging", want: ""},
		{name: "missing site name", subscription: "Sub", resourceGroup: "My_RG", slot: "staging", want: ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, ResourceID(tt.subscription, tt.resourceGroup, tt.siteName, tt.slot))
		})
	}
}
