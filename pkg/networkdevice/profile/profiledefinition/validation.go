// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package profiledefinition

import (
	"fmt"
	"regexp"
)

var validMetadataResources = map[string]map[string]bool{
	"device": {
		"name":          true,
		"description":   true,
		"sys_object_id": true,
		"location":      true,
		"serial_number": true,
		"vendor":        true,
		"version":       true,
		"product_name":  true,
		"model":         true,
		"os_name":       true,
		"os_version":    true,
		"os_hostname":   true,
		"type":          true,
	},
	"interface": {
		"name":         true,
		"alias":        true,
		"description":  true,
		"mac_address":  true,
		"admin_status": true,
		"oper_status":  true,
		"type":         true,
	},
}

// SymbolContext represent the context in which the symbol is used
type SymbolContext int64

// ScalarSymbol enums
const (
	ScalarSymbol SymbolContext = iota
	ColumnSymbol
	MetricTagSymbol
	MetadataSymbol
)

// IsLegacyMetrics returns true if one or more metrics config is written in the legacy Python syntax
func IsLegacyMetrics(metrics []MetricsConfig) bool {
	for i := range metrics {
		if metrics[i].IsLegacy() {
			return true
		}
	}
	return false
}

// ValidateEnrichProfile validates a profile and normalizes it.
func ValidateEnrichProfile(profile *ProfileDefinition) []string {
	NormalizeMetrics(profile.Metrics)
	// migrate legacy profile.Device.Vendor to metadata field.
	// TODO this is commented out because it changes existing behavior; uncomment when we want to support this properly.
	// if profile.Device.Vendor != "" {
	// 	dev, ok := profile.Metadata["device"]
	// 	if !ok {
	// 		profile.Metadata["device"] = MetadataResourceConfig{
	// 			Fields: make(map[string]MetadataField),
	// 		}
	// 		dev = profile.Metadata["device"]
	// 	}
	// 	_, ok = dev.Fields["vendor"]
	// 	if !ok {
	// 		dev.Fields["vendor"] = MetadataField{
	// 			Value: profile.Device.Vendor,
	// 		}
	// 	}
	// 	profile.Device.Vendor = ""
	// }
	errors := ValidateEnrichMetadata(profile.Metadata)
	errors = append(errors, ValidateEnrichMetrics(profile.Metrics)...)
	errors = append(errors, ValidateEnrichMetricTags(profile.MetricTags)...)
	return errors
}

// ValidateEnrichMetricTags validates and normalizes metric tags
func ValidateEnrichMetricTags(metricTags []MetricTagConfig) []string {
	var errors []string
	for i := range metricTags {
		errors = append(errors, validateEnrichMetricTag(&metricTags[i])...)
	}
	return errors
}

// ValidateEnrichMetrics will validate MetricsConfig and enrich it.
// Example of enrichment:
// - storage of compiled regex pattern
func ValidateEnrichMetrics(metrics []MetricsConfig) []string {
	var errors []string
	for i := range metrics {
		metricConfig := &metrics[i]
		if !metricConfig.IsScalar() && !metricConfig.IsColumn() {
			errors = append(errors, fmt.Sprintf("either a table symbol or a scalar symbol must be provided: %#v", metricConfig))
		}
		if metricConfig.IsScalar() && metricConfig.IsColumn() {
			errors = append(errors, fmt.Sprintf("table symbol and scalar symbol cannot be both provided: %#v", metricConfig))
		}
		effectiveMetricType := metricConfig.MetricType
		if effectiveMetricType == "" {
			effectiveMetricType = metricConfig.ForcedType
		}
		if metricConfig.IsScalar() {
			errors = append(errors, validateEnrichMetricSymbol(&metricConfig.Symbol, ScalarSymbol, effectiveMetricType)...)
		}
		if metricConfig.IsColumn() {
			for j := range metricConfig.Symbols {
				errors = append(errors, validateEnrichMetricSymbol(&metricConfig.Symbols[j], ColumnSymbol, effectiveMetricType)...)
			}
			if len(metricConfig.MetricTags) == 0 {
				errors = append(errors, fmt.Sprintf("column symbols doesn't have a 'metric_tags' section (%+v), all its metrics will use the same tags; "+
					"if the table has multiple rows, only one row will be submitted; "+
					"please add at least one discriminating metric tag (such as a row index) "+
					"to ensure metrics of all rows are submitted", metricConfig.Symbols))
			}
			for i := range metricConfig.MetricTags {
				metricTag := &metricConfig.MetricTags[i]
				errors = append(errors, validateEnrichMetricTag(metricTag)...)
			}
		}
		// Setting forced_type value to metric_type value for backward compatibility
		if metricConfig.MetricType == "" && metricConfig.ForcedType != "" {
			metricConfig.MetricType = metricConfig.ForcedType
		}
		metricConfig.ForcedType = ""
	}
	return errors
}

