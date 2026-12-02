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
	"time"

	eventplatform "github.com/DataDog/datadog-agent/comp/forwarder/eventplatform/def"
	"github.com/DataDog/datadog-agent/pkg/proto/pbgo/genresources"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	maxFieldsBytes = 1_000_000

	// TypeGPUDevice is the REDAPL generic resource type for physical GPUs.
	TypeGPUDevice = "gpu_device"
	// TypeGPUNVSwitch is the REDAPL generic resource type for NVSwitches.
	TypeGPUNVSwitch = "gpu_nvswitch"
	// TypeGPURDMANIC is the REDAPL generic resource type for RDMA NICs.
	TypeGPURDMANIC = "gpu_rdma_nic"
)

// resourceTypes defines the known resource types in drain priority order.
var resourceTypes = []string{
	TypeGPUDevice,
	TypeGPUNVSwitch,
	TypeGPURDMANIC,
}

// resource is a publishable REDAPL resource.
type resource interface {
	ResourceKey() string // normalized, globally unique
}

// submission groups resources of one type for publication.
type submission struct {
	Type     string
	Items    []resource
	Complete bool // false: keep refresh state, publish nothing for this type
}

// newSubmission builds a submission from a typed slice of resources.
func newSubmission[T resource](resourceType string, items []T, complete bool) submission {
	resources := make([]resource, len(items))
	for i := range items {
		resources[i] = items[i]
	}
	return submission{Type: resourceType, Items: resources, Complete: complete}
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

type published struct {
	digest      [32]byte
	nextRefresh time.Time
}

type storedSubmission struct {
	complete bool
	items    map[string]resource
}

// Publisher holds refresh state and latest per-type submissions for one GPU check instance.
type Publisher struct {
	options Options
	last    map[resourceID]published
	stored  map[string]storedSubmission
	cursors map[string]string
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
		stored:  make(map[string]storedSubmission),
		cursors: make(map[string]string),
	}, nil
}

// RefreshInterval returns how often unchanged resources are republished.
func (p *Publisher) RefreshInterval() time.Duration {
	return p.options.RefreshInterval
}

// SubmitGPU stores the latest physical GPU snapshot for publication.
func (p *Publisher) SubmitGPU(devices []Device, complete bool) error {
	return p.submit(newSubmission(TypeGPUDevice, devices, complete))
}

// submit stores the latest submission for sub.Type. When Complete is false,
// existing refresh state and cursor for that type are preserved and nothing is
// published for it until a complete submission arrives.
func (p *Publisher) submit(sub submission) error {
	if !slices.Contains(resourceTypes, sub.Type) {
		return fmt.Errorf("unknown resource type %q", sub.Type)
	}
	if !sub.Complete {
		entry := p.stored[sub.Type]
		entry.complete = false
		p.stored[sub.Type] = entry
		return nil
	}

	var failures []error
	byKey := make(map[string]resource, len(sub.Items))
	for _, item := range sub.Items {
		if isNilResource(item) {
			failures = append(failures, fmt.Errorf("%s: nil resource", sub.Type))
			continue
		}
		byKey[item.ResourceKey()] = item
	}
	for id := range p.last {
		if id.resourceType != sub.Type {
			continue
		}
		if _, exists := byKey[id.key]; !exists {
			delete(p.last, id)
		}
	}
	p.stored[sub.Type] = storedSubmission{
		complete: true,
		items:    byKey,
	}
	return errors.Join(failures...)
}

// Publish submits changed or refresh-due resources from stored complete
// submissions in fixed type priority order, up to MaxPerRun total events.
// Submission does not acknowledge delivery.
func (p *Publisher) Publish(now time.Time, sender Submitter) error {
	var failures []error
	submitted := 0
	for _, resourceType := range resourceTypes {
		if submitted >= p.options.MaxPerRun {
			break
		}
		sub, ok := p.stored[resourceType]
		if !ok || !sub.complete || len(sub.items) == 0 {
			continue
		}
		sent, err := p.publishType(now, resourceType, sub.items, p.options.MaxPerRun-submitted, sender)
		submitted += sent
		if err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func (p *Publisher) publishType(now time.Time, resourceType string, byKey map[string]resource, budget int, sender Submitter) (int, error) {
	keys := make([]string, 0, len(byKey))
	for key := range byKey {
		keys = append(keys, key)
	}
	slices.Sort(keys)

	cursor := p.cursors[resourceType]
	start := 0
	for start < len(keys) && keys[start] <= cursor {
		start++
	}
	if start == len(keys) {
		start = 0
	}

	var failures []error
	submitted := 0
	for offset := 0; offset < len(keys) && submitted < budget; offset++ {
		key := keys[(start+offset)%len(keys)]
		p.cursors[resourceType] = key
		id := resourceID{resourceType: resourceType, key: key}
		sent, err := p.publishResource(now, id, byKey[key], sender)
		if err != nil {
			failures = append(failures, fmt.Errorf("%s %s: %w", resourceType, key, err))
		}
		if sent {
			submitted++
		}
	}
	return submitted, errors.Join(failures...)
}

func (p *Publisher) publishResource(now time.Time, id resourceID, item resource, sender Submitter) (bool, error) {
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

func isNilResource(item resource) bool {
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
