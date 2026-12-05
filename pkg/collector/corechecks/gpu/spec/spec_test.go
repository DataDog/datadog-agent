// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml

package spec

import (
	"fmt"
	"math"
	"testing"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"

	ddnvml "github.com/DataDog/datadog-agent/pkg/gpu/safenvml"
	nvmltestutil "github.com/DataDog/datadog-agent/pkg/gpu/safenvml/testutil"
	"github.com/DataDog/datadog-agent/pkg/gpu/testutil"
)

func ptrTo[T any](v T) *T {
	return &v
}

func TestLoadSpecNotEmpty(t *testing.T) {
	specs, err := LoadSpecs()
	require.NoError(t, err)

	require.NotEmpty(t, specs.Metrics.MetricPrefix, "metric_prefix should not be empty")
	require.NotEmpty(t, specs.Metrics.Metrics, "metrics should not be empty")
	for name := range specs.Metrics.Metrics {
		require.NotEmpty(t, name, "metric name should not be empty")
	}
	for metricName, metricSpec := range specs.Metrics.Metrics {
		for deviceMode := range metricSpec.Support.DeviceModes {
			require.Containsf(t, []string{"physical", "mig", "mig_parent", "vgpu"}, string(deviceMode), "metric %s has invalid device mode key %q", metricName, deviceMode)
		}
	}

	require.NotEmpty(t, specs.Tags.Tags, "tags should not be empty")
	require.NotEmpty(t, specs.Tags.Tagsets, "tagsets should not be empty")
	for tagsetName, tagsetSpec := range specs.Tags.Tagsets {
		for _, tagName := range tagsetSpec.Tags {
			_, ok := specs.Tags.Tags[tagName]
			require.Truef(t, ok, "tagset %s references unknown tag %s", tagsetName, tagName)
		}
	}

	require.NotEmpty(t, specs.Architectures.Architectures, "architectures should not be empty")
	for name, archSpec := range specs.Architectures.Architectures {
		t.Run(name, func(t *testing.T) {
			require.NotNil(t, archSpec.UnsupportedDeviceModes, "unsupported_device_modes should be present")
		})
	}

	require.NotEmpty(t, specs.Aggregations.Aggregations, "aggregations should not be empty")
	for aggregationName, aggregationSpec := range specs.Aggregations.Aggregations {
		require.NotEmptyf(t, aggregationName, "aggregation name should not be empty")
		require.NotEmptyf(t, aggregationSpec.Description, "aggregation %s should define description", aggregationName)
		require.NotEmptyf(t, aggregationSpec.TimeAggregator, "aggregation %s should define time_aggregator", aggregationName)
		require.NotEmptyf(t, aggregationSpec.GroupAggregator, "aggregation %s should define group_aggregator", aggregationName)
		require.NotEmptyf(t, aggregationSpec.GranularityAggregator, "aggregation %s should define granularity_aggregator", aggregationName)
	}
}

func TestTagSpecUnmarshalYAML(t *testing.T) {
	t.Run("compiles regex", func(t *testing.T) {
		var spec TagSpec

		err := yaml.Unmarshal([]byte(`regex: "^foo$"`), &spec)

		require.NoError(t, err)
		require.NotNil(t, spec.Regex)
		require.True(t, spec.Regex.MatchString("foo"))
		require.False(t, spec.Regex.MatchString("bar"))
	})

	t.Run("rejects invalid regex", func(t *testing.T) {
		var spec TagSpec

		err := yaml.Unmarshal([]byte(`regex: "["`), &spec)

		require.Error(t, err)
		require.ErrorContains(t, err, `compile tag regex "["`)
	})
}

func TestMetricValidatorValidate(t *testing.T) {
	t.Run("range", func(t *testing.T) {
		min := 0.0
		max := 100.0
		validator := &MetricValidator{
			Range: &MetricValidatorRange{Min: &min, Max: &max},
		}

		require.NoError(t, validator.validateDefinition())
		require.NoError(t, validator.Validate(0, nil))
		require.NoError(t, validator.Validate(100, nil))
		require.Error(t, validator.Validate(-1, nil))
		require.Error(t, validator.Validate(101, nil))
	})

	t.Run("values", func(t *testing.T) {
		validator := &MetricValidator{
			Values: []float64{0, 1},
		}

		require.NoError(t, validator.validateDefinition())
		require.NoError(t, validator.Validate(0, nil))
		require.NoError(t, validator.Validate(1, nil))
		require.Error(t, validator.Validate(2, nil))
	})
}