// ValidateEnrichMetadata will validate MetadataConfig and enrich it.
func ValidateEnrichMetadata(metadata MetadataConfig) []string {
	var errors []string
	for resName := range metadata {
		_, isValidRes := validMetadataResources[resName]
		if !isValidRes {
			errors = append(errors, "invalid resource: "+resName)
		} else {
			res := metadata[resName]
			for fieldName := range res.Fields {
				_, isValidField := validMetadataResources[resName][fieldName]
				if !isValidField {
					errors = append(errors, fmt.Sprintf("invalid resource (%s) field: %s", resName, fieldName))
					continue
				}
				field := res.Fields[fieldName]
				for i := range field.Symbols {
					errors = append(errors, validateEnrichSymbol(&field.Symbols[i], MetadataSymbol)...)
				}
				if field.Symbol.OID != "" || field.Symbol.HasCandidates() || field.Symbol.SelectionStrategy != "" {
					errors = append(errors, validateEnrichSymbol(&field.Symbol, MetadataSymbol)...)
				}
				res.Fields[fieldName] = field
			}
			metadata[resName] = res
		}
		if resName == "device" && len(metadata[resName].IDTags) > 0 {
			errors = append(errors, "device resource does not support custom id_tags")
		}
		for i := range metadata[resName].IDTags {
			metricTag := &metadata[resName].IDTags[i]
			errors = append(errors, validateEnrichMetricTag(metricTag)...)
		}
	}
	return errors
}

func validateEnrichSymbol(symbol *SymbolConfig, symbolContext SymbolContext) []string {
	return validateEnrichSymbolWithOptions(symbol, symbolContext, false, "")
}

func validateEnrichMetricSymbol(symbol *SymbolConfig, symbolContext SymbolContext, metricType ProfileMetricType) []string {
	return validateEnrichSymbolWithOptions(symbol, symbolContext, false, metricType)
}

