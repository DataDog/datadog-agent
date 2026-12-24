// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package securitycontext

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/security/secl/containerutils"
)

// fakeWmeta implements wmetaSource for tests.
type fakeWmeta struct {
	containers map[string]*workloadmeta.Container
	pods       map[string]*workloadmeta.KubernetesPod
}

func (f *fakeWmeta) GetContainer(id string) (*workloadmeta.Container, error) {
	if c, ok := f.containers[id]; ok {
		return c, nil
	}
	return nil, errors.New("not found")
}

func (f *fakeWmeta) GetKubernetesPodForContainer(id string) (*workloadmeta.KubernetesPod, error) {
	if p, ok := f.pods[id]; ok {
		return p, nil
	}
	return nil, errors.New("not found")
}

func newPod(id, namespace string, owners []workloadmeta.KubernetesPodOwner) *workloadmeta.KubernetesPod {
	return &workloadmeta.KubernetesPod{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindKubernetesPod,
			ID:   id,
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name:      id,
			Namespace: namespace,
		},
		Owners: owners,
	}
}

func TestWorkloadmetaResolver_NoWmeta(t *testing.T) {
	r := NewWorkloadmetaResolver(nil)
	key, sc := r.Resolve(containerutils.ContainerID("cid"))
	assert.True(t, key.IsZero())
	assert.Nil(t, sc)
}

func TestWorkloadmetaResolver_EmptyID(t *testing.T) {
	r := &WorkloadmetaResolver{wmeta: &fakeWmeta{}}
	key, sc := r.Resolve(containerutils.ContainerID(""))
	assert.True(t, key.IsZero())
	assert.Nil(t, sc)
}

func TestWorkloadmetaResolver_NotFound(t *testing.T) {
	r := &WorkloadmetaResolver{wmeta: &fakeWmeta{}}
	key, sc := r.Resolve(containerutils.ContainerID("unknown-cid"))
	assert.True(t, key.IsZero())
	assert.Nil(t, sc)
}

func TestWorkloadmetaResolver_NoSecurityContext(t *testing.T) {
	r := &WorkloadmetaResolver{wmeta: &fakeWmeta{
		containers: map[string]*workloadmeta.Container{"cid": {}},
	}}
	key, sc := r.Resolve(containerutils.ContainerID("cid"))
	assert.True(t, key.IsZero())
	assert.Nil(t, sc)
}

func TestWorkloadmetaResolver_PrivilegedOnly(t *testing.T) {
	r := &WorkloadmetaResolver{wmeta: &fakeWmeta{
		containers: map[string]*workloadmeta.Container{
			"cid": {
				EntityMeta:      workloadmeta.EntityMeta{Name: "nginx"},
				SecurityContext: &workloadmeta.ContainerSecurityContext{Privileged: true},
			},
		},
	}}
	key, sc := r.Resolve(containerutils.ContainerID("cid"))
	require.NotNil(t, sc)
	assert.True(t, sc.Privileged)
	assert.Nil(t, sc.Seccomp)
	assert.Nil(t, sc.CapabilitiesAdd)
	assert.Nil(t, sc.CapabilitiesDrop)
	assert.Equal(t, Key{ContainerName: "nginx"}, key)
}

func TestWorkloadmetaResolver_EmptySecurityContext(t *testing.T) {
	r := &WorkloadmetaResolver{wmeta: &fakeWmeta{
		containers: map[string]*workloadmeta.Container{
			"cid": {
				EntityMeta:      workloadmeta.EntityMeta{Name: "nginx"},
				SecurityContext: &workloadmeta.ContainerSecurityContext{},
			},
		},
	}}
	key, sc := r.Resolve(containerutils.ContainerID("cid"))
	require.NotNil(t, sc)
	assert.False(t, sc.Privileged)
	assert.Nil(t, sc.CapabilitiesAdd)
	assert.Nil(t, sc.CapabilitiesDrop)
	assert.Nil(t, sc.Seccomp)
	assert.Nil(t, sc.RunAsNonRoot)
	assert.Nil(t, sc.AllowPrivilegeEscalation)
	assert.Nil(t, sc.ReadOnlyRootFilesystem)
	assert.Equal(t, Key{ContainerName: "nginx"}, key)
}

