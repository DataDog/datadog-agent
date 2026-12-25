// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build tracer && linux

package main

// The import registers the hook that hands the probe runtime to the agent
// when the tracer starts.
import _ "github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/tracerprobes"
