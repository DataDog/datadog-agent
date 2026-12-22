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

// tagEncoding is the image tags of an encoding of an activity tree.
type tagEncoding struct {
	// tagName returns the image tag of an image tag ID, or "" when the encoding doesn't carry it.
	tagName func(id uint64) string
	// perImageTag is set when the encoding only holds the nodes of its image tag. The encoding of the whole tree keeps
	// every node, whatever its seen elements.
	perImageTag bool
}

// allTagsEncoding returns the encoding of the whole tree, with every image tag.
func (at *ActivityTree) allTagsEncoding() tagEncoding {
	return tagEncoding{tagName: at.GetTagFromID}
}

// ToProto encodes an activity tree to its protobuf representation
func ToProto(at *ActivityTree) []*adproto.ProcessActivityNode {
	return toProto(at, at.allTagsEncoding())
}

// ToProtoForImageTag encodes the profile of one image tag of an activity tree to its protobuf representation: the
// nodes of the image tag, each with the seen element of the image tag only.
func ToProtoForImageTag(at *ActivityTree, imageTag string) []*adproto.ProcessActivityNode {
	return toProto(at, at.imageTagEncoder(imageTag))
}

// imageTagEncoder returns the encoding of a single image tag: its nodes only, each with the image tag itself for its
// ID and nothing for the others.
func (at *ActivityTree) imageTagEncoder(imageTag string) tagEncoding {
	imageTagID := at.GetImageTagID(imageTag)
	return tagEncoding{perImageTag: true, tagName: func(id uint64) string {
		if id != 0 && id == imageTagID {
			return imageTag
		}
		return ""
	}}
}

// keepNode reports whether a node is part of an encoding: every node for the whole tree, the nodes holding the image
// tag of the encoding otherwise.
func keepNode(nb *NodeBase, enc tagEncoding) bool {
	if !enc.perImageTag {
		return true
	}
	for _, entry := range nb.seen {
		if enc.tagName(entry.id) != "" {
			return true
		}
	}
	return false
}

func toProto(at *ActivityTree, enc tagEncoding) []*adproto.ProcessActivityNode {
	out := make([]*adproto.ProcessActivityNode, 0, len(at.ProcessNodes))

	for _, node := range at.ProcessNodes {
		if keepNode(&node.NodeBase, enc) {
			out = append(out, processActivityNodeToProto(node, enc))
		}
	}
	return out
}

// UnattributedActivityToProto encodes the unattributed activity of an activity tree to its protobuf representation
func UnattributedActivityToProto(at *ActivityTree) *adproto.UnattributedActivity {
	if at == nil {
		return nil
	}
	return unattributedActivityToProto(at, at.allTagsEncoding())
}

// UnattributedActivityToProtoForImageTag encodes the unattributed activity of one image tag of an activity tree to
// its protobuf representation.
func UnattributedActivityToProtoForImageTag(at *ActivityTree, imageTag string) *adproto.UnattributedActivity {
	if at == nil {
		return nil
	}
	return unattributedActivityToProto(at, at.imageTagEncoder(imageTag))
}

func unattributedActivityToProto(at *ActivityTree, enc tagEncoding) *adproto.UnattributedActivity {
	if at.UnattributedActivity == nil || !keepNode(&at.UnattributedActivity.NodeBase, enc) {
		return nil
	}

	// pan isn't returned to the pool: its activity nodes now belong to the output
	pan := processActivityNodeToProto(at.UnattributedActivity, enc)
	return &adproto.UnattributedActivity{
		NodeBase:        pan.NodeBase,
		Files:           pan.Files,
		DnsNames:        pan.DnsNames,
		Sockets:         pan.Sockets,
		ImdsEvents:      pan.ImdsEvents,
		SyscallNodes:    pan.SyscallNodes,
		NetworkDevices:  pan.NetworkDevices,
		CapabilityNodes: pan.CapabilityNodes,

		BlockedSyscallNodes: pan.BlockedSyscallNodes,
	}
}

// MountsToProto encodes the workload's deduplicated mount table to its protobuf representation
func MountsToProto(at *ActivityTree) []*adproto.MountNode {
	return mountsToProto(at, at.allTagsEncoding())
}

// MountsToProtoForImageTag encodes the mounts of one image tag of an activity tree to its protobuf representation
func MountsToProtoForImageTag(at *ActivityTree, imageTag string) []*adproto.MountNode {
	return mountsToProto(at, at.imageTagEncoder(imageTag))
}