func TestWorkloadmetaResolver_TriStateBooleansPreserveExplicitFalse(t *testing.T) {
	no, yes := false, true
	src := &fakeWmeta{
		containers: map[string]*workloadmeta.Container{
			"cid": {
				EntityMeta: workloadmeta.EntityMeta{Name: "nginx"},
				SecurityContext: &workloadmeta.ContainerSecurityContext{
					RunAsNonRoot:             &yes,
					AllowPrivilegeEscalation: &no,
					ReadOnlyRootFilesystem:   &yes,
				},
			},
		},
	}
	_, sc := (&WorkloadmetaResolver{wmeta: src}).Resolve(containerutils.ContainerID("cid"))
	require.NotNil(t, sc)
	require.NotNil(t, sc.RunAsNonRoot)
	assert.True(t, *sc.RunAsNonRoot)
	require.NotNil(t, sc.AllowPrivilegeEscalation)
	assert.False(t, *sc.AllowPrivilegeEscalation)
	require.NotNil(t, sc.ReadOnlyRootFilesystem)
	assert.True(t, *sc.ReadOnlyRootFilesystem)
}

func TestWorkloadmetaResolver_TriStateBooleansCloned(t *testing.T) {
	yes := true
	src := &fakeWmeta{
		containers: map[string]*workloadmeta.Container{
			"cid": {
				EntityMeta:      workloadmeta.EntityMeta{Name: "nginx"},
				SecurityContext: &workloadmeta.ContainerSecurityContext{RunAsNonRoot: &yes},
			},
		},
	}
	_, sc := (&WorkloadmetaResolver{wmeta: src}).Resolve(containerutils.ContainerID("cid"))
	require.NotNil(t, sc)
	require.NotNil(t, sc.RunAsNonRoot)
	*sc.RunAsNonRoot = false
	assert.True(t, *src.containers["cid"].SecurityContext.RunAsNonRoot)
}

func TestWorkloadmetaResolver_Full(t *testing.T) {
	src := &fakeWmeta{
		containers: map[string]*workloadmeta.Container{
			"cid": {
				EntityMeta: workloadmeta.EntityMeta{Name: "nginx"},
				SecurityContext: &workloadmeta.ContainerSecurityContext{
					Privileged: true,
					Capabilities: &workloadmeta.Capabilities{
						Add:  []string{"NET_ADMIN", "SYS_PTRACE"},
						Drop: []string{"MKNOD"},
					},
					SeccompProfile: &workloadmeta.SeccompProfile{
						Type:             workloadmeta.SeccompProfileTypeLocalhost,
						LocalhostProfile: "profiles/audit.json",
					},
				},
			},
		},
	}
	_, sc := (&WorkloadmetaResolver{wmeta: src}).Resolve(containerutils.ContainerID("cid"))
	require.NotNil(t, sc)
	assert.True(t, sc.Privileged)
	assert.Equal(t, []string{"NET_ADMIN", "SYS_PTRACE"}, sc.CapabilitiesAdd)
	assert.Equal(t, []string{"MKNOD"}, sc.CapabilitiesDrop)
	require.NotNil(t, sc.Seccomp)
	assert.Equal(t, SeccompLocalhost, sc.Seccomp.Type)
	assert.Equal(t, "profiles/audit.json", sc.Seccomp.LocalhostProfile)
}

