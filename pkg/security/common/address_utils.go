// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package common holds common related files
package common

import (
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/DataDog/datadog-agent/pkg/util/defaultpaths"
	"github.com/DataDog/datadog-agent/pkg/util/system/socket"
)

// vsockPrefix is the prefix of the vsock socket addresses, followed by the port
const vsockPrefix = "vsock:"

// defaultCmdSocketName is the name of the cmd unix socket used when the event socket is a vsock
const defaultCmdSocketName = "cmd-runtime-security.sock"

// GetFamilyAddress returns the address famility to use for system-probe <-> security-agent communication
func GetFamilyAddress(path string) string {
	if strings.HasPrefix(path, "/") {
		return "unix"
	}
	return "tcp"
}

// GetCmdSocketPath returns the path to the cmd socket for system-probe <-> security-agent communication
// it will use the cmd_socket config if set, otherwise it will use the socket config as a base.
//
// The cmd socket exposes the whole command API without authentication when it is not a TCP address, so it
// is never served over vsock, where any micro VM guest could reach it. When the event socket is a vsock,
// the cmd socket defaults to a local unix socket.
func GetCmdSocketPath(socketPath string, cmdSocketPath string) (string, error) {
	path, err := deriveCmdSocketPath(socketPath, cmdSocketPath)
	if err != nil {
		return "", err
	}

	// check the resolved address, as a TCP address such as "[vsock]:5678" is derived into "vsock:5679"
	if family, _ := socket.GetSocketAddress(path); family == "vsock" {
		return "", fmt.Errorf("the runtime security cmd socket can't be a vsock address: %s", path)
	}

	return path, nil
}

func deriveCmdSocketPath(socketPath string, cmdSocketPath string) (string, error) {
	if cmdSocketPath != "" {
		return cmdSocketPath, nil
	}

	if socketPath == "" {
		return "", errors.New("runtime_security_config.cmd_socket or runtime_security_config.socket must be set")
	}

	if strings.HasPrefix(socketPath, vsockPrefix) {
		if runtime.GOOS == "windows" {
			return "", errors.New("unix sockets are not supported on Windows, runtime_security_config.cmd_socket must be set")
		}
		return filepath.Join(defaultpaths.GetInstallPath(), "run", defaultCmdSocketName), nil
	}

	if GetFamilyAddress(socketPath) == "unix" {
		if runtime.GOOS == "windows" {
			return "", errors.New("unix sockets are not supported on Windows")
		}

		socketDir, socketName := filepath.Split(socketPath)
		return fmt.Sprintf("%scmd-%s", socketDir, socketName), nil
	}

	host, portStr, err := net.SplitHostPort(socketPath)
	if err != nil {
		return "", fmt.Errorf("invalid socket path: %s", socketPath)
	}

	port, err := strconv.Atoi(portStr)
	if err != nil {
		return "", fmt.Errorf("invalid socket port: %s", portStr)
	}

	return net.JoinHostPort(host, strconv.Itoa(port+1)), nil
}
