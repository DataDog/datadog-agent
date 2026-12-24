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

func TestBuildProfileForSysObjectID_UptimeDefaultAndOverrides(t *testing.T) {
	customUptimeOID := "1.3.6.1.4.1.9999.1.0"
	snmpEngineTimeOID := "1.3.6.1.6.3.10.2.1.3.0"

	profile.SetGlobalProfileConfigMap(profile.ProfileConfigMap{
		"profile-with-single-uptime-override": {
			Definition: profiledefinition.ProfileDefinition{
				Name:         "profile-with-single-uptime-override",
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
		"profile-with-multi-oid-uptime-override": {
			Definition: profiledefinition.ProfileDefinition{
				Name:         "profile-with-multi-oid-uptime-override",
				SysObjectIDs: profiledefinition.StringArray{"1.3.6.1.4.1.9999.2"},
				Metrics: []profiledefinition.MetricsConfig{
					{
						Symbol: profiledefinition.SymbolConfig{
							Name:              checkconfig.UptimeMetricName,
							MetricType:        profiledefinition.ProfileMetricTypeGauge,
							SelectionStrategy: profiledefinition.MetricSelectionStrategyRolloverSafe,
							Candidates: []profiledefinition.SymbolConfig{
								{OID: checkconfig.SysUpTimeOID, Name: "sysUpTime"},
								{OID: snmpEngineTimeOID, Name: "snmpEngineTime", ScaleFactor: 100},
							},
						},
					},
				},
			},
		},
		"profile-without-uptime-override": {
			Definition: profiledefinition.ProfileDefinition{
				Name:         "profile-without-uptime-override",
				SysObjectIDs: profiledefinition.StringArray{"1.3.6.1.4.1.9999.3"},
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

	t.Run("preserves single-OID sysUpTimeInstance override without duplicating default", func(t *testing.T) {
		prof, err := BuildProfileForSysObjectID("1.3.6.1.4.1.9999.1")
		require.NoError(t, err)

		var uptimeMetrics []profiledefinition.MetricsConfig
		for _, m := range prof.Metrics {
			if m.IsScalar() && m.Symbol.Name == checkconfig.UptimeMetricName {
				uptimeMetrics = append(uptimeMetrics, m)
			}
		}
		require.Len(t, uptimeMetrics, 1)
		assert.Equal(t, customUptimeOID, uptimeMetrics[0].Symbol.OID)
	})

	t.Run("preserves multi-OID sysUpTimeInstance override without duplicating default", func(t *testing.T) {
		prof, err := BuildProfileForSysObjectID("1.3.6.1.4.1.9999.2")
		require.NoError(t, err)

		var uptimeMetrics []profiledefinition.MetricsConfig
		for _, m := range prof.Metrics {
			if m.IsScalar() && m.Symbol.Name == checkconfig.UptimeMetricName {
				uptimeMetrics = append(uptimeMetrics, m)
			}
		}
		require.Len(t, uptimeMetrics, 1)
		assert.Equal(t, profiledefinition.MetricSelectionStrategyRolloverSafe, uptimeMetrics[0].Symbol.SelectionStrategy)
		require.Len(t, uptimeMetrics[0].Symbol.Candidates, 2)
		assert.Equal(t, checkconfig.SysUpTimeOID, uptimeMetrics[0].Symbol.Candidates[0].OID)
		assert.Equal(t, snmpEngineTimeOID, uptimeMetrics[0].Symbol.Candidates[1].OID)
	})

	t.Run("keeps built-in sysUpTime default only when profile defines no uptime override", func(t *testing.T) {
		prof, err := BuildProfileForSysObjectID("1.3.6.1.4.1.9999.3")
		require.NoError(t, err)

		var uptimeMetrics []profiledefinition.MetricsConfig
		for _, m := range prof.Metrics {
			if m.IsScalar() && (m.Symbol.Name == checkconfig.UptimeMetricName || m.Symbol.OID == snmpEngineTimeOID) {
				uptimeMetrics = append(uptimeMetrics, m)
			}
		}
		require.Len(t, uptimeMetrics, 1)
		assert.Equal(t, checkconfig.SysUpTimeOID, uptimeMetrics[0].Symbol.OID)
		assert.Equal(t, checkconfig.UptimeMetricName, uptimeMetrics[0].Symbol.Name)
	})
}