func TestWorkloadmetaResolver_CapabilitiesCloned(t *testing.T) {
	src := &fakeWmeta{
		containers: map[string]*workloadmeta.Container{
			"cid": {
				EntityMeta: workloadmeta.EntityMeta{Name: "nginx"},
				SecurityContext: &workloadmeta.ContainerSecurityContext{
					Capabilities: &workloadmeta.Capabilities{Add: []string{"NET_ADMIN"}},
				},
			},
		},
	}
	_, sc := (&WorkloadmetaResolver{wmeta: src}).Resolve(containerutils.ContainerID("cid"))
	require.NotNil(t, sc)
	require.Len(t, sc.CapabilitiesAdd, 1)
	sc.CapabilitiesAdd[0] = "MUTATED"
	assert.Equal(t, "NET_ADMIN", src.containers["cid"].SecurityContext.Capabilities.Add[0])
}

func TestWorkloadmetaResolver_SeccompTypeAbsentNotSet(t *testing.T) {
	src := &fakeWmeta{
		containers: map[string]*workloadmeta.Container{
			"cid": {
				EntityMeta: workloadmeta.EntityMeta{Name: "nginx"},
				SecurityContext: &workloadmeta.ContainerSecurityContext{
					Privileged:     true,
					SeccompProfile: &workloadmeta.SeccompProfile{Type: ""},
				},
			},
		},
	}
	_, sc := (&WorkloadmetaResolver{wmeta: src}).Resolve(containerutils.ContainerID("cid"))
	require.NotNil(t, sc)
	assert.Nil(t, sc.Seccomp)
}

func TestWorkloadmetaResolver_SeccompLocalhostPathIgnoredForNonLocalhost(t *testing.T) {
	src := &fakeWmeta{
		containers: map[string]*workloadmeta.Container{
			"cid": {
				EntityMeta: workloadmeta.EntityMeta{Name: "nginx"},
				SecurityContext: &workloadmeta.ContainerSecurityContext{
					SeccompProfile: &workloadmeta.SeccompProfile{
						Type:             workloadmeta.SeccompProfileTypeRuntimeDefault,
						LocalhostProfile: "bogus.json",
					},
				},
			},
		},
	}
	_, sc := (&WorkloadmetaResolver{wmeta: src}).Resolve(containerutils.ContainerID("cid"))
	require.NotNil(t, sc)
	require.NotNil(t, sc.Seccomp)
	assert.Equal(t, SeccompRuntimeDefault, sc.Seccomp.Type)
	assert.Empty(t, sc.Seccomp.LocalhostProfile)
}

func TestWorkloadmetaResolver_SeccompDefaultRuntimeDefaultForUndeclared(t *testing.T) {
	src := &fakeWmeta{
		containers: map[string]*workloadmeta.Container{
			"cid": {
				EntityMeta:      workloadmeta.EntityMeta{Name: "nginx"},
				SecurityContext: &workloadmeta.ContainerSecurityContext{Privileged: true},
			},
		},
		pods: map[string]*workloadmeta.KubernetesPod{
			"cid": newPod("web-abc", "frontend", nil),
		},
	}
	r := &WorkloadmetaResolver{wmeta: src, kubeletLookupTime: time.Now(), seccompDefaultEnabled: true}
	_, sc := r.Resolve(containerutils.ContainerID("cid"))
	require.NotNil(t, sc)
	require.NotNil(t, sc.Seccomp)
	assert.Equal(t, SeccompRuntimeDefault, sc.Seccomp.Type)
	assert.Empty(t, sc.Seccomp.LocalhostProfile)
}

func TestWorkloadmetaResolver_SeccompDefaultForPodWithoutSecurityContext(t *testing.T) {
	src := &fakeWmeta{
		containers: map[string]*workloadmeta.Container{
			"cid": {EntityMeta: workloadmeta.EntityMeta{Name: "nginx"}},
		},
		pods: map[string]*workloadmeta.KubernetesPod{
			"cid": newPod("web-abc", "frontend", nil),
		},
	}
	r := &WorkloadmetaResolver{wmeta: src, kubeletLookupTime: time.Now(), seccompDefaultEnabled: true}
	key, sc := r.Resolve(containerutils.ContainerID("cid"))
	require.NotNil(t, sc)
	require.NotNil(t, sc.Seccomp)
	assert.Equal(t, SeccompRuntimeDefault, sc.Seccomp.Type)
	assert.Equal(t, "nginx", key.ContainerName)
}