func mountsToProto(at *ActivityTree, enc tagEncoding) []*adproto.MountNode {
	if len(at.Mounts) == 0 {
		return nil
	}

	out := make([]*adproto.MountNode, 0, len(at.Mounts))
	for _, mn := range at.Mounts {
		if !keepNode(&mn.NodeBase, enc) {
			continue
		}
		out = append(out, &adproto.MountNode{
			NodeBase:      nodeBaseToProto(&mn.NodeBase, enc),
			MountPoint:    mn.MountPoint,
			MountRoot:     mn.MountRoot,
			Filesystem:    mn.Filesystem,
			MountFlags:    mn.MountFlags,
			BaseNamespace: mn.InBaseNamespace,
		})
	}
	return out
}

func processActivityNodeToProto(pan *ProcessNode, enc tagEncoding) *adproto.ProcessActivityNode {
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
		NodeBase:        nodeBaseToProto(&pan.NodeBase, enc),
		SyscallNodes:    make([]*adproto.SyscallNode, 0, len(pan.Syscalls)),
		NetworkDevices:  make([]*adproto.NetworkDeviceNode, 0, len(pan.NetworkDevices)),
		CapabilityNodes: make([]*adproto.CapabilityNode, 0, len(pan.Capabilities)),
	}
	if len(pan.BlockedSyscalls) > 0 {
		ppan.BlockedSyscallNodes = make([]*adproto.SyscallNode, 0, len(pan.BlockedSyscalls))
	}

	for _, rule := range pan.MatchedRules {
		ppan.MatchedRules = append(ppan.MatchedRules, matchedRuleToProto(rule))
	}

	for _, child := range pan.Children {
		if keepNode(&child.NodeBase, enc) {
			ppan.Children = append(ppan.Children, processActivityNodeToProto(child, enc))
		}
	}

	for _, fan := range pan.Files {
		if keepNode(&fan.NodeBase, enc) {
			ppan.Files = append(ppan.Files, fileActivityNodeToProto(fan, enc))
		}
	}

	for _, dns := range pan.DNSNames {
		// a DNS node only groups its requests: it's kept when one of them is of the image tag
		if pdn := dnsNodeToProto(dns, enc); len(pdn.Requests) > 0 {
			ppan.DnsNames = append(ppan.DnsNames, pdn)
		}
	}

	for _, imds := range pan.IMDSEvents {
		if keepNode(&imds.NodeBase, enc) {
			ppan.ImdsEvents = append(ppan.ImdsEvents, imdsNodeToProto(imds, enc))
		}
	}

	for _, socket := range pan.Sockets {
		if psn := socketNodeToProto(socket, enc); len(psn.Bind) > 0 || len(psn.Connect) > 0 {
			ppan.Sockets = append(ppan.Sockets, psn)
		}
	}

	ppan.SyscallNodes = appendSyscallNodesToProto(ppan.SyscallNodes, pan.Syscalls, enc)
	ppan.BlockedSyscallNodes = appendSyscallNodesToProto(ppan.BlockedSyscallNodes, pan.BlockedSyscalls, enc)

	// a network device without any flow of the image tag carries no activity of it, as a socket without bind or connect
	for _, networkDevice := range pan.NetworkDevices {
		if pnd := networkDeviceToProto(networkDevice, enc); len(pnd.FlowNodes) > 0 {
			ppan.NetworkDevices = append(ppan.NetworkDevices, pnd)
		}
	}

	for _, capNode := range pan.Capabilities {
		if keepNode(&capNode.NodeBase, enc) {
			ppan.CapabilityNodes = append(ppan.CapabilityNodes, capabilityNodeToProto(capNode, enc))
		}
	}

	return ppan
}

func networkDeviceToProto(device *NetworkDeviceNode, enc tagEncoding) *adproto.NetworkDeviceNode {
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
		if keepNode(&flowNode.NodeBase, enc) {
			ndn.FlowNodes = append(ndn.FlowNodes, flowNodeToProto(flowNode.Flow, &flowNode.NodeBase, enc))
		}
	}

	return ndn
}

