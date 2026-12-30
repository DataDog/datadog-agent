// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package profile holds profile related files
package profile

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	adprotov1 "github.com/DataDog/agent-payload/v5/cws/dumpsv1"

	"github.com/DataDog/datadog-agent/pkg/security/config"
	cgroupModel "github.com/DataDog/datadog-agent/pkg/security/resolvers/cgroup/model"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/securitycontext"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	activity_tree "github.com/DataDog/datadog-agent/pkg/security/security_profile/activity_tree"
	mtdt "github.com/DataDog/datadog-agent/pkg/security/security_profile/activity_tree/metadata"
	"github.com/DataDog/datadog-agent/pkg/security/utils"
)

func securityContextToProto(sc *securitycontext.SecurityContext) *adprotov1.SecurityContext {
	if sc == nil {
		return nil
	}
	return &adprotov1.SecurityContext{
		Privileged:               sc.Privileged,
		Seccomp:                  seccompToProto(sc.Seccomp),
		CapabilitiesAdd:          sc.CapabilitiesAdd,
		CapabilitiesDrop:         sc.CapabilitiesDrop,
		RunAsNonRoot:             copyBoolPtr(sc.RunAsNonRoot),
		AllowPrivilegeEscalation: copyBoolPtr(sc.AllowPrivilegeEscalation),
		ReadOnlyRootFilesystem:   copyBoolPtr(sc.ReadOnlyRootFilesystem),
		HostUsers:                copyBoolPtr(sc.HostUsers),
		HostNetwork:              sc.HostNetwork,
		HostPid:                  sc.HostPID,
		HostIpc:                  sc.HostIPC,
	}
}

func protoToSecurityContext(sc *adprotov1.SecurityContext) *securitycontext.SecurityContext {
	if sc == nil {
		return nil
	}
	return &securitycontext.SecurityContext{
		Privileged:               sc.GetPrivileged(),
		Seccomp:                  seccompFromProto(sc.GetSeccomp()),
		CapabilitiesAdd:          sc.GetCapabilitiesAdd(),
		CapabilitiesDrop:         sc.GetCapabilitiesDrop(),
		RunAsNonRoot:             copyBoolPtr(sc.RunAsNonRoot),
		AllowPrivilegeEscalation: copyBoolPtr(sc.AllowPrivilegeEscalation),
		ReadOnlyRootFilesystem:   copyBoolPtr(sc.ReadOnlyRootFilesystem),
		HostUsers:                copyBoolPtr(sc.HostUsers),
		HostNetwork:              sc.GetHostNetwork(),
		HostPID:                  sc.GetHostPid(),
		HostIPC:                  sc.GetHostIpc(),
	}
}

// securityContextsToProto converts the in-memory map to a sorted repeated
// list so encoding is deterministic.
func securityContextsToProto(m map[securitycontext.Key]*securitycontext.SecurityContext) []*adprotov1.SecurityContextEntry {
	if len(m) == 0 {
		return nil
	}
	keys := make([]securitycontext.Key, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, compareSecurityContextKeys)
	out := make([]*adprotov1.SecurityContextEntry, 0, len(keys))
	for _, k := range keys {
		out = append(out, &adprotov1.SecurityContextEntry{
			Namespace:       k.Namespace,
			OwnerKind:       k.OwnerKind,
			OwnerName:       k.OwnerName,
			ContainerName:   k.ContainerName,
			SecurityContext: securityContextToProto(m[k]),
		})
	}
	return out
}