func TestWorkloadmetaResolver_SeccompDefaultDoesNotOverrideDeclared(t *testing.T) {
	src := &fakeWmeta{
		containers: map[string]*workloadmeta.Container{
			"cid": {
				EntityMeta: workloadmeta.EntityMeta{Name: "nginx"},
				SecurityContext: &workloadmeta.ContainerSecurityContext{
					SeccompProfile: &workloadmeta.SeccompProfile{
						Type:             workloadmeta.SeccompProfileTypeLocalhost,
						LocalhostProfile: "profiles/audit.json",
					},
				},
			},
		},
		pods: map[string]*workloadmeta.KubernetesPod{
			"cid": newPod("web-abc", "frontend", nil),
		},
	}
	r := &WorkloadmetaResolver{wmeta: src, seccompDefaultEnabled: true}
	_, sc := r.Resolve(containerutils.ContainerID("cid"))
	require.NotNil(t, sc)
	require.NotNil(t, sc.Seccomp)
	assert.Equal(t, SeccompLocalhost, sc.Seccomp.Type)
}

func TestWorkloadmetaResolver_SeccompDefaultNotAppliedWithoutPod(t *testing.T) {
	src := &fakeWmeta{
		containers: map[string]*workloadmeta.Container{
			"cid": {
				EntityMeta:      workloadmeta.EntityMeta{Name: "nginx"},
				SecurityContext: &workloadmeta.ContainerSecurityContext{Privileged: true},
			},
		},
	}
	r := &WorkloadmetaResolver{wmeta: src, seccompDefaultEnabled: true}
	_, sc := r.Resolve(containerutils.ContainerID("cid"))
	require.NotNil(t, sc)
	assert.Nil(t, sc.Seccomp)
}

func TestWorkloadmetaResolver_SeccompDefaultDisabledLeavesUndeclaredNil(t *testing.T) {
	src := &fakeWmeta{
		containers: map[string]*workloadmeta.Container{
			"cid": {
				EntityMeta:      workloadmeta.EntityMeta{Name: "nginx"},
				SecurityContext: &workloadmeta.ContainerSecurityContext{Privileged: true},
			},
		},
		pods: map[string]*workloadmeta.KubernetesPod{
			"cid": newPod("web-abc", "frontend", nil),
		},
	}
	r := &WorkloadmetaResolver{wmeta: src, kubeletLookupTime: time.Now(), seccompDefaultEnabled: false}
	_, sc := r.Resolve(containerutils.ContainerID("cid"))
	require.NotNil(t, sc)
	assert.Nil(t, sc.Seccomp)
}

func TestWorkloadmetaResolver_SeccompDefaultFollowsKubeletRestart(t *testing.T) {
	proc := t.TempDir()
	writeKubelet := func(pid string, args ...string) {
		require.NoError(t, os.MkdirAll(filepath.Join(proc, pid), 0o755))
		cmdline := strings.Join(append([]string{"kubelet"}, args...), "\x00") + "\x00"
		require.NoError(t, os.WriteFile(filepath.Join(proc, pid, "cmdline"), []byte(cmdline), 0o600))
	}
	t.Setenv("HOST_PROC", proc)
	t.Setenv("HOST_ROOT", t.TempDir())
	src := &fakeWmeta{
		containers: map[string]*workloadmeta.Container{
			"cid": {EntityMeta: workloadmeta.EntityMeta{Name: "nginx"}},
		},
		pods: map[string]*workloadmeta.KubernetesPod{
			"cid": newPod("web-abc", "frontend", nil),
		},
	}

	writeKubelet("100", "--seccomp-default=false")
	r := &WorkloadmetaResolver{wmeta: src}
	_, sc := r.Resolve(containerutils.ContainerID("cid"))
	require.NotNil(t, sc)
	assert.Nil(t, sc.Seccomp)

	require.NoError(t, os.RemoveAll(filepath.Join(proc, "100")))
	writeKubelet("200", "--seccomp-default")
	r.kubeletLookupTime = time.Now().Add(-kubeletLookupInterval)

	_, sc = r.Resolve(containerutils.ContainerID("cid"))
	require.NotNil(t, sc)
	require.NotNil(t, sc.Seccomp)
	assert.Equal(t, SeccompRuntimeDefault, sc.Seccomp.Type)
}

