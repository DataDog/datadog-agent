// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package lldp provides shared LLDP identifier subtype mappings for NDM integrations.
//
// The string values in these maps are Datadog's topology vocabulary (lowercase
// snake case, for example "mac_address"), not the names of any one protocol model.
// SNMP maps LLDP-MIB numeric subtypes onto them, and gNMI normalizes OpenConfig
// names (for example MAC_ADDRESS) into the same values, so both integrations emit
// identical topology and device metadata payloads. Do not change them to match a
// source model's casing.
package lldp
