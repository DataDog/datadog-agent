// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package activitytree holds activitytree related files
package activitytree

import (
	"fmt"
	"html"
	"io"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/DataDog/datadog-agent/pkg/security/resolvers"
	sprocess "github.com/DataDog/datadog-agent/pkg/security/resolvers/process"
	"github.com/DataDog/datadog-agent/pkg/security/secl/containerutils"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/utils"
	"github.com/DataDog/datadog-agent/pkg/security/utils/pathutils"
)

// ProcessNodeParent is an interface used to identify the parent of a process node
type ProcessNodeParent interface {
	GetParent() ProcessNodeParent
	GetChildren() *[]*ProcessNode
	GetSiblings() *[]*ProcessNode
	AppendChild(node *ProcessNode)
}

// ProcessInfo is a slim, profile-local subset of model.Process.
type ProcessInfo struct {
	Pid    uint32
	Tid    uint32
	PPid   uint32
	Cookie uint64

	IsThread   bool
	IsExecExec bool

	FileEvent model.FileEvent

	CGroup model.CGroupContext

	TTYName string
	Comm    string

	ForkTime time.Time
	ExitTime time.Time
	ExecTime time.Time

	model.Credentials

	Argv0         string
	Argv          []string
	ArgsTruncated bool

	Envs          []string
	EnvsTruncated bool
}

// newProcessInfo builds the slim ProcessInfo from a model.Process. Args and envs are
// scrubbed/resolved eagerly here so the raw ArgsEntry/EnvsEntry can be dropped from the
// node. The cache entries are deep-copied onto the local copy first: pc := *p is only a
// shallow copy, so pc.ArgsEntry/EnvsEntry alias the live event's entries, and scrubbing
// (which rewrites ArgsEntry.Values in place) would otherwise redact the arguments still
// referenced by the event.
func newProcessInfo(p *model.Process, resolver *sprocess.EBPFResolver) ProcessInfo {
	pc := *p
	if pc.ArgsEntry != nil {
		pc.ArgsEntry = &model.ArgsEntry{
			Values:           slices.Clone(pc.ArgsEntry.Values),
			Truncated:        pc.ArgsEntry.Truncated,
			ScrubbedResolved: pc.ArgsEntry.ScrubbedResolved,
		}
	}
	if pc.EnvsEntry != nil {
		pc.EnvsEntry = &model.EnvsEntry{
			Values:    slices.Clone(pc.EnvsEntry.Values),
			Truncated: pc.EnvsEntry.Truncated,
		}
	}
	if resolver != nil {
		resolver.GetProcessArgvScrubbed(&pc)
		resolver.GetProcessEnvs(&pc)
	} else {
		sprocess.GetProcessArgv(&pc)
	}
	sprocess.GetProcessArgv0(&pc)

	pc.FileEvent.Filesystem = stringInterner.Deduplicate(pc.FileEvent.Filesystem)
	pc.FileEvent.PkgName = stringInterner.Deduplicate(pc.FileEvent.PkgName)
	pc.FileEvent.PkgVersion = stringInterner.Deduplicate(pc.FileEvent.PkgVersion)
	pc.Comm = stringInterner.Deduplicate(pc.Comm)
	pc.TTYName = stringInterner.Deduplicate(pc.TTYName)
	pc.Argv0 = stringInterner.Deduplicate(pc.Argv0)
	pc.Credentials.User = stringInterner.Deduplicate(pc.Credentials.User)
	pc.Credentials.Group = stringInterner.Deduplicate(pc.Credentials.Group)
	pc.Credentials.EUser = stringInterner.Deduplicate(pc.Credentials.EUser)
	pc.Credentials.EGroup = stringInterner.Deduplicate(pc.Credentials.EGroup)
	pc.Credentials.FSUser = stringInterner.Deduplicate(pc.Credentials.FSUser)
	pc.Credentials.FSGroup = stringInterner.Deduplicate(pc.Credentials.FSGroup)

	return ProcessInfo{
		Pid:           pc.Pid,
		Tid:           pc.Tid,
		PPid:          pc.PPid,
		Cookie:        pc.Cookie,
		IsThread:      pc.IsThread,
		IsExecExec:    pc.IsExecExec,
		FileEvent:     pc.FileEvent,
		CGroup:        pc.CGroup,
		TTYName:       pc.TTYName,
		Comm:          pc.Comm,
		ForkTime:      pc.ForkTime,
		ExitTime:      pc.ExitTime,
		ExecTime:      pc.ExecTime,
		Credentials:   pc.Credentials,
		Argv0:         pc.Argv0,
		Argv:          pc.Argv,
		ArgsTruncated: pc.ArgsTruncated,
		Envs:          pc.Envs,
		EnvsTruncated: pc.EnvsTruncated,
	}
}

// ToModelProcess rebuilds a model.Process from the slim ProcessInfo.
func (pi *ProcessInfo) ToModelProcess(containerID containerutils.ContainerID) model.Process {
	return model.Process{
		PIDContext:       model.PIDContext{Pid: pi.Pid, Tid: pi.Tid, PPid: pi.PPid},
		Cookie:           pi.Cookie,
		IsThread:         pi.IsThread,
		IsExecExec:       pi.IsExecExec,
		FileEvent:        pi.FileEvent,
		CGroup:           pi.CGroup,
		ContainerContext: model.ContainerContext{ContainerID: containerID},
		TTYName:          pi.TTYName,
		Comm:             pi.Comm,
		ForkTime:         pi.ForkTime,
		ExitTime:         pi.ExitTime,
		ExecTime:         pi.ExecTime,
		Credentials:      pi.Credentials,
		Argv0:            pi.Argv0,
		Argv:             pi.Argv,
		ArgsTruncated:    pi.ArgsTruncated,
		Envs:             pi.Envs,
		EnvsTruncated:    pi.EnvsTruncated,
	}
}