func TestWorkloadmetaResolver_KeyFromDeploymentOwnedPod(t *testing.T) {
	src := &fakeWmeta{
		containers: map[string]*workloadmeta.Container{
			"cid": {
				EntityMeta:      workloadmeta.EntityMeta{Name: "nginx"},
				SecurityContext: &workloadmeta.ContainerSecurityContext{Privileged: true},
			},
		},
		pods: map[string]*workloadmeta.KubernetesPod{
			"cid": newPod("frontend-web-abc", "frontend", []workloadmeta.KubernetesPodOwner{
				{Kind: "ReplicaSet", Name: "web-56c89cfff7"},
			}),
		},
	}
	key, sc := (&WorkloadmetaResolver{wmeta: src}).Resolve(containerutils.ContainerID("cid"))
	require.NotNil(t, sc)
	assert.Equal(t, Key{
		Namespace:     "frontend",
		OwnerKind:     "Deployment",
		OwnerName:     "web",
		ContainerName: "nginx",
	}, key)
}

func TestWorkloadmetaResolver_KeyFromCronJobOwnedPod(t *testing.T) {
	src := &fakeWmeta{
		containers: map[string]*workloadmeta.Container{
			"cid": {
				EntityMeta:      workloadmeta.EntityMeta{Name: "backup"},
				SecurityContext: &workloadmeta.ContainerSecurityContext{},
			},
		},
		pods: map[string]*workloadmeta.KubernetesPod{
			"cid": newPod("backup-1725969600-xyz", "batch", []workloadmeta.KubernetesPodOwner{
				{Kind: "Job", Name: "nightly-1725969600"},
			}),
		},
	}
	key, _ := (&WorkloadmetaResolver{wmeta: src}).Resolve(containerutils.ContainerID("cid"))
	assert.Equal(t, Key{
		Namespace:     "batch",
		OwnerKind:     "CronJob",
		OwnerName:     "nightly",
		ContainerName: "backup",
	}, key)
}

func TestWorkloadmetaResolver_KeyFromDaemonSetOwnedPod(t *testing.T) {
	src := &fakeWmeta{
		containers: map[string]*workloadmeta.Container{
			"cid": {
				EntityMeta:      workloadmeta.EntityMeta{Name: "agent"},
				SecurityContext: &workloadmeta.ContainerSecurityContext{},
			},
		},
		pods: map[string]*workloadmeta.KubernetesPod{
			"cid": newPod("datadog-agent-xyz", "datadog", []workloadmeta.KubernetesPodOwner{
				{Kind: "DaemonSet", Name: "datadog-agent"},
			}),
		},
	}
	key, _ := (&WorkloadmetaResolver{wmeta: src}).Resolve(containerutils.ContainerID("cid"))
	assert.Equal(t, Key{
		Namespace:     "datadog",
		OwnerKind:     "DaemonSet",
		OwnerName:     "datadog-agent",
		ContainerName: "agent",
	}, key)
}

