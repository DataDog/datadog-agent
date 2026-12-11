// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package activitytree holds activitytree related files
package activitytree

import (
	"slices"
	"time"

	adproto "github.com/DataDog/agent-payload/v5/cws/dumpsv1"
	"golang.org/x/text/runes"

	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/utils"
	"github.com/DataDog/datadog-agent/pkg/util/pointer"
)

// ToProto encodes an activity tree to its protobuf representation
func ToProto(at *ActivityTree) []*adproto.ProcessActivityNode {
	out := make([]*adproto.ProcessActivityNode, 0, len(at.ProcessNodes))

	for _, node := range at.ProcessNodes {
		out = append(out, processActivityNodeToProto(node, at.GetTagFromID))
	}
	return out
}

// UnattributedActivityToProto encodes the unattributed activity of an activity tree to its protobuf representation
func UnattributedActivityToProto(at *ActivityTree) *adproto.UnattributedActivity {
	if at == nil || at.UnattributedActivity == nil {
		return nil
	}

	// pan isn't returned to the pool: its activity nodes now belong to the output
	pan := processActivityNodeToProto(at.UnattributedActivity, at.GetTagFromID)
	return &adproto.UnattributedActivity{
		NodeBase:        pan.NodeBase,
		Files:           pan.Files,
		DnsNames:        pan.DnsNames,
		Sockets:         pan.Sockets,
		ImdsEvents:      pan.ImdsEvents,
		SyscallNodes:    pan.SyscallNodes,
		NetworkDevices:  pan.NetworkDevices,
		CapabilityNodes: pan.CapabilityNodes,
	}
}

// MountsToProto encodes the workload's deduplicated mount table to its protobuf representation
func MountsToProto(at *ActivityTree) []*adproto.MountNode {
	if len(at.Mounts) == 0 {
		return nil
	}

	out := make([]*adproto.MountNode, 0, len(at.Mounts))
	for _, mn := range at.Mounts {
		out = append(out, &adproto.MountNode{
			NodeBase:      nodeBaseToProto(&mn.NodeBase, at.GetTagFromID),
			MountPoint:    mn.MountPoint,
			MountRoot:     mn.MountRoot,
			Filesystem:    mn.Filesystem,
			MountFlags:    mn.MountFlags,
			BaseNamespace: mn.InBaseNamespace,
		})
	}
	return out
}

func processActivityNodeToProto(pan *ProcessNode, tagIDToImageTag func(id uint64) string) *adproto.ProcessActivityNode {
	if pan == nil {
		return nil
	}

	ppan := adproto.ProcessActivityNodeFromVTPool()
	*ppan = adproto.ProcessActivityNode{
		Process:         processNodeToProto(&pan.Process),
		GenerationType:  adproto.GenerationType(pan.GenerationType),
		MatchedRules:    make([]*adproto.MatchedRule, 0, len(pan.MatchedRules)),
		Children:        make([]*adproto.ProcessActivityNode, 0, len(pan.Children)),
		Files:           make([]*adproto.FileActivityNode, 0, len(pan.Files)),
		DnsNames:        make([]*adproto.DNSNode, 0, len(pan.DNSNames)),
		ImdsEvents:      make([]*adproto.IMDSNode, 0, len(pan.IMDSEvents)),
		Sockets:         make([]*adproto.SocketNode, 0, len(pan.Sockets)),
		NodeBase:        nodeBaseToProto(&pan.NodeBase, tagIDToImageTag),
		SyscallNodes:    make([]*adproto.SyscallNode, 0, len(pan.Syscalls)),
		NetworkDevices:  make([]*adproto.NetworkDeviceNode, 0, len(pan.NetworkDevices)),
		CapabilityNodes: make([]*adproto.CapabilityNode, 0, len(pan.Capabilities)),
	}

	for _, rule := range pan.MatchedRules {
		ppan.MatchedRules = append(ppan.MatchedRules, matchedRuleToProto(rule))
	}

	for _, child := range pan.Children {
		ppan.Children = append(ppan.Children, processActivityNodeToProto(child, tagIDToImageTag))
	}

	for _, fan := range pan.Files {
		ppan.Files = append(ppan.Files, fileActivityNodeToProto(fan, tagIDToImageTag))
	}

	for _, dns := range pan.DNSNames {
		ppan.DnsNames = append(ppan.DnsNames, dnsNodeToProto(dns, tagIDToImageTag))
	}

	for _, imds := range pan.IMDSEvents {
		ppan.ImdsEvents = append(ppan.ImdsEvents, imdsNodeToProto(imds, tagIDToImageTag))
	}

	for _, socket := range pan.Sockets {
		ppan.Sockets = append(ppan.Sockets, socketNodeToProto(socket, tagIDToImageTag))
	}

	syscallIDs := make([]int, 0, len(pan.Syscalls))
	for id := range pan.Syscalls {
		syscallIDs = append(syscallIDs, id)
	}
	slices.Sort(syscallIDs)
	for _, id := range syscallIDs {
		ppan.SyscallNodes = append(ppan.SyscallNodes, syscallNodeToProto(pan.Syscalls[id], tagIDToImageTag))
	}

	for _, networkDevice := range pan.NetworkDevices {
		ppan.NetworkDevices = append(ppan.NetworkDevices, networkDeviceToProto(networkDevice, tagIDToImageTag))
	}

	for _, capNode := range pan.Capabilities {
		ppan.CapabilityNodes = append(ppan.CapabilityNodes, capabilityNodeToProto(capNode, tagIDToImageTag))
	}

	return ppan
}

