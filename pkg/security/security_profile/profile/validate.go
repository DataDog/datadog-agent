// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package profile

import (
	"errors"
	"fmt"
	"slices"
	"time"

	adprotov1 "github.com/DataDog/agent-payload/v5/cws/dumpsv1"
)

// wallClockFloorNano is the year 2000 in nanoseconds since the epoch: a first or last seen below it can't be a wall
// clock time.
var wallClockFloorNano = uint64(time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC).UnixNano())

// ErrIncompatibleProfile is returned when a workload profile read from the local storage doesn't match the current
// format: it is dropped, and the profile is learned again from scratch.
var ErrIncompatibleProfile = errors.New("workload profile doesn't match the current format")

// validateWorkloadProfileProto checks that a workload profile read from the local storage holds every element of the
// current format. The first missing or invalid element fails the load of the whole profile.
func validateWorkloadProfileProto(input *adprotov1.SecurityProfile) error {
	headers := input.GetProfileContexts()
	for imageTag, header := range headers {
		if err := validateHeaderProto(imageTag, header); err != nil {
			return err
		}
	}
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

// validateHeaderProto checks the first and last seen of a header: both unset (a version that saw no event yet), or
// both wall clock times, the first seen not after the last seen.
func validateHeaderProto(imageTag string, header *adprotov1.ProfileContext) error {
	firstSeen, lastSeen := header.GetFirstSeen(), header.GetLastSeen()
	if firstSeen == 0 && lastSeen == 0 {
		return nil
	}
	if firstSeen == 0 || lastSeen == 0 {
		return fmt.Errorf("header of the image tag %q with only one of its first and last seen set", imageTag)
	}
	if firstSeen < wallClockFloorNano {
		return fmt.Errorf("header of the image tag %q with a first seen that isn't a wall clock time", imageTag)
	}
	if lastSeen < wallClockFloorNano {
		return fmt.Errorf("header of the image tag %q with a last seen that isn't a wall clock time", imageTag)
	}
	if firstSeen > lastSeen {
		return fmt.Errorf("header of the image tag %q with a first seen after its last seen", imageTag)
	}
	return nil
}

// validateNodeBaseProto checks that a node is seen with at least one image tag, only with image tags that have a
// header, and that its last anomaly sent is stored per image tag.
func validateNodeBaseProto(kind string, nodeBase *adprotov1.NodeBase, headers map[string]*adprotov1.ProfileContext) error {
	if len(nodeBase.GetSeen()) == 0 {
		return fmt.Errorf("%s node without seen", kind)
	}
	perImageTag := false
	for imageTag, times := range nodeBase.GetSeen() {
		header, ok := headers[imageTag]
		if !ok {
			return fmt.Errorf("%s node seen with the image tag %q, which has no header", kind, imageTag)
		}
		// a version is seen with its nodes: its header can only be unset while no node holds its image tag
		if header.GetFirstSeen() == 0 {
			return fmt.Errorf("%s node seen with the image tag %q, whose header is unset", kind, imageTag)
		}
		perImageTag = perImageTag || times.GetLastAnomalySent() != 0
	}
	// the last anomaly sent is stored per image tag: a node that holds the single one alone is of an older format
	if nodeBase.GetLastAnomalySent() != 0 && !perImageTag {
		return fmt.Errorf("%s node with a last anomaly sent that isn't per image tag", kind)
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
		// the header of an image tag holds the syscall of each of its syscall nodes
		for imageTag := range syscall.GetNodeBase().GetSeen() {
			if !slices.Contains(headers[imageTag].GetSyscalls(), uint32(syscall.GetSyscall())) {
				return fmt.Errorf("syscall %d missing from the header of the image tag %q", syscall.GetSyscall(), imageTag)
			}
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