func TestWorkloadmetaResolver_KeyFallsBackToPodForBarePod(t *testing.T) {
	src := &fakeWmeta{
		containers: map[string]*workloadmeta.Container{
			"cid": {
				EntityMeta:      workloadmeta.EntityMeta{Name: "debug"},
				SecurityContext: &workloadmeta.ContainerSecurityContext{},
			},
		},
		pods: map[string]*workloadmeta.KubernetesPod{
			"cid": newPod("adhoc-debug", "default", nil),
		},
	}
	key, _ := (&WorkloadmetaResolver{wmeta: src}).Resolve(containerutils.ContainerID("cid"))
	assert.Equal(t, Key{
		Namespace:     "default",
		OwnerKind:     "Pod",
		OwnerName:     "adhoc-debug",
		ContainerName: "debug",
	}, key)
}

func TestWorkloadmetaResolver_KeyFallsBackWhenReplicaSetIsNotDeploymentManaged(t *testing.T) {
	src := &fakeWmeta{
		containers: map[string]*workloadmeta.Container{
			"cid": {
				EntityMeta:      workloadmeta.EntityMeta{Name: "worker"},
				SecurityContext: &workloadmeta.ContainerSecurityContext{},
			},
		},
		pods: map[string]*workloadmeta.KubernetesPod{
			"cid": newPod("manually-created-abc", "workshop", []workloadmeta.KubernetesPodOwner{
				{Kind: "ReplicaSet", Name: "manually-created"},
			}),
		},
	}
	key, _ := (&WorkloadmetaResolver{wmeta: src}).Resolve(containerutils.ContainerID("cid"))
	assert.Equal(t, Key{
		Namespace:     "workshop",
		OwnerKind:     "ReplicaSet",
		OwnerName:     "manually-created",
		ContainerName: "worker",
	}, key)
}

func TestWorkloadmetaResolver_HostNamespaces(t *testing.T) {
	hostUsers := false
	pod := newPod("web-abc", "frontend", nil)
	pod.HostNetwork = true
	pod.HostPID = true
	pod.HostIPC = true
	pod.HostUsers = &hostUsers
	src := &fakeWmeta{
		containers: map[string]*workloadmeta.Container{
			"cid": {
				EntityMeta:      workloadmeta.EntityMeta{Name: "nginx"},
				SecurityContext: &workloadmeta.ContainerSecurityContext{Privileged: true},
			},
		},
		pods: map[string]*workloadmeta.KubernetesPod{"cid": pod},
	}
	r := &WorkloadmetaResolver{wmeta: src, kubeletLookupTime: time.Now()}
	_, sc := r.Resolve(containerutils.ContainerID("cid"))
	require.NotNil(t, sc)
	assert.True(t, sc.Privileged)
	assert.True(t, sc.HostNetwork)
	assert.True(t, sc.HostPID)
	assert.True(t, sc.HostIPC)
	require.NotNil(t, sc.HostUsers)
	assert.False(t, *sc.HostUsers)

	// the resolved value must not alias workloadmeta's
	*sc.HostUsers = true
	assert.False(t, hostUsers)
}

// A pod that declares no security context still gets an entry: its host
// namespace fields are known, and everything else is unset.
func TestWorkloadmetaResolver_PodWithoutSecurityContext(t *testing.T) {
	src := &fakeWmeta{
		containers: map[string]*workloadmeta.Container{
			"cid": {EntityMeta: workloadmeta.EntityMeta{Name: "nginx"}},
		},
		pods: map[string]*workloadmeta.KubernetesPod{
			"cid": newPod("web-abc", "frontend", nil),
		},
	}
	r := &WorkloadmetaResolver{wmeta: src, kubeletLookupTime: time.Now()}
	key, sc := r.Resolve(containerutils.ContainerID("cid"))
	require.NotNil(t, sc)
	assert.Equal(t, "frontend", key.Namespace)
	assert.Equal(t, "nginx", key.ContainerName)
	assert.False(t, sc.Privileged)
	assert.Nil(t, sc.Seccomp)
	assert.Nil(t, sc.RunAsNonRoot)
	assert.False(t, sc.HostNetwork)
	assert.False(t, sc.HostPID)
	assert.False(t, sc.HostIPC)
	assert.Nil(t, sc.HostUsers)
}
