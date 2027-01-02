// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package k8sconfig

import (
	"testing"

	"github.com/moby/sys/mountinfo"
	"github.com/stretchr/testify/assert"
)

func mnt(id, parent, major, minor int, root, mountpoint string) *mountinfo.Info {
	return &mountinfo.Info{ID: id, Parent: parent, Major: major, Minor: minor, Root: root, Mountpoint: mountpoint}
}

// rhcosAgentMounts are the mounts of an agent container on a Red Hat CoreOS
// node: its image, then the root of the host at hostroot with the mounts below
// it. The root of the host is an ostree deployment on the xfs filesystem
// mounted at /sysroot.
func rhcosAgentMounts(hostroot string) []*mountinfo.Info {
	return []*mountinfo.Info{
		mnt(300, 299, 0, 300, "/", "/"),
		mnt(301, 300, 252, 4, "/ostree/deploy/rhcos/deploy/0123abcd.0", hostroot),
		mnt(302, 301, 252, 4, "/ostree/deploy/rhcos/var", hostroot+"/var"),
		mnt(303, 301, 252, 4, "/", hostroot+"/sysroot"),
		mnt(304, 301, 252, 3, "/", hostroot+"/boot"),
	}
}

// openshiftEtcdMounts are the mounts of the etcd container of OpenShift: its
// image, then the hostPath volumes of the etcd static pod.
var openshiftEtcdMounts = []*mountinfo.Info{
	mnt(100, 99, 0, 200, "/", "/"),
	mnt(101, 100, 252, 4, "/ostree/deploy/rhcos/deploy/0123abcd.0/etc/kubernetes/static-pod-resources/etcd-pod-5", "/etc/kubernetes/static-pod-resources"),
	mnt(102, 100, 252, 4, "/ostree/deploy/rhcos/deploy/0123abcd.0/etc/kubernetes/static-pod-resources/etcd-certs", "/etc/kubernetes/static-pod-certs"),
	mnt(103, 100, 252, 4, "/ostree/deploy/rhcos/var/lib/etcd", "/var/lib/etcd"),
}