func flowNodeToProto(flow model.Flow, nodeBase *NodeBase, enc tagEncoding) *adproto.FlowNode {
	return &adproto.FlowNode{
		NodeBase:    nodeBaseToProto(nodeBase, enc),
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

// appendSyscallNodesToProto appends the syscall nodes of the image tag, sorted by syscall number
func appendSyscallNodesToProto(psns []*adproto.SyscallNode, syscallNodes map[int]*SyscallNode, enc tagEncoding) []*adproto.SyscallNode {
	syscallIDs := make([]int, 0, len(syscallNodes))
	for id := range syscallNodes {
		syscallIDs = append(syscallIDs, id)
	}
	slices.Sort(syscallIDs)
	for _, id := range syscallIDs {
		if keepNode(&syscallNodes[id].NodeBase, enc) {
			psns = append(psns, syscallNodeToProto(syscallNodes[id], enc))
		}
	}
	return psns
}

func syscallNodeToProto(sysc *SyscallNode, enc tagEncoding) *adproto.SyscallNode {
	if sysc == nil {
		return nil
	}

	return &adproto.SyscallNode{
		NodeBase: nodeBaseToProto(&sysc.NodeBase, enc),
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

func fileActivityNodeToProto(fan *FileNode, enc tagEncoding) *adproto.FileActivityNode {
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
		NodeBase:       nodeBaseToProto(&fan.NodeBase, enc),
	}

	for _, rule := range fan.MatchedRules {
		pfan.MatchedRules = append(pfan.MatchedRules, matchedRuleToProto(rule))
	}

	for _, child := range fan.Children {
		if keepNode(&child.NodeBase, enc) {
			pfan.Children = append(pfan.Children, fileActivityNodeToProto(child, enc))
		}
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

func dnsNodeToProto(dn *DNSNode, enc tagEncoding) *adproto.DNSNode {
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
		if keepNode(&req.NodeBase, enc) {
			pdn.Requests = append(pdn.Requests, dnsRequestNodeToProto(req, enc))
		}
	}

	return pdn
}

func dnsRequestNodeToProto(req *DNSRequestNode, enc tagEncoding) *adproto.DNSInfo {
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
		NodeBase: nodeBaseToProto(&req.NodeBase, enc),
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

func imdsNodeToProto(in *IMDSNode, enc tagEncoding) *adproto.IMDSNode {
	if in == nil {
		return nil
	}

	pin := &adproto.IMDSNode{
		MatchedRules: make([]*adproto.MatchedRule, 0, len(in.MatchedRules)),
		NodeBase:     nodeBaseToProto(&in.NodeBase, enc),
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

func socketNodeToProto(sn *SocketNode, enc tagEncoding) *adproto.SocketNode {
	if sn == nil {
		return nil
	}

	psn := &adproto.SocketNode{
		Family:  sn.Family,
		Bind:    make([]*adproto.BindNode, 0, len(sn.Bind)),
		Connect: make([]*adproto.ConnectNode, 0, len(sn.Connect)),
	}

	for _, bn := range sn.Bind {
		if !keepNode(&bn.NodeBase, enc) {
			continue
		}
		pbn := &adproto.BindNode{
			MatchedRules: make([]*adproto.MatchedRule, 0, len(bn.MatchedRules)),
			Port:         uint32(bn.Port),
			Ip:           bn.IP,
			Protocol:     uint32(bn.Protocol),
			NodeBase:     nodeBaseToProto(&bn.NodeBase, enc),
		}

		for _, rule := range bn.MatchedRules {
			pbn.MatchedRules = append(pbn.MatchedRules, matchedRuleToProto(rule))
		}

		psn.Bind = append(psn.Bind, pbn)
	}

	for _, cn := range sn.Connect {
		if !keepNode(&cn.NodeBase, enc) {
			continue
		}
		pcn := &adproto.ConnectNode{
			MatchedRules: make([]*adproto.MatchedRule, 0, len(cn.MatchedRules)),
			Port:         uint32(cn.Port),
			Ip:           cn.IP,
			Protocol:     uint32(cn.Protocol),
			NodeBase:     nodeBaseToProto(&cn.NodeBase, enc),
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

func nodeBaseToProto(nb *NodeBase, enc tagEncoding) *adproto.NodeBase {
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
		tag := enc.tagName(entry.id)
		if tag == "" {
			// ID is stale (slot was freed before this node was evicted), or not part of the encoding of a
			// single image tag; skip to avoid writing an empty key into the proto map.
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

func capabilityNodeToProto(cap *CapabilityNode, enc tagEncoding) *adproto.CapabilityNode {
	if cap == nil {
		return nil
	}

	return &adproto.CapabilityNode{
		NodeBase:              nodeBaseToProto(&cap.NodeBase, enc),
		Capability:            cap.Capability,
		IsCapable:             cap.Capable,
		IsAttemptedHostUserns: cap.AttemptedHostUserNS,
		IsCapableHostUserns:   cap.CapableHostUserNS,
	}
}