// ProcessNode holds the activity of a process
type ProcessNode struct {
	NodeBase
	Process        ProcessInfo
	Parent         ProcessNodeParent
	GenerationType NodeGenerationType
	MatchedRules   []*model.MatchedRule

	Files          map[string]*FileNode
	DNSNames       map[string]*DNSNode
	IMDSEvents     map[IMDSInfo]*IMDSNode
	NetworkDevices map[model.NetworkDeviceContext]*NetworkDeviceNode

	Sockets  []*SocketNode
	Syscalls map[int]*SyscallNode
	// BlockedSyscalls are the syscalls that the seccomp filters of the process prevented from running
	BlockedSyscalls map[int]*SyscallNode
	Capabilities    []*CapabilityNode
	Children        []*ProcessNode

	filesIndex *childIndex
}

// size approximates the in-memory heap footprint of this process node, excluding the
// child nodes it owns
func (pn *ProcessNode) size() int64 {
	s := int64(unsafe.Sizeof(*pn))
	s += seenBytes(pn.NodeBase)
	s += processStringsBytes(&pn.Process)

	// Backing arrays for direct-children slices. We charge for the slice slots only;
	// the nodes pointed to are accounted for by their own size() invocations.
	s += sliceBackingBytes(cap(pn.Sockets), unsafe.Sizeof((*SocketNode)(nil)))
	s += sliceBackingBytes(cap(pn.Capabilities), unsafe.Sizeof((*CapabilityNode)(nil)))
	s += sliceBackingBytes(cap(pn.Children), unsafe.Sizeof((*ProcessNode)(nil)))
	s += sliceBackingBytes(cap(pn.MatchedRules), unsafe.Sizeof((*model.MatchedRule)(nil)))

	// Map bucket overhead. We use stringMapBytes for string-keyed maps (it adds the key
	// content too) and fixedKeyMapBytes for struct-keyed maps where the key has no heap.
	s += stringMapBytes(pn.Files)
	s += stringMapBytes(pn.DNSNames)
	s += fixedKeyMapBytes(pn.IMDSEvents)
	s += fixedKeyMapBytes(pn.NetworkDevices)
	s += fixedKeyMapBytes(pn.Syscalls)
	s += fixedKeyMapBytes(pn.BlockedSyscalls)
	return s
}

// hasActivity reports whether the node holds activity of its own, beside its process and children
func (pn *ProcessNode) hasActivity() bool {
	return len(pn.Files) > 0 || len(pn.DNSNames) > 0 || len(pn.IMDSEvents) > 0 || len(pn.NetworkDevices) > 0 ||
		len(pn.Sockets) > 0 || len(pn.Syscalls) > 0 || len(pn.BlockedSyscalls) > 0 || len(pn.Capabilities) > 0
}

// NewProcessNode returns a new ProcessNode instance
func NewProcessNode(entry *model.ProcessCacheEntry, generationType NodeGenerationType, resolvers *resolvers.EBPFResolvers) *ProcessNode {
	// call the callback to resolve additional fields before copying them
	var processResolver *sprocess.EBPFResolver
	if resolvers != nil {
		resolvers.HashResolver.ComputeHashes(model.ExecEventType, &entry.ProcessContext.Process, &entry.ProcessContext.FileEvent, 0)
		if entry.ProcessContext.HasInterpreter() {
			resolvers.HashResolver.ComputeHashes(model.ExecEventType, &entry.ProcessContext.Process, &entry.ProcessContext.LinuxBinprm.FileEvent, 0)
		}
		processResolver = resolvers.ProcessResolver
	}
	node := &ProcessNode{
		Process:        newProcessInfo(&entry.Process, processResolver),
		GenerationType: generationType,
	}
	node.NodeBase = NewNodeBase()

	return node
}

// GetChildren returns the list of children from the ProcessNode
func (pn *ProcessNode) GetChildren() *[]*ProcessNode {
	return &pn.Children
}

// GetSiblings returns the list of siblings of the current node
func (pn *ProcessNode) GetSiblings() *[]*ProcessNode {
	if pn.Parent != nil {
		return pn.Parent.GetChildren()
	}
	return nil
}

// GetParent returns nil for the ActivityTree
func (pn *ProcessNode) GetParent() ProcessNodeParent {
	return pn.Parent
}

// AppendChild appends a new root node in the ActivityTree
func (pn *ProcessNode) AppendChild(node *ProcessNode) {
	pn.Children = append(pn.Children, node)
	node.Parent = pn
}

func (pn *ProcessNode) getNodeLabel(args string) string {
	var builder strings.Builder
	builder.WriteString(tableHeader)

	builder.WriteString("<TR><TD>Command</TD><TD><FONT POINT-SIZE=\"" + strconv.Itoa(bigText) + "\">")
	var cmd string
	if sprocess.IsBusybox(pn.Process.FileEvent.PathnameStr) {
		arg0 := pn.Process.Argv0
		cmd = fmt.Sprintf("%s %s", arg0, args)
	} else {
		cmd = fmt.Sprintf("%s %s", pn.Process.FileEvent.PathnameStr, args)
	}
	if len(cmd) > 100 {
		cmd = cmd[:100] + " ..."
	}
	builder.WriteString(html.EscapeString(cmd))
	builder.WriteString("</FONT></TD></TR>")

	if len(pn.Process.FileEvent.PkgName) != 0 {
		builder.WriteString("<TR><TD>Package</TD><TD>" + pn.Process.FileEvent.PkgName + ":" + pn.Process.FileEvent.PkgVersion + "</TD></TR>")
	}
	// add hashes
	if len(pn.Process.FileEvent.Hashes) > 0 {
		builder.WriteString("<TR><TD>Hashes</TD><TD>" + pn.Process.FileEvent.Hashes[0] + "</TD></TR>")
		for _, h := range pn.Process.FileEvent.Hashes {
			builder.WriteString("<TR><TD></TD><TD>" + h + "</TD></TR>")
		}
	} else {
		builder.WriteString("<TR><TD>Hash state</TD><TD>" + pn.Process.FileEvent.HashState.String() + "</TD></TR>")
	}
	builder.WriteString("</TABLE>>")
	return builder.String()
}

