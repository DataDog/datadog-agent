// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package resources

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	eventplatform "github.com/DataDog/datadog-agent/comp/forwarder/eventplatform/def"
	"github.com/DataDog/datadog-agent/pkg/proto/pbgo/genresources"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const maxFieldsBytes = 1_000_000

// Resource is a publishable REDAPL resource.
type Resource interface {
	ResourceKey() string // normalized, globally unique
}

// Submission groups resources of one type for publication.
type Submission struct {
	Type     string
	Items    []Resource
	Complete bool // false: keep refresh state, publish nothing for this type
}

// NewSubmission builds a Submission from a typed slice of resources.
func NewSubmission[T Resource](resourceType string, items []T, complete bool) Submission {
	resources := make([]Resource, len(items))
	for i := range items {
		resources[i] = items[i]
	}
	return Submission{Type: resourceType, Items: resources, Complete: complete}
}

// Options controls resource retention and publication frequency.
type Options struct {
	TTL             time.Duration
	RefreshInterval time.Duration
	MaxPerRun       int
}

// Submitter is the event-platform subset of the check sender.
type Submitter interface{ EventPlatformEvent([]byte, string) }

type resourceID struct {
	resourceType string
	key          string
}

func compareResourceID(a, b resourceID) int {
	if c := strings.Compare(a.resourceType, b.resourceType); c != 0 {
		return c
	}
	return strings.Compare(a.key, b.key)
}

type published struct {
	digest      [32]byte
	nextRefresh time.Time
}

// Publisher holds refresh state for one GPU check instance.
type Publisher struct {
	options Options
	last    map[resourceID]published
	cursor  resourceID
}

// NewPublisher creates a publisher. A zero refresh interval selects TTL/4.
func NewPublisher(options Options) (*Publisher, error) {
	if options.TTL <= 0 {
		return nil, errors.New("resource TTL must be positive")
	}
	if options.RefreshInterval == 0 {
		options.RefreshInterval = options.TTL / 4
	}
	if options.RefreshInterval <= 0 || options.RefreshInterval > options.TTL/4 {
		return nil, errors.New("resource refresh interval must be positive and at most one quarter of TTL")
	}
	if options.MaxPerRun == 0 {
		options.MaxPerRun = 64
	}
	if options.MaxPerRun < 0 {
		return nil, errors.New("maximum resources per run must be positive")
	}
	return &Publisher{
		options: options,
		last:    make(map[resourceID]published),
	}, nil
}

// RefreshInterval returns how often unchanged resources are republished.
func (p *Publisher) RefreshInterval() time.Duration {
	return p.options.RefreshInterval
}

// Publish submits changed or refresh-due resources. Each event carries the full
// resource as currently reported, so fields no longer reported are dropped.
// Submission does not acknowledge delivery.
func (p *Publisher) Publish(now time.Time, subs []Submission, sender Submitter) error {
	ordered := slices.Clone(subs)
	slices.SortStableFunc(ordered, func(a, b Submission) int {
		return strings.Compare(a.Type, b.Type)
	})

	var failures []error
	seenTypes := make(map[string]struct{}, len(ordered))
	byID := make(map[resourceID]Resource)

	for _, sub := range ordered {
		if sub.Type == "" {
			failures = append(failures, errors.New("submission has empty resource type"))
			continue
		}
		if _, dup := seenTypes[sub.Type]; dup {
			failures = append(failures, fmt.Errorf("duplicate submission for resource type %q", sub.Type))
			continue
		}
		seenTypes[sub.Type] = struct{}{}
		if !sub.Complete {
			continue
		}
		byKey := make(map[string]struct{}, len(sub.Items))
		for _, item := range sub.Items {
			if isNilResource(item) {
				failures = append(failures, fmt.Errorf("%s: nil resource", sub.Type))
				continue
			}
			key := item.ResourceKey()
			byKey[key] = struct{}{}
			byID[resourceID{resourceType: sub.Type, key: key}] = item
		}
		for id := range p.last {
			if id.resourceType != sub.Type {
				continue
			}
			if _, exists := byKey[id.key]; !exists {
				delete(p.last, id)
			}
		}
	}

	ids := make([]resourceID, 0, len(byID))
	for id := range byID {
		ids = append(ids, id)
	}
	slices.SortFunc(ids, compareResourceID)

	start := 0
	for start < len(ids) && compareResourceID(ids[start], p.cursor) <= 0 {
		start++
	}
	if start == len(ids) {
		start = 0
	}

	submitted := 0
	// Send only updated or refresh-due resources, limiting total submissions per run.
	for offset := 0; offset < len(ids) && submitted < p.options.MaxPerRun; offset++ {
		id := ids[(start+offset)%len(ids)]
		p.cursor = id
		sent, err := p.publishResource(now, id, byID[id], sender)
		if err != nil {
			failures = append(failures, fmt.Errorf("%s %s: %w", id.resourceType, id.key, err))
		}
		if sent {
			submitted++
		}
	}
	return errors.Join(failures...)
}

func (p *Publisher) publishResource(now time.Time, id resourceID, item Resource, sender Submitter) (bool, error) {
	// Each event replaces the whole resource, so the payload is exactly the
	// resource as reported now; fields that are no longer reported are dropped.
	encodedFields, err := json.Marshal(item)
	if err != nil {
		return false, fmt.Errorf("encode fields: %w", err)
	}
	if len(encodedFields) > maxFieldsBytes {
		return false, fmt.Errorf("payload is %d bytes, exceeding limit %d", len(encodedFields), maxFieldsBytes)
	}
	previous, exists := p.last[id]
	digest := sha256.Sum256(encodedFields)
	if exists && digest == previous.digest && now.Before(previous.nextRefresh) {
		return false, nil
	}
	event := &genresources.GenericResourceEvent{
		// REDAPL only copies the authenticated org into events for this source.
		// Using "agent" would attribute these resources to org 0.
		Source: "integrations-core",
		Resource: &genresources.GenericResource{
			Type: id.resourceType, Key: id.key, FieldsJson: encodedFields,
			SeenAt: timestamppb.New(now), ExpireAt: timestamppb.New(now.Add(p.options.TTL)),
		},
	}
	encoded, err := proto.Marshal(event)
	if err != nil {
		return false, fmt.Errorf("encode event: %w", err)
	}
	sender.EventPlatformEvent(encoded, eventplatform.EventTypeGenResources)
	p.last[id] = published{
		digest:      digest,
		nextRefresh: now.Add(p.options.RefreshInterval + refreshJitter(id, p.options.RefreshInterval)),
	}
	return true, nil
}

func isNilResource(item Resource) bool {
	if item == nil {
		return true
	}
	v := reflect.ValueOf(item)
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface, reflect.Slice, reflect.Map, reflect.Func, reflect.Chan:
		return v.IsNil()
	default:
		return false
	}
}

func refreshJitter(id resourceID, interval time.Duration) time.Duration {
	maxJitter := interval / 10
	if maxJitter <= 0 {
		return 0
	}
	h := sha256.New()
	_, _ = h.Write([]byte(id.resourceType))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(id.key))
	sum := h.Sum(nil)
	v := binary.BigEndian.Uint64(sum[:8])
	span := 2*uint64(maxJitter) + 1
	return time.Duration(int64(v%span) - int64(maxJitter))
}
