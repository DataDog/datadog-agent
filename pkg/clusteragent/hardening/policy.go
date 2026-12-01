// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

// Package hardening enforces workload hardening policies. A policy turns on
// one control for every Deployment of the clusters it lists, minus exceptions.
// The leader marks each Deployment's pod template with the policy, and the
// hardening admission webhook sets the control on the marked containers of
// each new pod.
package hardening

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/distribution/reference"
)

// Control is the hardening control a policy enforces.
type Control string

const (
	// ControlCapabilities drops every capability the manifest does not add.
	ControlCapabilities Control = "capabilities"
	// ControlNonRoot sets runAsNonRoot.
	ControlNonRoot Control = "non_root"
	// ControlNoPrivilegeEscalation sets allowPrivilegeEscalation to false.
	ControlNoPrivilegeEscalation Control = "no_privilege_escalation"
)

func (c Control) valid() bool {
	return c == ControlCapabilities || c == ControlNonRoot || c == ControlNoPrivilegeEscalation
}

// State is what a policy asks of the clusters it lists.
type State string

const (
	// StateEnforce hardens the listed clusters' Deployments.
	StateEnforce State = "enforce"
	// StateStopped rolls back what the policy hardened.
	StateStopped State = "stopped"
)

const (
	typePolicy     = "policy"
	typeExceptions = "exceptions"
)

// Cluster is one cluster a policy covers, by the ID of its
// datadog-cluster-id ConfigMap. AddedAt is when the team last added it:
// re-adding a paused cluster resumes it, since only reverts and failures
// after AddedAt count towards a pause.
type Cluster struct {
	ID      string    `json:"id"`
	AddedAt time.Time `json:"added_at"`
}

// Limits paces a leader's rollouts.
type Limits struct {
	// FirstBatch is how many Deployments the leader hardens before it waits
	// for their rollouts, and where it goes back to after a revert.
	FirstBatch int `json:"first_batch"`
	// HourlyCap bounds how many Deployments the leader marks in an hour.
	HourlyCap int `json:"hourly_cap"`
	// PauseThreshold is how many reverts pause the cluster.
	PauseThreshold int `json:"pause_threshold"`
}

// Policy is the hardening-policy-<control> config.
type Policy struct {
	Type     string    `json:"type"`
	ID       string    `json:"id"`
	Control  Control   `json:"control"`
	State    State     `json:"state"`
	Clusters []Cluster `json:"clusters"`
	Limits   Limits    `json:"limits"`
	// MinExceptionsGeneration is the oldest exceptions generation the leader
	// may start rollouts with.
	MinExceptionsGeneration int64 `json:"min_exceptions_generation"`
	// Requires names the features a Cluster Agent must know to act on the
	// policy. One that does not know them all refuses the policy: its leader
	// marks no new Deployment, but keeps watching, reverting and unmarking
	// those it marked, and its webhook keeps hardening their pods.
	Requires []string `json:"requires,omitempty"`

	// cluster is this cluster's entry in Clusters, nil when it is not listed.
	cluster *Cluster
	// refused is why this Cluster Agent refuses the policy, or nil.
	refused error
	// rcVersion is the Remote Config version of the config, 0 from the configs file.
	rcVersion uint64
}

// Listed reports whether the policy covers this cluster.
func (p *Policy) Listed() bool {
	return p.cluster != nil
}

// Active reports whether the policy is to be enforced in this cluster.
func (p *Policy) Active() bool {
	return p.State == StateEnforce && p.Listed()
}

// WorkloadRef names a workload definition. An empty Container covers every
// container of the workload.
type WorkloadRef struct {
	Kind      string `json:"kind"`
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	Container string `json:"container,omitempty"`
}

func (w WorkloadRef) matches(namespace, name, container string) bool {
	return w.Kind == "Deployment" && w.Namespace == namespace && w.Name == name &&
		(w.Container == "" || w.Container == container)
}

// WorkloadException is a workload definition a policy skips, and why.
type WorkloadException struct {
	WorkloadRef
	// Reason is evidence, user or rollback; only the backend reads it.
	Reason string `json:"reason"`
}

// Matcher selects containers by namespace, image repository or workload.
type Matcher struct {
	Namespaces        []string            `json:"namespaces,omitempty"`
	ImageRepositories []string            `json:"image_repositories,omitempty"`
	Workloads         []WorkloadException `json:"workloads,omitempty"`
}

func (m *Matcher) empty() bool {
	return len(m.Namespaces) == 0 && len(m.ImageRepositories) == 0 && len(m.Workloads) == 0
}

func (m *Matcher) matches(namespace, name, container, image string) bool {
	return slices.Contains(m.Namespaces, namespace) ||
		slices.Contains(m.ImageRepositories, imageRepository(image)) ||
		slices.ContainsFunc(m.Workloads, func(w WorkloadException) bool { return w.matches(namespace, name, container) })
}