// nolint: unused
func (pn *ProcessNode) debug(w io.Writer, prefix string) {
	fmt.Fprintf(w, "%s- process: %s (argv0: %s) (is_exec_exec:%v)\n", prefix, pn.Process.FileEvent.PathnameStr, pn.Process.Argv0, pn.Process.IsExecExec)
	if len(pn.Files) > 0 {
		fmt.Fprintf(w, "%s  files:\n", prefix)
		sortedFiles := make([]*FileNode, 0, len(pn.Files))
		for _, f := range pn.Files {
			sortedFiles = append(sortedFiles, f)
		}
		sort.Slice(sortedFiles, func(i, j int) bool {
			return sortedFiles[i].Name < sortedFiles[j].Name
		})

		for _, f := range sortedFiles {
			f.debug(w, prefix+"    -")
		}
	}
	if len(pn.DNSNames) > 0 {
		fmt.Fprintf(w, "%s  dns:\n", prefix)
		for dnsName := range pn.DNSNames {
			fmt.Fprintf(w, "%s    - %s\n", prefix, dnsName)
		}
	}
	if len(pn.IMDSEvents) > 0 {
		fmt.Fprintf(w, "%s  imds:\n", prefix)
		for evt := range pn.IMDSEvents {
			fmt.Fprintf(w, "%s    - %s | %s\n", prefix, evt.CloudProvider, evt.Type)
		}
	}
	for _, sock := range pn.Sockets {
		if len(sock.Connect) > 0 {
			fmt.Fprintf(w, "%s  connect (%s):\n", prefix, sock.Family)
			for _, conn := range sock.Connect {
				fmt.Fprintf(w, "%s    - %s:%d\n", prefix, conn.IP, conn.Port)
			}
		}
	}
	if len(pn.Children) > 0 {
		fmt.Fprintf(w, "%s  children:\n", prefix)
		for _, child := range pn.Children {
			child.debug(w, prefix+"    ")
		}
	}
}

// Matches return true if the process fields used to generate the dump are identical with the provided model.Process
func (pn *ProcessNode) Matches(entry *model.Process, matchArgs bool, normalize bool) bool {
	var entryArg0 string
	if sprocess.IsBusybox(entry.FileEvent.PathnameStr) {
		entryArg0, _ = sprocess.GetProcessArgv0(entry)
	}
	var entryArgs []string
	if matchArgs {
		entryArgs, _ = sprocess.GetProcessArgv(entry)
	}
	return pn.Process.matches(entry.FileEvent.PathnameStr, entryArg0, entryArgs, matchArgs, normalize)
}

// MatchesProcessInfo returns true if the process fields used to generate the dump are identical with the provided ProcessInfo.
func (pn *ProcessNode) MatchesProcessInfo(entry *ProcessInfo, matchArgs bool, normalize bool) bool {
	return pn.Process.Matches(entry, matchArgs, normalize)
}

// Matches returns true if the process fields used to generate the dump are identical with the provided ProcessInfo.
func (pi *ProcessInfo) Matches(other *ProcessInfo, matchArgs bool, normalize bool) bool {
	return pi.matches(other.FileEvent.PathnameStr, other.Argv0, other.Argv, matchArgs, normalize)
}

func (pi *ProcessInfo) matches(pathnameStr, argv0 string, argv []string, matchArgs, normalize bool) bool {
	if normalize {
		match := pathutils.PathPatternMatch(pi.FileEvent.PathnameStr, pathnameStr, pathutils.PathPatternMatchOpts{WildcardLimit: 3, PrefixNodeRequired: 1, SuffixNodeRequired: 1, NodeSizeLimit: 8})
		if !match {
			return false
		}
	} else if pi.FileEvent.PathnameStr != pathnameStr {
		return false
	}

	if sprocess.IsBusybox(pathnameStr) && pi.Argv0 != argv0 {
		return false
	}
	if matchArgs {
		return slices.Equal(pi.Argv, argv)
	}
	return true
}

// InsertSyscalls inserts the syscalls used and the syscalls blocked by seccomp of the process in the dump.
// The returned nodes are the syscall nodes the event matched or created, in event order (used syscalls
// first), including nodes that already existed. A dry run returns no nodes and stops at the first syscall
// that is not already present.
func (pn *ProcessNode) InsertSyscalls(e *model.Event, imageTagID uint64, syscallMask map[int]int, stats *Stats, dryRun bool) (bool, []*NodeBase) {
	hasNewSyscalls, nodes := insertSyscallNodes(&pn.Syscalls, e.Syscalls.Syscalls, e.ResolveEventTime(), imageTagID, syscallMask, stats, dryRun, nil)
	if hasNewSyscalls && dryRun {
		return true, nil
	}
	// the syscalls mask lists the syscalls that the workload runs, blocked syscalls don't belong there
	hasNewBlockedSyscalls, nodes := insertSyscallNodes(&pn.BlockedSyscalls, e.Syscalls.BlockedSyscalls, e.ResolveEventTime(), imageTagID, nil, stats, dryRun, nodes)
	return hasNewSyscalls || hasNewBlockedSyscalls, nodes
}

func insertSyscallNodes(syscallNodes *map[int]*SyscallNode, syscalls []model.Syscall, timestamp time.Time, imageTagID uint64, syscallMask map[int]int, stats *Stats, dryRun bool, nodes []*NodeBase) (bool, []*NodeBase) {
	var hasNewSyscalls bool
	for _, newSyscall := range syscalls {
		syscallID := int(newSyscall)
		if existingSyscall, ok := (*syscallNodes)[syscallID]; ok {
			if !dryRun {
				if existingSyscall.refreshImageTag(imageTagID, timestamp, stats) {
					stats.markTagAdded()
				}
				nodes = append(nodes, &existingSyscall.NodeBase)
			}
			continue
		}

		hasNewSyscalls = true
		if dryRun {
			// exit early
			break
		}
		sn := NewSyscallNode(syscallID, timestamp, imageTagID, Runtime)
		if *syscallNodes == nil {
			*syscallNodes = make(map[int]*SyscallNode)
		}
		(*syscallNodes)[syscallID] = sn
		if syscallMask != nil {
			syscallMask[syscallID] = syscallID
		}
		stats.SyscallNodes++
		stats.SizeBytes += sn.size()
		nodes = append(nodes, &sn.NodeBase)
	}

	return hasNewSyscalls, nodes
}