func protoToSecurityContexts(in []*adprotov1.SecurityContextEntry) map[securitycontext.Key]*securitycontext.SecurityContext {
	if len(in) == 0 {
		return nil
	}
	out := make(map[securitycontext.Key]*securitycontext.SecurityContext, len(in))
	for _, e := range in {
		if e == nil {
			continue
		}
		k := securitycontext.Key{
			Namespace:     e.GetNamespace(),
			OwnerKind:     e.GetOwnerKind(),
			OwnerName:     e.GetOwnerName(),
			ContainerName: e.GetContainerName(),
		}
		sc := protoToSecurityContext(e.GetSecurityContext())
		if k.IsZero() || sc == nil {
			continue
		}
		out[k] = sc
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func compareSecurityContextKeys(a, b securitycontext.Key) int {
	if c := strings.Compare(a.Namespace, b.Namespace); c != 0 {
		return c
	}
	if c := strings.Compare(a.OwnerKind, b.OwnerKind); c != 0 {
		return c
	}
	if c := strings.Compare(a.OwnerName, b.OwnerName); c != 0 {
		return c
	}
	return strings.Compare(a.ContainerName, b.ContainerName)
}

// copyBoolPtr returns a fresh *bool with src's value, or nil when src is nil.
func copyBoolPtr(src *bool) *bool {
	if src == nil {
		return nil
	}
	v := *src
	return &v
}

func seccompToProto(s *securitycontext.SeccompProfile) *adprotov1.SeccompProfile {
	if s == nil {
		return nil
	}
	out := &adprotov1.SeccompProfile{Type: seccompTypeToProto(s.Type)}
	if s.Type == securitycontext.SeccompLocalhost && s.LocalhostProfile != "" {
		lp := s.LocalhostProfile
		out.LocalhostProfile = &lp
	}
	if s.Filter != nil {
		out.Filter = seccompFilterToProto(s.Filter)
	}
	return out
}

func seccompFromProto(s *adprotov1.SeccompProfile) *securitycontext.SeccompProfile {
	if s == nil {
		return nil
	}
	t := seccompTypeFromProto(s.GetType())
	if t == securitycontext.SeccompUnknown {
		return nil
	}
	out := &securitycontext.SeccompProfile{Type: t}
	if t == securitycontext.SeccompLocalhost {
		out.LocalhostProfile = s.GetLocalhostProfile()
	}
	if pf := s.GetFilter(); pf != nil {
		out.Filter = seccompFilterFromProto(pf)
	}
	return out
}

func seccompFilterToProto(f *securitycontext.SeccompFilterResult) *adprotov1.SeccompFilter {
	if f == nil {
		return nil
	}
	out := &adprotov1.SeccompFilter{
		DefaultAction: string(f.DefaultAction),
	}
	if len(f.Syscalls) > 0 {
		out.Syscalls = make(map[string]*adprotov1.SyscallRule, len(f.Syscalls))
		for name, rule := range f.Syscalls {
			pr := &adprotov1.SyscallRule{Action: string(rule.Action)}
			for _, c := range rule.ArgConditions {
				pr.Conditions = append(pr.Conditions, &adprotov1.ArgCondition{
					ArgIndex: int32(c.Index),
					Op:       c.Op,
					Value:    c.Value,
					Action:   string(c.Action),
				})
			}
			out.Syscalls[name] = pr
		}
	}
	return out
}

func seccompFilterFromProto(pf *adprotov1.SeccompFilter) *securitycontext.SeccompFilterResult {
	if pf == nil {
		return nil
	}
	out := &securitycontext.SeccompFilterResult{
		DefaultAction: securitycontext.SeccompAction(pf.GetDefaultAction()),
	}
	if len(pf.GetSyscalls()) > 0 {
		out.Syscalls = make(map[string]securitycontext.SyscallRule, len(pf.GetSyscalls()))
		for name, pr := range pf.GetSyscalls() {
			rule := securitycontext.SyscallRule{
				Action: securitycontext.SeccompAction(pr.GetAction()),
			}
			for _, c := range pr.GetConditions() {
				rule.ArgConditions = append(rule.ArgConditions, securitycontext.ArgCondition{
					Index:  int(c.GetArgIndex()),
					Op:     c.GetOp(),
					Value:  c.GetValue(),
					Action: securitycontext.SeccompAction(c.GetAction()),
				})
			}
			out.Syscalls[name] = rule
		}
	}
	return out
}

func seccompTypeToProto(t securitycontext.SeccompProfileType) adprotov1.SeccompProfile_Type {
	switch t {
	case securitycontext.SeccompUnconfined:
		return adprotov1.SeccompProfile_TYPE_UNCONFINED
	case securitycontext.SeccompRuntimeDefault:
		return adprotov1.SeccompProfile_TYPE_RUNTIME_DEFAULT
	case securitycontext.SeccompLocalhost:
		return adprotov1.SeccompProfile_TYPE_LOCALHOST
	default:
		return adprotov1.SeccompProfile_TYPE_UNKNOWN
	}
}

func seccompTypeFromProto(t adprotov1.SeccompProfile_Type) securitycontext.SeccompProfileType {
	switch t {
	case adprotov1.SeccompProfile_TYPE_UNCONFINED:
		return securitycontext.SeccompUnconfined
	case adprotov1.SeccompProfile_TYPE_RUNTIME_DEFAULT:
		return securitycontext.SeccompRuntimeDefault
	case adprotov1.SeccompProfile_TYPE_LOCALHOST:
		return securitycontext.SeccompLocalhost
	default:
		return securitycontext.SeccompUnknown
	}
}

// profileToSecDumpProto creates a protobuf SecDump object from the given Profile
func profileToSecDumpProto(p *Profile) *adprotov1.SecDump {
	if p == nil {
		return nil
	}

	// the encoded tree must hold the invariants: sync under the same lock as the encoding
	if p.ActivityTree != nil {
		p.ActivityTree.SyncLastSeen()
	}

	pad := adprotov1.SecDumpFromVTPool()
	*pad = adprotov1.SecDump{
		Host:                   p.Header.Host,
		Service:                p.Header.Service,
		Source:                 p.Header.Source,
		Metadata:               mtdt.ToProto(&p.Metadata),
		Tags:                   p.getDumpTags(),
		Tree:                   activity_tree.ToProto(p.ActivityTree),
		SecurityContexts:       securityContextsToProto(p.SecurityContexts),
		Mounts:                 activity_tree.MountsToProto(p.ActivityTree),
		UnattributedActivity:   activity_tree.UnattributedActivityToProto(p.ActivityTree),
		CapabilitiesMonitoring: p.CapabilitiesMonitoring,
	}

	return pad
}

// profileToSecDumpProtoForImageTag converts the profile of one image tag of a Profile to a SecDump protobuf object.
// The dump carries the header of the image tag: the service of its workloads, its tags, its first and last seen as
// the start and end of the dump, and its syscalls.
func profileToSecDumpProtoForImageTag(p *Profile, imageTag string, versionTags []string) *adprotov1.SecDump {
	if p == nil {
		return nil
	}

	metadata := p.Metadata
	var tags []string
	var syscalls []uint32
	if ctx, ok := p.versionContexts[imageTag]; ok {
		metadata.Start = time.Unix(0, int64(ctx.FirstSeenNano))
		metadata.End = time.Unix(0, int64(ctx.LastEditNano))
		tags = versionTags
		syscalls = slices.Clone(ctx.Syscalls)
	}

	pad := adprotov1.SecDumpFromVTPool()
	*pad = adprotov1.SecDump{
		Host:                   p.Header.Host,
		Service:                p.serviceForImageTagLocked(imageTag),
		Source:                 p.Header.Source,
		Metadata:               mtdt.ToProto(&metadata),
		Tags:                   tags,
		Tree:                   activity_tree.ToProtoForImageTag(p.ActivityTree, imageTag),
		SecurityContexts:       securityContextsToProto(p.SecurityContexts),
		Mounts:                 activity_tree.MountsToProtoForImageTag(p.ActivityTree, imageTag),
		UnattributedActivity:   activity_tree.UnattributedActivityToProtoForImageTag(p.ActivityTree, imageTag),
		Syscalls:               syscalls,
		CapabilitiesMonitoring: p.CapabilitiesMonitoring,
	}

	return pad
}

// secDumpProtoToProfile converts a SecDump protobuf object to a Profile
func secDumpProtoToProfile(p *Profile, ad *adprotov1.SecDump) {
	if ad == nil {
		return
	}

	p.Header.Host = ad.Host
	p.Header.Service = ad.Service
	p.Header.Source = ad.Source
	p.Metadata = mtdt.ProtoMetadataToMetadata(ad.Metadata)
	p.SecurityContexts = protoToSecurityContexts(ad.SecurityContexts)
	p.CapabilitiesMonitoring = ad.CapabilitiesMonitoring

	activity_tree.ProtoDecodeActivityTree(p.ActivityTree, ad.Tree)
	activity_tree.ProtoDecodeMounts(p.ActivityTree, ad.Mounts)
	activity_tree.ProtoDecodeUnattributedActivity(p.ActivityTree, ad.UnattributedActivity)
	p.ActivityTree.SyncLastSeen()

	recordNodeSeen := func(nb *activity_tree.NodeBase) {
		nb.EachSeen(func(id uint64, firstSeen, lastSeen int64) {
			tag := p.ActivityTree.GetTagFromID(id)
			if tag == "" {
				return
			}
			p.ensureVersionLocked(tag, nil)
			if firstSeen > 0 {
				p.recordVersionSeenLocked(tag, time.Unix(0, firstSeen))
			}
			if lastSeen > 0 {
				p.recordVersionSeenLocked(tag, time.Unix(0, lastSeen))
			}
		})
	}
	for _, root := range p.ActivityTree.ProcessNodes {
		recordNodeSeen(&root.NodeBase)
	}
	for _, mnt := range p.ActivityTree.Mounts {
		recordNodeSeen(&mnt.NodeBase)
	}
	if p.ActivityTree.UnattributedActivity != nil {
		recordNodeSeen(&p.ActivityTree.UnattributedActivity.NodeBase)
	}
	for id, syscalls := range p.ActivityTree.SyscallsByImageTagID() {
		if ctx, ok := p.versionContexts[p.ActivityTree.GetTagFromID(id)]; ok {
			ctx.Syscalls = slices.Clone(syscalls)
		}
	}

	imageTag := utils.GetTagValue("image_tag", ad.Tags)
	if imageTag == "" && p.Metadata.ContainerID == "" && p.Metadata.CGroupContext.CGroupID != "" {
		imageTag = utils.GetTagValue("version", ad.Tags)
	}
	multipleImageTags := false
	for _, tag := range ad.Tags {
		if v, ok := strings.CutPrefix(tag, "image_tag:"); ok && v != "" && v != imageTag {
			multipleImageTags = true
			break
		}
	}
	isMultiVersion := len(p.versionContexts) > 1 || multipleImageTags
	if isMultiVersion {
		// Multi-version SecDumps already have per-version timestamps and syscalls reconstructed
		// from the tree above; attach shared non-image_tag tags plus each version's own image_tag.
		if len(ad.Tags) > 0 {
			sharedTags := make([]string, 0, len(ad.Tags))
			for _, tag := range ad.Tags {
				if !strings.HasPrefix(tag, "image_tag:") {
					sharedTags = append(sharedTags, tag)
				}
			}
			for tag := range p.versionContexts {
				versionTags := make([]string, 0, len(sharedTags)+1)
				versionTags = append(versionTags, sharedTags...)
				versionTags = append(versionTags, "image_tag:"+tag)
				p.ensureVersionLocked(tag, versionTags)
			}
		}
	} else if len(ad.Tags) > 0 || len(ad.Syscalls) > 0 {
		if imageTag == "" {
			if len(p.versionContexts) == 1 {
				for tag := range p.versionContexts {
					imageTag = tag
				}
			} else {
				imageTag = effectiveInstanceImageTag("")
			}
		}
		ctx, _ := p.ensureVersionLocked(imageTag, ad.Tags)
		if !p.Metadata.Start.IsZero() && p.Metadata.Start.UnixNano() > 0 {
			p.recordVersionSeenLocked(imageTag, p.Metadata.Start)
		}
		if !p.Metadata.End.IsZero() && p.Metadata.End.UnixNano() > 0 {
			p.recordVersionSeenLocked(imageTag, p.Metadata.End)
		}
		if len(ad.Syscalls) > 0 {
			ctx.Syscalls = slices.Clone(ad.Syscalls)
		}
	}
	if !p.selector.IsReady() {
		selectorTag := imageTag
		if isMultiVersion {
			selectorTag = "*"
		}
		if imageName := utils.GetTagValue("image_name", ad.Tags); imageName != "" {
			if selector, err := cgroupModel.NewWorkloadSelector(imageName, selectorTag); err == nil {
				p.selector = selector
			}
		} else if p.Metadata.CGroupContext.CGroupID != "" {
			if selector, err := cgroupModel.NewWorkloadSelector(utils.GetTagValue("service", ad.Tags), utils.GetTagValue("version", ad.Tags)); err == nil {
				p.selector = selector
			}
		}
	}
}

// encodeSecDumpProtobufForImageTagLocked encodes the profile of one image tag of a Profile to its SecDump protobuf
// binary representation. The caller holds p's lock, and synced the tree.
func (p *Profile) encodeSecDumpProtobufForImageTagLocked(imageTag string, versionTags []string) (*bytes.Buffer, error) {
	pad := profileToSecDumpProtoForImageTag(p, imageTag, versionTags)
	defer pad.ReturnToVTPool()

	raw, err := pad.MarshalVT()
	if err != nil {
		return nil, fmt.Errorf("couldn't encode in protobuf: %v", err)
	}
	return bytes.NewBuffer(raw), nil
}

// EncodeSecDumpProtobuf encodes a Profile to its SecDump protobuf binary representation
func (p *Profile) EncodeSecDumpProtobuf() (*bytes.Buffer, error) {
	p.Lock()
	defer p.Unlock()

	pad := profileToSecDumpProto(p)
	defer pad.ReturnToVTPool()

	raw, err := pad.MarshalVT()
	if err != nil {
		return nil, fmt.Errorf("couldn't encode in protobuf: %v", err)
	}
	return bytes.NewBuffer(raw), nil
}

// DecodeSecDumpProtobuf decodes a SecDump binary representation
func (p *Profile) DecodeSecDumpProtobuf(reader io.Reader) error {
	p.Lock()
	defer p.Unlock()

	raw, err := io.ReadAll(reader)
	if err != nil {
		return fmt.Errorf("couldn't open security profile file: %w", err)
	}

	inter := &adprotov1.SecDump{}
	if err := inter.UnmarshalVT(raw); err != nil {
		return fmt.Errorf("couldn't decode protobuf security profile file: %w", err)
	}

	secDumpProtoToProfile(p, inter)

	return nil
}

// Security Profiles protobuf encoding/decoding

// eventFilteringProfileStateToProto convert a profile state to a proto one
func eventFilteringProfileStateToProto(efr model.EventFilteringProfileState) adprotov1.EventProfileState {
	switch efr {
	case model.NoProfile:
		return adprotov1.EventProfileState_NO_PROFILE
	case model.ProfileAtMaxSize:
		return adprotov1.EventProfileState_PROFILE_AT_MAX_SIZE
	case model.UnstableEventType:
		return adprotov1.EventProfileState_UNSTABLE_PROFILE
	case model.StableEventType:
		return adprotov1.EventProfileState_STABLE_PROFILE
	case model.AutoLearning:
		return adprotov1.EventProfileState_AUTO_LEARNING
	case model.WorkloadWarmup:
		return adprotov1.EventProfileState_WORKLOAD_WARMUP
	}
	return adprotov1.EventProfileState_NO_PROFILE
}

// protoToState converts a proto state to a profile one
func protoToState(eps adprotov1.EventProfileState) model.EventFilteringProfileState {
	switch eps {
	case adprotov1.EventProfileState_NO_PROFILE:
		return model.NoProfile
	case adprotov1.EventProfileState_PROFILE_AT_MAX_SIZE:
		return model.ProfileAtMaxSize
	case adprotov1.EventProfileState_UNSTABLE_PROFILE:
		return model.UnstableEventType
	case adprotov1.EventProfileState_STABLE_PROFILE:
		return model.StableEventType
	case adprotov1.EventProfileState_AUTO_LEARNING:
		return model.AutoLearning
	case adprotov1.EventProfileState_WORKLOAD_WARMUP:
		return model.WorkloadWarmup
	}
	return model.NoProfile
}

// profileToSecurityProfileProto creates a protobuf SecurityProfile object from the given Profile
func profileToSecurityProfileProto(p *Profile) (*adprotov1.SecurityProfile, error) {
	if p == nil {
		return nil, errors.New("imput == nil")
	}
	// the encoded tree must hold the invariants: sync under the same lock as the encoding
	if p.ActivityTree != nil {
		p.ActivityTree.SyncLastSeen()
	}
	return profileToSecurityProfileProtoForImageTag(p, "")
}

// profileToSecurityProfileProtoForImageTag creates a protobuf SecurityProfile object holding the nodes and the
// profile context of one image tag of the given Profile, or of all of them when imageTag is empty. The caller synced
// the tree.
func profileToSecurityProfileProtoForImageTag(p *Profile, imageTag string) (*adprotov1.SecurityProfile, error) {
	if p == nil {
		return nil, errors.New("imput == nil")
	}

	if !p.selector.IsReady() {
		return nil, errors.New("can't get profile selector, tags shouldn't be resolved yet")
	}

	output := adprotov1.SecurityProfile{
		Metadata:         mtdt.ToProto(&p.Metadata),
		ProfileContexts:  make(map[string]*adprotov1.ProfileContext),
		Selector:         cgroupModel.WorkloadSelectorToProto(&p.selector),
		Disabled:         !p.isEnabled,
		SecurityContexts: securityContextsToProto(p.SecurityContexts),
	}
	if imageTag == "" {
		output.Tree = activity_tree.ToProto(p.ActivityTree)
		output.Mounts = activity_tree.MountsToProto(p.ActivityTree)
		output.UnattributedActivity = activity_tree.UnattributedActivityToProto(p.ActivityTree)
	} else {
		output.Tree = activity_tree.ToProtoForImageTag(p.ActivityTree, imageTag)
		output.Mounts = activity_tree.MountsToProtoForImageTag(p.ActivityTree, imageTag)
		output.UnattributedActivity = activity_tree.UnattributedActivityToProtoForImageTag(p.ActivityTree, imageTag)
	}

	needShortImage := !p.isEnabled && p.shortImage != ""
	for key, ctx := range p.versionContexts {
		if imageTag != "" && key != imageTag {
			continue
		}
		syscalls := ctx.Syscalls
		persistedTags := FilterOutInstanceTags(ctx.Tags)
		// Disable() clears ctx.Tags to free RAM, but short_image has no dedicated protobuf field
		// and is recovered from ProfileContexts[*].Tags on startup scan and reload. Retain only
		// that single bounded tag on one context so disabled profiles keep profile_short_image telemetry.
		if needShortImage {
			if utils.GetTagValue("short_image", persistedTags) == "" {
				persistedTags = append(persistedTags, "short_image:"+p.shortImage)
			}
			needShortImage = false
		}

		outCtx := &adprotov1.ProfileContext{
			FirstSeen:      ctx.FirstSeenNano,
			LastSeen:       ctx.LastSeenNano,
			EventTypeState: make(map[uint32]*adprotov1.EventTypeState),
			Syscalls:       make([]uint32, len(syscalls)),
			Tags:           persistedTags,
		}
		for evtType, evtState := range ctx.EventTypeState {
			outCtx.EventTypeState[uint32(evtType)] = &adprotov1.EventTypeState{
				LastAnomalyNano:   evtState.LastAnomalyNano,
				EventProfileState: eventFilteringProfileStateToProto(evtState.State),
			}
		}
		copy(outCtx.Syscalls, syscalls)
		output.ProfileContexts[key] = outCtx
	}

	return &output, nil
}

// EncodeSecurityProfileProtobuf encodes a Profile to its SecurityProfile protobuf binary representation
func (p *Profile) EncodeSecurityProfileProtobuf() (*bytes.Buffer, error) {
	p.Lock()
	defer p.Unlock()

	profileProto, err := profileToSecurityProfileProto(p)
	return encodeSecurityProfileProto(profileProto, err)
}

func encodeSecurityProfileProto(profileProto *adprotov1.SecurityProfile, err error) (*bytes.Buffer, error) {
	if err != nil {
		return nil, fmt.Errorf("Error while encoding security dump: %v", err)
	}
	raw, err := profileProto.MarshalVT()
	if err != nil {
		return nil, fmt.Errorf("couldn't encode dump to `%s` format: %v", config.Profile, err)
	}
	return bytes.NewBuffer(raw), nil
}

// protoToSecurityProfile converts a SecurityProfile protobuf object to a Profile
func protoToSecurityProfile(output *Profile, input *adprotov1.SecurityProfile) {
	if input == nil {
		return
	}

	output.Metadata = mtdt.ProtoMetadataToMetadata(input.Metadata)
	output.selector = cgroupModel.ProtoToWorkloadSelector(input.Selector)
	output.isEnabled = !input.Disabled
	output.SecurityContexts = protoToSecurityContexts(input.SecurityContexts)

	for key, ctx := range input.ProfileContexts {
		output.learnShortImage(ctx.Tags)
		var loadedTags []string
		if output.isEnabled {
			loadedTags = FilterOutInstanceTags(ctx.Tags)
		}
		outCtx := &VersionContext{
			FirstSeenNano:  ctx.FirstSeen,
			LastSeenNano:   ctx.LastSeen,
			LastEditNano:   ctx.LastSeen,
			EventTypeState: make(map[model.EventType]*EventTypeState),
			Syscalls:       make([]uint32, len(ctx.Syscalls)),
			Tags:           loadedTags,
		}
		for evtType, evtState := range ctx.EventTypeState {
			outCtx.EventTypeState[model.EventType(evtType)] = &EventTypeState{
				LastAnomalyNano: evtState.LastAnomalyNano,
				State:           protoToState(evtState.EventProfileState),
			}
		}
		copy(outCtx.Syscalls, ctx.Syscalls)
		output.versionContexts[key] = outCtx
	}
	output.recomputeTagsHeapSizeLocked()

	activity_tree.ProtoDecodeActivityTree(output.ActivityTree, input.Tree)
	activity_tree.ProtoDecodeMounts(output.ActivityTree, input.Mounts)
	activity_tree.ProtoDecodeUnattributedActivity(output.ActivityTree, input.UnattributedActivity)
}

// ShortImageFromProto returns the first short_image found in the version contexts of a protobuf profile
func ShortImageFromProto(input *adprotov1.SecurityProfile) string {
	for _, ctx := range input.GetProfileContexts() {
		if shortImage := utils.GetTagValue("short_image", ctx.GetTags()); shortImage != "" {
			return shortImage
		}
	}
	return ""
}

var ErrDecodeProtobufProfile = errors.New("couldn't decode protobuf profile")

// LoadProtoFromFile loads proto profile from file
func LoadProtoFromFile(filepath string) (*adprotov1.SecurityProfile, error) {
	raw, err := os.ReadFile(filepath)
	if err != nil {
		return nil, fmt.Errorf("couldn't read profile: %w", err)
	}

	pp := &adprotov1.SecurityProfile{}
	if err = pp.UnmarshalVT(raw); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrDecodeProtobufProfile, err)
	}

	return pp, nil
}

// DecodeSecurityProfileProtobuf decodes a SecurityProfile binary representation
func (p *Profile) DecodeSecurityProfileProtobuf(reader io.Reader) error {
	p.Lock()
	defer p.Unlock()

	raw, err := io.ReadAll(reader)
	if err != nil {
		return fmt.Errorf("couldn't open security profile file: %w", err)
	}

	inter := &adprotov1.SecurityProfile{}
	if err := inter.UnmarshalVT(raw); err != nil {
		return fmt.Errorf("couldn't decode protobuf security profile file: %w", err)
	}

	// a workload profile written in an older format is dropped, and learned again from scratch
	if p.observedRollups {
		if err := validateWorkloadProfileProto(inter); err != nil {
			return fmt.Errorf("%w: %w", ErrIncompatibleProfile, err)
		}
	}

	protoToSecurityProfile(p, inter)

	return nil
}