func networkDeviceToProto(device *NetworkDeviceNode, tagIDToImageTag func(id uint64) string) *adproto.NetworkDeviceNode {
	if device == nil {
		return nil
	}

	ndn := &adproto.NetworkDeviceNode{
		MatchedRules: make([]*adproto.MatchedRule, 0, len(device.MatchedRules)),
		Netns:        device.Context.NetNS,
		Ifindex:      device.Context.IfIndex,
		Ifname:       device.Context.IfName,
		FlowNodes:    make([]*adproto.FlowNode, 0, len(device.FlowNodes)),
	}

	for _, rule := range device.MatchedRules {
		ndn.MatchedRules = append(ndn.MatchedRules, matchedRuleToProto(rule))
	}

	for _, flowNode := range device.FlowNodes {
		ndn.FlowNodes = append(ndn.FlowNodes, flowNodeToProto(flowNode.Flow, &flowNode.NodeBase, tagIDToImageTag))
	}

	return ndn
}

func flowNodeToProto(flow model.Flow, nodeBase *NodeBase, tagIDToImageTag func(id uint64) string) *adproto.FlowNode {
	return &adproto.FlowNode{
		NodeBase:    nodeBaseToProto(nodeBase, tagIDToImageTag),
		L3Protocol:  uint32(flow.L3Protocol),
		L4Protocol:  uint32(flow.L4Protocol),
		Source:      ipPortContextToProto(&flow.Source),
		Destination: ipPortContextToProto(&flow.Destination),
		Ingress:     networkStatsToProto(&flow.Ingress),
		Egress:      networkStatsToProto(&flow.Egress),
	}
}

func ipPortContextToProto(ipPort *model.IPPortContext) *adproto.IPPortContext {
	if ipPort == nil {
		return nil
	}
	return &adproto.IPPortContext{
		Ip:   utils.GetIPStringFromIPNet(ipPort.IPNet),
		Port: uint32(ipPort.Port),
	}
}

func networkStatsToProto(stats *model.NetworkStats) *adproto.NetworkStats {
	if stats == nil {
		return nil
	}
	return &adproto.NetworkStats{
		DataSize:    stats.DataSize,
		PacketCount: stats.PacketCount,
	}
}

func syscallNodeToProto(sysc *SyscallNode, tagIDToImageTag func(id uint64) string) *adproto.SyscallNode {
	if sysc == nil {
		return nil
	}

	return &adproto.SyscallNode{
		NodeBase: nodeBaseToProto(&sysc.NodeBase, tagIDToImageTag),
		Syscall:  int32(sysc.Syscall),
	}
}