// InsertFileEvent inserts the provided file event in the current node. Returns whether a new entry was
// added and the NodeBase of the leaf FileNode reached or created.
func (pn *ProcessNode) InsertFileEvent(fileEvent *model.FileEvent, event *model.Event, imageTagID uint64, generationType NodeGenerationType, stats *Stats, dryRun bool, reducer *PathsReducer, resolvers *resolvers.EBPFResolvers) (bool, *NodeBase) {
	var filePath string
	if generationType != Snapshot {
		filePath = event.FieldHandlers.ResolveFilePath(event, fileEvent)
	} else {
		filePath = fileEvent.PathnameStr
	}

	rawFilePath := filePath
	if reducer != nil {
		filePath = reducer.ReducePath(filePath, fileEvent, pn)
	}

	parent, nextParentIndex := ExtractFirstParent(filePath)
	if nextParentIndex == 0 {
		return false, nil
	}
	rawParent, nextRawParentIndex := ExtractFirstParent(rawFilePath)
	rawRest := rawFilePath[nextRawParentIndex:]

	child, ok := findChildWithPatternFallback(pn.Files, &pn.filesIndex, parent, len(filePath) <= nextParentIndex+1 && !fileEvent.IsDir(), stats)
	if ok {
		if child.IsPattern && child.Name != parent && stats != nil {
			stats.FilePatternLookupHits++
		}
		if !dryRun {
			// only the file itself counts as an added node: a directory gains the tag of its files
			if len(filePath) <= nextParentIndex+1 {
				if child.refreshImageTag(imageTagID, event.ResolveEventTime(), stats) {
					stats.markTagAdded()
				}
			} else {
				child.ensureImageTag(imageTagID, event.ResolveEventTime(), stats)
			}
		}
		rest := filePath[nextParentIndex:]
		filePath = withPatternComponent(filePath, filePath, parent, child.Name)
		return child.InsertFileEvent(fileEvent, event, rest, rawRest, imageTagID, generationType, stats, dryRun, filePath, resolvers)
	}

	if !dryRun {
		if pn.Files == nil {
			pn.Files = make(map[string]*FileNode)
		}
		isPattern := reducedComponentIsPattern(parent, rawParent)
		if len(filePath) <= nextParentIndex+1 {
			// this is the last child, add the fileEvent context at the leaf of the files tree.
			node := NewFileNode(fileEvent, event, parent, isPattern, imageTagID, generationType, filePath, resolvers)
			node.MatchedRules = model.AppendMatchedRule(node.MatchedRules, event.Rules)
			stats.FileNodes++
			owner := insertChildAndMerge(pn.Files, &pn.filesIndex, parent, node, stats)
			owner.refreshImageTag(imageTagID, event.ResolveEventTime(), stats)
			return true, &owner.NodeBase
		}
		newChild := NewFileNode(nil, nil, parent, isPattern, imageTagID, generationType, filePath, resolvers)
		stats.FileNodes++
		owner := insertChildAndMerge(pn.Files, &pn.filesIndex, parent, newChild, stats)
		owner.ensureImageTag(imageTagID, event.ResolveEventTime(), stats)
		rest := filePath[nextParentIndex:]
		filePath = withPatternComponent(filePath, filePath, parent, owner.Name)
		_, leafNodeBase := owner.InsertFileEvent(fileEvent, event, rest, rawRest, imageTagID, generationType, stats, dryRun, filePath, resolvers)
		return true, leafNodeBase
	}
	return true, nil
}

func (pn *ProcessNode) findDNSNode(DNSName string, DNSMatchMaxDepth int, DNSType uint16) bool {
	if DNSMatchMaxDepth == 0 {
		_, ok := pn.DNSNames[DNSName]
		return ok
	}

	toSearch := dnsFilterSubdomains(DNSName, DNSMatchMaxDepth)
	for name, dnsNode := range pn.DNSNames {
		if dnsFilterSubdomains(name, DNSMatchMaxDepth) == toSearch {
			for _, req := range dnsNode.Requests {
				if req.Question.Type == DNSType {
					return true
				}
			}
		}
	}
	return false
}

// InsertDNSEvent inserts a DNS event in a process node. The NodeBase is the DNS node the
// question matched or created. A dry run returns a nil node.
func (pn *ProcessNode) InsertDNSEvent(evt *model.Event, imageTagID uint64, generationType NodeGenerationType, stats *Stats, DNSNames *utils.StringKeys, dryRun bool, dnsMatchMaxDepth int) (bool, *NodeBase) {
	if dryRun {
		// Use DNSMatchMaxDepth only when searching for a node, not when trying to insert
		return !pn.findDNSNode(evt.DNS.Question.Name, dnsMatchMaxDepth, evt.DNS.Question.Type), nil
	}

	DNSNames.Insert(evt.DNS.Question.Name)
	dnsNode, ok := pn.DNSNames[evt.DNS.Question.Name]
	if ok {
		dnsNode.MatchedRules = model.AppendMatchedRule(dnsNode.MatchedRules, evt.Rules)

		// look for the DNS request type
		for i, req := range dnsNode.Requests {
			if req.Question.Type == evt.DNS.Question.Type {
				// the request is the node of the event: it counts as added when it gets the tag
				if evt.DNS.Response == nil {
					if req.refreshImageTag(imageTagID, evt.ResolveEventTime(), stats) {
						stats.markTagAdded()
					}
					return false, &req.NodeBase
				}
				// enrich the known question with the answers of this response. This deliberately still reports
				// "nothing new": see DNSNode.mergeDNSResponse.
				sizeBefore := dnsNode.size()
				if _, added := req.AppendImageTagID(imageTagID, evt.ResolveEventTime()); added {
					stats.markTagAdded()
					stats.recordImageTagAdded(&req.NodeBase, added)
				}
				dnsNode.mergeDNSResponse(i, evt.DNS.Response)
				stats.SizeBytes += dnsNode.size() - sizeBefore
				return false, &req.NodeBase
			}
		}

		req := newDNSRequestEntry(&evt.DNS, imageTagID, evt.ResolveEventTime())
		sizeBefore := dnsNode.size()
		dnsNode.Requests = append(dnsNode.Requests, req)
		stats.SizeBytes += dnsNode.size() - sizeBefore
		return true, &req.NodeBase
	}

	dnsNode = NewDNSNode(&evt.DNS, evt, evt.Rules, generationType, imageTagID)
	if pn.DNSNames == nil {
		pn.DNSNames = make(map[string]*DNSNode)
	}
	pn.DNSNames[evt.DNS.Question.Name] = dnsNode
	stats.DNSNodes++
	stats.SizeBytes += dnsNode.size()
	return true, &dnsNode.Requests[0].NodeBase
}

