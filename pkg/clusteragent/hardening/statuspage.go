// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package hardening

import (
	"cmp"
	"embed"
	"io"
	"slices"
	"sync"
	"time"

	"github.com/DataDog/datadog-agent/comp/core/status"
)

//go:embed status_templates
var templatesFS embed.FS

// statusPage is what the workload hardening status section reads: this
// replica's Store and controller, once hardening started.
var statusPage struct {
	sync.RWMutex
	store  *Store
	leader *Controller
}

func registerStatusPage(store *Store, c *Controller) {
	statusPage.Lock()
	defer statusPage.Unlock()
	statusPage.store, statusPage.leader = store, c
}

// Provider renders the workload hardening section of the Cluster Agent
// status, which a flare carries in the status it includes.
type Provider struct{}

// Name returns the name of the section.
func (Provider) Name() string { return "Workload Hardening" }

// Section returns the section.
func (Provider) Section() string { return "Workload Hardening" }

// JSON adds the section to stats.
func (Provider) JSON(_ bool, stats map[string]interface{}) error {
	stats["workloadHardening"] = currentPage()
	return nil
}

// Text renders the section as text.
func (Provider) Text(_ bool, buffer io.Writer) error {
	return renderText(buffer, currentPage())
}

// HTML renders the section as HTML.
func (Provider) HTML(_ bool, buffer io.Writer) error {
	return status.RenderHTML(templatesFS, "hardeningHTML.tmpl", buffer, map[string]any{"workloadHardening": currentPage()})
}

func renderText(buffer io.Writer, pg page) error {
	return status.RenderText(templatesFS, "hardening.tmpl", buffer, map[string]any{"workloadHardening": pg})
}

// page is the content of the section.
type page struct {
	// Started is false until hardening starts, and when it failed to.
	Started bool
	// Leader reports whether this replica leads, Synced whether its informers
	// synced, and Passed whether it completed a pass since it leads: only the
	// leader knows the pauses and the pacing.
	Leader, Synced, Passed bool
	Policies               []policyPage
	// Unclaimed are the exceptions no policy uses.
	Unclaimed []exceptionsPage
	Ignored   []ignoredConfig
}

// policyPage is what this replica holds of a policy, and what its leader found.
type policyPage struct {
	ID      string
	Control Control
	State   State
	// Source is where the policy comes from, and Version its Remote Config version.
	Source                  string
	Version                 uint64
	Listed                  bool
	AddedAt                 string
	MinExceptionsGeneration int64
	Refused                 string
	// ExceptionsInUse is the newest complete generation of at least
	// MinExceptionsGeneration, 0 while there is none.
	ExceptionsInUse int64
	Exceptions      []generationPage
	// Leader is what the leader's last pass over this version found, while it
	// enforces the policy. PendingPass is set while it has completed none.
	Leader      *leaderStatus
	PendingPass bool
}

// exceptionsPage is a control's exceptions that a source holds.
type exceptionsPage struct {
	Control     Control
	Source      string
	Generations []generationPage
}

// generationPage is an exceptions generation this replica holds shards of.
type generationPage struct {
	Generation     int64
	Loaded, Shards int
	Refused        string
}

func currentPage() page {
	statusPage.RLock()
	store, leader := statusPage.store, statusPage.leader
	statusPage.RUnlock()
	if store == nil {
		return page{}
	}
	return store.page(leader.leaderState())
}

// page returns what this replica holds, with what its leader found, from one
// snapshot of the Store.
func (s *Store) page(ls leaderState) page {
	s.mu.RLock()
	defer s.mu.RUnlock()
	pg := page{Started: true, Leader: ls.leading, Synced: ls.synced, Passed: ls.passed, Unclaimed: s.unclaimedExceptions(), Ignored: s.ignoredConfigs()}
	for _, p := range s.policies() {
		pp := s.policyPage(p)
		ls.attach(&pp, p, s.generation)
		pg.Policies = append(pg.Policies, pp)
	}
	return pg
}

// policyPage describes p. The caller holds s.mu.
func (s *Store) policyPage(p *Policy) policyPage {
	source := s.sourceFor(p.Control)
	pp := policyPage{
		ID: p.ID, Control: p.Control, State: p.State, Source: source.source, Version: p.rcVersion, Listed: p.Listed(),
		MinExceptionsGeneration: p.MinExceptionsGeneration, Refused: errorString(p.refused),
		Exceptions: source.generationPages(p.Control),
	}
	if p.Listed() {
		pp.AddedAt = p.cluster.AddedAt.Format(time.RFC3339Nano)
	}
	if exc, ok := s.exceptions(p.Control, p.MinExceptionsGeneration); ok {
		pp.ExceptionsInUse = exc.Generation
	}
	return pp
}

// unclaimedExceptions describes the exceptions no policy uses: those of a
// control without a policy, or from the source that does not hold its
// policy. The caller holds s.mu.
func (s *Store) unclaimedExceptions() []exceptionsPage {
	var out []exceptionsPage
	for _, c := range []configs{s.rc, s.file} {
		for _, control := range c.exceptionControls() {
			source := s.sourceFor(control)
			if _, ok := source.policies[control]; !ok || source.source != c.source {
				out = append(out, exceptionsPage{Control: control, Source: c.source, Generations: c.generationPages(control)})
			}
		}
	}
	return out
}

// exceptionControls returns the controls c holds exceptions of, sorted.
func (c configs) exceptionControls() []Control {
	var controls []Control
	for k := range c.exceptions {
		if !slices.Contains(controls, k.control) {
			controls = append(controls, k.control)
		}
	}
	slices.Sort(controls)
	return controls
}

// generationPages describes the exceptions generations of control that c
// holds shards of, oldest first.
func (c configs) generationPages(control Control) []generationPage {
	var out []generationPage
	for generation, shards := range c.generations(control, 0) {
		slices.SortFunc(shards, func(a, b *Exceptions) int { return cmp.Compare(a.Shard, b.Shard) })
		g := generationPage{Generation: generation, Loaded: len(shards), Shards: shards[0].Shards}
		if i := slices.IndexFunc(shards, func(e *Exceptions) bool { return e.refused != nil }); i >= 0 {
			g.Refused = shards[i].refused.Error()
		}
		out = append(out, g)
	}
	slices.SortFunc(out, func(a, b generationPage) int { return cmp.Compare(a.Generation, b.Generation) })
	return out
}

// ignoredConfigs returns every config the Store ignores. The caller holds s.mu.
func (s *Store) ignoredConfigs() []ignoredConfig {
	return slices.Concat(s.ignoredIn(s.rc), s.ignoredIn(s.file))
}