// Stop is an emergency stop: the leader removes the policy from what it
// matches at once, without pacing. No cluster means every cluster, and an
// empty matcher means every container. An unreadable stop matches nothing,
// because a field this Cluster Agent cannot read might narrow its scope.
type Stop struct {
	Matcher
	Clusters []string `json:"clusters,omitempty"`

	unknownFields bool
}

func (s *Stop) matches(clusterID, namespace, name, container, image string) bool {
	if s.unknownFields || (len(s.Clusters) > 0 && !slices.Contains(s.Clusters, clusterID)) {
		return false
	}
	return s.Matcher.empty() || s.Matcher.matches(namespace, name, container, image)
}

// Exceptions is one shard of the hardening-exceptions-<control> config.
type Exceptions struct {
	Type       string  `json:"type"`
	Control    Control `json:"control"`
	Generation int64   `json:"generation"`
	Shard      int     `json:"shard"`
	Shards     int     `json:"shards"`
	Matcher
	EmergencyStops []Stop `json:"emergency_stops,omitempty"`
	// Requires is as for a Policy. The leader marks no new Deployment with a
	// refused generation, but still removes the policy from what its
	// exceptions match, as far as this Cluster Agent can read them, and from
	// what the stops it can read in full match.
	Requires []string `json:"requires,omitempty"`

	// refused is why this Cluster Agent refuses the shard, or nil.
	refused error
}

// knownFeatures are the features a config's requires may name for this
// Cluster Agent to act on it. cws-api requires a feature only for new fields
// that change what gets hardened: add it here with the code that reads them.
var knownFeatures = []string{}

var featureNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

func validateRequires(requires []string) error {
	seen := make(map[string]struct{}, len(requires))
	for _, feature := range requires {
		if !featureNamePattern.MatchString(feature) {
			return fmt.Errorf("invalid feature name %q in requires", feature)
		}
		if _, duplicate := seen[feature]; duplicate {
			return fmt.Errorf("duplicate feature %q in requires", feature)
		}
		seen[feature] = struct{}{}
	}
	return nil
}

// unknownFeatures returns the features of requires this Cluster Agent does not know.
func unknownFeatures(requires []string) []string {
	return slices.DeleteFunc(slices.Clone(requires), func(f string) bool { return slices.Contains(knownFeatures, f) })
}

// refuse returns why this Cluster Agent refuses a config that requires the
// unknown features, or nil.
func refuse(unknown []string) error {
	if len(unknown) == 0 {
		return nil
	}
	return fmt.Errorf("refused: requires features this Cluster Agent does not know (%s)", strings.Join(unknown, ", "))
}

// explainInvalid adds to why a config is invalid the unknown features it
// requires, which likely explain it.
func explainInvalid(err error, unknown []string) error {
	if len(unknown) == 0 {
		return err
	}
	return fmt.Errorf("%w; it also requires features this Cluster Agent does not know (%s)", err, strings.Join(unknown, ", "))
}

var policyIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

// parseConfig decodes one policy or exceptions config. It ignores the fields
// it does not know: cws-api gates those that change what gets hardened on a
// feature in requires.
func parseConfig(raw []byte, clusterID string) (*Policy, *Exceptions, error) {
	var head struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(raw, &head); err != nil {
		return nil, nil, fmt.Errorf("invalid config: %w", err)
	}
	switch head.Type {
	case typePolicy:
		p, err := parsePolicy(raw, clusterID)
		return p, nil, err
	case typeExceptions:
		e, err := parseExceptions(raw)
		return nil, e, err
	}
	return nil, nil, fmt.Errorf("unknown config type %q", head.Type)
}

func parsePolicy(raw []byte, clusterID string) (*Policy, error) {
	var p Policy
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, fmt.Errorf("invalid policy: %w", err)
	}
	if err := validateRequires(p.Requires); err != nil {
		return nil, err
	}
	unknown := unknownFeatures(p.Requires)
	if err := p.validate(); err != nil {
		return nil, explainInvalid(err, unknown)
	}
	for i := range p.Clusters {
		if p.Clusters[i].ID == clusterID {
			p.cluster = &p.Clusters[i]
		}
	}
	p.refused = refuse(unknown)
	return &p, nil
}

func (p *Policy) validate() error {
	if !policyIDPattern.MatchString(p.ID) {
		return fmt.Errorf("invalid policy id %q", p.ID)
	}
	if !p.Control.valid() {
		return fmt.Errorf("policy %s: unknown control %q", p.ID, p.Control)
	}
	if p.State != StateEnforce && p.State != StateStopped {
		return fmt.Errorf("policy %s: unknown state %q", p.ID, p.State)
	}
	if l := p.Limits; l.FirstBatch < 1 || l.HourlyCap < l.FirstBatch || l.PauseThreshold < 1 {
		return fmt.Errorf("policy %s: invalid limits %+v", p.ID, l)
	}
	for _, c := range p.Clusters {
		if c.ID == "" || c.AddedAt.IsZero() {
			return fmt.Errorf("policy %s: a cluster has no id or added_at", p.ID)
		}
	}
	return nil
}

