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
	// PriorityGPUDevice is the default drain priority for gpu_device resources.
	PriorityGPUDevice = 100
)

// Submitter is the event-platform subset of the check sender.
type Submitter interface{ EventPlatformEvent([]byte, string) }

// ResourceProvider emits at most one resource event per Publish call.
type ResourceProvider interface {
	Publish(now time.Time, sender Submitter) (bool, error)
}

// Resource is a publishable REDAPL resource.
type Resource interface {
	ResourceKey() string // normalized, globally unique
}

// Options controls resource retention and publication frequency.
type Options struct {
	TTL             time.Duration
	RefreshInterval time.Duration
	MaxPerRun       int
}

func normalizeOptions(options Options) (Options, error) {
	if options.TTL <= 0 {
		return Options{}, errors.New("resource TTL must be positive")
	}
	if options.RefreshInterval == 0 {
		options.RefreshInterval = options.TTL / 4
	}
	if options.RefreshInterval <= 0 || options.RefreshInterval > options.TTL/4 {
		return Options{}, errors.New("resource refresh interval must be positive and at most one quarter of TTL")
	}
	if options.MaxPerRun == 0 {
		options.MaxPerRun = 64
	}
	if options.MaxPerRun < 0 {
		return Options{}, errors.New("maximum resources per run must be positive")
	}
	return options, nil
}

type registeredProvider struct {
	priority int
	order    int
	provider ResourceProvider
}

// Publisher coordinates resource publication across registered providers in
// priority order, bounding total submissions per run.
type Publisher struct {
	options   Options
	providers []registeredProvider
}

// NewPublisher creates a publisher. A zero refresh interval selects TTL/4.
func NewPublisher(options Options) (*Publisher, error) {
	normalized, err := normalizeOptions(options)
	if err != nil {
		return nil, err
	}
	return &Publisher{options: normalized}, nil
}

// Options returns the normalized publisher options.
func (p *Publisher) Options() Options {
	return p.options
}

// RefreshInterval returns how often unchanged resources are republished.
func (p *Publisher) RefreshInterval() time.Duration {
	return p.options.RefreshInterval
}

// RegisterProvider registers a provider with the given priority (higher values
// are drained first; ties preserve registration order).
func (p *Publisher) RegisterProvider(priority int, provider ResourceProvider) {
	if provider == nil {
		return
	}
	p.providers = append(p.providers, registeredProvider{
		priority: priority,
		order:    len(p.providers),
		provider: provider,
	})
	slices.SortFunc(p.providers, func(a, b registeredProvider) int {
		if a.priority != b.priority {
			return b.priority - a.priority
		}
		return a.order - b.order
	})
}

// Publish drains due resources from registered providers in priority order,
// emitting at most MaxPerRun events total. Submission does not acknowledge delivery.
func (p *Publisher) Publish(now time.Time, sender Submitter) error {
	var failures []error
	submitted := 0
	for _, entry := range p.providers {
		for submitted < p.options.MaxPerRun {
			sent, err := entry.provider.Publish(now, sender)
			if err != nil {
				failures = append(failures, err)
			}
			if !sent {
				break
			}
			submitted++
		}
		if submitted >= p.options.MaxPerRun {
			break
		}
	}
	return errors.Join(failures...)
}

type published struct {
	digest      [32]byte
	nextRefresh time.Time
}

// TypePublisher manages dedup, pruning, round-robin cursor, jittered refresh,
// and protobuf encoding for a single REDAPL resource type.
type TypePublisher struct {
	resourceType string
	options      Options
	last         map[string]published
	items        map[string]Resource
	complete     bool
	cursor       string
}

// NewTypePublisher creates a single-type publisher.
func NewTypePublisher(resourceType string, options Options) (*TypePublisher, error) {
	if resourceType == "" {
		return nil, errors.New("resource type must not be empty")
	}
	normalized, err := normalizeOptions(options)
	if err != nil {
		return nil, err
	}
	return &TypePublisher{
		resourceType: resourceType,
		options:      normalized,
		last:         make(map[string]published),
	}, nil
}

