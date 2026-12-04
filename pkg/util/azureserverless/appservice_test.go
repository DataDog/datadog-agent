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

// TestSlotFromHostname has the host names and site names of App Service
// apps, and a few mixed case versions of them.
func TestSlotFromHostname(t *testing.T) {
	for _, tt := range []struct {
		name            string
		defaultHostname string
		siteName        string
		want            string
		wantShortened   bool
	}{
		{
			name:            "hc9888-c40-classic-abcdefgh-ijklmnopqrst production",
			defaultHostname: "hc9888-c40-classic-abcdefgh-ijklmnopqrst.azurewebsites.net",
			siteName:        "hc9888-c40-classic-abcdefgh-ijklmnopqrst",
			want:            ProductionSlot,
		},
		{
			name:            "hc9888-c40-classic-abcdefgh-ijklmnopqrst qa",
			defaultHostname: "hc9888-c40-classic-abcdefgh-ijklmnopqrst-qa.azurewebsites.net",
			siteName:        "hc9888-c40-classic-abcdefgh-ijklmnopqrst",
			want:            "qa",
		},
		{
			name:            "hc9888-c40-classic-abcdefgh-ijklmnopqrst stagingxlongxslotx",
			defaultHostname: "hc9888-c40-classic-abcdefgh-ijklmnopqrst-stagingxlongxslotx.azurewebsites.net",
			siteName:        "hc9888-c40-classic-abcdefgh-ijklmnopqrst",
			want:            "stagingxlongxslotx",
			wantShortened:   true,
		},
		{
			name:            "hc9888-c60-classic-abcdefgh-ijklmnop-qrstuvwx-yzabcdef-ghijk production",
			defaultHostname: "hc9888-c60-classic-abcdefgh-ijklmnop-qrstuvwx-yzabcdef-ghijk.azurewebsites.net",
			siteName:        "hc9888-c60-classic-abcdefgh-ijklmnop-qrstuvwx-yzabcdef-ghijk",
			want:            ProductionSlot,
		},
		{
			name:            "hc9888-c60-classic-abcdefgh-ijklmnop-qrstuvwx-yzabcdef-ghijk qa",
			defaultHostname: "hc9888-c60-classic-abcdefgh-ijklmnop-qrs-qa.azurewebsites.net",
			siteName:        "hc9888-c60-classic-abcdefgh-ijklmnop-qrstuvwx-yzabcdef-ghijk",
			want:            "qa",
		},
		{
			name:            "hc9888-e1-abcdefghijklm-api-prod production",
			defaultHostname: "hc9888-e1-abcdefghijklm-api-prod-chaqfvghanecexc3.canadacentral-01.azurewebsites.net",
			siteName:        "hc9888-e1-abcdefghijklm-api-prod",
			want:            ProductionSlot,
		},
		{
			name:            "hc9888-e1-abcdefghijklm-api-prod api",
			defaultHostname: "hc9888-e1-abcdefghijklm-api-gfdhgghvetb3b5dp.canadacentral-01.azurewebsites.net",
			siteName:        "hc9888-e1-abcdefghijklm-api-prod",
			want:            "api",
		},
		{
			name:            "hc9888-e1-abcdefghijklm-api-prod api-qa",
			defaultHostname: "hc9888-e1-abcdefghijklm-api-qa-esbehxdrc0eudufn.canadacentral-01.azurewebsites.net",
			siteName:        "hc9888-e1-abcdefghijklm-api-prod",
			want:            "api-qa",
		},
		{
			name:            "hc9888-e3-abcdefghijkl-mnop production",
			defaultHostname: "hc9888-e3-abcdefghijkl-mnop-bcgzhjbzefgphbfu.canadacentral-01.azurewebsites.net",
			siteName:        "hc9888-e3-abcdefghijkl-mnop",
			want:            ProductionSlot,
		},
		{
			name:            "hc9888-e3-abcdefghijkl-mnop qa",
			defaultHostname: "hc9888-e3-abcdefghijkl--qa-dff9b5a4e4g3ethh.canadacentral-01.azurewebsites.net",
			siteName:        "hc9888-e3-abcdefghijkl-mnop",
			want:            "qa",
		},
		{
			name:            "hc9888-e4-classic-abcdefghijklmnopqrstuv-a production",
			defaultHostname: "hc9888-e4-classic-abcdefghijklmnopqrstuv-a.azurewebsites.net",
			siteName:        "hc9888-e4-classic-abcdefghijklmnopqrstuv-a",
			want:            ProductionSlot,
		},
		{
			name:            "hc9888-e4-classic-abcdefghijklmnopqrstuv-a a-qa",
			defaultHostname: "hc9888-e4-classic-abcdefghijklmnopqrstuv-a-qa.azurewebsites.net",
			siteName:        "hc9888-e4-classic-abcdefghijklmnopqrstuv-a",
			want:            "a-qa",
		},
		{
			name:            "hc9888-my-app-api-prod production",
			defaultHostname: "hc9888-my-app-api-prod-erazgfaxa8ayetcu.canadacentral-01.azurewebsites.net",
			siteName:        "hc9888-my-app-api-prod",
			want:            ProductionSlot,
		},
		{
			name:            "hc9888-my-app-api-prod api-staging",
			defaultHostname: "hc9888-my-app-api-prod-api-staging-gggzbvbvf8enfpgh.canadacentral-01.azurewebsites.net",
			siteName:        "hc9888-my-app-api-prod",
			want:            "api-staging",
		},
		{
			name:            "hc9888-u24-abcdefghijklm production",
			defaultHostname: "hc9888-u24-abcdefghijklm-gha2a6hjfqftftgf.canadacentral-01.azurewebsites.net",
			siteName:        "hc9888-u24-abcdefghijklm",
			want:            ProductionSlot,
		},
		{
			name:            "hc9888-u24-abcdefghijklm qa",
			defaultHostname: "hc9888-u24-abcdefghijkl-qa-dkdxgbcehxeyfcb9.canadacentral-01.azurewebsites.net",
			siteName:        "hc9888-u24-abcdefghijklm",
			want:            "qa",
		},
		{
			name:            "hc9888-u24-abcdefghijklm slot-of-nineteen-ch",
			defaultHostname: "hc9888-u24-abcdefghijkl-slot-of-nineteen-ch-fbbwdebzd6ddfyck.canadacentral-01.azurewebsites.net",
			siteName:        "hc9888-u24-abcdefghijklm",
			want:            "slot-of-nineteen-ch",
		},
		{
			name:            "hc9888-u24-abcdefghijklm staging",
			defaultHostname: "hc9888-u24-abcdefghijkl-staging-g9hdgcfrb4g6atck.canadacentral-01.azurewebsites.net",
			siteName:        "hc9888-u24-abcdefghijklm",
			want:            "staging",
		},
		{
			name:            "hc9888-u30-abcd-efgh-ijkl-mnop production",
			defaultHostname: "hc9888-u30-abcd-efgh-ijkl-mnop-d0cmebhpdpc4f9at.canadacentral-01.azurewebsites.net",
			siteName:        "hc9888-u30-abcd-efgh-ijkl-mnop",
			want:            ProductionSlot,
		},
		{
			name:            "hc9888-u30-abcd-efgh-ijkl-mnop qa",
			defaultHostname: "hc9888-u30-abcd-efgh-ij-qa-hwgnf9h0gra7epe9.canadacentral-01.azurewebsites.net",
			siteName:        "hc9888-u30-abcd-efgh-ijkl-mnop",
			want:            "qa",
		},
		{
			name:            "hc9888-u30-abcd-efgh-ijkl-mnop slot-of-nineteen-ch",
			defaultHostname: "hc9888-u30-abcd-efgh-ij-slot-of-nineteen-ch-h7esfgdzgkc2a0by.canadacentral-01.azurewebsites.net",
			siteName:        "hc9888-u30-abcd-efgh-ijkl-mnop",
			want:            "slot-of-nineteen-ch",
		},
		{
			name:            "hc9888-u30-abcd-efgh-ijkl-mnop staging",
			defaultHostname: "hc9888-u30-abcd-efgh-ij-staging-djcebbg8f3hkb4b0.canadacentral-01.azurewebsites.net",
			siteName:        "hc9888-u30-abcd-efgh-ijkl-mnop",
			want:            "staging",
		},
		{
			name:            "hc9888-u43-abcdefghijklmnopqrstuvwxyz012345 production",
			defaultHostname: "hc9888-u43-abcdefghijklmnopqrstuvwxyz012345-crfkechsehexdacj.canadacentral-01.azurewebsites.net",
			siteName:        "hc9888-u43-abcdefghijklmnopqrstuvwxyz012345",
			want:            ProductionSlot,
		},
		{
			name:            "hc9888-u43-abcdefghijklmnopqrstuvwxyz012345 qa",
			defaultHostname: "hc9888-u43-abcdefghijkl-qa-f0buhnfneuaxgeh5.canadacentral-01.azurewebsites.net",
			siteName:        "hc9888-u43-abcdefghijklmnopqrstuvwxyz012345",
			want:            "qa",
		},
		{
			name:            "hc9888-u43-abcdefghijklmnopqrstuvwxyz012345 slot-name-twenty-two-c",
			defaultHostname: "hc9888-u43-abcdefghijkl-slot-name-twenty-two-c-csfzfvdzgfe7ehh4.canadacentral-01.azurewebsites.net",
			siteName:        "hc9888-u43-abcdefghijklmnopqrstuvwxyz012345",
			want:            "slot-name-twenty-two-c",
		},
		{
			name:            "hc9888-u43-abcdefghijklmnopqrstuvwxyz012345 slot-of-nineteen-ch",
			defaultHostname: "hc9888-u43-abcdefghijkl-slot-of-nineteen-ch-bub9awbgf9f3b3a8.canadacentral-01.azurewebsites.net",
			siteName:        "hc9888-u43-abcdefghijklmnopqrstuvwxyz012345",
			want:            "slot-of-nineteen-ch",
		},
		{
			name:            "hc9888-u43-abcdefghijklmnopqrstuvwxyz012345 slot-of-twenty-chars",
			defaultHostname: "hc9888-u43-abcdefghijkl-slot-of-twenty-chars-hbhbg0cebwg6bqdx.canadacentral-01.azurewebsites.net",
			siteName:        "hc9888-u43-abcdefghijklmnopqrstuvwxyz012345",
			want:            "slot-of-twenty-chars",
		},
		{
			name:            "hc9888-u43-abcdefghijklmnopqrstuvwxyz012345 staging",
			defaultHostname: "hc9888-u43-abcdefghijkl-staging-cqerbdczfhbzbkhf.canadacentral-01.azurewebsites.net",
			siteName:        "hc9888-u43-abcdefghijklmnopqrstuvwxyz012345",
			want:            "staging",
		},
		{
			name:            "slotprobe-9888-lnx-code production",
			defaultHostname: "slotprobe-9888-lnx-code.azurewebsites.net",
			siteName:        "slotprobe-9888-lnx-code",
			want:            ProductionSlot,
		},
		{
			name:            "slotprobe-9888-lnx-code qa",
			defaultHostname: "slotprobe-9888-lnx-code-qa.azurewebsites.net",
			siteName:        "slotprobe-9888-lnx-code",
			want:            "qa",
		},
		{
			name:            "slotprobe-9888-lnx-code staging-long-slot-x",
			defaultHostname: "slotprobe-9888-lnx-code-staging-long-slot-x.azurewebsites.net",
			siteName:        "slotprobe-9888-lnx-code",
			want:            "staging-long-slot-x",
		},
		{
			name:            "slotprobe-9888-lnx-code staging",
			defaultHostname: "slotprobe-9888-lnx-code-staging.azurewebsites.net",
			siteName:        "slotprobe-9888-lnx-code",
			want:            "staging",
		},
		{
			name:            "slotprobe-9888-lnx-ctr production",
			defaultHostname: "slotprobe-9888-lnx-ctr.azurewebsites.net",
			siteName:        "slotprobe-9888-lnx-ctr",
			want:            ProductionSlot,
		},
		{
			name:            "slotprobe-9888-lnx-ctr staging",
			defaultHostname: "slotprobe-9888-lnx-ctr-staging.azurewebsites.net",
			siteName:        "slotprobe-9888-lnx-ctr",
			want:            "staging",
		},
		{
			name:            "slotprobe-9888-lnx-uniq production",
			defaultHostname: "slotprobe-9888-lnx-uniq-dkgqfdh8cyewagdn.canadacentral-01.azurewebsites.net",
			siteName:        "slotprobe-9888-lnx-uniq",
			want:            ProductionSlot,
		},
		{
			name:            "slotprobe-9888-lnx-uniq staging",
			defaultHostname: "slotprobe-9888-lnx-uniq-staging-bmg4ftbpbwgqgmdd.canadacentral-01.azurewebsites.net",
			siteName:        "slotprobe-9888-lnx-uniq",
			want:            "staging",
		},
		{
			name:            "slotprobe-9888-long-classic-hostname-tst production",
			defaultHostname: "slotprobe-9888-long-classic-hostname-tst.azurewebsites.net",
			siteName:        "slotprobe-9888-long-classic-hostname-tst",
			want:            ProductionSlot,
		},
		{
			name:            "slotprobe-9888-long-classic-hostname-tst staging",
			defaultHostname: "slotprobe-9888-long-classic-hostname-tst-staging.azurewebsites.net",
			siteName:        "slotprobe-9888-long-classic-hostname-tst",
			want:            "staging",
		},
		{
			name:            "slotprobe-9888-long-unique-hostname-test production",
			defaultHostname: "slotprobe-9888-long-unique-hostname-test-e4hxf7b2fgfhezbc.canadacentral-01.azurewebsites.net",
			siteName:        "slotprobe-9888-long-unique-hostname-test",
			want:            ProductionSlot,
		},
		{
			name:            "slotprobe-9888-long-unique-hostname-test staging",
			defaultHostname: "slotprobe-9888-long-uni-staging-cxg7hbh8hxghhphj.canadacentral-01.azurewebsites.net",
			siteName:        "slotprobe-9888-long-unique-hostname-test",
			want:            "staging",
		},
		{
			name:            "slotprobe-9888-long-unique-hostname-test staging-long-slot-x",
			defaultHostname: "slotprobe-9888-long-uni-staging-long-slot-x-gahwf0exgcedc0b0.canadacentral-01.azurewebsites.net",
			siteName:        "slotprobe-9888-long-unique-hostname-test",
			want:            "staging-long-slot-x",
		},
		{
			name:            "slotprobe-9888-win-dotnet production",
			defaultHostname: "slotprobe-9888-win-dotnet.azurewebsites.net",
			siteName:        "slotprobe-9888-win-dotnet",
			want:            ProductionSlot,
		},
		{
			name:            "slotprobe-9888-win-dotnet staging",
			defaultHostname: "slotprobe-9888-win-dotnet-staging.azurewebsites.net",
			siteName:        "slotprobe-9888-win-dotnet",
			want:            "staging",
		},
		{
			name:            "slotprobe-9888-win-node production",
			defaultHostname: "slotprobe-9888-win-node.azurewebsites.net",
			siteName:        "slotprobe-9888-win-node",
			want:            ProductionSlot,
		},
		{
			name:            "slotprobe-9888-win-node staging",
			defaultHostname: "slotprobe-9888-win-node-staging.azurewebsites.net",
			siteName:        "slotprobe-9888-win-node",
			want:            "staging",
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
			if tt.wantShortened {
				require.ErrorIs(t, err, ErrSlotNameMayBeShortened)
			} else {
				require.NoError(t, err)
			}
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
			wantError:       "does not start with the site prefix",
		},
		{
			name:            "unique label with the start of the site name and no slot part",
			defaultHostname: "my-very-long-site-name-dkgqfdh8cyewagdn.canadacentral-01.azurewebsites.net",
			siteName:        "my-very-long-site-name-for-a-slot",
			wantError:       "does not start with the site prefix",
		},
		{
			name:            "unique label that starts with a part of a short site name",
			defaultHostname: "my-app-api-staging-gggzbvbvf8enfpgh.canadacentral-01.azurewebsites.net",
			siteName:        "my-app-api-prod",
			wantError:       "does not start with the site prefix",
		},
		{
			name:            "unique slot label with the full site name instead of the site prefix",
			defaultHostname: "hc9888-u30-abcd-efgh-ijkl-mnop-staging-djcebbg8f3hkb4b0.canadacentral-01.azurewebsites.net",
			siteName:        "hc9888-u30-abcd-efgh-ijkl-mnop",
			wantError:       "does not start with the site prefix",
		},
		{
			name:            "classic slot label with the full site name instead of the site prefix",
			defaultHostname: "hc9888-c60-classic-abcdefgh-ijklmnop-qrstuvwx-yzabcdef-ghijk-qa.azurewebsites.net",
			siteName:        "hc9888-c60-classic-abcdefgh-ijklmnop-qrstuvwx-yzabcdef-ghijk",
			wantError:       "does not start with the site prefix",
		},
		{
			name:            "classic label of another site",
			defaultHostname: "other-site-staging.azurewebsites.net",
			siteName:        "slotprobe-9888-lnx-code",
			wantError:       "does not start with the site prefix",
		},
		{
			name:            "classic label with an empty slot part",
			defaultHostname: "slotprobe-9888-lnx-code-.azurewebsites.net",
			siteName:        "slotprobe-9888-lnx-code",
			wantError:       "does not start with the site prefix",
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

func TestSlotFromEnvironment(t *testing.T) {
	const (
		siteName        = "slotprobe-9888-lnx-code"
		stagingHostname = "slotprobe-9888-lnx-code-staging.azurewebsites.net"
	)
	for _, tt := range []struct {
		name            string
		goos            string
		setting         string
		defaultHostname string
		want            string
		wantError       string
	}{
		{name: "setting on linux", goos: "linux", setting: "staging", want: "staging"},
		{name: "setting on windows", goos: "windows", setting: "staging", want: "staging"},
		{name: "setting with uppercase letters and spaces", goos: "linux", setting: " Staging ", want: "staging"},
		{name: "production setting", goos: "linux", setting: "Production", want: ProductionSlot},
		{name: "setting before a host name of another slot", goos: "windows", setting: "qa", defaultHostname: stagingHostname, want: "qa"},
		{
			name:            "invalid setting without a fallback to the host name",
			goos:            "windows",
			setting:         "staging_1",
			defaultHostname: stagingHostname,
			wantError:       `DD_AAS_SLOT_NAME "staging_1" is not a valid slot name`,
		},
		{name: "setting with spaces only is not set", goos: "linux", setting: "  ", defaultHostname: stagingHostname, wantError: "DD_AAS_SLOT_NAME is not set"},
		{name: "no setting on linux ignores the host name", goos: "linux", defaultHostname: stagingHostname, wantError: "DD_AAS_SLOT_NAME is not set"},
		{name: "no setting on windows uses the host name", goos: "windows", defaultHostname: stagingHostname, want: "staging"},
		{
			name:            "no setting on windows and an unknown host name",
			goos:            "windows",
			defaultHostname: "www.example.com",
			wantError:       `DD_AAS_SLOT_NAME is not set, so the slot comes from WEBSITE_DEFAULT_HOSTNAME "www.example.com" and WEBSITE_SITE_NAME "slotprobe-9888-lnx-code": the host name has an unknown domain`,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			env := map[string]string{
				"DD_AAS_SLOT_NAME":         tt.setting,
				"WEBSITE_DEFAULT_HOSTNAME": tt.defaultHostname,
				"WEBSITE_SITE_NAME":        siteName,
			}
			slot, err := slotFromEnvironment(tt.goos, func(name string) string { return env[name] })
			if tt.wantError != "" {
				assert.EqualError(t, err, tt.wantError)
				assert.Empty(t, slot)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, slot)
		})
	}
}

func TestSlotNameMayBeShortened(t *testing.T) {
	env := map[string]string{
		"WEBSITE_DEFAULT_HOSTNAME": "hc9888-c40-classic-abcdefgh-ijklmnopqrst-stagingxlongxslotx.azurewebsites.net",
		"WEBSITE_SITE_NAME":        "hc9888-c40-classic-abcdefgh-ijklmnopqrst",
	}
	slot, err := slotFromEnvironment("windows", func(name string) string { return env[name] })
	require.ErrorIs(t, err, ErrSlotNameMayBeShortened)
	assert.EqualError(t, err, `DD_AAS_SLOT_NAME is not set, so the slot comes from WEBSITE_DEFAULT_HOSTNAME "hc9888-c40-classic-abcdefgh-ijklmnopqrst-stagingxlongxslotx.azurewebsites.net" and WEBSITE_SITE_NAME "hc9888-c40-classic-abcdefgh-ijklmnopqrst": the first label of the host name has the maximum length of a classic slot label, so the slot name "stagingxlongxslotx" can be the start of a longer name`)
	assert.Equal(t, "stagingxlongxslotx", slot, "the slot comes with the error")
}

func TestSlot(t *testing.T) {
	t.Setenv("DD_AAS_SLOT_NAME", "Staging")
	slot, err := Slot()
	require.NoError(t, err)
	assert.Equal(t, "staging", slot)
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