func processNodeToProto(p *ProcessInfo) *adproto.ProcessInfo {
	if p == nil {
		return nil
	}

	ppi := adproto.ProcessInfoFromVTPool()
	*ppi = adproto.ProcessInfo{
		Pid:         p.Pid,
		Tid:         p.Tid,
		Ppid:        p.PPid,
		Cookie64:    p.Cookie,
		IsThread:    p.IsThread,
		IsExecChild: p.IsExecExec,
		File:        fileEventToProto(&p.FileEvent),
		Tty:         escape(p.TTYName),
		Comm:        escape(p.Comm),

		ForkTime: TimestampToProto(&p.ForkTime),
		ExitTime: TimestampToProto(&p.ExitTime),
		ExecTime: TimestampToProto(&p.ExecTime),

		Credentials: credentialsToProto(&p.Credentials),

		Args:          copyAndEscape(p.Argv),
		Argv0:         escape(p.Argv0),
		ArgsTruncated: p.ArgsTruncated,

		Envs:          copyAndEscape(p.Envs),
		EnvsTruncated: p.EnvsTruncated,
	}

	return ppi
}

func credentialsToProto(creds *model.Credentials) *adproto.Credentials {
	if creds == nil {
		return nil
	}

	pcreds := &adproto.Credentials{
		Uid:            creds.UID,
		Gid:            creds.GID,
		User:           creds.User,
		Group:          creds.Group,
		EffectiveUid:   creds.EUID,
		EffectiveGid:   creds.EGID,
		EffectiveUser:  creds.EUser,
		EffectiveGroup: creds.EGroup,
		FsUid:          creds.FSUID,
		FsGid:          creds.FSGID,
		FsUser:         creds.FSUser,
		FsGroup:        creds.FSGroup,
		CapEffective:   creds.CapEffective,
		CapPermitted:   creds.CapPermitted,
	}

	return pcreds
}

// fileInfoToProto encodes a slim FileInfo directly into the proto, without round-tripping
// through a reconstructed model.FileEvent.
func fileInfoToProto(fi *FileInfo) *adproto.FileInfo {
	if fi == nil {
		return nil
	}

	pfi := adproto.FileInfoFromVTPool()
	*pfi = adproto.FileInfo{
		Uid:               fi.UID,
		User:              fi.User,
		Gid:               fi.GID,
		Group:             fi.Group,
		Mode:              uint32(fi.Mode), // yeah sorry
		Ctime:             fi.CTime,
		Mtime:             fi.MTime,
		MountId:           fi.MountID,
		Inode:             fi.Inode,
		InUpperLayer:      fi.InUpperLayer,
		Path:              escape(fi.PathnameStr),
		Basename:          escape(fi.BasenameStr),
		Filesystem:        escape(fi.Filesystem),
		PackageName:       fi.PkgName,
		PackageVersion:    fi.PkgVersion,
		PackageEpoch:      pointer.Ptr(uint32(fi.PkgEpoch)),
		PackageRelease:    pointer.Ptr(fi.PkgRelease),
		PackageSrcVersion: fi.PkgSrcVersion,
		PackageSrcEpoch:   pointer.Ptr(uint32(fi.PkgSrcEpoch)),
		PackageSrcRelease: pointer.Ptr(fi.PkgSrcRelease),
		Hashes:            make([]string, len(fi.Hashes)),
		HashState:         adproto.HashState(fi.HashState),
	}
	copy(pfi.Hashes, fi.Hashes)

	return pfi
}

// fileEventToProto encodes the process' exec file, which is still held as a full
// model.FileEvent, by projecting it onto the same slim FileInfo the encoder uses.
func fileEventToProto(fe *model.FileEvent) *adproto.FileInfo {
	if fe == nil {
		return nil
	}
	return fileInfoToProto(newFileInfo(fe))
}

func fileActivityNodeToProto(fan *FileNode, tagIDToImageTag func(id uint64) string) *adproto.FileActivityNode {
	if fan == nil {
		return nil
	}

	pfan := adproto.FileActivityNodeFromVTPool()
	*pfan = adproto.FileActivityNode{
		MatchedRules:   make([]*adproto.MatchedRule, 0, len(fan.MatchedRules)),
		Name:           escape(fan.Name),
		IsPattern:      fan.IsPattern,
		File:           fileInfoToProto(fan.File),
		GenerationType: adproto.GenerationType(fan.GenerationType),
		Open:           openNodeToProto(fan.Open),
		Children:       make([]*adproto.FileActivityNode, 0, len(fan.Children)),
		NodeBase:       nodeBaseToProto(&fan.NodeBase, tagIDToImageTag),
	}

	for _, rule := range fan.MatchedRules {
		pfan.MatchedRules = append(pfan.MatchedRules, matchedRuleToProto(rule))
	}

	for _, child := range fan.Children {
		pfan.Children = append(pfan.Children, fileActivityNodeToProto(child, tagIDToImageTag))
	}

	return pfan
}