// SubmitTyped submits a typed slice of resources to tp.
func SubmitTyped[T Resource](tp *TypePublisher, items []T, complete bool) error {
	resources := make([]Resource, len(items))
	for i := range items {
		resources[i] = items[i]
	}
	return tp.Submit(resources, complete)
}

// Submit updates the current snapshot for this resource type. When complete is
// false, existing refresh state and cursor are preserved and PublishNext emits
// nothing until a complete submission arrives.
func (tp *TypePublisher) Submit(items []Resource, complete bool) error {
	if !complete {
		tp.complete = false
		return nil
	}
	var failures []error
	byKey := make(map[string]Resource, len(items))
	for _, item := range items {
		if isNilResource(item) {
			failures = append(failures, fmt.Errorf("%s: nil resource", tp.resourceType))
			continue
		}
		byKey[item.ResourceKey()] = item
	}
	for key := range tp.last {
		if _, exists := byKey[key]; !exists {
			delete(tp.last, key)
		}
	}
	tp.items = byKey
	tp.complete = true
	return errors.Join(failures...)
}

// PublishNext sends the next changed or refresh-due resource, advancing the
// round-robin cursor. It returns true if an event was sent, or false when no
// due items remain.
func (tp *TypePublisher) PublishNext(now time.Time, sender Submitter) (bool, error) {
	if !tp.complete || len(tp.items) == 0 {
		return false, nil
	}
	keys := make([]string, 0, len(tp.items))
	for key := range tp.items {
		keys = append(keys, key)
	}
	slices.Sort(keys)

	start := 0
	for start < len(keys) && keys[start] <= tp.cursor {
		start++
	}
	if start == len(keys) {
		start = 0
	}

	var failures []error
	for offset := 0; offset < len(keys); offset++ {
		key := keys[(start+offset)%len(keys)]
		tp.cursor = key
		sent, err := tp.publishItem(now, key, tp.items[key], sender)
		if err != nil {
			failures = append(failures, fmt.Errorf("%s %s: %w", tp.resourceType, key, err))
			continue
		}
		if sent {
			return true, errors.Join(failures...)
		}
	}
	return false, errors.Join(failures...)
}

func (tp *TypePublisher) publishItem(now time.Time, key string, item Resource, sender Submitter) (bool, error) {
	// Each event replaces the whole resource, so the payload is exactly the
	// resource as reported now; fields that are no longer reported are dropped.
	encodedFields, err := json.Marshal(item)
	if err != nil {
		return false, fmt.Errorf("encode fields: %w", err)
	}
	if len(encodedFields) > maxFieldsBytes {
		return false, fmt.Errorf("payload is %d bytes, exceeding limit %d", len(encodedFields), maxFieldsBytes)
	}
	previous, exists := tp.last[key]
	digest := sha256.Sum256(encodedFields)
	if exists && digest == previous.digest && now.Before(previous.nextRefresh) {
		return false, nil
	}
	event := &genresources.GenericResourceEvent{
		// REDAPL only copies the authenticated org into events for this source.
		// Using "agent" would attribute these resources to org 0.
		Source: "integrations-core",
		Resource: &genresources.GenericResource{
			Type: tp.resourceType, Key: key, FieldsJson: encodedFields,
			SeenAt: timestamppb.New(now), ExpireAt: timestamppb.New(now.Add(tp.options.TTL)),
		},
	}
	encoded, err := proto.Marshal(event)
	if err != nil {
		return false, fmt.Errorf("encode event: %w", err)
	}
	sender.EventPlatformEvent(encoded, eventplatform.EventTypeGenResources)
	tp.last[key] = published{
		digest:      digest,
		nextRefresh: now.Add(tp.options.RefreshInterval + refreshJitter(tp.resourceType, key, tp.options.RefreshInterval)),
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

func refreshJitter(resourceType, key string, interval time.Duration) time.Duration {
	maxJitter := interval / 10
	if maxJitter <= 0 {
		return 0
	}
	h := sha256.New()
	_, _ = h.Write([]byte(resourceType))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(key))
	sum := h.Sum(nil)
	v := binary.BigEndian.Uint64(sum[:8])
	span := 2*uint64(maxJitter) + 1
	return time.Duration(int64(v%span) - int64(maxJitter))
}