func TestValidateConfigRequirements(t *testing.T) {
	require.NoError(t, validateConfigRequirements("metric", []ConfigFeature{
		ConfigFeatureSystemProbeEBPF,
		ConfigFeatureSystemProbePRM,
	}))
	require.ErrorContains(t, validateConfigRequirements("metric", []ConfigFeature{"unknown"}), `metric "metric" references unknown config feature "unknown"`)
}

func TestMetricValidatorValidateDefinition(t *testing.T) {
	rangeMinZero := 0.0
	rangeMaxOne := 1.0
	rangeMinInvalid := 10.0
	rangeMaxInvalid := 5.0
	nonFinite := math.NaN()

	tests := []struct {
		name      string
		validator *MetricValidator
	}{
		{
			name: "range min greater than max",
			validator: &MetricValidator{
				Range: &MetricValidatorRange{Min: &rangeMinInvalid, Max: &rangeMaxInvalid},
			},
		},
		{
			name:      "empty validator",
			validator: &MetricValidator{},
		},
		{
			name: "both range and values",
			validator: &MetricValidator{
				Range:  &MetricValidatorRange{Min: &rangeMinZero, Max: &rangeMaxOne},
				Values: []float64{0, 1},
			},
		},
		{
			name: "non finite values",
			validator: &MetricValidator{
				Values: []float64{nonFinite},
			},
		},
		{
			name:      "external source missing tolerance",
			validator: &MetricValidator{NvidiaSMI: true},
		},
		{
			name:      "tolerance without external source",
			validator: &MetricValidator{ValueTolerance: &MetricValueTolerance{Absolute: ptrTo(1.0)}},
		},
		{
			name:      "empty tolerance",
			validator: &MetricValidator{NvidiaSMI: true, ValueTolerance: &MetricValueTolerance{}},
		},
		{
			name:      "negative absolute tolerance",
			validator: &MetricValidator{NvidiaSMI: true, ValueTolerance: &MetricValueTolerance{Absolute: ptrTo(-1.0)}},
		},
		{
			name:      "relative tolerance greater than 100",
			validator: &MetricValidator{NvidiaSMI: true, ValueTolerance: &MetricValueTolerance{Relative: ptrTo(101.0)}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Error(t, tt.validator.validateDefinition())
		})
	}
}

func TestMetricValidatorValidateKnownGood(t *testing.T) {
	knownGood := 100.0
	validator := &MetricValidator{
		NvidiaSMI: true,
		ValueTolerance: &MetricValueTolerance{
			Absolute: ptrTo(10.0),
			Relative: ptrTo(5.0),
		},
	}
	require.NoError(t, validator.validateDefinition())
	require.NoError(t, validator.Validate(104, &knownGood))
	require.ErrorContains(t, validator.Validate(106, &knownGood), "relative tolerance")
	require.ErrorContains(t, validator.Validate(100, nil), "known-good value is required")

	t.Run("zero known-good uses zero relative allowance", func(t *testing.T) {
		zero := 0.0
		relativeOnly := &MetricValidator{
			NvidiaSMI:      true,
			ValueTolerance: &MetricValueTolerance{Relative: ptrTo(5.0)},
		}
		require.NoError(t, relativeOnly.validateDefinition())
		require.NoError(t, relativeOnly.Validate(0, &zero))
		require.Error(t, relativeOnly.Validate(0.1, &zero))
	})
}

func TestMetricValidatorUnmarshalRejectsInvalidRange(t *testing.T) {
	var validator MetricValidator

	err := yaml.Unmarshal([]byte("range:\n  min: 10\n  max: 5\n"), &validator)
	require.Error(t, err)
	require.ErrorContains(t, err, "metric validator range min 10 must be less than or equal to max 5")
}

func TestMetricValidatorUnmarshalRejectsNonFiniteValues(t *testing.T) {
	var validator MetricValidator

	err := yaml.Unmarshal([]byte("values: [.nan]\n"), &validator)
	require.Error(t, err)
	require.ErrorContains(t, err, "metric validator values must be finite")
}

