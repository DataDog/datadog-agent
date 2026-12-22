// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package profile holds profile related files
package profile

import (
	"slices"
	"time"

	"github.com/DataDog/datadog-agent/pkg/security/config"
	"github.com/DataDog/datadog-agent/pkg/security/proto/api"
)

// ToSecurityActivityDumpMessage returns a pointer to a SecurityActivityDumpMessage
func (p *Profile) ToSecurityActivityDumpMessage(timeout time.Duration, storageRequests map[config.StorageFormat][]config.StorageRequest) *api.ActivityDumpMessage {
	p.Lock()
	defer p.Unlock()
	var storage []*api.StorageRequestMessage
	for _, requests := range storageRequests {
		for _, request := range requests {
			storage = append(storage, request.ToStorageRequestMessage(p.Metadata.Name))
		}
	}

	msg := &api.ActivityDumpMessage{
		Host:    p.Header.Host,
		Source:  p.Header.Source,
		Service: p.Header.Service,
		Tags:    p.getDumpTags(),
		Storage: storage,
		Metadata: &api.MetadataMessage{
			AgentVersion:      p.Metadata.AgentVersion,
			AgentCommit:       p.Metadata.AgentCommit,
			KernelVersion:     p.Metadata.KernelVersion,
			LinuxDistribution: p.Metadata.LinuxDistribution,
			Name:              p.Metadata.Name,
			ProtobufVersion:   p.Metadata.ProtobufVersion,
			DifferentiateArgs: p.Metadata.DifferentiateArgs,
			ContainerID:       string(p.Metadata.ContainerID),
			CGroupID:          string(p.Metadata.CGroupContext.CGroupID),
			Start:             p.Metadata.Start.Format(time.RFC822),
			Timeout:           timeout.String(),
			Size:              p.Metadata.Size,
			Arch:              p.Metadata.Arch,
		},
		DNSNames: p.Header.DNSNames.Keys(),
	}
	if p.ActivityTree != nil {
		msg.Stats = &api.ActivityTreeStatsMessage{
			ProcessNodesCount:    p.ActivityTree.Stats.ProcessNodes,
			FileNodesCount:       p.ActivityTree.Stats.FileNodes,
			DNSNodesCount:        p.ActivityTree.Stats.DNSNodes,
			SocketNodesCount:     p.ActivityTree.Stats.SocketNodes,
			IMDSNodesCount:       p.ActivityTree.Stats.IMDSNodes,
			SyscallNodesCount:    p.ActivityTree.Stats.SyscallNodes,
			FlowNodesCount:       p.ActivityTree.Stats.FlowNodes,
			CapabilityNodesCount: p.ActivityTree.Stats.CapabilityNodes,
			ApproximateSize:      p.ActivityTree.Stats.ApproximateSize(),
		}
	}
	return msg
}

// ToSecurityProfileMessage returns a SecurityProfileMessage filled with the content of the current Security Profile
func (p *Profile) ToSecurityProfileMessage() *api.SecurityProfileMessage {
	p.Lock()
	defer p.Unlock()

	// construct the list of image tags for this profile
	imageTags := ""
	for key := range p.versionContexts {
		if imageTags != "" {
			imageTags = imageTags + ","
		}
		imageTags = imageTags + key
	}

	msg := &api.SecurityProfileMessage{
		Selector: &api.WorkloadSelectorMessage{
			Name: p.selector.Image,
			Tag:  imageTags,
		},
		Metadata: &api.MetadataMessage{
			Name: p.Metadata.Name,
		},
		ProfileGlobalState: p.getGlobalState().String(),
		ProfileContexts:    make(map[string]*api.ProfileContextMessage),
	}
	for imageTag, ctx := range p.versionContexts {
		msgCtx := &api.ProfileContextMessage{
			FirstSeen:      ctx.FirstSeenNano,
			LastSeen:       ctx.LastSeenNano,
			EventTypeState: make(map[string]*api.EventTypeState),
			Tags:           slices.Clone(ctx.Tags),
		}
		for et, state := range ctx.EventTypeState {
			msgCtx.EventTypeState[et.String()] = &api.EventTypeState{
				LastAnomalyNano:   state.LastAnomalyNano,
				EventProfileState: state.State.String(),
			}
		}
		msg.ProfileContexts[imageTag] = msgCtx
	}

	if p.ActivityTree != nil {
		msg.Stats = &api.ActivityTreeStatsMessage{
			ProcessNodesCount: p.ActivityTree.Stats.ProcessNodes,
			FileNodesCount:    p.ActivityTree.Stats.FileNodes,
			DNSNodesCount:     p.ActivityTree.Stats.DNSNodes,
			SocketNodesCount:  p.ActivityTree.Stats.SocketNodes,
			ApproximateSize:   p.ActivityTree.Stats.ApproximateSize(),
		}
	}

	for _, evt := range p.eventTypes {
		msg.EventTypes = append(msg.EventTypes, evt.String())
	}

	p.InstancesLock.Lock()
	defer p.InstancesLock.Unlock()
	for _, inst := range p.Instances {
		inst.RLock()
		msg.Instances = append(msg.Instances, &api.InstanceMessage{
			ContainerID: string(inst.GCroupCacheEntry.GetContainerID()),
			CGroupID:    string(inst.GCroupCacheEntry.GetCGroupID()),
			Tags:        slices.Clone(inst.Tags),
		})
		inst.RUnlock()
	}
	return msg
}