// InsertIMDSEvent inserts an IMDS event in a process node
func (pn *ProcessNode) InsertIMDSEvent(evt *model.Event, imageTagID uint64, generationType NodeGenerationType, stats *Stats, dryRun bool) bool {
	key := newIMDSInfo(&evt.IMDS)
	imdsNode, ok := pn.IMDSEvents[key]
	if ok {
		if !dryRun {
			imdsNode.MatchedRules = model.AppendMatchedRule(imdsNode.MatchedRules, evt.Rules)
			if imdsNode.refreshImageTag(imageTagID, evt.ResolveEventTime(), stats) {
				stats.markTagAdded()
			}
		}
		return false
	}

	if !dryRun {
		// create new node
		imdsNode := NewIMDSNode(&evt.IMDS, evt, evt.Rules, generationType, imageTagID)
		if pn.IMDSEvents == nil {
			pn.IMDSEvents = make(map[IMDSInfo]*IMDSNode)
		}
		pn.IMDSEvents[key] = imdsNode
		stats.IMDSNodes++
		stats.SizeBytes += imdsNode.size()
	}
	return true
}

// InsertNetworkFlowMonitorEvent inserts a Network Flow Monitor event in a process node
func (pn *ProcessNode) InsertNetworkFlowMonitorEvent(evt *model.Event, imageTagID uint64, generationType NodeGenerationType, stats *Stats, dryRun bool) bool {
	deviceNode, ok := pn.NetworkDevices[evt.NetworkFlowMonitor.Device]
	if ok {
		return deviceNode.insertNetworkFlowMonitorEvent(&evt.NetworkFlowMonitor, evt, dryRun, evt.Rules, generationType, imageTagID, stats)
	}

	if !dryRun {
		newNode := NewNetworkDeviceNode(&evt.NetworkFlowMonitor.Device, generationType)
		if pn.NetworkDevices == nil {
			pn.NetworkDevices = make(map[model.NetworkDeviceContext]*NetworkDeviceNode)
		}
		pn.NetworkDevices[evt.NetworkFlowMonitor.Device] = newNode
		// Charge for the device struct itself before its first flow is inserted; the
		// flow's own size is added by insertNetworkFlowMonitorEvent below.
		stats.SizeBytes += newNode.size()
		newNode.insertNetworkFlowMonitorEvent(&evt.NetworkFlowMonitor, evt, dryRun, evt.Rules, generationType, imageTagID, stats)
	}
	return true
}

// InsertBindEvent inserts a bind event in a process node. Returns whether a new entry was
// added and the NodeBase of the matched or newly created BindNode.
func (pn *ProcessNode) InsertBindEvent(evt *model.Event, imageTagID uint64, generationType NodeGenerationType, stats *Stats, dryRun bool) (bool, *NodeBase) {
	if evt.Bind.SyscallEvent.Retval != 0 {
		return false, nil
	}
	sock, newSocket := pn.socketNode(model.AddressFamily(evt.Bind.AddrFamily).String(), generationType, stats, dryRun)
	newBind, bindNodeBase := sock.InsertBindEvent(&evt.Bind, evt, imageTagID, generationType, evt.Rules, stats, dryRun)
	return newSocket || newBind, bindNodeBase
}

// InsertConnectEvent inserts a connect event in a process node. Returns whether a new entry was
// added and the NodeBase of the matched or newly created ConnectNode.
func (pn *ProcessNode) InsertConnectEvent(evt *model.Event, imageTagID uint64, generationType NodeGenerationType, stats *Stats, dryRun bool) (bool, *NodeBase) {
	if evt.Connect.SyscallEvent.Retval != 0 &&
		evt.Connect.SyscallEvent.Retval != -int64(syscall.EINPROGRESS) &&
		evt.Connect.SyscallEvent.Retval != -int64(syscall.EAGAIN) {
		return false, nil
	}
	sock, newSocket := pn.socketNode(model.AddressFamily(evt.Connect.AddrFamily).String(), generationType, stats, dryRun)
	newConnect, connectNodeBase := sock.InsertConnectEvent(&evt.Connect, evt, imageTagID, generationType, evt.Rules, stats, dryRun)
	return newSocket || newConnect, connectNodeBase
}

// socketNode returns the socket node of the address family, and creates it when it doesn't exist yet. A dry run
// doesn't add the new socket node to the process. Returns true when the socket node is new.
func (pn *ProcessNode) socketNode(family string, generationType NodeGenerationType, stats *Stats, dryRun bool) (*SocketNode, bool) {
	for _, sock := range pn.Sockets {
		if sock.Family == family {
			return sock, false
		}
	}
	sock := NewSocketNode(family, generationType)
	if !dryRun {
		stats.SocketNodes++
		stats.SizeBytes += sock.size()
		pn.Sockets = append(pn.Sockets, sock)
	}
	return sock, true
}