func TestGPUConfigCanRunWorkloads(t *testing.T) {
	for _, mode := range AllDeviceModes {
		config := GPUConfig{DeviceMode: mode}
		require.Equalf(t, mode != DeviceModeMIGParent, config.CanRunWorkloads(), "mode %s", mode)
	}
}

// TestLoadedArchitecturesDoNotConfigureUnsupportedModes checks that the architectures spec has no support entry
// for a device mode that the architecture does not support, since nothing reads such an entry.
func TestLoadedArchitecturesDoNotConfigureUnsupportedModes(t *testing.T) {
	archSpecs, err := LoadArchitecturesSpec()
	require.NoError(t, err)

	for name, archSpec := range archSpecs.Architectures {
		for _, support := range archSpec.Support {
			for _, mode := range support.DeviceModes {
				require.Truef(t, IsModeSupportedByArchitecture(archSpec, mode), "architecture %s has a support entry for the unsupported device mode %s", name, mode)
			}
		}
	}
}

func TestArchitecturesSpecValidate(t *testing.T) {
	supportEntry := func(modes ...DeviceMode) ArchitectureSupportSpec {
		return ArchitectureSupportSpec{DeviceModes: modes}
	}

	tests := []struct {
		name          string
		archs         map[string]ArchitectureSpec
		expectedError []string
	}{
		{
			name: "support entries only for supported modes",
			archs: map[string]ArchitectureSpec{
				"pascal": {
					Support:                []ArchitectureSupportSpec{supportEntry(DeviceModePhysical), supportEntry(DeviceModeVGPU)},
					UnsupportedDeviceModes: []DeviceMode{DeviceModeMIG, DeviceModeMIGParent},
				},
				"ampere": {Support: []ArchitectureSupportSpec{supportEntry(DeviceModeMIG, DeviceModeMIGParent, DeviceModeVGPU)}},
			},
		},
		{
			name: "support entry for an unsupported mode",
			archs: map[string]ArchitectureSpec{
				"pascal": {
					Support:                []ArchitectureSupportSpec{supportEntry(DeviceModeMIG, DeviceModeVGPU)},
					UnsupportedDeviceModes: []DeviceMode{DeviceModeMIG},
				},
			},
			expectedError: []string{`architecture pascal: device mode "mig"`},
		},
		{
			name: "every inconsistency is reported",
			archs: map[string]ArchitectureSpec{
				"pascal": {
					Support:                []ArchitectureSupportSpec{supportEntry(DeviceModeMIG, DeviceModeMIGParent)},
					UnsupportedDeviceModes: []DeviceMode{DeviceModeMIG, DeviceModeMIGParent},
				},
				"ada": {
					Support:                []ArchitectureSupportSpec{supportEntry(DeviceModeMIGParent)},
					UnsupportedDeviceModes: []DeviceMode{DeviceModeMIGParent},
				},
			},
			expectedError: []string{`architecture ada: device mode "mig_parent"`, `architecture pascal: device mode "mig"`, `architecture pascal: device mode "mig_parent"`},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := (&ArchitecturesSpec{Architectures: tt.archs}).validate()
			if len(tt.expectedError) == 0 {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			for _, expected := range tt.expectedError {
				require.ErrorContains(t, err, expected)
			}
		})
	}
}

func TestMetricMetadataSpecUnmarshalYAML(t *testing.T) {
	var spec MetricSpec

	err := yaml.Unmarshal([]byte(`
metadata:
  metric_type: gauge
  unit: byte/second
  used_in_dd_ui: true
  description: Example description
  aggregation: absolute_usage
tagsets:
  - device
support:
  unsupported_architectures: []
  device_modes:
    physical: true
    mig: true
    vgpu: true
`), &spec)

	require.NoError(t, err)
	require.NotNil(t, spec.Metadata)
	require.Equal(t, "gauge", spec.Metadata.MetricType)
	require.Equal(t, "byte/second", spec.Metadata.Unit)
	require.True(t, spec.Metadata.UsedInDDUI)
	require.Equal(t, "Example description", spec.Metadata.Description)
	require.Equal(t, "absolute_usage", spec.Metadata.Aggregation)
}

