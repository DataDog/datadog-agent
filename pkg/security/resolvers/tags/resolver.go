// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package tags holds tags related files
package tags

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	taggertags "github.com/DataDog/datadog-agent/comp/core/tagger/tags"
	"github.com/DataDog/datadog-agent/comp/core/tagger/types"
	"github.com/DataDog/datadog-agent/pkg/security/secl/containerutils"
	"github.com/DataDog/datadog-agent/pkg/security/seclog"
	"github.com/DataDog/datadog-agent/pkg/security/utils"
)

var taggerResubscribeDelay = time.Second

// Event defines the tags event type
type Event int

const (
	// WorkloadSelectorResolved is used to notify that a new cgroup with a resolved workload selector is ready
	WorkloadSelectorResolved Event = iota
	// WorkloadSelectorDeleted is used to notify that a cgroup with a resolved workload selector is deleted
	WorkloadSelectorDeleted
)

// Tagger defines a Tagger for the Tags Resolver
type Tagger interface {
	Tag(entity types.EntityID, cardinality types.TagCardinality) ([]string, error)
	GlobalTags(cardinality types.TagCardinality) ([]string, error)
}

// SubscribableTagger is an optional interface implemented by taggers that support entity event subscriptions
type SubscribableTagger interface {
	Tagger
	Subscribe(subscriptionID string, filter *types.Filter) (types.Subscription, error)
}

// Resolver represents a cache resolver
type Resolver interface {
	Start(ctx context.Context) error
	Stop() error
	Resolve(id containerutils.WorkloadID) []string
	ResolveWithErr(id containerutils.WorkloadID) ([]string, error)
	GetValue(id containerutils.WorkloadID, tag string) string
}

// DefaultResolver represents a default resolver based directly on the underlying tagger
type DefaultResolver struct {
	tagger Tagger
}

// Resolve returns the tags for the given id
func (t *DefaultResolver) Resolve(id containerutils.WorkloadID) []string {
	tags, _ := t.ResolveWithErr(id)
	return tags
}

// ResolveWithErr returns the tags for the given id
func (t *DefaultResolver) ResolveWithErr(id containerutils.WorkloadID) ([]string, error) {
	return t.resolveWorkloadTags(id)
}

// resolveWorkloadTags resolves tags for a workload ID, handling both container and cgroup workloads
func (t *DefaultResolver) resolveWorkloadTags(id containerutils.WorkloadID) ([]string, error) {
	if id == nil {
		return nil, errors.New("nil workload id")
	}

	switch v := id.(type) {
	case containerutils.ContainerID:
		if len(v) == 0 {
			return nil, errors.New("empty container id")
		}
		// Resolve as a container ID
		return GetTagsOfContainer(t.tagger, v)
	case containerutils.CGroupID:
		if len(v) == 0 {
			return nil, errors.New("empty cgroup id")
		}
		// CGroup resolution is only supported on Linux
		return nil, errors.New("cgroup resolution not supported on this platform")
	default:
		return nil, fmt.Errorf("unknown workload id type: %T", id)
	}
}

// GetTagsOfContainer returns the tags for the given container id
// exported to share the code with other non-resolver users of tagger
func GetTagsOfContainer(tagger Tagger, containerID containerutils.ContainerID) ([]string, error) {
	if tagger == nil {
		return nil, nil
	}

	entityContainerID := types.NewEntityID(types.ContainerID, string(containerID))
	tags, err := tagger.Tag(entityContainerID, types.OrchestratorCardinality)

	if imageTag := utils.GetTagValue("image_tag", tags); len(imageTag) != 0 {
		return tags, err
	}
	// If we don't have image_tag we fallback and try to get it from the Container Image Metadata
	if imageID := utils.GetTagValue("image_id", tags); len(imageID) != 0 {
		entityContainerImageMetadataID := types.NewEntityID(types.ContainerImageMetadata, string(imageID))
		fallbackTags, _ := tagger.Tag(entityContainerImageMetadataID, types.OrchestratorCardinality)
		if imageTag := utils.GetTagValue("image_tag", fallbackTags); len(imageTag) != 0 {
			tags = append(tags, "image_tag:"+imageTag)
		}
	}
	return tags, err
}

// GetValue return the tag value for the given id and tag name
func (t *DefaultResolver) GetValue(id containerutils.WorkloadID, tag string) string {
	return utils.GetTagValue(tag, t.Resolve(id))
}

// GlobalTags returns the global tags from the underlying tagger
func (t *DefaultResolver) GlobalTags() ([]string, error) {
	if t == nil || t.tagger == nil {
		return nil, nil
	}
	return t.tagger.GlobalTags(types.OrchestratorCardinality)
}

// OrchClusterIDFromTags picks the lexicographically first non-blank ID so
// conflicting cluster tags resolve consistently regardless of tag order.
func OrchClusterIDFromTags(tags []string) string {
	var clusterID string
	for _, tag := range tags {
		id, found := strings.CutPrefix(tag, taggertags.OrchClusterID+":")
		if !found {
			continue
		}
		id = strings.TrimSpace(id)
		if id != "" && (clusterID == "" || id < clusterID) {
			clusterID = id
		}
	}
	return clusterID
}

// Start the resolver
func (t *DefaultResolver) Start(_ context.Context) error {
	return nil
}

// Stop the resolver
func (t *DefaultResolver) Stop() error {
	return nil
}

// SubscribeContainerTags subscribes to container and container image metadata tag updates
// and invokes onTagsUpdated whenever tags are added or modified.
func (t *DefaultResolver) SubscribeContainerTags(ctx context.Context, subscriptionID string, onTagsUpdated func()) error {
	if t == nil || t.tagger == nil || onTagsUpdated == nil {
		return nil
	}
	subscribable, ok := t.tagger.(SubscribableTagger)
	if !ok {
		return nil
	}

	filter := types.NewFilterBuilder().
		Include(types.ContainerID, types.ContainerImageMetadata).
		Build(types.OrchestratorCardinality)

	sub, err := subscribable.Subscribe(subscriptionID, filter)
	if err != nil || sub == nil {
		return err
	}

	go func() {
		defer func() {
			if sub != nil {
				sub.Unsubscribe()
			}
		}()

		for {
			select {
			case <-ctx.Done():
				return
			case events, ok := <-sub.EventsChan():
				if !ok {
					for {
						if ctx.Err() != nil {
							return
						}
						var err error
						sub, err = subscribable.Subscribe(subscriptionID, filter)
						if err == nil && sub != nil {
							onTagsUpdated()
							break
						}
						seclog.Warnf("failed to resubscribe to tagger events: %v", err)
						select {
						case <-ctx.Done():
							return
						case <-time.After(taggerResubscribeDelay):
						}
					}
					continue
				}
				for _, ev := range events {
					if ev.EventType == types.EventTypeAdded || ev.EventType == types.EventTypeModified {
						onTagsUpdated()
						break
					}
				}
			}
		}
	}()

	return nil
}

// NewDefaultResolver returns a new default tags resolver
func NewDefaultResolver(tagger Tagger) *DefaultResolver {
	if tagger == nil {
		seclog.Errorf("initializing tags resolver with nil tagger")
	}

	return &DefaultResolver{
		tagger: tagger,
	}
}