func openNodeToProto(openNode *OpenNode) *adproto.OpenNode {
	if openNode == nil {
		return nil
	}

	pon := &adproto.OpenNode{
		Retval: openNode.Retval,
		Flags:  openNode.Flags,
		Mode:   openNode.Mode,
	}

	return pon
}

func dnsNodeToProto(dn *DNSNode, tagIDToImageTag func(id uint64) string) *adproto.DNSNode {
	if dn == nil {
		return nil
	}

	pdn := &adproto.DNSNode{
		MatchedRules: make([]*adproto.MatchedRule, 0, len(dn.MatchedRules)),
		Requests:     make([]*adproto.DNSInfo, 0, len(dn.Requests)),
	}

	for _, rule := range dn.MatchedRules {
		pdn.MatchedRules = append(pdn.MatchedRules, matchedRuleToProto(rule))
	}

	for _, req := range dn.Requests {
		pdn.Requests = append(pdn.Requests, dnsRequestNodeToProto(req, tagIDToImageTag))
	}

	pdn.NodeBase = nodeBaseToProto(&dn.NodeBase, tagIDToImageTag)

	return pdn
}

func dnsRequestNodeToProto(req *DNSRequestNode, tagIDToImageTag func(id uint64) string) *adproto.DNSInfo {
	if req == nil {
		return nil
	}

	return &adproto.DNSInfo{
		Name:     escape(req.Question.Name),
		Type:     uint32(req.Question.Type),
		Class:    uint32(req.Question.Class),
		Size:     uint32(req.Question.Size),
		Count:    uint32(req.Question.Count),
		Response: dnsResponseToProto(req.Response),
		NodeBase: nodeBaseToProto(&req.NodeBase, tagIDToImageTag),
	}
}

func dnsResponseToProto(resp *DNSResponseAggregate) *adproto.DNSResponseInfo {
	if resp == nil {
		return nil
	}

	presp := &adproto.DNSResponseInfo{
		Ips:    make([]string, 0, len(resp.IPs)),
		Cnames: make([]string, 0, len(resp.CNames)),
	}

	for _, ip := range resp.IPs {
		if str := utils.GetIPStringFromIPNet(ip); str != "" {
			presp.Ips = append(presp.Ips, str)
		}
	}

	for _, cname := range resp.CNames {
		presp.Cnames = append(presp.Cnames, escape(cname))
	}

	return presp
}

func imdsNodeToProto(in *IMDSNode, tagIDToImageTag func(id uint64) string) *adproto.IMDSNode {
	if in == nil {
		return nil
	}

	pin := &adproto.IMDSNode{
		MatchedRules: make([]*adproto.MatchedRule, 0, len(in.MatchedRules)),
		NodeBase:     nodeBaseToProto(&in.NodeBase, tagIDToImageTag),
		Event:        imdsEventToProto(in.Event),
	}

	return pin
}

func imdsEventToProto(event IMDSInfo) *adproto.IMDSEvent {
	return &adproto.IMDSEvent{
		Type:          event.Type,
		CloudProvider: event.CloudProvider,
		Url:           event.URL,
		Host:          event.Host,
		UserAgent:     event.UserAgent,
		Server:        event.Server,
		Aws:           awsIMDSEventToProto(event),
	}
}

func awsIMDSEventToProto(event IMDSInfo) *adproto.AWSIMDSEvent {
	if event.CloudProvider != model.IMDSAWSCloudProvider {
		return nil
	}
	return &adproto.AWSIMDSEvent{
		IsImdsV2: event.AWS.IsIMDSv2,
		SecurityCredentials: &adproto.AWSSecurityCredentials{
			Type:          event.AWS.SecurityCredentials.Type,
			Code:          event.AWS.SecurityCredentials.Code,
			AccessKeyId:   event.AWS.SecurityCredentials.AccessKeyID,
			LastUpdated:   event.AWS.SecurityCredentials.LastUpdated,
			ExpirationRaw: event.AWS.SecurityCredentials.ExpirationRaw,
		},
	}
}