func TestHostPath(t *testing.T) {
	const hostroot = "/host/root"
	agent := rhcosAgentMounts(hostroot)
	// Recent Red Hat CoreOS mounts a read-only composefs image at / and the
	// writable /etc of the deployment over it.
	composefsAgent := []*mountinfo.Info{
		mnt(300, 299, 0, 300, "/", "/"),
		mnt(301, 300, 0, 31, "/", hostroot),
		mnt(302, 301, 252, 4, "/ostree/deploy/rhcos/deploy/0123abcd.0/etc", hostroot+"/etc"),
		mnt(303, 301, 252, 4, "/ostree/deploy/rhcos/var", hostroot+"/var"),
		mnt(304, 301, 252, 4, "/", hostroot+"/sysroot"),
	}
	flatAgent := []*mountinfo.Info{mnt(300, 299, 0, 300, "/", "/"), mnt(301, 300, 252, 4, "/", hostroot)}
	// /data/child was mounted first, then /data over its parent directory, so
	// the process reaches /data/child through the mount at /data.
	hiddenMounts := []*mountinfo.Info{
		mnt(10, 9, 0, 200, "/", "/"),
		mnt(11, 10, 252, 4, "/child", "/data/child"),
		mnt(12, 10, 252, 4, "/data", "/data"),
	}
	// A second mount at /stack sits on the first, which is its parent.
	stackedMounts := []*mountinfo.Info{
		mnt(10, 9, 0, 200, "/", "/"),
		mnt(11, 10, 252, 4, "/old", "/stack"),
		mnt(12, 11, 252, 4, "/new", "/stack"),
	}
	stackedAgent := []*mountinfo.Info{mnt(300, 299, 0, 300, "/", "/"), mnt(301, 300, 0, 1, "/", hostroot), mnt(302, 301, 252, 4, "/", hostroot+"/sysroot")}
	// The process mounts /etc/kubernetes/pki/etcd of the host at /pki. The
	// agent sees a tmpfs over /etc/kubernetes, which hides that directory,
	// and in one case the root filesystem a second time at /mnt/root.
	pkiMounts := []*mountinfo.Info{
		mnt(50, 49, 0, 99, "/", "/"),
		mnt(51, 50, 8, 1, "/etc/kubernetes/pki/etcd", "/pki"),
	}
	shadowedAgent := []*mountinfo.Info{
		mnt(300, 299, 0, 300, "/", "/"),
		mnt(301, 300, 8, 1, "/", hostroot),
		mnt(302, 301, 0, 50, "/", hostroot+"/etc/kubernetes"),
	}
	rebindAgent := append(shadowedAgent[:3:3], mnt(303, 301, 8, 1, "/", hostroot+"/mnt/root"))
	// The kubelet runs in the mount namespace of the host, where a pod with a
	// subPath of /etc/kubernetes/pki was started after the agent. The agent
	// sees the mounts of the host as they were when it started.
	kubeletMounts := []*mountinfo.Info{
		mnt(1, 0, 8, 1, "/", "/"),
		mnt(7, 1, 8, 1, "/etc/kubernetes/pki", "/var/lib/kubelet/pods/u/volume-subpaths/pki/c/0"),
	}
	// A process chrooted to the mount at /srv/jail shares the mounts of the
	// agent, which sees them below /srv/jail.
	jailAgent := []*mountinfo.Info{
		mnt(1, 0, 8, 1, "/", "/"),
		mnt(5, 1, 8, 2, "/", "/srv/jail"),
		mnt(7, 5, 8, 3, "/", "/srv/jail/etc/kubernetes"),
	}
	jailMounts := []*mountinfo.Info{
		mnt(5, 1, 8, 2, "/", "/"),
		mnt(7, 5, 8, 3, "/", "/etc/kubernetes"),
	}
	kubeadmAgent := []*mountinfo.Info{mnt(300, 299, 0, 300, "/", "/"), mnt(301, 300, 8, 1, "/", hostroot)}
	// The kubelet binds a file of the host below /var/lib/kubelet for a pod
	// with a subPath.
	subPathAgent := append(kubeadmAgent[:2:2], mnt(302, 301, 8, 1, "/etc/kubernetes/pki/etcd/server.crt", hostroot+"/var/lib/kubelet/pods/u/volume-subpaths/pki/c/0"))
	// NFS shows / as the root of every mount, here a bind of the export's
	// pki directory.
	nfs := func(id, parent int, mountpoint string) *mountinfo.Info {
		m := mnt(id, parent, 0, 45, "/", mountpoint)
		m.FSType = "nfs4"
		return m
	}
	// A mount sits on the root of the process, which path lookup starts
	// below.
	stackedRootMounts := []*mountinfo.Info{mnt(10, 9, 0, 200, "/", "/"), mnt(11, 10, 0, 201, "/", "/")}
	stackedRootAgent := []*mountinfo.Info{
		mnt(300, 299, 0, 300, "/", "/"),
		mnt(301, 300, 0, 200, "/", hostroot+"/lower"),
		mnt(302, 300, 0, 201, "/", hostroot+"/upper"),
	}
	// The agent read its mounts, then a tmpfs of its own went away and the
	// kernel gave its ID to a mount of the process.
	reusedMounts := []*mountinfo.Info{mnt(50, 49, 0, 99, "/", "/"), mnt(301, 50, 8, 1, "/etc/kubernetes/pki", "/pki")}
	reusedAgent := []*mountinfo.Info{mnt(300, 299, 0, 300, "/", "/"), mnt(301, 300, 0, 77, "/", "/run/old"), mnt(302, 300, 8, 1, "/", hostroot)}
	kubeadmMounts := []*mountinfo.Info{
		mnt(50, 49, 0, 99, "/", "/"),
		mnt(51, 50, 8, 1, "/etc/kubernetes/pki/etcd", "/etc/kubernetes/pki/etcd"),
	}
	// kube-scheduler keeps reading a kubeconfig that was replaced by a rename.
	deletedMounts := []*mountinfo.Info{
		mnt(50, 49, 0, 99, "/", "/"),
		mnt(51, 50, 8, 1, "/etc/kubernetes/scheduler.conf//deleted", "/etc/kubernetes/scheduler.conf"),
	}
	const cert = "/etc/kubernetes/static-pod-certs/secrets/etcd-all-certs/etcd-serving-master-0.crt"
	tests := []struct {
		name        string
		file        string
		mounts      []*mountinfo.Info
		agentMounts []*mountinfo.Info
		hostroot    string
		want        string // empty when hostPath reports false
	}{
		{"revision volume", "/etc/kubernetes/static-pod-resources/configmaps/etcd-pod/pod.yaml", openshiftEtcdMounts, agent, hostroot,
			"/host/root/etc/kubernetes/static-pod-resources/etcd-pod-5/configmaps/etcd-pod/pod.yaml"},
		{"certificate volume", cert, openshiftEtcdMounts, agent, hostroot,
			"/host/root/etc/kubernetes/static-pod-resources/etcd-certs/secrets/etcd-all-certs/etcd-serving-master-0.crt"},
		{"mount point", "/etc/kubernetes/static-pod-certs/", openshiftEtcdMounts, agent, hostroot,
			"/host/root/etc/kubernetes/static-pod-resources/etcd-certs"},
		{"var volume", "/var/lib/etcd/member", openshiftEtcdMounts, agent, hostroot, "/host/root/var/lib/etcd/member"},
		{"composefs root", cert, openshiftEtcdMounts, composefsAgent, hostroot,
			"/host/root/etc/kubernetes/static-pod-resources/etcd-certs/secrets/etcd-all-certs/etcd-serving-master-0.crt"},
		{"image file", "/usr/bin/etcd", openshiftEtcdMounts, agent, hostroot, ""},
		{"sibling of a mount point", "/etc/kubernetes/static-pod-certs.old/ca.crt", openshiftEtcdMounts, agent, hostroot, ""},
		{"hidden mount", "/data/child/a", hiddenMounts, flatAgent, hostroot, "/host/root/data/child/a"},
		{"stacked mounts", "/stack/a", stackedMounts, stackedAgent, hostroot, "/host/root/sysroot/new/a"},
		{"shadowed for the agent", "/pki/server.crt", pkiMounts, shadowedAgent, hostroot, ""},
		{"shadowed for the agent, mounted twice", "/pki/server.crt", pkiMounts, rebindAgent, hostroot,
			"/host/root/mnt/root/etc/kubernetes/pki/etcd/server.crt"},
		{"mount of the host the agent lacks", "/etc/kubernetes/pki/ca.crt", kubeletMounts, kubeadmAgent, hostroot,
			"/host/root/etc/kubernetes/pki/ca.crt"},
		{"mounts shared with the agent", "/etc/kubernetes/pki/ca.crt", kubeletMounts, kubeletMounts, "", "/etc/kubernetes/pki/ca.crt"},
		{"chrooted process", "/etc/kubernetes/admin.conf", jailMounts, jailAgent, "", "/srv/jail/etc/kubernetes/admin.conf"},
		{"mount outside the host root", "/pki/server.crt", pkiMounts, []*mountinfo.Info{mnt(300, 299, 0, 300, "/", "/"), mnt(301, 300, 8, 1, "/etc/kubernetes/pki/etcd", "/pki")}, hostroot, ""},
		{"deleted root", "/etc/kubernetes/scheduler.conf", deletedMounts, kubeadmAgent, hostroot, ""},
		{"kubeadm", "/etc/kubernetes/pki/etcd/server.crt", kubeadmMounts, kubeadmAgent, hostroot, "/host/root/etc/kubernetes/pki/etcd/server.crt"},
		{"subPath bind of the file", "/etc/kubernetes/pki/etcd/server.crt", kubeadmMounts, subPathAgent, hostroot, "/host/root/etc/kubernetes/pki/etcd/server.crt"},
		{"NFS", "/etc/kubernetes/pki/ca.crt", []*mountinfo.Info{mnt(50, 49, 0, 99, "/", "/"), nfs(51, 50, "/etc/kubernetes/pki")},
			[]*mountinfo.Info{mnt(300, 299, 0, 300, "/", "/"), nfs(301, 300, hostroot)}, hostroot, ""},
		{"stacked on the root", "/etc/x", stackedRootMounts, stackedRootAgent, hostroot, "/host/root/lower/etc/x"},
		{"mount ID given anew", "/pki/ca.crt", reusedMounts, reusedAgent, hostroot, "/host/root/etc/kubernetes/pki/ca.crt"},
		{"agent on the host", "/etc/kubernetes/pki/etcd/server.crt", kubeadmMounts, []*mountinfo.Info{mnt(1, 0, 8, 1, "/", "/")}, "",
			"/etc/kubernetes/pki/etcd/server.crt"},
		{"no mounts", cert, nil, agent, hostroot, ""},
		{"no agent mounts", cert, openshiftEtcdMounts, nil, hostroot, ""},
		{"relative", "server.crt", openshiftEtcdMounts, agent, hostroot, ""},
	}
	for _, tt := range tests {
		got, ok := hostPath(tt.file, tt.mounts, tt.agentMounts, tt.hostroot)
		assert.Equal(t, tt.want, got, tt.name)
		assert.Equal(t, tt.want != "", ok, tt.name)
	}
}