// count is the type of interval deltas such as monotonic counts, which the
// metadata generator lists as count rather than rate.
func TestMetricMetadataSpecUnmarshalYAMLAcceptsCount(t *testing.T) {
	var metadata MetricMetadataSpec
	require.NoError(t, yaml.Unmarshal([]byte("metric_type: count\n"), &metadata))
	require.Equal(t, "count", metadata.MetricType)
}

func TestMetricMetadataSpecUnmarshalYAMLRejectsInvalidMetricType(t *testing.T) {
	var spec MetricSpec

	err := yaml.Unmarshal([]byte(`
metadata:
  metric_type: this-will-never-be-a-valid-metric-type
  unit: byte/second
  description: Example description
tagsets:
  - device
support:
  unsupported_architectures: []
  device_modes:
    physical: true
    mig: true
    vgpu: true
`), &spec)

	require.Error(t, err)
	require.ErrorContains(t, err, `invalid metric_type "this-will-never-be-a-valid-metric-type": must be one of [gauge, count, counter, histogram]`)
}

func TestLoadedMetricsIncludeMetadata(t *testing.T) {
	specs, err := LoadSpecs()
	require.NoError(t, err)

	for metricName, metricSpec := range specs.Metrics.Metrics {
		require.NotNilf(t, metricSpec.Metadata, "metric %s should define metadata", metricName)
		require.NotEmptyf(t, metricSpec.Metadata.MetricType, "metric %s should define metadata.metric_type", metricName)
		require.NotEmptyf(t, metricSpec.Metadata.Description, "metric %s should define metadata.description", metricName)
	}
}

func TestUnsupportedFieldsForModeIncludesHigherNVLinkGenerations(t *testing.T) {
	archSpecs := &ArchitecturesSpec{
		NVLinkGenerations: map[int]FieldSupportSpec{
			1: {SupportedFields: []string{"FI_DEV_NVLINK_LINK_COUNT"}},
			2: {SupportedFields: []string{"FI_DEV_NVLINK_THROUGHPUT_DATA_RX"}},
		},
		C2C: FieldSupportSpec{SupportedFields: []string{"FI_DEV_C2C_LINK_ERROR_INTR"}},
	}
	archSpec := ArchitectureSpec{
		Support: []ArchitectureSupportSpec{
			{
				DeviceModes: []DeviceMode{DeviceModePhysical},
				Capabilities: ArchitectureCapabilitiesOverride{
					NVLink: ptrTo(1),
					C2C:    ptrTo(false),
				},
				UnsupportedFields: []string{"FI_DEV_MEMORY_TEMP"},
			},
		},
	}

	unsupported := archSpec.UnsupportedFieldsForMode(DeviceModePhysical, archSpecs)

	assert.Contains(t, unsupported, "FI_DEV_MEMORY_TEMP")
	assert.NotContains(t, unsupported, "FI_DEV_NVLINK_LINK_COUNT")
	assert.Contains(t, unsupported, "FI_DEV_NVLINK_THROUGHPUT_DATA_RX")
	assert.NotContains(t, unsupported, "FI_DEV_NVSWITCH_CONNECTED_LINK_COUNT")
	assert.Contains(t, unsupported, "FI_DEV_C2C_LINK_ERROR_INTR")
}

func TestSupportsCapabilitiesNVLinkRange(t *testing.T) {
	metricSpec := MetricSpec{Support: MetricSupportSpec{CapabilitiesRequired: MetricCapabilitiesRequired{
		NVLink:    ptrTo(1),
		MaxNVLink: ptrTo(6),
	}}}

	assert.False(t, metricSpec.SupportsCapabilities(ArchitectureCapabilities{NVLink: 0}))
	assert.True(t, metricSpec.SupportsCapabilities(ArchitectureCapabilities{NVLink: 1}))
	assert.True(t, metricSpec.SupportsCapabilities(ArchitectureCapabilities{NVLink: 6}))
	assert.False(t, metricSpec.SupportsCapabilities(ArchitectureCapabilities{NVLink: 7}))
}

