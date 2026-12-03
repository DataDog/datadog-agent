// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package hardening

import (
	"encoding/json"
	"slices"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	configsConfigMap = "hardening-configs"
	configsKey       = "configs.json"
	configsPath      = "/etc/hardening/" + configsKey

	policyCaps    = "e2e-capabilities"
	policyNonRoot = "e2e-non-root"
	// policyElsewhere lists another cluster only, as one of the org's policies
	// that this cluster loads but doesn't enforce.
	policyElsewhere = "e2e-elsewhere"
	// policyUnknown is in no config: a mark copied from another org.
	policyUnknown = "e2e-unknown"
	otherCluster  = "e2e-another-cluster"
	controlCaps   = "capabilities"
	controlNoRoot = "non_root"
	controlNoPE   = "no_privilege_escalation"
)

// The configs file's JSON, as pkg/clusteragent/hardening/policy.go parses it.
type (
	clusterEntry struct {
		ID      string    `json:"id"`
		AddedAt time.Time `json:"added_at"`
	}
	limits struct {
		FirstBatch     int `json:"first_batch"`
		HourlyCap      int `json:"hourly_cap"`
		PauseThreshold int `json:"pause_threshold"`
	}
	policyConfig struct {
		Type                    string         `json:"type"`
		ID                      string         `json:"id"`
		Control                 string         `json:"control"`
		State                   string         `json:"state"`
		Clusters                []clusterEntry `json:"clusters"`
		Limits                  limits         `json:"limits"`
		MinExceptionsGeneration int64          `json:"min_exceptions_generation"`
	}
	workloadRef struct {
		Kind      string `json:"kind"`
		Namespace string `json:"namespace"`
		Name      string `json:"name"`
		Reason    string `json:"reason"`
	}
	matcher struct {
		Namespaces []string      `json:"namespaces,omitempty"`
		Workloads  []workloadRef `json:"workloads,omitempty"`
	}
	emergencyStop struct {
		matcher
		Clusters []string `json:"clusters,omitempty"`
	}
	exceptionsConfig struct {
		Type       string `json:"type"`
		Control    string `json:"control"`
		Generation int64  `json:"generation"`
		Shard      int    `json:"shard"`
		Shards     int    `json:"shards"`
		matcher
		EmergencyStops []emergencyStop `json:"emergency_stops,omitempty"`
	}
)

// policySpec is one policy of the suite and what its exceptions cover.
type policySpec struct {
	id      string
	control string
	state   string
	addedAt time.Time
	limits  limits
	// namespaces are excepted on top of those every policy excepts.
	namespaces []string
	// elsewhere lists another cluster instead of this one.
	elsewhere bool
	exempt    []string
	stopped   []string
}

// configsFile is what the suite writes to the configs ConfigMap. Every write
// starts a new exceptions generation, and the policies require it, so a
// Cluster Agent that shows the generation in use acts on the latest write.
type configsFile struct {
	clusterID  string
	addedAt    time.Time
	generation int64
	// namespaces held the cluster's own workloads before the suite started:
	// every policy excepts them.
	namespaces []string
	workloads  string
	policies   []*policySpec
}

// suiteLimits keep every Deployment of the suite in reach of the first batches,
// and never pause the cluster: each test expects its own reverts.
var suiteLimits = limits{FirstBatch: 8, HourlyCap: 1000, PauseThreshold: 1000}

func (s *hardeningSuite) newConfigs() *configsFile {
	return &configsFile{
		clusterID:  s.clusterID(),
		addedAt:    time.Now().UTC().Truncate(time.Second),
		namespaces: s.existingNamespaces(),
		workloads:  s.namespace,
		policies: []*policySpec{
			{id: policyCaps, control: controlCaps, limits: suiteLimits},
			{id: policyNonRoot, control: controlNoRoot, limits: suiteLimits},
			{id: policyElsewhere, control: controlNoPE, limits: suiteLimits, elsewhere: true},
		},
	}
}

func (f *configsFile) policy(id string) *policySpec {
	i := slices.IndexFunc(f.policies, func(p *policySpec) bool { return p.id == id })
	if i < 0 {
		return nil
	}
	return f.policies[i]
}