func validateEnrichSymbolWithOptions(symbol *SymbolConfig, symbolContext SymbolContext, isCandidate bool, metricType ProfileMetricType) []string {
	var errors []string

	if isCandidate {
		if symbol.HasCandidates() {
			errors = append(errors, "`candidates` cannot be nested inside another candidate")
		}
		if symbol.SelectionStrategy != "" {
			errors = append(errors, "`selection_strategy` cannot be set on a candidate symbol")
		}
	} else if symbol.HasCandidates() || symbol.SelectionStrategy != "" {
		if symbolContext != ScalarSymbol && symbolContext != ColumnSymbol {
			errors = append(errors, "`candidates` and `selection_strategy` can only be used on scalar and table column metric symbols")
		}
	}

	if !isCandidate && symbol.Name == "" {
		errors = append(errors, fmt.Sprintf("symbol name missing: name=`%s` oid=`%s`", symbol.Name, symbol.OID))
	}

	if !isCandidate && symbol.HasCandidates() {
		if symbol.OID != "" {
			errors = append(errors, fmt.Sprintf("symbol `%s` cannot specify both `OID` and `candidates`", symbol.Name))
		}
		if symbol.ExtractValue != "" {
			errors = append(errors, fmt.Sprintf("symbol `%s` cannot specify `extract_value` alongside `candidates`; set it on each candidate instead", symbol.Name))
		}
		if symbol.MatchPattern != "" || symbol.MatchValue != "" {
			errors = append(errors, fmt.Sprintf("symbol `%s` cannot specify `match_pattern` or `match_value` alongside `candidates`; set them on each candidate instead", symbol.Name))
		}
		if symbol.ScaleFactor != 0 || symbol.ScaleFactorString != "" {
			errors = append(errors, fmt.Sprintf("symbol `%s` cannot specify `scale_factor` alongside `candidates`; set it on each candidate instead", symbol.Name))
		}
		if symbol.Format != "" {
			errors = append(errors, fmt.Sprintf("symbol `%s` cannot specify `format` alongside `candidates`; set it on each candidate instead", symbol.Name))
		}
		if symbol.ConstantValueOne {
			errors = append(errors, fmt.Sprintf("symbol `%s` cannot specify `constant_value_one` alongside `candidates`; set it on a candidate instead", symbol.Name))
		}

		strategy := symbol.EffectiveSelectionStrategy()
		switch strategy {
		case MetricSelectionStrategyFirstAvailable, MetricSelectionStrategyMax, MetricSelectionStrategyRolloverSafe:
		default:
			errors = append(errors, fmt.Sprintf("invalid `selection_strategy` `%s` on symbol `%s`", symbol.SelectionStrategy, symbol.Name))
		}

		if strategy == MetricSelectionStrategyRolloverSafe && len(symbol.Candidates) < 2 {
			errors = append(errors, fmt.Sprintf("`selection_strategy: rollover_safe` on symbol `%s` requires at least 2 candidates", symbol.Name))
		}

		if strategy == MetricSelectionStrategyMax || strategy == MetricSelectionStrategyRolloverSafe {
			if symbol.MetricType == ProfileMetricTypeFlagStream || metricType == ProfileMetricTypeFlagStream {
				errors = append(errors, fmt.Sprintf("`metric_type: flag_stream` is not compatible with `selection_strategy: %s` on symbol `%s`", strategy, symbol.Name))
			}
		}

		for i := range symbol.Candidates {
			candidate := &symbol.Candidates[i]
			errors = append(errors, validateEnrichSymbolWithOptions(candidate, symbolContext, true, metricType)...)
			if (strategy == MetricSelectionStrategyMax || strategy == MetricSelectionStrategyRolloverSafe) && candidate.MetricType == ProfileMetricTypeFlagStream {
				errors = append(errors, fmt.Sprintf("`metric_type: flag_stream` on candidate %d is not compatible with `selection_strategy: %s` on symbol `%s`", i, strategy, symbol.Name))
			}
			if strategy == MetricSelectionStrategyRolloverSafe {
				if candidate.ConstantValueOne {
					errors = append(errors, fmt.Sprintf("`constant_value_one` on candidate %d is not compatible with `selection_strategy: rollover_safe` on symbol `%s`", i, symbol.Name))
				}
				if candidate.ScaleFactor < 0 {
					errors = append(errors, fmt.Sprintf("negative `scale_factor` on candidate %d is not compatible with `selection_strategy: rollover_safe` on symbol `%s`", i, symbol.Name))
				}
			}
		}
		return errors
	}

	if !isCandidate && symbol.SelectionStrategy != "" {
		errors = append(errors, fmt.Sprintf("`selection_strategy` cannot be set without `candidates` on symbol `%s`", symbol.Name))
	}

	if symbol.OID == "" {
		if symbolContext == ColumnSymbol && !symbol.ConstantValueOne {
			errors = append(errors, fmt.Sprintf("symbol oid or send_as_one missing: name=`%s` oid=`%s`", symbol.Name, symbol.OID))
		} else if symbolContext != ColumnSymbol {
			errors = append(errors, fmt.Sprintf("symbol oid missing: name=`%s` oid=`%s`", symbol.Name, symbol.OID))
		}
	}
	if symbol.ExtractValue != "" {
		pattern, err := regexp.Compile(symbol.ExtractValue)
		if err != nil {
			errors = append(errors, fmt.Sprintf("cannot compile `extract_value` (%s): %s", symbol.ExtractValue, err.Error()))
		} else {
			symbol.ExtractValueCompiled = pattern
		}
	}
	if symbol.MatchPattern != "" {
		pattern, err := regexp.Compile(symbol.MatchPattern)
		if err != nil {
			errors = append(errors, fmt.Sprintf("cannot compile `extract_value` (%s): %s", symbol.ExtractValue, err.Error()))
		} else {
			symbol.MatchPatternCompiled = pattern
		}
	}
	if symbolContext != ColumnSymbol && symbol.ConstantValueOne {
		errors = append(errors, "`constant_value_one` cannot be used outside of tables")
	}
	if (symbolContext != ColumnSymbol && symbolContext != ScalarSymbol) && symbol.MetricType != "" {
		errors = append(errors, "`metric_type` cannot be used outside scalar/table metric symbols and metrics root")
	}
	return errors
}
func validateEnrichMetricTag(metricTag *MetricTagConfig) []string {
	var errors []string
	if (metricTag.Column.OID != "" || metricTag.Column.Name != "") && (metricTag.Symbol.OID != "" || metricTag.Symbol.Name != "") {
		errors = append(errors, fmt.Sprintf("metric tag symbol and column cannot be both declared: symbol=%v, column=%v", metricTag.Symbol, metricTag.Column))
	}

	// Move deprecated metricTag.Column to metricTag.Symbol
	if metricTag.Column.OID != "" || metricTag.Column.Name != "" {
		metricTag.Symbol = SymbolConfigCompat(metricTag.Column)
		metricTag.Column = SymbolConfig{}
	}

	// OID/Name to Symbol harmonization:
	// When users declare metric tag like:
	//   metric_tags:
	//     - OID: 1.2.3
	//       symbol: aSymbol
	// this will lead to OID stored as MetricTagConfig.OID  and name stored as MetricTagConfig.Symbol.Name
	// When this happens, we harmonize by moving MetricTagConfig.OID to MetricTagConfig.Symbol.OID.
	if metricTag.OID != "" && metricTag.Symbol.OID != "" {
		errors = append(errors, fmt.Sprintf("metric tag OID and symbol.OID cannot be both declared: OID=%s, symbol.OID=%s", metricTag.OID, metricTag.Symbol.OID))
	}
	if metricTag.OID != "" && metricTag.Symbol.OID == "" {
		metricTag.Symbol.OID = metricTag.OID
		metricTag.OID = ""
	}
	if metricTag.Symbol.OID != "" || metricTag.Symbol.Name != "" || len(metricTag.Symbol.Candidates) > 0 || metricTag.Symbol.SelectionStrategy != "" {
		symbol := SymbolConfig(metricTag.Symbol)
		errors = append(errors, validateEnrichSymbol(&symbol, MetricTagSymbol)...)
		metricTag.Symbol = SymbolConfigCompat(symbol)
	}
	if metricTag.Match != "" {
		pattern, err := regexp.Compile(metricTag.Match)
		if err != nil {
			errors = append(errors, fmt.Sprintf("cannot compile `match` (`%s`): %s", metricTag.Match, err.Error()))
		} else {
			metricTag.Pattern = pattern
		}
		if len(metricTag.Tags) == 0 {
			errors = append(errors, fmt.Sprintf("`tags` mapping must be provided if `match` (`%s`) is defined", metricTag.Match))
		}
	}
	if len(metricTag.Mapping) > 0 && metricTag.Tag == "" {
		errors = append(errors, fmt.Sprintf("``tag` must be provided if `mapping` (`%s`) is defined", metricTag.Mapping))
	}
	for _, transform := range metricTag.IndexTransform {
		if transform.Start > transform.End {
			errors = append(errors, fmt.Sprintf("transform rule end should be greater than start. Invalid rule: %#v", transform))
		}
	}
	return errors
}