func socketNodeToProto(sn *SocketNode, tagIDToImageTag func(id uint64) string) *adproto.SocketNode {
	if sn == nil {
		return nil
	}

	psn := &adproto.SocketNode{
		Family:   sn.Family,
		Bind:     make([]*adproto.BindNode, 0, len(sn.Bind)),
		Connect:  make([]*adproto.ConnectNode, 0, len(sn.Connect)),
		NodeBase: nodeBaseToProto(&sn.NodeBase, tagIDToImageTag),
	}

	for _, bn := range sn.Bind {
		pbn := &adproto.BindNode{
			MatchedRules: make([]*adproto.MatchedRule, 0, len(bn.MatchedRules)),
			Port:         uint32(bn.Port),
			Ip:           bn.IP,
			Protocol:     uint32(bn.Protocol),
			NodeBase:     nodeBaseToProto(&bn.NodeBase, tagIDToImageTag),
		}

		for _, rule := range bn.MatchedRules {
			pbn.MatchedRules = append(pbn.MatchedRules, matchedRuleToProto(rule))
		}

		psn.Bind = append(psn.Bind, pbn)
	}

	for _, cn := range sn.Connect {
		pcn := &adproto.ConnectNode{
			MatchedRules: make([]*adproto.MatchedRule, 0, len(cn.MatchedRules)),
			Port:         uint32(cn.Port),
			Ip:           cn.IP,
			Protocol:     uint32(cn.Protocol),
			NodeBase:     nodeBaseToProto(&cn.NodeBase, tagIDToImageTag),
		}

		for _, rule := range cn.MatchedRules {
			pcn.MatchedRules = append(pcn.MatchedRules, matchedRuleToProto(rule))
		}

		psn.Connect = append(psn.Connect, pcn)
	}

	return psn
}

func matchedRuleToProto(r *model.MatchedRule) *adproto.MatchedRule {
	if r == nil {
		return nil
	}

	pmr := &adproto.MatchedRule{
		RuleId:        r.RuleID,
		RuleVersion:   r.RuleVersion,
		RuleTags:      r.RuleTags,
		PolicyName:    r.PolicyName,
		PolicyVersion: r.PolicyVersion,
	}

	return pmr
}

// TimestampToProto encode a timestamp
func TimestampToProto(t *time.Time) uint64 {
	if t.IsZero() {
		return 0
	}
	return uint64(t.UnixNano())
}

func copyAndEscape(in []string) []string {
	out := make([]string, 0, len(in))
	transformer := runes.ReplaceIllFormed()
	for _, value := range in {
		out = append(out, transformer.String(value))
	}
	return out
}

func escape(in string) string {
	transformer := runes.ReplaceIllFormed()
	return transformer.String(in)
}

func nodeBaseToProto(nb *NodeBase, tagIDToImageTag func(id uint64) string) *adproto.NodeBase {
	if nb == nil {
		return nil
	}

	// each image tag carries its own last anomaly sent; the node one is the most recent of the image tags it holds.
	// A last anomaly sent without image tag applies to every image tag.
	lastAnomalySent := nb.lastAnomalySent
	pnb := &adproto.NodeBase{
		Seen: make(map[string]*adproto.ImageTagTimes, nb.SeenLen()),
	}

	for _, entry := range nb.seen {
		tag := tagIDToImageTag(entry.id)
		if tag == "" {
			// ID is stale (slot was freed before this node was evicted); skip to avoid
			// writing an empty key into the proto map.
			continue
		}
		tagLastAnomalySent := max(nb.lastAnomalySent, entry.lastAnomalySent)
		pnb.Seen[tag] = &adproto.ImageTagTimes{
			FirstSeen:       uint64(entry.firstSeen),
			LastSeen:        uint64(entry.lastSeen),
			LastAnomalySent: uint64(tagLastAnomalySent),
		}
		lastAnomalySent = max(lastAnomalySent, tagLastAnomalySent)
	}
	pnb.LastAnomalySent = uint64(lastAnomalySent)

	return pnb
}

func capabilityNodeToProto(cap *CapabilityNode, tagIDToImageTag func(id uint64) string) *adproto.CapabilityNode {
	if cap == nil {
		return nil
	}

	return &adproto.CapabilityNode{
		NodeBase:              nodeBaseToProto(&cap.NodeBase, tagIDToImageTag),
		Capability:            cap.Capability,
		IsCapable:             cap.Capable,
		IsAttemptedHostUserns: cap.AttemptedHostUserNS,
		IsCapableHostUserns:   cap.CapableHostUserNS,
	}
}
