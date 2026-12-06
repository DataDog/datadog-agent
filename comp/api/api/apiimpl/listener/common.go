// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package listener supports platform specific net.Listener implementations for IPC Server creation
package listener

import (
	"fmt"
	pkgconfighelper "github.com/DataDog/datadog-agent/pkg/config/helper"
	"net"
	"strconv"
	"strings"

	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	"github.com/DataDog/datadog-agent/pkg/util/system/socket"
	"github.com/mdlayher/vsock"
)

// GetIPCAddressPort returns a listening connection
func GetIPCAddressPort() (string, error) {
	address, err := pkgconfighelper.GetIPCAddress(pkgconfigsetup.Datadog())
	if err != nil {
		return "", err
	}
	return net.JoinHostPort(address, pkgconfighelper.GetIPCPort(pkgconfigsetup.Datadog())), nil
}

// GetListener returns a listening connection
func GetListener(address string) (net.Listener, error) {
	if vsockAddr := pkgconfigsetup.Datadog().GetString("vsock_addr"); vsockAddr != "" {
		_, sPort, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}

		port, err := strconv.ParseUint(sPort, 10, 16)
		if err != nil {
			return nil, fmt.Errorf("invalid port for vsock listener: %v", err)
		}

		cid, err := socket.ParseVSockAddress(vsockAddr)
		if err != nil {
			return nil, err
		}

		listener, err := vsock.ListenContextID(cid, uint32(port), &vsock.Config{})
		return listener, err
	}

	// this is used by both the CMDServer as well as the IPCServer so we cannot rely on the config value
	if strings.Contains(address, "/") {
		// currently only unix sockets are supported
		return platformSpecificListener(address)
	}

	return net.Listen("tcp", address)
}

// GetCMDSocketPath returns the unix socket path on which the CMD server should also listen
// (`cmd_socket_path`), and whether it is enabled. It is only supported where unix sockets are.
func GetCMDSocketPath() (string, bool) {
	socketPath := pkgconfigsetup.Datadog().GetString("cmd_socket_path")
	if socketPath == "" || !hasPlatformSupport() {
		return "", false
	}
	return socketPath, true
}

// GetUnixListener returns a unix socket listener on socketPath. Unlike GetListener, it never
// switches to vsock, so the CMD unix socket keeps working when vsock_addr is set.
func GetUnixListener(socketPath string) (net.Listener, error) {
	if !hasPlatformSupport() {
		return nil, fmt.Errorf("unix socket listener %q is not supported on this platform", socketPath)
	}
	return platformSpecificListener(socketPath)
}

// GetIPCServerPath returns whether the IPC server is enabled, and if so its host:port or unix socket path
func GetIPCServerPath() (string, bool) {
	if pkgconfigsetup.Datadog().GetBool("agent_ipc.use_socket") {
		if !hasPlatformSupport() {
			return "", false
		}

		socketPath := pkgconfigsetup.Datadog().GetString("agent_ipc.socket_path")
		return socketPath, true
	}

	ipcServerPort := pkgconfigsetup.Datadog().GetInt("agent_ipc.port")
	if ipcServerPort == 0 {
		return "", false
	}

	ipcServerHost := pkgconfigsetup.Datadog().GetString("agent_ipc.host")
	ipcServerHostPort := net.JoinHostPort(ipcServerHost, strconv.Itoa(ipcServerPort))

	return ipcServerHostPort, true
}