func (f *configsFile) render() ([]byte, error) {
	var entries []any
	for _, p := range f.policies {
		entries = append(entries, f.policyEntry(p), f.exceptionsEntry(p))
	}
	return json.Marshal(entries)
}

func (f *configsFile) policyEntry(p *policySpec) policyConfig {
	cluster := f.clusterID
	if p.elsewhere {
		cluster = otherCluster
	}
	addedAt := p.addedAt
	if addedAt.IsZero() {
		addedAt = f.addedAt
	}
	return policyConfig{
		Type:                    "policy",
		ID:                      p.id,
		Control:                 p.control,
		State:                   cmpOr(p.state, "enforce"),
		Clusters:                []clusterEntry{{ID: cluster, AddedAt: addedAt}},
		Limits:                  p.limits,
		MinExceptionsGeneration: f.generation,
	}
}

func (f *configsFile) exceptionsEntry(p *policySpec) exceptionsConfig {
	e := exceptionsConfig{
		Type:       "exceptions",
		Control:    p.control,
		Generation: f.generation,
		Shards:     1,
		matcher: matcher{
			Namespaces: append(slices.Clone(f.namespaces), p.namespaces...),
			Workloads:  f.refs(p.exempt),
		},
	}
	if len(p.stopped) > 0 {
		e.EmergencyStops = []emergencyStop{{matcher: matcher{Workloads: f.refs(p.stopped)}, Clusters: []string{f.clusterID}}}
	}
	return e
}

func (f *configsFile) refs(names []string) []workloadRef {
	refs := make([]workloadRef, 0, len(names))
	for _, name := range names {
		refs = append(refs, workloadRef{Kind: "Deployment", Namespace: f.workloads, Name: name, Reason: "user"})
	}
	return refs
}

// writeConfigs writes a new generation of the configs and waits until every
// Cluster Agent replica uses it.
func (s *hardeningSuite) writeConfigs() {
	s.T().Helper()
	s.configs.generation++
	data, err := s.configs.render()
	require.NoError(s.T(), err)
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: configsConfigMap, Namespace: s.dca.namespace},
		Data:       map[string]string{configsKey: string(data)},
	}
	cms := s.client.CoreV1().ConfigMaps(s.dca.namespace)
	_, err = cms.Update(s.T().Context(), cm, metav1.UpdateOptions{})
	if apierrors.IsNotFound(err) {
		_, err = cms.Create(s.T().Context(), cm, metav1.CreateOptions{})
	}
	require.NoError(s.T(), err)
	s.waitForPolicies()
}

// updateConfigs changes the configs with change and writes them. The test
// restores them when it ends, even if the write fails half way.
func (s *hardeningSuite) updateConfigs(change func(*configsFile)) {
	s.T().Helper()
	saved := s.configs.snapshot()
	s.T().Cleanup(func() {
		s.configs.policies = saved
		s.writeConfigs()
	})
	change(s.configs)
	s.writeConfigs()
}

func (f *configsFile) snapshot() []*policySpec {
	saved := make([]*policySpec, 0, len(f.policies))
	for _, p := range f.policies {
		c := *p
		c.namespaces, c.exempt, c.stopped = slices.Clone(p.namespaces), slices.Clone(p.exempt), slices.Clone(p.stopped)
		saved = append(saved, &c)
	}
	return saved
}

// waitForPolicies waits until every replica of the Cluster Agent is ready and
// loaded the current generation of every policy, which the kubelet takes up to
// a minute or so to project.
func (s *hardeningSuite) waitForPolicies() {
	s.T().Helper()
	s.eventually(func(c *assert.CollectT) {
		pods := s.clusterAgentPods(c)
		require.Len(c, pods, s.clusterAgentReplicas(c), "not every Cluster Agent replica is ready")
		for _, pod := range pods {
			page := s.statusPage(c, pod)
			for _, p := range s.configs.policies {
				loaded := page.policy(p.id)
				require.NotNil(c, loaded, "%s has not loaded policy %s", pod, p.id)
				require.Equal(c, s.configs.generation, loaded.ExceptionsInUse, "%s does not use exceptions generation %d of %s yet", pod, s.configs.generation, p.id)
			}
		}
	}, 4*time.Minute, "the Cluster Agent replicas did not load the configs")
}
