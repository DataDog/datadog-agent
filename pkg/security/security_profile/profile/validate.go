// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package profile

import (
	"errors"
	"fmt"

	adprotov1 "github.com/DataDog/agent-payload/v5/cws/dumpsv1"
)

// ErrIncompatibleProfile is returned when a workload profile read from the local storage doesn't match the current
// format: it is dropped, and the profile is learned again from scratch.
var ErrIncompatibleProfile = errors.New("workload profile doesn't match the current format")

// validateWorkloadProfileProto checks that a workload profile read from the local storage holds every element of the
// current format. The first missing or invalid element fails the load of the whole profile.
func validateWorkloadProfileProto(input *adprotov1.SecurityProfile) error {
	headers := input.GetProfileContexts()
	for _, node := range input.GetTree() {
		if err := validateProcessNodeProto(node, headers); err != nil {
			return err
		}
	}
	for _, mount := range input.GetMounts() {
		if err := validateNodeBaseProto("mount", mount.GetNodeBase(), headers); err != nil {
			return err
		}
	}
	if ua := input.GetUnattributedActivity(); ua != nil {
		if err := validateNodeBaseProto("unattributed activity", ua.GetNodeBase(), headers); err != nil {
			return err
		}
		return validateActivityProto(ua.GetFiles(), ua.GetDnsNames(), ua.GetSockets(), ua.GetImdsEvents(), ua.GetSyscallNodes(), ua.GetCapabilityNodes(), headers)
	}
	return nil
}

// validateNodeBaseProto checks that a node is seen with at least one image tag, and only with image tags that have a
// header.
func validateNodeBaseProto(kind string, nodeBase *adprotov1.NodeBase, headers map[string]*adprotov1.ProfileContext) error {
	if len(nodeBase.GetSeen()) == 0 {
		return fmt.Errorf("%s node without seen", kind)
	}
	for imageTag := range nodeBase.GetSeen() {
		if _, ok := headers[imageTag]; !ok {
			return fmt.Errorf("%s node seen with the image tag %q, which has no header", kind, imageTag)
		}
	}
	return nil
}

func validateProcessNodeProto(node *adprotov1.ProcessActivityNode, headers map[string]*adprotov1.ProfileContext) error {
	if err := validateNodeBaseProto("process", node.GetNodeBase(), headers); err != nil {
		return err
	}
	if err := validateActivityProto(node.GetFiles(), node.GetDnsNames(), node.GetSockets(), node.GetImdsEvents(), node.GetSyscallNodes(), node.GetCapabilityNodes(), headers); err != nil {
		return err
	}
	for _, child := range node.GetChildren() {
		if err := validateProcessNodeProto(child, headers); err != nil {
			return err
		}
	}
	return nil
}

// validateActivityProto checks the activity of a process node, or the unattributed activity of the profile.
func validateActivityProto(files []*adprotov1.FileActivityNode, dnsNodes []*adprotov1.DNSNode, sockets []*adprotov1.SocketNode, imdsNodes []*adprotov1.IMDSNode, syscallNodes []*adprotov1.SyscallNode, capabilityNodes []*adprotov1.CapabilityNode, headers map[string]*adprotov1.ProfileContext) error {
	for _, file := range files {
		if err := validateFileNodeProto(file, headers); err != nil {
			return err
		}
	}
	for _, dns := range dnsNodes {
		// a DNS node only groups its requests, which hold the seen
		if len(dns.GetRequests()) == 0 {
			return errors.New("DNS node without request")
		}
		for _, request := range dns.GetRequests() {
			if err := validateNodeBaseProto("DNS request", request.GetNodeBase(), headers); err != nil {
				return err
			}
		}
	}
	for _, socket := range sockets {
		// a socket node only groups its bind and connect nodes, which hold the seen
		if len(socket.GetBind()) == 0 && len(socket.GetConnect()) == 0 {
			return errors.New("socket node without bind or connect")
		}
		for _, bind := range socket.GetBind() {
			if err := validateNodeBaseProto("bind", bind.GetNodeBase(), headers); err != nil {
				return err
			}
		}
		for _, connect := range socket.GetConnect() {
			if err := validateNodeBaseProto("connect", connect.GetNodeBase(), headers); err != nil {
				return err
			}
		}
	}
	for _, imds := range imdsNodes {
		if err := validateNodeBaseProto("IMDS", imds.GetNodeBase(), headers); err != nil {
			return err
		}
	}
	for _, syscall := range syscallNodes {
		if err := validateNodeBaseProto("syscall", syscall.GetNodeBase(), headers); err != nil {
			return err
		}
	}
	for _, capability := range capabilityNodes {
		if err := validateNodeBaseProto("capability", capability.GetNodeBase(), headers); err != nil {
			return err
		}
	}
	return nil
}

func validateFileNodeProto(node *adprotov1.FileActivityNode, headers map[string]*adprotov1.ProfileContext) error {
	if err := validateNodeBaseProto("file", node.GetNodeBase(), headers); err != nil {
		return err
	}
	for _, child := range node.GetChildren() {
		if err := validateFileNodeProto(child, headers); err != nil {
			return err
		}
	}
	return nil
}