func TestValidateCapabilitiesRequired(t *testing.T) {
	require.NoError(t, validateCapabilitiesRequired("m", MetricCapabilitiesRequired{}))
	require.NoError(t, validateCapabilitiesRequired("m", MetricCapabilitiesRequired{NVLink: ptrTo(1), MaxNVLink: ptrTo(1)}))
	require.ErrorContains(t, validateCapabilitiesRequired("m", MetricCapabilitiesRequired{MaxNVLink: ptrTo(6)}), "without capabilities_required.nvlink")
	require.ErrorContains(t, validateCapabilitiesRequired("m", MetricCapabilitiesRequired{NVLink: ptrTo(7), MaxNVLink: ptrTo(6)}), "lower than")
}

// TestMockCapabilitiesMatchArchitectureSpec ensures that for each architecture and supported device mode,
// the NVML mock configured from architectures.yaml returns API behavior that matches the capability flags
// (gpm, unsupported_fields_by_device_mode). This validates that the mock actually applies the spec.
func TestMockCapabilitiesMatchArchitectureSpec(t *testing.T) {
	specs, err := LoadSpecs()
	require.NoError(t, err)

	configs := KnownGPUConfigs(specs)
	for _, config := range configs {
		subtestName := fmt.Sprintf("arch=%s/mode=%s", config.Architecture, config.DeviceMode)
		t.Run(subtestName, func(t *testing.T) {
			archSpec := specs.Architectures.Architectures[config.Architecture]
			opts := BuildMockOptionsForConfig(t, config, specs.Architectures, archSpec)

			nvmltestutil.SetupMockNVML(t, opts...)

			lib, err := ddnvml.GetSafeNvmlLib()
			require.NoError(t, err, "should be able to get NVML lib")
			dev, err := lib.DeviceGetHandleByIndex(0)
			require.NoError(t, err, "should be able to get device 0")

			// gpm -> GpmQueryDeviceSupport(): IsSupportedDevice 1 when enabled, 0 when disabled
			support, err := dev.GpmQueryDeviceSupport()
			require.NoError(t, err, "GpmQueryDeviceSupport should not report an error")
			expected := uint32(0)
			effectiveCapabilities := archSpec.EffectiveCapabilities(config.DeviceMode)
			if effectiveCapabilities.GPM {
				expected = 1
			}
			if config.DeviceMode == DeviceModeVGPU {
				// Mocks model vGPU as not supporting GPM collection even on architectures
				// where physical devices support GPM.
				expected = 0
			}
			assert.Equal(t, expected, support.IsSupportedDevice, "GpmQueryDeviceSupport.IsSupportedDevice should be %d when gpm=%v", expected, effectiveCapabilities.GPM)

			// Check also that GpmSampleGet returns NOT_SUPPORTED when GPM is not supported
			var sample testutil.MockGpmSample
			err = dev.GpmSampleGet(sample)
			if effectiveCapabilities.GPM && config.DeviceMode != DeviceModeVGPU {
				require.NoError(t, err, "GpmSampleGet should not return an error")
			} else {
				require.Error(t, err, "GpmSampleGet should return an error")
				require.True(t, ddnvml.IsUnsupported(err), "GpmSampleGet should return an API_UNSUPPORTED_ON_DEVICE error")
			}

			nvlinkState, err := dev.GetNvLinkState(0)
			if config.Capabilities.NVLink > 0 {
				require.NoError(t, err, "GetNvLinkState should not return an error")
				if config.NVLinkLinkCount > 0 {
					assert.Equal(t, nvml.FEATURE_ENABLED, nvlinkState, "GetNvLinkState should report enabled when NVLink links are active")
				} else {
					assert.Equal(t, nvml.FEATURE_DISABLED, nvlinkState, "GetNvLinkState should report disabled when no NVLink links are active")
				}
			} else {
				require.Error(t, err, "GetNvLinkState should return an error")
				require.True(t, ddnvml.IsUnsupported(err), "GetNvLinkState should return an API_UNSUPPORTED_ON_DEVICE error")
			}

			unsupportedIDs := UnsupportedFieldIDsForConfig(t, specs.Architectures, archSpec, config.DeviceMode)
			unsupportedSet := make(map[uint32]struct{}, len(unsupportedIDs))
			for _, id := range unsupportedIDs {
				unsupportedSet[id] = struct{}{}
			}

			fieldValues := AllConfiguredNVMLFieldValues()
			err = dev.GetFieldValues(fieldValues)
			require.NoError(t, err, "GetFieldValues should not return an error")
			for _, fv := range fieldValues {
				_, isUnsupported := unsupportedSet[fv.FieldId]
				if isUnsupported {
					require.Equal(t, uint32(nvml.ERROR_NOT_SUPPORTED), fv.NvmlReturn, "field id %d should be unsupported", fv.FieldId)
				} else {
					require.Equal(t, uint32(nvml.SUCCESS), fv.NvmlReturn, "field id %d should be supported", fv.FieldId)
				}
			}
		})
	}
}

