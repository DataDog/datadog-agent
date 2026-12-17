// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml

package safenvsdm

import (
	"errors"
	"fmt"
)

var (
	// ErrSymbolNotAvailable indicates a non-critical libnvsdm symbol is missing in
	// the loaded library version.
	ErrSymbolNotAvailable = errors.New("nvsdm symbol not available")
	// ErrNotInitialized indicates the library has not been initialized.
	ErrNotInitialized = errors.New("nvsdm library not initialized")
	// ErrLibraryLoad indicates libnvsdm could not be loaded via dlopen.
	ErrLibraryLoad = errors.New("failed to load libnvsdm")
)

// Return mirrors nvsdmRet_t from nvsdm.h.
type Return uint32

const (
	Success                     Return = 0
	ErrorUninitialized          Return = 1
	ErrorNotSupported           Return = 2
	ErrorInvalidArg             Return = 3
	ErrorInsufficientSize       Return = 4
	ErrorVersionNotSupported    Return = 5
	ErrorMemory                 Return = 6
	ErrorDeviceDiscoveryFailure Return = 7
	ErrorLibraryLoad            Return = 8
	ErrorFunctionNotFound       Return = 9
	ErrorInvalidCtr             Return = 10
	ErrorTelemetryRead          Return = 11
	ErrorDeviceNotFound         Return = 12
	ErrorUMADInit               Return = 13
	ErrorUMADLibCall            Return = 14
	ErrorMADLibCall             Return = 15
	ErrorNLSocketOpenFailed     Return = 16
	ErrorNLSocketBindFailed     Return = 17
	ErrorNLSocketSendFailed     Return = 18
	ErrorNLSocketRecvFailed     Return = 19
	ErrorFileOpenFailed         Return = 20
	ErrorInsufficientPermission Return = 21
	ErrorFileNotFound           Return = 22
	ErrorDOCAResourceFailure    Return = 23
	ErrorUnknown                Return = 0xFFFFFFFF
)

// String returns a readable name for the nvsdmRet_t code.
func (r Return) String() string {
	switch r {
	case Success:
		return "NVSDM_SUCCESS"
	case ErrorUninitialized:
		return "NVSDM_ERROR_UNINITIALIZED"
	case ErrorNotSupported:
		return "NVSDM_ERROR_NOT_SUPPORTED"
	case ErrorInvalidArg:
		return "NVSDM_ERROR_INVALID_ARG"
	case ErrorInsufficientSize:
		return "NVSDM_ERROR_INSUFFICIENT_SIZE"
	case ErrorVersionNotSupported:
		return "NVSDM_ERROR_VERSION_NOT_SUPPORTED"
	case ErrorMemory:
		return "NVSDM_ERROR_MEMORY"
	case ErrorDeviceDiscoveryFailure:
		return "NVSDM_ERROR_DEVICE_DISCOVERY_FAILURE"
	case ErrorLibraryLoad:
		return "NVSDM_ERROR_LIBRARY_LOAD"
	case ErrorFunctionNotFound:
		return "NVSDM_ERROR_FUNCTION_NOT_FOUND"
	case ErrorInvalidCtr:
		return "NVSDM_ERROR_INVALID_CTR"
	case ErrorTelemetryRead:
		return "NVSDM_ERROR_TELEMETRY_READ"
	case ErrorDeviceNotFound:
		return "NVSDM_ERROR_DEVICE_NOT_FOUND"
	case ErrorUMADInit:
		return "NVSDM_ERROR_UMAD_INIT"
	case ErrorUMADLibCall:
		return "NVSDM_ERROR_UMAD_LIB_CALL"
	case ErrorMADLibCall:
		return "NVSDM_ERROR_MAD_LIB_CALL"
	case ErrorNLSocketOpenFailed:
		return "NVSDM_ERROR_NLSOCKET_OPEN_FAILED"
	case ErrorNLSocketBindFailed:
		return "NVSDM_ERROR_NLSOCKET_BIND_FAILED"
	case ErrorNLSocketSendFailed:
		return "NVSDM_ERROR_NLSOCKET_SEND_FAILED"
	case ErrorNLSocketRecvFailed:
		return "NVSDM_ERROR_NLSOCKET_RECV_FAILED"
	case ErrorFileOpenFailed:
		return "NVSDM_ERROR_FILE_OPEN_FAILED"
	case ErrorInsufficientPermission:
		return "NVSDM_ERROR_INSUFFICIENT_PERMISSION"
	case ErrorFileNotFound:
		return "NVSDM_ERROR_FILE_NOT_FOUND"
	case ErrorDOCAResourceFailure:
		return "NVSDM_ERROR_DOCA_RESUORCE_FAILURE"
	default:
		return fmt.Sprintf("NVSDM_ERROR(%d)", uint32(r))
	}
}

// NVSDMError wraps a non-success return code from libnvsdm.
type NVSDMError struct {
	Op   string
	Code Return
	Msg  string
}

func (e *NVSDMError) Error() string {
	if e.Msg != "" {
		return fmt.Sprintf("%s: %s (code %d: %s)", e.Op, e.Code.String(), uint32(e.Code), e.Msg)
	}
	return fmt.Sprintf("%s: %s (code %d)", e.Op, e.Code.String(), uint32(e.Code))
}

// Is allows errors.Is(err, &NVSDMError{Code: ErrorUMADInit}) to match on Code.
func (e *NVSDMError) Is(target error) bool {
	var other *NVSDMError
	if errors.As(target, &other) {
		return e.Code == other.Code
	}
	return false
}
