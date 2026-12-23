// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024-present Datadog, Inc.

package snmp

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/snmp/internal/checkconfig"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/snmp/internal/profile"
	"github.com/DataDog/datadog-agent/pkg/networkdevice/profile/profiledefinition"
)

func TestBuildProfileForSysObjectID_UptimeOverridesAndAutoCandidates(t *testing.T) {
	customUptimeOID := "1.3.6.1.4.1.9999.1.0"
	profile.SetGlobalProfileConfigMap(profile.ProfileConfigMap{
		"profile-with-uptime-override": {
			Definition: profiledefinition.ProfileDefinition{
				Name:         "profile-with-uptime-override",
				SysObjectIDs: profiledefinition.StringArray{"1.3.6.1.4.1.9999.1"},
				Metrics: []profiledefinition.MetricsConfig{
					{
						Symbol: profiledefinition.SymbolConfig{
							OID:         customUptimeOID,
							Name:        checkconfig.UptimeMetricName,
							ScaleFactor: 100,
						},
					},
				},
			},
		},
		"profile-without-uptime-override": {
			Definition: profiledefinition.ProfileDefinition{
				Name:         "profile-without-uptime-override",
				SysObjectIDs: profiledefinition.StringArray{"1.3.6.1.4.1.9999.2"},
				Metrics: []profiledefinition.MetricsConfig{
					{
						Symbol: profiledefinition.SymbolConfig{
							OID:  "1.3.6.1.2.1.2.1.0",
							Name: "ifNumber",
						},
					},
				},
			},
		},
	})
	t.Cleanup(func() {
		profile.SetGlobalProfileConfigMap(nil)
	})

	t.Run("preserves custom profile sysUpTimeInstance override without injecting auto candidates", func(t *testing.T) {
		prof, err := BuildProfileForSysObjectID("1.3.6.1.4.1.9999.1")
		require.NoError(t, err)

		var uptimeOIDs []string
		for _, m := range prof.Metrics {
			if m.IsScalar() && (m.Symbol.Name == checkconfig.UptimeMetricName || m.Symbol.OID == checkconfig.SnmpEngineTimeOID) {
				uptimeOIDs = append(uptimeOIDs, m.Symbol.OID)
			}
		}
		assert.Equal(t, []string{customUptimeOID}, uptimeOIDs)
	})

	t.Run("appends automatic uptime candidates when profile defines no uptime override", func(t *testing.T) {
		prof, err := BuildProfileForSysObjectID("1.3.6.1.4.1.9999.2")
		require.NoError(t, err)

		var uptimeOIDs []string
		for _, m := range prof.Metrics {
			if m.IsScalar() && (m.Symbol.Name == checkconfig.UptimeMetricName || m.Symbol.OID == checkconfig.SnmpEngineTimeOID) {
				uptimeOIDs = append(uptimeOIDs, m.Symbol.OID)
			}
		}
		assert.Equal(t, []string{checkconfig.SysUpTimeOID, checkconfig.SnmpEngineTimeOID}, uptimeOIDs)
	})
}