func TestBuildMockOptionsCreatesCorrectDevices(t *testing.T) {
	modes := []DeviceMode{DeviceModePhysical, DeviceModeMIG, DeviceModeMIGParent, DeviceModeVGPU}
	archSpec, err := LoadArchitecturesSpec()
	require.NoError(t, err)
	archName := "blackwell"
	require.Contains(t, archSpec.Architectures, archName)
	arch := archSpec.Architectures[archName]

	for _, mode := range modes {
		require.True(t, IsModeSupportedByArchitecture(arch, mode))

		t.Run(string(mode), func(t *testing.T) {
			capabilities := arch.EffectiveCapabilities(mode)
			config := GPUConfig{Architecture: archName, DeviceMode: mode, Capabilities: capabilities}
			opts := BuildMockOptionsForConfig(t, config, archSpec, arch)
			nvmltestutil.SetupMockNVML(t, opts...)

			lib, err := ddnvml.GetSafeNvmlLib()
			require.NoError(t, err, "should be able to get NVML lib")

			count, err := lib.DeviceGetCount()
			require.NoError(t, err, "should be able to get device count")
			assert.Equal(t, 1, count, "should be 1 device for physical and vgpu modes")

			for i := 0; i < count; i++ {
				dev, err := lib.DeviceGetHandleByIndex(i)
				require.NoError(t, err, "should be able to get device %d", i)

				isMig, err := dev.IsMigDeviceHandle()
				require.NoError(t, err, "should be able to check if device is a MIG device")
				assert.False(t, isMig, "top-level devices should not be MIG devices")

				virtMode, err := dev.GetVirtualizationMode()
				require.NoError(t, err, "should be able to get virtualization mode")

				migEnabled, _, err := dev.GetMigMode()
				require.NoError(t, err, "should be able to get MIG mode")

				if mode != DeviceModeMIG && mode != DeviceModeMIGParent {
					assert.False(t, isMig, "device %d should not be a MIG device", i)
					if mode == DeviceModeVGPU {
						assert.Equal(t, nvml.GPU_VIRTUALIZATION_MODE_VGPU, virtMode, "virtualization mode should be vGPU for vgpu mode")
					} else {
						assert.Equal(t, nvml.GPU_VIRTUALIZATION_MODE_NONE, virtMode, "virtualization mode should be none for physical device")
					}
				} else {
					assert.Equal(t, nvml.DEVICE_MIG_ENABLE, migEnabled, "MIG mode should be enabled on the parent GPU")
					migChildrenCount, err := dev.GetMaxMigDeviceCount()
					require.NoError(t, err, "should be able to get MIG children count")
					assert.Equal(t, 1, migChildrenCount, "should have 1 MIG child for mig mode")

					for j := 0; j < migChildrenCount; j++ {
						migChild, err := dev.GetMigDeviceHandleByIndex(j)
						require.NoError(t, err, "should be able to get MIG child %d", j)

						migChildIsMig, err := migChild.IsMigDeviceHandle()
						require.NoError(t, err, "should be able to check if MIG child is a MIG device")
						assert.True(t, migChildIsMig, "MIG child %d should be a MIG device", j)

						migChildVirtMode, err := migChild.GetVirtualizationMode()
						require.NoError(t, err, "should be able to get virtualization mode for MIG child")
						assert.Equal(t, nvml.GPU_VIRTUALIZATION_MODE_NONE, migChildVirtMode, "virtualization mode should be none for MIG child")
					}
				}

			}
		})
	}
}
