// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build !python

// Package python implements the layer to interact with the Python interpreter.
package python

// GetPythonFIPSMode returns -1 (unknown) because the agent was built without python.
func GetPythonFIPSMode() int {
	return -1
}
