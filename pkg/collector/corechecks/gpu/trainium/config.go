// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package trainium contains the Trainium core check, which collects the metrics of
// AWS Neuron devices (Trainium and Inferentia2) from the Neuron driver's sysfs files.
package trainium

// CheckName defines the name of the Trainium check
const CheckName = "trainium"