// InsertCapabilitiesUsageEvent inserts a capabilities usage event in a process node.
// The returned nodes are every capability the event touched, existing or newly created,
// in capability-number order. A dry run returns no nodes and stops at the first capability
// that is not already present.
func (pn *ProcessNode) InsertCapabilitiesUsageEvent(evt *model.Event, imageTagID uint64, stats *Stats, dryRun bool) (bool, []*NodeBase) {
	var nodes []*NodeBase
	hasNewCapabilitiesUsage := false
nextCapability:
	for capability := uint64(0); capability <= unix.CAP_LAST_CAP; capability++ {
		if evt.CapabilitiesUsage.Attempted&(1<<capability) == 0 {
			continue
		}

		capable := evt.CapabilitiesUsage.Used&(1<<capability) != 0
		attemptedHostUserNS := evt.CapabilitiesUsage.AttemptedHostUserNS&(1<<capability) != 0
		capableHostUserNS := evt.CapabilitiesUsage.UsedHostUserNS&(1<<capability) != 0

		for _, existingCapabilityNode := range pn.Capabilities {
			if existingCapabilityNode.Capability == capability &&
				existingCapabilityNode.Capable == capable &&
				existingCapabilityNode.AttemptedHostUserNS == attemptedHostUserNS &&
				existingCapabilityNode.CapableHostUserNS == capableHostUserNS {
				if !dryRun {
					if existingCapabilityNode.refreshImageTag(imageTagID, evt.ResolveEventTime(), stats) {
						stats.markTagAdded()
					}
					nodes = append(nodes, &existingCapabilityNode.NodeBase)
				}
				continue nextCapability
			}
		}

		hasNewCapabilitiesUsage = true
		if dryRun {
			break
		}

		capabilityNode := NewCapabilityNode(capability, capable, attemptedHostUserNS, capableHostUserNS, evt.ResolveEventTime(), imageTagID, Runtime)
		nodes = append(nodes, &capabilityNode.NodeBase)
		pn.Capabilities = append(pn.Capabilities, capabilityNode)
		stats.CapabilityNodes++
		stats.SizeBytes += capabilityNode.size()
	}

	return hasNewCapabilitiesUsage, nodes
}

// refreshLineage records that the process was seen for the image tag at timestamp, and gives the tag to the
// ancestors that miss it. Since a node carries every tag of its children, the walk stops at the first ancestor
// that already has the tag. The last seen of the ancestors catches up with their children's at the next
// ActivityTree.SyncLastSeen. It returns how many process nodes of the chain did not hold the image tag yet.
func (pn *ProcessNode) refreshLineage(imageTagID uint64, timestamp time.Time, stats *Stats) int {
	if imageTagID == 0 {
		return 0
	}
	var added int
	if pn.refreshImageTag(imageTagID, timestamp, stats) {
		added = 1
	}
	if parent, ok := pn.Parent.(*ProcessNode); ok && parent != nil && !parent.HasImageTag(imageTagID) {
		added += parent.refreshLineage(imageTagID, timestamp, stats)
	}
	return added
}

// syncLastSeen makes every node of the subtree of the process carry the image tags of its children, with a last
// seen at least as recent as theirs, from the leaves up, and charges stats with the size of the seen entries it adds.
func (pn *ProcessNode) syncLastSeen(stats *Stats) {
	var delta int64
	for _, child := range pn.Children {
		child.syncLastSeen(stats)
		delta += pn.syncSeenFrom(&child.NodeBase)
	}
	for _, file := range pn.Files {
		delta += file.syncLastSeen()
		delta += pn.syncSeenFrom(&file.NodeBase)
	}
	// the DNS and socket nodes only group their requests, bind and connect nodes: the process gets their seen directly
	for _, dns := range pn.DNSNames {
		for _, req := range dns.Requests {
			delta += pn.syncSeenFrom(&req.NodeBase)
		}
	}
	for _, imds := range pn.IMDSEvents {
		delta += pn.syncSeenFrom(&imds.NodeBase)
	}
	for _, sock := range pn.Sockets {
		for _, bind := range sock.Bind {
			delta += pn.syncSeenFrom(&bind.NodeBase)
		}
		for _, connect := range sock.Connect {
			delta += pn.syncSeenFrom(&connect.NodeBase)
		}
	}
	for _, scall := range pn.Syscalls {
		delta += pn.syncSeenFrom(&scall.NodeBase)
	}
	for _, scall := range pn.BlockedSyscalls {
		delta += pn.syncSeenFrom(&scall.NodeBase)
	}
	for _, capabilityNode := range pn.Capabilities {
		delta += pn.syncSeenFrom(&capabilityNode.NodeBase)
	}
	for _, device := range pn.NetworkDevices {
		for _, flow := range device.FlowNodes {
			delta += pn.syncSeenFrom(&flow.NodeBase)
		}
	}
	if stats != nil {
		stats.SizeBytes += delta
	}
}

// syncSeenToLineage gives the image tags of the process to all its ancestors, with a last seen at least as recent as
// its own, and charges stats with the size of the seen entries it adds.
func (pn *ProcessNode) syncSeenToLineage(stats *Stats) {
	parent, ok := pn.Parent.(*ProcessNode)
	if !ok || parent == nil {
		return
	}
	if delta := parent.syncSeenFrom(&pn.NodeBase); stats != nil {
		stats.SizeBytes += delta
	}
	parent.syncSeenToLineage(stats)
}

