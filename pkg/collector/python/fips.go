// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build python

// Package python implements the layer to interact with the Python interpreter.
package python

// pythonFIPSMode is the OpenSSL FIPS mode of the embedded interpreter, as reported
// by its `_hashlib`: -1 unknown, 0 not enabled, 1 enabled. It stays -1 until the
// interpreter is initialized.
var pythonFIPSMode = -1

// GetPythonFIPSMode returns the OpenSSL FIPS mode of the embedded interpreter:
// -1 unknown (or the agent was built without python), 0 not enabled, 1 enabled.
func GetPythonFIPSMode() int {
	return pythonFIPSMode
}

// pythonFIPSMismatchWarning returns a warning to log when the agent's own crypto
// is FIPS-enabled but Python's OpenSSL is not, since Python-based checks would
// then run with non-FIPS-compliant cryptography. Empty when there is no mismatch.
func pythonFIPSMismatchWarning(goFIPSEnabled bool, pythonFIPSMode int) string {
	if !goFIPSEnabled {
		return ""
	}
	switch pythonFIPSMode {
	case 0:
		return "FIPS mode is enabled in the agent but Python's OpenSSL is not FIPS-enabled: " +
			"Python-based checks will run with non-FIPS-compliant cryptography"
	case -1:
		return "FIPS mode is enabled in the agent but Python's OpenSSL FIPS mode could not be determined"
	}
	return ""
}