func parseExceptions(raw []byte) (*Exceptions, error) {
	var e Exceptions
	if err := json.Unmarshal(raw, &e); err != nil {
		return nil, fmt.Errorf("invalid exceptions: %w", err)
	}
	if err := validateRequires(e.Requires); err != nil {
		return nil, err
	}
	unknown := unknownFeatures(e.Requires)
	if err := e.validate(); err != nil {
		return nil, explainInvalid(err, unknown)
	}
	e.refused = refuse(unknown)
	flagUnknownStopFields(raw, &e)
	return &e, nil
}

// validate checks e's fields, and normalizes its image repositories.
func (e *Exceptions) validate() error {
	if !e.Control.valid() {
		return fmt.Errorf("exceptions: unknown control %q", e.Control)
	}
	if e.Generation < 1 || e.Shards < 1 || e.Shard < 0 || e.Shard >= e.Shards {
		return fmt.Errorf("exceptions for %s: invalid generation %d or shard %d of %d", e.Control, e.Generation, e.Shard, e.Shards)
	}
	matchers := []*Matcher{&e.Matcher}
	for i := range e.EmergencyStops {
		matchers = append(matchers, &e.EmergencyStops[i].Matcher)
	}
	for _, m := range matchers {
		if err := normalizeMatcher(m); err != nil {
			return fmt.Errorf("exceptions for %s: %w", e.Control, err)
		}
	}
	return nil
}

// flagUnknownStopFields sets unknownFields on the stops of e, decoded from
// raw, that this Cluster Agent cannot read as stop objects in full.
func flagUnknownStopFields(raw []byte, e *Exceptions) {
	var shard struct {
		EmergencyStops []json.RawMessage `json:"emergency_stops"`
	}
	// raw already decoded into e, so this cannot fail.
	_ = json.Unmarshal(raw, &shard)
	for i, stop := range shard.EmergencyStops {
		dec := json.NewDecoder(bytes.NewReader(stop))
		dec.DisallowUnknownFields()
		e.EmergencyStops[i].unknownFields = dec.Decode(&Stop{}) != nil || stopContainsNull(stop)
	}
}

func stopContainsNull(raw json.RawMessage) bool {
	// Go decodes null as an absent selector or a zero-value stop, which
	// could turn a malformed matcher into a wildcard.
	dec := json.NewDecoder(bytes.NewReader(raw))
	for {
		token, err := dec.Token()
		if err != nil {
			return false // raw already decoded successfully
		}
		if token == nil {
			return true
		}
	}
}

func normalizeMatcher(m *Matcher) error {
	for _, w := range m.Workloads {
		if w.Kind == "" || w.Namespace == "" || w.Name == "" {
			return fmt.Errorf("incomplete workload %+v", w.WorkloadRef)
		}
	}
	for i, r := range m.ImageRepositories {
		repo := imageRepository(r)
		if repo == "" {
			return fmt.Errorf("invalid image repository %q", r)
		}
		m.ImageRepositories[i] = repo
	}
	return nil
}

// imageRepository returns the normalized repository of an image reference,
// such as docker.io/library/nginx for nginx:1.25, or "" if it is invalid.
func imageRepository(image string) string {
	ref, err := reference.ParseNormalizedNamed(image)
	if err != nil {
		return ""
	}
	return ref.Name()
}

// ExceptionSet is every shard of one exceptions generation.
type ExceptionSet struct {
	Generation int64
	Matcher
	EmergencyStops []Stop

	// refused is why this Cluster Agent refuses one of the shards, or nil.
	refused error
}

func mergeShards(shards []*Exceptions) *ExceptionSet {
	set := &ExceptionSet{Generation: shards[0].Generation}
	for _, s := range shards {
		if set.refused == nil {
			set.refused = s.refused
		}
		set.Namespaces = append(set.Namespaces, s.Namespaces...)
		set.ImageRepositories = append(set.ImageRepositories, s.ImageRepositories...)
		set.Workloads = append(set.Workloads, s.Workloads...)
		set.EmergencyStops = append(set.EmergencyStops, s.EmergencyStops...)
	}
	return set
}

// Exempts reports whether an exception covers the container.
func (s *ExceptionSet) Exempts(namespace, name, container, image string) bool {
	return s.Matcher.matches(namespace, name, container, image)
}

// Stops reports whether an emergency stop covers the container in this cluster.
func (s *ExceptionSet) Stops(clusterID, namespace, name, container, image string) bool {
	return slices.ContainsFunc(s.EmergencyStops, func(stop Stop) bool {
		return stop.matches(clusterID, namespace, name, container, image)
	})
}