// TagAllNodes tags this process, its files/dns/socks and childrens with the given image tag
func (pn *ProcessNode) TagAllNodes(imageTagID uint64, timestamp time.Time) {
	if imageTagID == 0 {
		return
	}

	pn.AppendImageTagID(imageTagID, timestamp)
	for _, file := range pn.Files {
		file.tagAllNodes(imageTagID, timestamp)
	}
	for _, dns := range pn.DNSNames {
		for _, req := range dns.Requests {
			req.AppendImageTagID(imageTagID, timestamp)
		}
	}
	for _, sock := range pn.Sockets {
		for _, bind := range sock.Bind {
			bind.AppendImageTagID(imageTagID, timestamp)
		}
		for _, conn := range sock.Connect {
			conn.AppendImageTagID(imageTagID, timestamp)
		}
	}
	for _, scall := range pn.Syscalls {
		scall.AppendImageTagID(imageTagID, timestamp)
	}
	for _, scall := range pn.BlockedSyscalls {
		scall.AppendImageTagID(imageTagID, timestamp)
	}
	for _, imds := range pn.IMDSEvents {
		imds.AppendImageTagID(imageTagID, timestamp)
	}
	for _, device := range pn.NetworkDevices {
		device.appendImageTag(imageTagID, timestamp)
	}
	for _, capabilityNode := range pn.Capabilities {
		capabilityNode.AppendImageTagID(imageTagID, timestamp)
	}
	for _, child := range pn.Children {
		child.TagAllNodes(imageTagID, timestamp)
	}
}

// EvictImageTag removes every trace of this image tag from the process and its subtree. Returns whether the
// process node has no image tag left and has to be removed by its parent, the number of process nodes removed
// (the whole subtree of the process when it has to be removed), and the bytes freed.
func (pn *ProcessNode) EvictImageTag(imageTagID uint64) (bool, int, int64) {
	if !pn.HasImageTag(imageTagID) {
		return false, 0, 0 // this node doesn't have the tag, and all its children/files/dns/etc shouldn't have it either
	}
	IsNodeEmpty := pn.NodeBase.EvictImageTag(imageTagID)
	if IsNodeEmpty {
		// if we removed the last tag, remove entirely the process node from the tree
		return pn.removeSubtree()
	}

	var removed int64

	for filename, file := range pn.Files {
		shouldRemove, fileRemoved := file.evictImageTag(imageTagID)
		if shouldRemove {
			removed += stringMapEntryBytes(pn.Files, filename)
			delete(pn.Files, filename)
			pn.filesIndex.reset()
		}
		removed += fileRemoved
	}

	// Evict image tag from dns nodes
	for question, dns := range pn.DNSNames {
		shouldRemoveNode, dnsRemoved := dns.evictImageTag(imageTagID)
		removed += dnsRemoved
		if shouldRemoveNode {
			removed += dns.size()
			delete(pn.DNSNames, question)
		}
	}

	// Evict image tag from IMDS nodes
	for key, imds := range pn.IMDSEvents {
		if shouldRemoveNode := imds.EvictImageTag(imageTagID); shouldRemoveNode {
			removed += imds.size()
			delete(pn.IMDSEvents, key)
		}
	}

	// Evict image tag from network device nodes
	for key, device := range pn.NetworkDevices {
		shouldRemove, deviceRemoved := device.evictImageTag(imageTagID)
		removed += deviceRemoved
		if shouldRemove {
			removed += device.size()
			delete(pn.NetworkDevices, key)
		}
	}

	newSockets := []*SocketNode{}
	for _, sock := range pn.Sockets {
		shouldRemoveNode, bindBytes := sock.evictImageTag(imageTagID)
		removed += bindBytes
		if shouldRemoveNode {
			removed += sock.size()
			continue
		}
		newSockets = append(newSockets, sock)
	}
	pn.Sockets = newSockets

	for _, syscallNodes := range []map[int]*SyscallNode{pn.Syscalls, pn.BlockedSyscalls} {
		for id, scall := range syscallNodes {
			if shouldRemove := scall.EvictImageTag(imageTagID); shouldRemove {
				removed += scall.size()
				delete(syscallNodes, id)
			}
		}
	}

	var newCapabilities []*CapabilityNode
	for _, capabilityNode := range pn.Capabilities {
		if shouldRemove := capabilityNode.EvictImageTag(imageTagID); !shouldRemove {
			newCapabilities = append(newCapabilities, capabilityNode)
		} else {
			removed += capabilityNode.size()
		}
	}
	pn.Capabilities = newCapabilities

	var removedProcesses int
	newChildren := []*ProcessNode{}
	for _, child := range pn.Children {
		shouldRemoveNode, childProcesses, childRemoved := child.EvictImageTag(imageTagID)
		if !shouldRemoveNode {
			newChildren = append(newChildren, child)
		}
		removedProcesses += childProcesses
		removed += childRemoved
	}
	pn.Children = newChildren
	return false, removedProcesses, removed
}

// removeSubtree prepares the removal of the process with its whole subtree: it clears the seen elements of every
// node of the subtree, so that the references that outlive them, such as the sample cookies, see them as orphaned.
// Returns true, the number of process nodes of the subtree and their total size.
func (pn *ProcessNode) removeSubtree() (bool, int, int64) {
	processes, bytes := processSubtreeSize(pn)
	pn.clearSubtreeSeen()
	return true, processes, bytes
}

// clearSubtreeSeen clears the seen elements of the process and of every node below it.
func (pn *ProcessNode) clearSubtreeSeen() {
	pn.clearSeen()
	for _, file := range pn.Files {
		file.clearSubtreeSeen()
	}
	for _, dns := range pn.DNSNames {
		for _, req := range dns.Requests {
			req.clearSeen()
		}
	}
	for _, imds := range pn.IMDSEvents {
		imds.clearSeen()
	}
	for _, sock := range pn.Sockets {
		for _, bind := range sock.Bind {
			bind.clearSeen()
		}
		for _, connect := range sock.Connect {
			connect.clearSeen()
		}
	}
	for _, scall := range pn.Syscalls {
		scall.clearSeen()
	}
	for _, scall := range pn.BlockedSyscalls {
		scall.clearSeen()
	}
	for _, capabilityNode := range pn.Capabilities {
		capabilityNode.clearSeen()
	}
	for _, device := range pn.NetworkDevices {
		for _, flow := range device.FlowNodes {
			flow.clearSeen()
		}
	}
	for _, child := range pn.Children {
		child.clearSubtreeSeen()
	}
}

// refreshFromProcessCache records the image tags of the process that would expire before the given timestamp
// while an entry of the process cache still runs its binary, with the image and the tag, as seen now. It runs on a
// synced tree, and gives the refreshed seen entry to the ancestors, to keep a parent at least as recent as its
// children. The file
// path might not be sufficient to uniquely identify the node, but it's a good enough approximation: in
// foo->bar->foo, the second foo is refreshed by the first one.
func (pn *ProcessNode) refreshFromProcessCache(before, now time.Time, filepathsInProcessCache map[ImageProcessKey]bool, key ImageProcessKey, imageTags map[uint64]string, refreshed map[uint64]bool, stats *Stats) {
	key.Filepath = pn.Process.FileEvent.PathnameStr
	refreshedHere := false
	for _, imageTagID := range pn.expiredImageTags(before) {
		key.ImageTag = imageTags[imageTagID]
		if key.ImageTag != "" && filepathsInProcessCache[key] {
			pn.refreshImageTag(imageTagID, now, stats)
			refreshed[imageTagID] = true
			refreshedHere = true
		}
	}
	if refreshedHere {
		// one walk up the lineage gives the ancestors every refreshed seen entry
		pn.syncSeenToLineage(stats)
	}
	for _, child := range pn.Children {
		child.refreshFromProcessCache(before, now, filepathsInProcessCache, key, imageTags, refreshed, stats)
	}
}

// evictBefore runs the eviction tick on the process and its subtree: an image tag whose last seen is before
// the given timestamp is removed from the node and from its whole subtree, then the children run the tick for
// the image tags they still hold. Returns whether the process has no image tag left and has to be removed by
// its parent, the number of process nodes removed, including the process itself, and the bytes freed,
// including the whole subtree of the process when it has to be removed.
func (pn *ProcessNode) evictBefore(before time.Time) (bool, int, int64) {
	if pn.SeenIsEmpty() {
		// a process without any image tag, such as one decoded from a profile that has no seen elements, carries
		// no tag below it either once the tree is synced
		return pn.removeSubtree()
	}
	expired := pn.expiredImageTags(before)
	if len(expired) == pn.SeenLen() {
		// once the tree is synced, the nodes below carry only these image tags: they all go, in one walk
		return pn.removeSubtree()
	}
	var evicted int
	var removed int64
	for _, imageTagID := range expired {
		empty, processes, bytes := pn.EvictImageTag(imageTagID)
		evicted += processes
		removed += bytes
		if empty {
			return true, evicted, removed
		}
	}

	pn.Children = slices.DeleteFunc(pn.Children, func(child *ProcessNode) bool {
		remove, childEvicted, bytes := child.evictBefore(before)
		evicted += childEvicted
		removed += bytes
		return remove
	})

	for name, fileNode := range pn.Files {
		remove, bytes := fileNode.evictBefore(before)
		removed += bytes
		if remove {
			removed += stringMapEntryBytes(pn.Files, name)
			delete(pn.Files, name)
			pn.filesIndex.reset()
		}
	}
	for name, dnsNode := range pn.DNSNames {
		remove, bytes := dnsNode.evictBefore(before)
		removed += bytes
		if remove {
			removed += dnsNode.size()
			delete(pn.DNSNames, name)
		}
	}
	for key, imdsNode := range pn.IMDSEvents {
		if imdsNode.evictLeafBefore(before) {
			removed += imdsNode.size()
			delete(pn.IMDSEvents, key)
		}
	}
	// a network device is removed once it holds no flows
	for key, device := range pn.NetworkDevices {
		empty, bytes := device.evictBeforeTimestamp(before)
		removed += bytes
		if empty {
			removed += device.size()
			delete(pn.NetworkDevices, key)
		}
	}
	pn.Sockets = slices.DeleteFunc(pn.Sockets, func(socketNode *SocketNode) bool {
		remove, bytes := socketNode.evictBefore(before)
		removed += bytes
		if remove {
			removed += socketNode.size()
		}
		return remove
	})
	for _, syscallNodes := range []map[int]*SyscallNode{pn.Syscalls, pn.BlockedSyscalls} {
		for id, syscallNode := range syscallNodes {
			if syscallNode.evictLeafBefore(before) {
				removed += syscallNode.size()
				delete(syscallNodes, id)
			}
		}
	}
	pn.Capabilities = slices.DeleteFunc(pn.Capabilities, func(capabilityNode *CapabilityNode) bool {
		if capabilityNode.evictLeafBefore(before) {
			removed += capabilityNode.size()
			return true
		}
		return false
	})

	return false, evicted, removed
}

// eachNodeBase calls fn on the base node of the process and of every node of its subtree, its activity included.
func (pn *ProcessNode) eachNodeBase(fn func(*NodeBase)) {
	fn(&pn.NodeBase)
	for _, child := range pn.Children {
		child.eachNodeBase(fn)
	}
	for _, file := range pn.Files {
		file.eachNodeBase(fn)
	}
	for _, dns := range pn.DNSNames {
		for _, req := range dns.Requests {
			fn(&req.NodeBase)
		}
	}
	for _, imds := range pn.IMDSEvents {
		fn(&imds.NodeBase)
	}
	for _, sock := range pn.Sockets {
		for _, bind := range sock.Bind {
			fn(&bind.NodeBase)
		}
		for _, connect := range sock.Connect {
			fn(&connect.NodeBase)
		}
	}
	for _, scall := range pn.Syscalls {
		fn(&scall.NodeBase)
	}
	for _, scall := range pn.BlockedSyscalls {
		fn(&scall.NodeBase)
	}
	for _, capabilityNode := range pn.Capabilities {
		fn(&capabilityNode.NodeBase)
	}
	for _, device := range pn.NetworkDevices {
		for _, flow := range device.FlowNodes {
			fn(&flow.NodeBase)
		}
	}
}
