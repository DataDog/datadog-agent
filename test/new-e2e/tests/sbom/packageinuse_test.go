// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package sbom

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DataDog/agent-payload/v5/cyclonedx_v1_4"
	"github.com/DataDog/agent-payload/v5/sbom"

	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/apps/sbomtargets"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/kubernetesagentparams"
	e2eos "github.com/DataDog/datadog-agent/test/e2e-framework/components/os"
	scenec2 "github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/ec2"
	"github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/fakeintake"
	scenkubeadm "github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/kubeadm"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners"
	provkubeadm "github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/aws/kubernetes/kubeadm"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner/parameters"
	"github.com/DataDog/datadog-agent/test/fakeintake/aggregator"
	fakeintakeclient "github.com/DataDog/datadog-agent/test/fakeintake/client"

	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
)

// Runtime-usage ("package in use") properties the sbom check of the core agent
// stamps on the components of the image and host SBOMs, from the usage reports
// of the files system-probe saw run. "Not in use" is reported as
// LastSeenRunning == "0", "in use" as a recent Unix timestamp (seconds).
// HasSetSuidBit and RunningAsRoot are "true" or "false". See
// pkg/security/resolvers/inuse and pkg/sbom/sbomutil/stamp.go.
const (
	propLastSeenRunning = "LastSeenRunning"
	propHasSetSuidBit   = "HasSetSuidBit"
	propRunningAsRoot   = "RunningAsRoot"
	// propRunningReplaced names the purl of a replaced build of a host
	// package that a process still runs.
	propRunningReplaced = "datadog:usage:RunningReplaced"
)

// propUsageObservedSince names the metadata property of an enriched SBOM holding
// when the usage it carries started being recorded, as a Unix timestamp
// (seconds). Until the usage window of its workload closes, one refresh period
// later, an unseen package goes out stripped of its runtime properties.
const propUsageObservedSince = "datadog:usage:ObservedSince"

// usageWindow is how long the usage of a workload is recorded before an unseen
// package reads "0": the refresh period the suites set for the host and the
// images, in packageInUseHelmValues.
const usageWindow = time.Minute

const (
	// inUseWindow is the maximum age a LastSeenRunning timestamp may have while we
	// consider the package "in use". It must comfortably exceed the end-to-end
	// latency (enrichment forward + container SBOM periodic refresh) so a freshly
	// re-emitted payload still reads as recent.
	inUseWindowSec = int64(150)
	// staleWindow is the age past which a frozen LastSeenRunning is considered
	// "no longer in use". Greater than inUseWindow so the two phases never overlap.
	staleWindowSec = int64(210)
)

// pkgInUseDistro parameterizes the package-in-use phases for one workload so the
// same not-in-use -> in-use -> stale -> security -> refresh cycle runs against
// each package format (rpm, dpkg, apk). Package/binary names and the commands
// that drop privileges or write the package database differ per distro; the
// enrichment behaviour under test does not.
type pkgInUseDistro struct {
	name       string // subtest name + log tag
	workload   string // sbomtargets deployment/label (app=)
	repo       string // fakeintake SBOM id match: strings.Contains(id, repo+"@")
	inUsePkg   string // package that flips not-in-use -> in-use
	inUseBin   string // binary run as "<inUseBin> --version"
	controlPkg string // always-in-use positive control (owns the cat the keep-alive runs)
	suidPkg    string // package owning the setuid binary
	suidCmd    string // shell to exec the setuid binary
	stickyCmd  string // shell to exec a NON-setuid binary of suidPkg (stickiness check); "" to skip
	nonRootPkg string // package run only as nobody
	nonRootCmd string // shell that runs a nonRootPkg binary as the nobody user
	dbProbe    string // existing-file path under the package DB dir to write for the refresh trigger
	upgrade    bool   // rebuild inUsePkg with dpkg-deb and upgrade it in place
}

// pkgInUseDistros are the workloads exercised end to end. gzip/curl are the
// in-use packages (a real OS package whose binary the idle `tail` workload never
// runs); the setuid coverage uses each distro's setuid binary (util-linux `su`
// on rpm/dpkg, iputils-ping `ping` on apk); non-root coverage runs a package
// only as `nobody`. Alpine has no setuid binary in a stock image, so the apk
// workload is wbitt/network-multitool, whose apk-owned `ping` is setuid-root.
var pkgInUseDistros = []pkgInUseDistro{
	{name: "ubi9", workload: "sbom-ubi9", repo: "registry.access.redhat.com/ubi9/ubi",
		inUsePkg: "gzip", inUseBin: "gzip", controlPkg: "coreutils-single",
		suidPkg: "util-linux", suidCmd: "su --version >/dev/null 2>&1", stickyCmd: "cal >/dev/null 2>&1",
		nonRootPkg: "grep", nonRootCmd: "/usr/sbin/chroot --userspec=nobody / /usr/bin/grep --version >/dev/null 2>&1",
		dbProbe: "/var/lib/rpm/.sbom-refresh-probe"},
	{name: "ubuntu", workload: "sbom-ubuntu", repo: "ubuntu",
		inUsePkg: "gzip", inUseBin: "gzip", controlPkg: "coreutils",
		suidPkg: "util-linux", suidCmd: "su --version >/dev/null 2>&1", stickyCmd: "",
		nonRootPkg: "grep", nonRootCmd: "/usr/sbin/chroot --userspec=nobody / /usr/bin/grep --version >/dev/null 2>&1",
		dbProbe: "/var/lib/dpkg/.sbom-refresh-probe", upgrade: true},
	{name: "alpine", workload: "sbom-alpine", repo: "wbitt/network-multitool",
		inUsePkg: "curl", inUseBin: "curl", controlPkg: "busybox",
		suidPkg: "iputils-ping", suidCmd: "ping -c 1 -W 1 127.0.0.1 >/dev/null 2>&1", stickyCmd: "",
		nonRootPkg: "jq", nonRootCmd: `su -s /bin/sh nobody -c "/usr/bin/jq --version" >/dev/null 2>&1`,
		dbProbe: "/lib/apk/db/.sbom-refresh-probe"},
}

// packageInUseHelmValues extends the container-image SBOM Helm values
// (overlayfs direct scan, os+languages analyzers) for the "package in use"
// enrichment on a containerd kubeadm node. The host is scanned every minute,
// since a usage report of the host rides the next host scan, hourly by
// default. cwsHelmValues and usageOnlyHelmValues complete them, with CWS on
// and off.
func packageInUseHelmValues() string {
	return `datadog:
  criSocketPath: /run/containerd/containerd.sock
  confd:
    sbom.yaml: |-
      ad_identifiers:
        - _sbom
      init_config:
      instances:
        - periodic_refresh_seconds: 60
          host_periodic_refresh_seconds: 60
  kubelet:
    tlsVerify: false
  useHostPID: true
  sbom:
    containerImage:
      enabled: true
      uncompressedLayersSupport: true
      overlayFSDirectScan: true
      analyzers: ["os", "languages"]
agents:
  useHostNetwork: true
  volumeMounts:
    - name: trivycache
      mountPath: /root/.cache/trivy
    - name: imageoverlay
      mountPath: /var/lib/containerd
      readOnly: true
  volumes:
    - name: trivycache
      emptyDir: {}
    - name: imageoverlay
      hostPath:
        path: /var/lib/containerd
`
}

// cwsHelmValues turns on, with CWS:
//   - the runtime usage enrichment (DD_SBOM_ENRICHMENT_USAGE_ENABLED), in
//     system-probe, which records the files that run, and in the core agent,
//     which stamps their usage on the Trivy SBOMs, and
//   - the SBOM resolver of CWS, for the containers and the host
//     (DD_RUNTIME_SECURITY_CONFIG_SBOM_ENABLED and
//     DD_RUNTIME_SECURITY_CONFIG_SBOM_HOST_ENABLED), for the package fields of
//     CWS and the rules that refresh the SBOMs.
//
// The enrichment and forward intervals are shortened so a package's in-use
// timestamp surfaces within the test window instead of the 30m and 1m
// defaults.
func cwsHelmValues() string {
	return `datadog:
  securityAgent:
    runtime:
      enabled: true
agents:
  containers:
    agent:
      env:
        - name: DD_SBOM_ENRICHMENT_USAGE_ENABLED
          value: "true"
        # Must live on the agent container: streaming wipes the security-agent's own env.
        - name: DD_RUNTIME_SECURITY_CONFIG_ENABLED
          value: "true"
    systemProbe:
      env:
        # The UsageConsumer that registers the SBOMCollector gRPC stream the core
        # agent consumes is created by system-probe only when it sees
        # sbom.enrichment.usage.enabled, so this must be set on the system-probe
        # container too (not just the core agent), else the agent's collector gets
        # "unknown service datadog.sbom.SBOMCollector".
        - name: DD_SBOM_ENRICHMENT_USAGE_ENABLED
          value: "true"
        - name: DD_RUNTIME_SECURITY_CONFIG_SBOM_ENABLED
          value: "true"
        - name: DD_RUNTIME_SECURITY_CONFIG_SBOM_HOST_ENABLED
          value: "true"
        - name: DD_RUNTIME_SECURITY_CONFIG_SBOM_ENRICHMENT_INTERVAL
          value: "10s"
        - name: DD_RUNTIME_SECURITY_CONFIG_SBOM_FORWARD_INTERVAL
          value: "20s"
`
}

// usageOnlyHelmValues turns on the usage enrichment of the Helm chart, with
// CWS off. The chart then runs system-probe for the enrichment alone, with
// sbom.enrichment.usage.enabled on system-probe and the core agent and with
// HOST_ROOT unset. The enrichment and forward intervals are shortened as in
// cwsHelmValues.
func usageOnlyHelmValues() string {
	return `datadog:
  sbom:
    enrichment:
      usage:
        enabled: true
agents:
  containers:
    systemProbe:
      env:
        - name: DD_RUNTIME_SECURITY_CONFIG_SBOM_ENRICHMENT_INTERVAL
          value: "10s"
        - name: DD_RUNTIME_SECURITY_CONFIG_SBOM_FORWARD_INTERVAL
          value: "20s"
`
}

type packageInUseSuite struct {
	baseSuite[environments.Kubernetes]

	// usageOnly is set when system-probe runs the usage enrichment alone, with
	// CWS and its rules that refresh the SBOMs off.
	usageOnly bool
}

// usageOnlyKubeadmSuite is the package-in-use suite with CWS off, under a
// type of its own, as the stack of a suite takes the name of its type.
type usageOnlyKubeadmSuite struct {
	packageInUseSuite
}

// packageInUseProvisioner provisions the RHEL 10 single-node kubeadm cluster of
// TestSBOMKubeadmSuite with the SBOM workloads and the SBOM targets that run
// their application, and the Agent with packageInUseHelmValues and helmValues.
// The fake intake keeps an hour of SBOMs, and each query reads them all.
func packageInUseProvisioner(helmValues string) provisioners.TypedProvisioner[environments.Kubernetes] {
	return provkubeadm.Provisioner(
		provkubeadm.WithRunOptions(
			// TODO: Mirror kubeadm/runtime packages, Flannel, and their images internally.
			scenkubeadm.WithInternetAccess(),
			scenkubeadm.WithVMOptions(
				scenec2.WithOS(e2eos.RedHat10),
				scenec2.WithInstanceType("t3.2xlarge"),
			),
			scenkubeadm.WithFakeintakeOptions(fakeintake.WithCPU(4096), fakeintake.WithMemory(8192), fakeintake.WithRetentionPeriod(sbomHostRetentionPeriod)),
			scenkubeadm.WithDeploySBOMApps(),
			scenkubeadm.WithAgentOptions(
				kubernetesagentparams.WithDualShipping(),
				kubernetesagentparams.WithTimeout(900),
				kubernetesagentparams.WithHelmValues(packageInUseHelmValues()),
				kubernetesagentparams.WithHelmValues(helmValues),
			),
		),
	)
}

// TestSBOMPackageInUseKubeadmSuite provisions the same RHEL 10 single-node
// kubeadm cluster as TestSBOMKubeadmSuite, but additionally enables the CWS SBOM
// resolver and the core-agent usage enrichment, then verifies the "package in
// use" feature end to end across package formats, ubi9 (rpm), ubuntu (dpkg) and
// alpine (apk). A package goes from not in use, to in use once a service runs
// its binary, and back to stale once the service stops.
func TestSBOMPackageInUseKubeadmSuite(t *testing.T) {
	e2e.Run(t, &packageInUseSuite{}, e2e.WithProvisioner(packageInUseProvisioner(cwsHelmValues())))
}

// TestSBOMUsageOnlyKubeadmSuite runs the package-in-use checks on the same
// cluster with the usage enrichment of the Helm chart and CWS off. The refresh
// checks need the rules of CWS, and skip.
func TestSBOMUsageOnlyKubeadmSuite(t *testing.T) {
	e2e.Run(t, &usageOnlyKubeadmSuite{packageInUseSuite{usageOnly: true}}, e2e.WithProvisioner(packageInUseProvisioner(usageOnlyHelmValues())))
}

func (s *packageInUseSuite) SetupSuite() {
	s.baseSuite.SetupSuite()
	s.clusterName = s.Env().KubernetesCluster.ClusterName
	s.Fakeintake = s.Env().FakeIntake.Client()
}

// Test00UpAndRunning waits (the 00 prefix runs it first) for the Agent DaemonSet
// pods to be ready before the package-in-use assertions run, and checks the
// premise of the suite.
func (s *packageInUseSuite) Test00UpAndRunning() {
	err := s.Env().WaitForAgentReady(
		s.T().Context(),
		environments.WithLinuxNodeAgentReady(),
		environments.WithAgentReadinessTimeout(10*time.Minute),
	)
	s.Require().NoError(err, "Not all agents eventually became ready in time.")

	if s.usageOnly {
		s.assertUsageOnlyDeployment()
	} else {
		s.assertCWSDeployment()
	}
}

// assertCWSDeployment checks the premise of the CWS suite: system-probe brings
// up the usage consumer and the usage recorder next to the CWS consumer.
func (s *packageInUseSuite) assertCWSDeployment() {
	s.EventuallyWithTf(func(c *assert.CollectT) {
		log := s.systemProbeLog(c, 0)
		assert.Truef(c, strings.Contains(log, "event monitoring cws consumer initialized"), "system-probe logged no CWS consumer")
		assert.Truef(c, strings.Contains(log, "event monitoring usage consumer initialized"), "system-probe logged no usage consumer")
		assert.Truef(c, strings.Contains(log, "usage recorder started (host: true)"), "system-probe logged no recorder of the host usage")
	}, 5*time.Minute, 10*time.Second, "system-probe never ran the usage enrichment next to CWS")
}

// assertUsageOnlyDeployment checks the premise of the usage-only suite: the
// containers of the Agent pod, the environment of system-probe, the consumers
// system-probe brings up, and its recorder of the files that run on the host,
// which takes the place of a scan of the host packages.
func (s *packageInUseSuite) assertUsageOnlyDeployment() {
	agent := s.nodeAgent(s.T())
	var systemProbe *corev1.Container
	for i, c := range agent.Spec.Containers {
		s.NotEqualf("security-agent", c.Name, "the Agent pod %s runs the security-agent", agent.Name)
		if c.Name == "system-probe" {
			systemProbe = &agent.Spec.Containers[i]
		}
	}
	s.Require().NotNilf(systemProbe, "the Agent pod %s runs no system-probe", agent.Name)
	for _, env := range systemProbe.Env {
		s.NotEqualf("HOST_ROOT", env.Name, "system-probe runs with HOST_ROOT=%s", env.Value)
	}

	s.EventuallyWithTf(func(c *assert.CollectT) {
		log := s.systemProbeLog(c, 0)
		assert.Truef(c, strings.Contains(log, "event monitoring usage consumer initialized"), "system-probe logged no usage consumer")
		assert.Falsef(c, strings.Contains(log, "event monitoring cws consumer initialized"), "system-probe logged the CWS consumer")
		assert.Truef(c, strings.Contains(log, "usage recorder started (host: true)"), "system-probe logged no recorder of the host usage")
		assert.Falsef(c, strings.Contains(log, "Generating SBOM for "), "system-probe scanned packages")
	}, 5*time.Minute, 10*time.Second, "system-probe never ran the usage enrichment alone")
}

// TestApplicationTargets checks the targets that run their application, which
// the usage of application packages starts from: their applications run, and
// their SBOMs list the jars of Tomcat, and the Debian packages the distroless
// image lists in status.d alone.
func (s *packageInUseSuite) TestApplicationTargets() {
	for _, tc := range []struct{ workload, repo, purl string }{
		{"sbom-tomcat", "tomcat", "pkg:maven/"},
		{"sbom-distroless-python", "python3-debian12", "pkg:deb/debian/"},
	} {
		s.Run(tc.repo, func() {
			s.EventuallyWithTf(func(c *assert.CollectT) {
				s.assertWorkloadRuns(c, tc.workload)
				sboms := s.repoUsageSBOMs(c, tc.repo)
				require.NotEmptyf(c, sboms, "no %s SBOM yet", tc.repo)
				newest := lo.MaxBy(sboms, func(a, b usageSBOM) bool { return a.collected.After(b.collected) })
				s.T().Logf("PKG-IN-USE[%s] application: %d components in the newest of %d SBOMs", tc.repo, len(newest.components), len(sboms))
				assert.Truef(c, hasComponentWithPurlPrefix(newest.components, tc.purl), "the %s SBOM lists no %s component", tc.repo, tc.purl)
				// 15m: run on its own, the subtest waits out the first scans of
				// the images, which land ~10-15m into the run.
			}, 15*time.Minute, 30*time.Second, "the %s SBOM never listed %s components", tc.repo, tc.purl)
		})
	}
}

// TestApplicationPackageInUse checks the runtime usage of application
// packages, which the sbom check stamps from the files that ran, positive
// alone: a package reads in use once a file of it runs, and carries no runtime
// property before. A case with a command runs it in the pod of its target, and
// the others rely on the application their target runs.
func (s *packageInUseSuite) TestApplicationPackageInUse() {
	for _, tc := range []struct {
		name, workload, repo string
		cmd                  []string
		purl                 string // prefix of the purl of the package the run puts in use
	}{
		{"pip", "sbom-python", "python", []string{"python3", "-c", "import pip"}, "pkg:pypi/pip@"},
		{"npm", "sbom-node", "node", []string{"npm", "--version"}, "pkg:npm/npm@"},
		{"rake", "sbom-ruby", "ruby", []string{"rake", "--version"}, "pkg:gem/rake@"},
		{"go", "sbom-golang", "golang", []string{"go", "version"}, "pkg:golang/stdlib@"},
		{"tomcat", "sbom-tomcat", "tomcat", nil, "pkg:maven/"},
		{"distroless python", "sbom-distroless-python", "python3-debian12", nil, "pkg:deb/debian/python3.11-minimal@"},
	} {
		s.Run(tc.name, func() {
			var startedAt int64
			if tc.cmd != nil {
				stdout, _ := s.workloadExec(s.T(), tc.workload, "date", "+%s")
				startedAt, _ = strconv.ParseInt(strings.TrimSpace(stdout), 10, 64)
			}
			s.EventuallyWithTf(func(collect *assert.CollectT) {
				c := &myCollectT{CollectT: collect, errors: []error{}}
				collect = nil //nolint:ineffassign

				if tc.cmd != nil {
					s.workloadExec(c, tc.workload, tc.cmd...)
				}
				comps := s.newestRepoComponents(c, tc.repo)
				var used int64
				matched := 0
				for _, comp := range comps {
					if strings.HasPrefix(comp.GetPurl(), tc.purl) {
						matched++
						ts, _ := lastSeenRunning(comp)
						used = max(used, ts)
					}
				}
				s.T().Logf("PKG-IN-USE[%s] application: %d components of %s, LastSeenRunning=%d, run at %d", tc.repo, matched, tc.purl, used, startedAt)
				require.Positivef(c, matched, "the %s SBOM lists no %s component", tc.repo, tc.purl)
				assert.Positivef(c, used, "no %s component of the %s SBOM reads in use", tc.purl, tc.repo)
				assert.GreaterOrEqualf(c, used, startedAt, "%s LastSeenRunning %d predates the run at %d", tc.purl, used, startedAt)
				for _, comp := range applicationComponents(comps) {
					assertApplicationUsage(c, tc.repo, comp)
				}
			}, 10*time.Minute, 20*time.Second, "the %s SBOM never reported %s in use", tc.repo, tc.purl)
		})
	}

	// Ruby holds its default gems in its standard library, whose files carry
	// no key of their gemspecs, so a require of one leaves its gem bare. The
	// run of rake shows that the SBOM carries the usage of the runs.
	s.Run("default gem", func() {
		s.EventuallyWithTf(func(collect *assert.CollectT) {
			c := &myCollectT{CollectT: collect, errors: []error{}}
			collect = nil //nolint:ineffassign

			s.workloadExec(c, "sbom-ruby", "rake", "--version")
			s.workloadExec(c, "sbom-ruby", "ruby", "-e", `require "json"; JSON.generate({})`)
			comps := s.newestRepoComponents(c, "ruby")
			jsonGem := lo.Filter(comps, func(comp *cyclonedx_v1_4.Component, _ int) bool {
				return strings.HasPrefix(comp.GetPurl(), "pkg:gem/json@")
			})
			require.NotEmptyf(c, jsonGem, "the ruby SBOM lists no json gem")
			rake := lo.ContainsBy(comps, func(comp *cyclonedx_v1_4.Component) bool {
				ts, _ := lastSeenRunning(comp)
				return strings.HasPrefix(comp.GetPurl(), "pkg:gem/rake@") && ts > 0
			})
			require.Truef(c, rake, "the ruby SBOM went out before the run of rake")
			for _, comp := range jsonGem {
				for _, name := range []string{propLastSeenRunning, propHasSetSuidBit, propRunningAsRoot} {
					assert.Emptyf(c, propertyValues(comp.GetProperties(), name), "the default gem %s carries %s, with no file of its gemspec run", comp.GetPurl(), name)
				}
			}
		}, 10*time.Minute, 20*time.Second, "the ruby SBOM never showed its json gem bare")
	})
}

// newestRepoComponents returns the components of the newest successful image
// SBOM of repo.
func (s *packageInUseSuite) newestRepoComponents(c require.TestingT, repo string) []*cyclonedx_v1_4.Component {
	sboms := s.repoUsageSBOMs(c, repo)
	require.NotEmptyf(c, sboms, "no %s SBOM yet", repo)
	return lo.MaxBy(sboms, func(a, b usageSBOM) bool { return a.collected.After(b.collected) }).components
}

// TestPackageInUse drives the full not-in-use -> in-use -> stale -> security ->
// refresh cycle for each workload (rpm, dpkg, apk) as a nested subtest, then
// checks the scope and the shape of the SBOMs the enrichment merges into.
func (s *packageInUseSuite) TestPackageInUse() {
	for _, d := range pkgInUseDistros {
		s.Run(d.name, func() {
			s.runPackageInUse(d)
		})
	}

	s.Run("out-of-scope-components", func() {
		s.runOutOfScopeComponents()
	})
	s.Run("component-list-preserved", func() {
		s.runComponentListPreserved()
	})
}

func (s *packageInUseSuite) runPackageInUse(d pkgInUseDistro) {
	repo := d.repo

	// Keep the idle workload reporting its usage steadily, without
	// touching the in-use package, so that its payloads carry fresh usage.
	s.keepActive(d)

	// Phase 1: baseline. The enrichment merge must have run (the in-use package
	// carries a LastSeenRunning property at all) and it must be reported "not in
	// use" (LastSeenRunning == "0"): the idle workload only runs `tail`.
	s.Run("not-in-use", func() {
		s.EventuallyWithTf(func(collect *assert.CollectT) {
			c := &myCollectT{CollectT: collect, errors: []error{}}
			collect = nil //nolint:ineffassign

			ts, present, inUse := s.packageUsage(c, repo, d.inUsePkg)
			require.Truef(c, present, "no enriched %s SBOM yet (%s carries no %s property)", d.name, d.inUsePkg, propLastSeenRunning)
			// Positive control: a package the keep-alive actually runs must be in
			// use, proving enrichment is flowing - otherwise inUsePkg=="0" below would
			// also hold for a dead pipeline (the property now defaults to "0").
			ctrlTS, _, _ := s.packageUsage(c, repo, d.controlPkg)
			require.Positivef(c, ctrlTS, "positive control %s not in use - enrichment not flowing; %s=0 cannot be trusted", d.controlPkg, d.inUsePkg)
			s.T().Logf("PKG-IN-USE[%s] baseline: %s LastSeenRunning=%d; %s(control)=%d; in-use components=%v", d.name, d.inUsePkg, ts, d.controlPkg, ctrlTS, inUse)
			assert.Zerof(c, ts, "%s should be not-in-use at baseline, got LastSeenRunning=%d", d.inUsePkg, ts)
			// 14m: the enrichment can only merge once the workload's overlayfs Trivy
			// SBOM is ready in workloadmeta, which lands ~10-15m into the run.
		}, 14*time.Minute, 15*time.Second, "%s SBOM never reported %s as not-in-use", d.name, d.inUsePkg)

		starts := lo.CountBy(s.repoUsageSBOMs(s.T(), repo), func(sb usageSBOM) bool { return !sb.since.IsZero() })
		s.Positivef(starts, "no %s SBOM holds the start of its usage", d.name)
	})

	// The first SBOM of the image in use waits for the usage of the image,
	// which merges before it goes out, so every SBOM of the image in use
	// carries it. An SBOM sent before the first container of the image runs
	// goes out unused, as it is.
	s.Run("first-sbom-enriched", func() {
		s.EventuallyWithTf(func(c *assert.CollectT) {
			enriched, raw := s.repoPayloads(c, repo)
			s.T().Logf("PKG-IN-USE[%s] first-sbom: %d SBOMs with usage, %d without", d.name, enriched, raw)
			require.Positivef(c, enriched, "no %s SBOM with usage", d.name)
			assert.Zerof(c, raw, "%d %s SBOMs went out without the usage of the image", raw, d.name)
		}, time.Minute, 15*time.Second, "%s SBOMs went out without usage", d.name)
	})

	// Phase 2: start a service that repeatedly runs the in-use binary, and verify
	// the package flips to in-use (a recent LastSeenRunning timestamp).
	s.Run("in-use", func() {
		// Node-clock instant just before the workload starts running the binary; the
		// observed timestamp must be at or after this, proving it reflects a real
		// access from this phase rather than a stale or coincidental value.
		startedAt := s.nodeEpoch(d)
		s.startInUseService(d)

		s.EventuallyWithTf(func(collect *assert.CollectT) {
			c := &myCollectT{CollectT: collect, errors: []error{}}
			collect = nil //nolint:ineffassign

			ts, present, inUse := s.packageUsage(c, repo, d.inUsePkg)
			require.Truef(c, present, "%s carries no %s property", d.inUsePkg, propLastSeenRunning)
			require.Positivef(c, ts, "%s still reported not-in-use (LastSeenRunning=0); in-use components=%v", d.inUsePkg, inUse)
			age := time.Now().Unix() - ts
			s.T().Logf("PKG-IN-USE[%s] running: %s LastSeenRunning=%d age=%ds startedAt=%d; in-use components=%v", d.name, d.inUsePkg, ts, age, startedAt, inUse)
			assert.GreaterOrEqualf(c, ts, startedAt, "%s LastSeenRunning %d predates the service start %d (stale/coincidental value)", d.inUsePkg, ts, startedAt)
			assert.LessOrEqualf(c, age, inUseWindowSec, "%s LastSeenRunning is %ds old, expected <= %ds while in use", d.inUsePkg, age, inUseWindowSec)
			// The workload runs as root and the in-use binary is not setuid, so the
			// security enrichment must reflect that on the in-use component.
			assert.Equalf(c, "true", s.packageProperty(c, repo, d.inUsePkg, propRunningAsRoot), "%s RunningAsRoot should be true (workload runs as root)", d.inUsePkg)
			assert.Equalf(c, "false", s.packageProperty(c, repo, d.inUsePkg, propHasSetSuidBit), "%s HasSetSuidBit should be false (not a setuid binary)", d.inUsePkg)
		}, 5*time.Minute, 15*time.Second, "%s SBOM never reported %s as in-use after starting the service", d.name, d.inUsePkg)
	})

	// Phase 3: stop the service and verify the package ages out of the in-use
	// window. LastSeenRunning is a monotonic "last seen" timestamp that is not
	// reset on process exit, so "back to not in use" is observed as the timestamp
	// freezing and growing stale rather than returning to "0".
	s.Run("stale-after-stop", func() {
		s.stopInUseService(d)

		s.EventuallyWithTf(func(collect *assert.CollectT) {
			c := &myCollectT{CollectT: collect, errors: []error{}}
			collect = nil //nolint:ineffassign

			ts, _, _ := s.packageUsage(c, repo, d.inUsePkg)
			require.Positivef(c, ts, "%s was never reported in-use, cannot assert staleness", d.inUsePkg)
			age := time.Now().Unix() - ts
			s.T().Logf("PKG-IN-USE[%s] stopped: %s LastSeenRunning=%d age=%ds", d.name, d.inUsePkg, ts, age)
			assert.Greaterf(c, age, staleWindowSec, "%s LastSeenRunning is only %ds old, expected > %ds (stale/not running)", d.inUsePkg, age, staleWindowSec)
		}, 5*time.Minute, 20*time.Second, "%s SBOM never reported %s as stale after stopping the service", d.name, d.inUsePkg)
	})

	// Phase 4: security properties. Cover the property values the in-use phases do
	// not: HasSetSuidBit == "true" (a setuid-root binary is run, owned by suidPkg)
	// and RunningAsRoot == "false" (nonRootPkg is run only as the unprivileged
	// nobody user).
	s.Run("security-properties", func() {
		s.startSecurityProbes(d)
		defer s.stopSecurityProbes(d)

		s.EventuallyWithTf(func(collect *assert.CollectT) {
			c := &myCollectT{CollectT: collect, errors: []error{}}
			collect = nil //nolint:ineffassign

			suidTS, suidPresent, _ := s.packageUsage(c, repo, d.suidPkg)
			require.Truef(c, suidPresent, "%s carries no %s property yet", d.suidPkg, propLastSeenRunning)
			require.Positivef(c, suidTS, "%s was never reported in use", d.suidPkg)

			nrTS, nrPresent, _ := s.packageUsage(c, repo, d.nonRootPkg)
			require.Truef(c, nrPresent, "%s carries no %s property yet", d.nonRootPkg, propLastSeenRunning)
			require.Positivef(c, nrTS, "%s was never reported in use", d.nonRootPkg)

			suidVal := s.packageProperty(c, repo, d.suidPkg, propHasSetSuidBit)
			rootVal := s.packageProperty(c, repo, d.nonRootPkg, propRunningAsRoot)
			s.T().Logf("PKG-IN-USE[%s] security: %s HasSetSuidBit=%q (ts=%d), %s RunningAsRoot=%q (ts=%d)", d.name, d.suidPkg, suidVal, suidTS, d.nonRootPkg, rootVal, nrTS)

			assert.Equalf(c, "true", suidVal, "%s HasSetSuidBit should be true (a setuid-root binary of it was run)", d.suidPkg)
			assert.Equalf(c, "false", rootVal, "%s RunningAsRoot should be false (run only as nobody)", d.nonRootPkg)
		}, 5*time.Minute, 15*time.Second, "%s SBOM never reported the expected security properties", d.name)
	})

	// Phase 5: refresh. Writing the package database and exiting fires the
	// bundled need_refresh_sbom / refresh_sbom rules, which scan the workload
	// again for the package fields of CWS. The usage comes from the files that
	// ran, so the in-use package, stopped by then, keeps its usage, and the
	// usage window of the image keeps its start.
	s.Run("refresh-keeps-usage", func() {
		if s.usageOnly {
			s.T().Skip("the rules that refresh the SBOMs run with CWS")
		}
		refreshedAt := time.Unix(s.nodeEpoch(d), 0)
		s.triggerSBOMRefresh(d)

		// An SBOM sent a usage window past the refresh follows the rescan.
		s.EventuallyWithTf(func(c *assert.CollectT) {
			checked := 0
			for _, sb := range s.repoUsageSBOMs(c, repo) {
				if sb.collected.Before(refreshedAt.Add(usageWindow)) || sb.since.IsZero() {
					continue
				}
				checked++
				ts, _ := lastSeenRunning(findComponent(sb.components, d.inUsePkg))
				assert.Positivef(c, ts, "%s reads %s %d in the SBOM of %s, after the package-DB refresh at %s", d.inUsePkg, propLastSeenRunning, ts, sb.collected, refreshedAt)
				assert.Truef(c, sb.since.Before(refreshedAt), "the usage window of the SBOM of %s starts at %s, after the package-DB refresh at %s", sb.collected, sb.since, refreshedAt)
			}
			s.T().Logf("PKG-IN-USE[%s] refresh: %d SBOMs a usage window past the refresh", d.name, checked)
			require.Positivef(c, checked, "no %s SBOM sent a usage window past the refresh yet", d.name)
		}, 6*time.Minute, 20*time.Second, "%s SBOMs lost the usage of %s after the package-DB refresh", d.name, d.inUsePkg)
	})

	// Phase 6: upgrade. dpkg installs a higher version of the in-use package
	// while the service runs it.
	s.Run("upgrade", func() {
		if !d.upgrade {
			s.T().Skipf("%s: the upgrade phase rebuilds a dpkg package", d.name)
		}
		s.runUpgrade(d)
	})
}

// upgradeScript rebuilds a dpkg package at its version plus "+e2e1", prints
// the time, installs the build and runs its binary.
const upgradeScript = `set -eu
pkg=$1 bin=$2 dir=/var/tmp/sbom-upgrade
rm -rf "$dir"
mkdir -p "$dir/root/DEBIAN"
dpkg-query -L "$pkg" | while read -r f; do
	if [ -f "$f" ]; then printf '%s\n' "${f#/}"; fi
done | tar -C / -cf - -T - | tar -C "$dir/root" -xf -
cp "/var/lib/dpkg/info/$pkg.md5sums" "$dir/root/DEBIAN/md5sums"
printf 'Package: %s\nVersion: %s\nArchitecture: %s\nMaintainer: e2e\nDescription: rebuilt by the package-in-use e2e test\n' \
	"$pkg" "$(dpkg-query -W -f='${Version}' "$pkg")+e2e1" "$(dpkg-query -W -f='${Architecture}' "$pkg")" >"$dir/root/DEBIAN/control"
# a compressed build overflows the 64Mi memory limit of the pod
dpkg-deb -Znone --build --root-owner-group "$dir/root" "$dir/upgrade.deb" >/dev/null
date +%s
dpkg -i "$dir/upgrade.deb" >/dev/null
"$bin" --version >/dev/null
`

// runUpgrade installs a higher version of the in-use package of d while its
// service runs it. The upgrade writes the package database of the container,
// so the runs of the upgraded build, a file of the upper layer of the
// container, drift from the image: the package keeps the usage of the build of
// the image, from before the upgrade, while dpkg, which the image ships, reads
// in use. The pod is deleted after, as its container keeps the upgrade.
func (s *packageInUseSuite) runUpgrade(d pkgInUseDistro) {
	repo := d.repo
	defer s.deleteWorkloadPod(d)

	startedAt := s.nodeEpoch(d)
	s.stopInUseService(d)
	s.startInUseService(d)
	defer s.stopInUseService(d)

	s.Require().EventuallyWithTf(func(collect *assert.CollectT) {
		c := &myCollectT{CollectT: collect, errors: []error{}}
		collect = nil //nolint:ineffassign

		ts, _, _ := s.packageUsage(c, repo, d.inUsePkg)
		assert.GreaterOrEqualf(c, ts, startedAt, "%s LastSeenRunning %d predates the service start %d", d.inUsePkg, ts, startedAt)
	}, 5*time.Minute, 15*time.Second, "%s SBOM never reported %s in use before the upgrade", d.name, d.inUsePkg)

	stdout, stderr := s.podExec(d, "sh", "-c", upgradeScript, "sh", d.inUsePkg, d.inUseBin)
	s.T().Logf("PKG-IN-USE[%s] upgrade: stdout=%q stderr=%q", d.name, stdout, stderr)
	upgradedAt, err := strconv.ParseInt(strings.TrimSpace(stdout), 10, 64)
	s.Require().NoErrorf(err, "the upgrade printed %q", stdout)

	s.EventuallyWithTf(func(collect *assert.CollectT) {
		c := &myCollectT{CollectT: collect, errors: []error{}}
		collect = nil //nolint:ineffassign

		// The loop runs the binary every 15s, so a payload that saw the
		// control package run 20s past the upgrade follows runs of the
		// upgraded build.
		control, _ := strconv.ParseInt(s.packageProperty(c, repo, d.controlPkg, propLastSeenRunning), 10, 64)
		require.Greaterf(c, control, upgradedAt+20, "%s LastSeenRunning %d in the newest payload is within 20s of the upgrade at %d", d.controlPkg, control, upgradedAt)

		dpkg, _ := strconv.ParseInt(s.packageProperty(c, repo, "dpkg", propLastSeenRunning), 10, 64)
		inUse, _ := strconv.ParseInt(s.packageProperty(c, repo, d.inUsePkg, propLastSeenRunning), 10, 64)
		s.T().Logf("PKG-IN-USE[%s] upgraded at %d: dpkg LastSeenRunning=%d, %s LastSeenRunning=%d", d.name, upgradedAt, dpkg, d.inUsePkg, inUse)
		assert.GreaterOrEqualf(c, dpkg, upgradedAt, "dpkg LastSeenRunning %d predates the upgrade at %d", dpkg, upgradedAt)
		assert.GreaterOrEqualf(c, inUse, startedAt, "%s LastSeenRunning %d predates the service start %d", d.inUsePkg, inUse, startedAt)
		// dpkg replaces the binary during the second the install takes.
		assert.LessOrEqualf(c, inUse, upgradedAt+5, "%s LastSeenRunning %d follows the upgrade at %d: a run of the upgraded build counted for the image", d.inUsePkg, inUse, upgradedAt)
	}, 6*time.Minute, 20*time.Second, "%s SBOM never showed the usage after the upgrade", d.name)

	// The loop of the service still runs.
	s.podExec(d, "sh", "-c", `kill -0 "$(cat /tmp/inuse.pid)"`)
}

// deleteWorkloadPod deletes the pod of the workload of d and waits for the
// container of the pod that replaces it to run.
func (s *packageInUseSuite) deleteWorkloadPod(d pkgInUseDistro) {
	client := s.Env().KubernetesCluster.Client().CoreV1().Pods(sbomtargets.Namespace)
	selector := metav1.ListOptions{LabelSelector: fields.OneTermEqualSelector("app", d.workload).String()}
	pods, err := client.List(s.T().Context(), selector)
	s.Require().NoErrorf(err, "failed to list the %s pods", d.workload)
	deleted := make(map[string]bool)
	for _, pod := range pods.Items {
		s.Require().NoErrorf(client.Delete(s.T().Context(), pod.Name, metav1.DeleteOptions{}), "failed to delete the %s pod %s", d.workload, pod.Name)
		deleted[pod.Name] = true
	}

	s.Require().EventuallyWithTf(func(c *assert.CollectT) {
		pods, err := client.List(s.T().Context(), selector)
		require.NoErrorf(c, err, "failed to list the %s pods", d.workload)
		running := lo.CountBy(pods.Items, func(pod corev1.Pod) bool {
			return !deleted[pod.Name] && lo.SomeBy(pod.Status.ContainerStatuses, func(status corev1.ContainerStatus) bool {
				return status.Name == "main" && status.State.Running != nil
			})
		})
		assert.Positivef(c, running, "no new %s pod runs yet", d.workload)
	}, 5*time.Minute, 5*time.Second, "the %s pod was never replaced", d.workload)
}

// hostShellNamespace and hostShellContainer name the namespace and the
// container of the pod startHostShell runs, in the namespace of the Agent.
const (
	hostShellNamespace = "datadog"
	hostShellContainer = "shell"
)

// TestHostPackageInUse checks the runtime usage enrichment of the host SBOM: a
// package the host itself runs carries the properties the image SBOMs carry.
// Each subtest runs its own host processes.
func (s *packageInUseSuite) TestHostPackageInUse() {
	shell := s.startHostShell()

	// The first host SBOM waits for the usage of the host, so it holds that of
	// kubelet, which starts with the node before the Agent. A second host SBOM
	// settles which one came first.
	s.Run("first-sbom", func() {
		var first []*cyclonedx_v1_4.Component
		s.EventuallyWithTf(func(c *assert.CollectT) {
			var bodies int
			first, bodies = oldestHostSBOM(c, s.Fakeintake)
			require.GreaterOrEqualf(c, bodies, 2, "a single host SBOM with a body in fake intake yet")
			// 10m: run on its own, the subtest also waits out the Agent start and
			// its first host scans.
		}, 10*time.Minute, 15*time.Second, "the host SBOM never went out twice")

		kubelet := findComponent(first, "kubelet")
		s.Require().NotNil(kubelet, "no kubelet in the first host SBOM")
		ts, _ := lastSeenRunning(kubelet)
		s.T().Logf("PKG-IN-USE[host] first-sbom: kubelet LastSeenRunning=%d", ts)
		s.Positivef(ts, "the first host SBOM went out without the usage of kubelet")
		s.Equalf([]string{"true"}, propertyValues(kubelet.GetProperties(), propRunningAsRoot), "kubelet %s in the first host SBOM", propRunningAsRoot)
	})

	// kubelet starts with the node, before the Agent, so its use comes from
	// the processes the probe finds running when it starts.
	s.Run("daemon", func() {
		s.EventuallyWithTf(func(c *assert.CollectT) {
			kubelet := findComponent(newestHostSBOM(c, s.Fakeintake, time.Time{}), "kubelet")
			require.NotNilf(c, kubelet, "no kubelet in the host SBOM")
			ts, _ := lastSeenRunning(kubelet)
			s.T().Logf("PKG-IN-USE[host] daemon: kubelet LastSeenRunning=%d", ts)
			assert.Positivef(c, ts, "kubelet, running since the node started, is unused")
			assert.Equalf(c, []string{"true"}, propertyValues(kubelet.GetProperties(), propRunningAsRoot), "kubelet %s, kubelet runs as root", propRunningAsRoot)
			// 10m: run on its own, the subtest also waits out the Agent start and
			// its first host scans.
		}, 10*time.Minute, 15*time.Second, "the host SBOM never reported kubelet in use")
	})

	// rpm lists the directories a package owns among its files, and a listing
	// of the license directory of gzip leaves gzip unused. sed, run after the
	// listing, is the positive control: the host SBOM that carries its run
	// carries the listing too.
	s.Run("directory", func() {
		listedAt := s.hostEpoch(shell)

		s.EventuallyWithTf(func(collect *assert.CollectT) {
			c := &myCollectT{CollectT: collect, errors: []error{}}
			collect = nil //nolint:ineffassign

			s.hostExec(c, shell, "ls /usr/share/licenses/gzip >/dev/null && sed --version >/dev/null")

			comps := newestHostSBOM(c, s.Fakeintake, time.Time{})
			sed := findComponent(comps, "sed")
			require.NotNilf(c, sed, "no sed in the host SBOM")
			sedTS, _ := lastSeenRunning(sed)
			require.GreaterOrEqualf(c, sedTS, listedAt, "sed not reported in use yet")
			gzip := findComponent(comps, "gzip")
			require.NotNilf(c, gzip, "no gzip in the host SBOM")
			gzipTS, _ := lastSeenRunning(gzip)
			s.T().Logf("PKG-IN-USE[host] directory: gzip LastSeenRunning=%d, sed LastSeenRunning=%d, listed at %d", gzipTS, sedTS, listedAt)
			assert.Lessf(c, gzipTS, listedAt, "the listing of /usr/share/licenses/gzip put gzip in use")
			// 10m: run on its own, the subtest also waits out the Agent start and
			// its first host scans.
		}, 10*time.Minute, 15*time.Second, "the host SBOM never reported sed in use after the listing")
	})

	// A read of a time zone leaves tzdata unused, as tzdata holds data alone,
	// which no read puts in use, whatever process reads it. The same cat reads
	// crictl, the positive control: the host SBOM that carries the read of
	// crictl carries the read of the time zone too. cat starts two seconds into
	// its unit (see hostExec).
	s.Run("data", func() {
		readAt := s.hostEpoch(shell)

		s.EventuallyWithTf(func(collect *assert.CollectT) {
			c := &myCollectT{CollectT: collect, errors: []error{}}
			collect = nil //nolint:ineffassign

			s.hostExec(c, shell, "sleep 2 && cat /usr/share/zoneinfo/UTC /usr/bin/crictl >/dev/null")

			comps := newestHostSBOM(c, s.Fakeintake, time.Time{})
			criTools := findComponent(comps, "cri-tools")
			require.NotNilf(c, criTools, "no cri-tools in the host SBOM")
			criToolsTS, _ := lastSeenRunning(criTools)
			require.GreaterOrEqualf(c, criToolsTS, readAt, "cri-tools not reported in use since the read of /usr/bin/crictl yet")
			tzdata := findComponent(comps, "tzdata")
			require.NotNilf(c, tzdata, "no tzdata in the host SBOM")
			tzdataTS, _ := lastSeenRunning(tzdata)
			s.T().Logf("PKG-IN-USE[host] data: tzdata LastSeenRunning=%d, cri-tools LastSeenRunning=%d, read at %d", tzdataTS, criToolsTS, readAt)
			assert.Lessf(c, tzdataTS, readAt, "the read of /usr/share/zoneinfo/UTC put tzdata in use")
		}, 5*time.Minute, 15*time.Second, "the host SBOM never reported cri-tools in use after the read of /usr/bin/crictl")
	})

	s.Run("in-use", func() {
		startedAt := s.hostEpoch(shell)

		s.EventuallyWithTf(func(collect *assert.CollectT) {
			c := &myCollectT{CollectT: collect, errors: []error{}}
			collect = nil //nolint:ineffassign

			s.hostExec(c, shell, "gzip --version >/dev/null")

			comps := newestHostSBOM(c, s.Fakeintake, time.Time{})
			gzip := findComponent(comps, "gzip")
			require.NotNilf(c, gzip, "no gzip in the host SBOM")
			ts, present := lastSeenRunning(gzip)
			glibc := findComponent(comps, "glibc")
			require.NotNilf(c, glibc, "no glibc in the host SBOM")
			glibcTS, _ := lastSeenRunning(glibc)
			s.T().Logf("PKG-IN-USE[host] gzip LastSeenRunning=%d present=%v, glibc LastSeenRunning=%d, startedAt=%d", ts, present, glibcTS, startedAt)
			require.Truef(c, present, "gzip carries no %s yet", propLastSeenRunning)
			assert.GreaterOrEqualf(c, ts, startedAt, "gzip LastSeenRunning %d predates the run at %d", ts, startedAt)
			// The loader opens libc.so.6 for every process of the run, and the
			// probe samples those opens.
			assert.GreaterOrEqualf(c, glibcTS, startedAt, "glibc LastSeenRunning %d predates the run at %d", glibcTS, startedAt)
			assert.Equalf(c, []string{"true"}, propertyValues(gzip.GetProperties(), propRunningAsRoot), "gzip %s, the host runs it as root", propRunningAsRoot)
			assert.Equalf(c, []string{"false"}, propertyValues(gzip.GetProperties(), propHasSetSuidBit), "gzip %s, the gzip package ships no setuid binary", propHasSetSuidBit)
			osComp := findOSComponent(comps)
			if osComp == nil {
				osComp = findComponent(comps, "redhat")
			}
			require.NotNilf(c, osComp, "no OS component in the host SBOM")
			assertNoRuntimeProperties(c, "host", osComp)
			// 10m: run on its own, the subtest also waits out the Agent start and
			// its first host scans.
		}, 10*time.Minute, 15*time.Second, "the host SBOM never reported gzip in use")
	})

	s.Run("setuid", func() {
		s.EventuallyWithTf(func(collect *assert.CollectT) {
			c := &myCollectT{CollectT: collect, errors: []error{}}
			collect = nil //nolint:ineffassign

			s.hostExec(c, shell, "su --version >/dev/null")

			utilLinux := findComponent(newestHostSBOM(c, s.Fakeintake, time.Time{}), "util-linux")
			require.NotNilf(c, utilLinux, "no util-linux in the host SBOM")
			suid := propertyValues(utilLinux.GetProperties(), propHasSetSuidBit)
			s.T().Logf("PKG-IN-USE[host] util-linux HasSetSuidBit=%v", suid)
			assert.Equalf(c, []string{"true"}, suid, "util-linux %s, the host ran its setuid su", propHasSetSuidBit)
		}, 5*time.Minute, 15*time.Second, "the host SBOM never reported the setuid su of util-linux")
	})

	// While the usage of the host was recorded for less than its window, the
	// unseen packages lose their runtime properties. Past the window, every
	// package carries them, and the unseen ones read "0".
	s.Run("unobserved", func() {
		s.EventuallyWithTf(func(c *assert.CollectT) {
			open, closed := 0, 0
			for _, sb := range hostUsageSBOMs(c, s.Fakeintake) {
				inWindow, pastWindow := usageWindowOf(sb, usageWindow)
				if inWindow {
					open++
					assertUsageUnknown(c, sb)
				}
				if pastWindow {
					closed++
					assertUsageDefaulted(c, sb)
				}
			}
			s.T().Logf("PKG-IN-USE[host] unobserved: %d host SBOMs in the usage window, %d past it", open, closed)
			require.Positivef(c, closed, "no host SBOM past the usage window yet")
		}, 10*time.Minute, 15*time.Second, "the host SBOMs never gave every package its usage past the usage window")
	})

	// The running kernel runs outside of any process, and the usage recorder
	// records as run by root, at its start, the files of the running kernel and
	// of its loaded modules, which kernel-core and the packages of the modules
	// own, found on the node with modinfo and rpm.
	s.Run("kernel", func() {
		release := strings.TrimSpace(s.hostExec(s.T(), shell, "uname -r"))
		modulePkgs := strings.Fields(s.hostExec(s.T(), shell,
			`for m in $(cut -d" " -f1 /proc/modules); do modinfo -n "$m"; done 2>/dev/null | grep "^/" | xargs -r rpm -qf --qf "%{NAME}\n" 2>/dev/null | grep -v " " | sort -u`))
		s.T().Logf("PKG-IN-USE[host] kernel: release %s, packages of the loaded modules %v", release, modulePkgs)

		s.EventuallyWithTf(func(collect *assert.CollectT) {
			c := &myCollectT{CollectT: collect, errors: []error{}}
			collect = nil //nolint:ineffassign

			comps := newestHostSBOM(c, s.Fakeintake, time.Time{})
			kernel, ok := lo.Find(comps, func(comp *cyclonedx_v1_4.Component) bool {
				return comp.GetName() == "kernel-core" && strings.HasPrefix(release, comp.GetVersion())
			})
			require.Truef(c, ok, "no kernel-core of the running release %s in the host SBOM", release)
			ts, _ := lastSeenRunning(kernel)
			root := propertyValues(kernel.GetProperties(), propRunningAsRoot)
			s.T().Logf("PKG-IN-USE[host] kernel: kernel-core %s LastSeenRunning=%d RunningAsRoot=%v", kernel.GetVersion(), ts, root)
			assert.Positivef(c, ts, "kernel-core %s, the running kernel, not reported in use", kernel.GetVersion())
			assert.Equalf(c, []string{"true"}, root, "kernel-core %s %s", kernel.GetVersion(), propRunningAsRoot)

			for _, name := range modulePkgs {
				running := lo.ContainsBy(comps, func(comp *cyclonedx_v1_4.Component) bool {
					ts, _ := lastSeenRunning(comp)
					return comp.GetName() == name && ts > 0 && lo.Contains(propertyValues(comp.GetProperties(), propRunningAsRoot), "true")
				})
				assert.Truef(c, running, "%s, the package of a loaded module, not reported in use as root", name)
			}
		}, 5*time.Minute, 15*time.Second, "the host SBOM never reported the running kernel in use")
	})

	// A write to the rpm database of the host leaves the usage of the host
	// packages as it is, gzip among them, as the usage comes from the files
	// that ran. With CWS on, the write fires the bundled need_refresh_sbom /
	// refresh_sbom rules, which scan the host packages again for the package
	// fields of CWS.
	s.Run("refresh", func() {
		var used int64
		s.EventuallyWithTf(func(collect *assert.CollectT) {
			c := &myCollectT{CollectT: collect, errors: []error{}}
			collect = nil //nolint:ineffassign

			s.hostExec(c, shell, "gzip --version >/dev/null")

			gzip := findComponent(newestHostSBOM(c, s.Fakeintake, time.Time{}), "gzip")
			require.NotNilf(c, gzip, "no gzip in the host SBOM")
			used, _ = lastSeenRunning(gzip)
			assert.Positivef(c, used, "gzip not reported in use yet")
		}, 5*time.Minute, 15*time.Second, "the host SBOM never reported gzip in use before the write")

		// The rules match a write to an existing file of the package database,
		// so the probe is created first and then written.
		const probe = "/var/lib/rpm/.sbom-refresh-probe"
		s.T().Cleanup(func() { s.hostExec(s.T(), shell, "rm -f "+probe) })
		out := s.hostExec(s.T(), shell, "date +%s && touch "+probe+" && echo probe >> "+probe)
		n, err := strconv.ParseInt(strings.TrimSpace(out), 10, 64)
		s.Require().NoErrorf(err, "date printed %q", out)
		written := time.Unix(n, 0)

		// The host is scanned every minute, so the host SBOM sent two minutes
		// past the write follows a scan of the host packages since.
		s.EventuallyWithTf(func(collect *assert.CollectT) {
			c := &myCollectT{CollectT: collect, errors: []error{}}
			collect = nil //nolint:ineffassign

			gzip := findComponent(newestHostSBOM(c, s.Fakeintake, written.Add(2*time.Minute)), "gzip")
			require.NotNilf(c, gzip, "no gzip in the host SBOM")
			ts, _ := lastSeenRunning(gzip)
			s.T().Logf("PKG-IN-USE[host] refresh: gzip LastSeenRunning=%d, %d before the write at %s", ts, used, written)
			assert.GreaterOrEqualf(c, ts, used, "gzip lost the usage recorded before the write")
		}, 6*time.Minute, 20*time.Second, "the host SBOM never carried gzip after the write")
	})

	// rpm opens each executable it replaces, to clear its file capabilities,
	// right before it renames the new file over it. A process that does the
	// same to /usr/bin/kubeadm leaves kubeadm unused, and its open of
	// /usr/bin/crictl, left in place, puts cri-tools in use. The kubeadm install
	// brings both packages, and nothing runs them afterwards. The new file is
	// created a step earlier: with CWS on, the open of a file renamed right
	// after resolves under the new path. The process opens both files a second
	// and a half after it starts, past the first second of its unit (see
	// hostExec).
	s.Run("replaced", func() {
		const kubeadm = "/usr/bin/kubeadm"
		const restore = "if [ -e " + kubeadm + ".orig ]; then mv -f " + kubeadm + ".orig " + kubeadm + "; fi; rm -f " + kubeadm + ".new"
		s.T().Cleanup(func() { s.hostExec(s.T(), shell, restore) })
		openedAt := s.hostEpoch(shell)

		// Each attempt runs the whole sequence, as the open sampler may drop
		// either open. The new file is created a step ahead of the rename, as
		// the rename hook gives an open under way the path of its target.
		s.EventuallyWithTf(func(collect *assert.CollectT) {
			c := &myCollectT{CollectT: collect, errors: []error{}}
			collect = nil //nolint:ineffassign

			s.hostExec(c, shell, restore+"; ln "+kubeadm+" "+kubeadm+".orig && : > "+kubeadm+".new")
			s.hostExec(c, shell, `python3 -c '
import os, time
time.sleep(1.5)
f = "`+kubeadm+`"
os.close(os.open(f, os.O_RDONLY | os.O_NOFOLLOW))
os.rename(f + ".new", f)
os.close(os.open("/usr/bin/crictl", os.O_RDONLY | os.O_NOFOLLOW))
'`)

			comps := newestHostSBOM(c, s.Fakeintake, time.Time{})
			criTools := findComponent(comps, "cri-tools")
			require.NotNilf(c, criTools, "no cri-tools in the host SBOM")
			criToolsTS, _ := lastSeenRunning(criTools)
			require.GreaterOrEqualf(c, criToolsTS, openedAt, "cri-tools not reported in use since the open of /usr/bin/crictl yet")
			kubeadmComp := findComponent(comps, "kubeadm")
			require.NotNilf(c, kubeadmComp, "no kubeadm in the host SBOM")
			kubeadmTS, _ := lastSeenRunning(kubeadmComp)
			s.T().Logf("PKG-IN-USE[host] replaced: kubeadm LastSeenRunning=%d, cri-tools LastSeenRunning=%d, opened at %d", kubeadmTS, criToolsTS, openedAt)
			assert.Lessf(c, kubeadmTS, openedAt, "the open of %s before its replacement put kubeadm in use", kubeadm)
		}, 5*time.Minute, 15*time.Second, "the host SBOM never reported cri-tools in use after the open of /usr/bin/crictl")
	})
}

// startHostShell runs a privileged pod in the PID namespace of the node, on the
// Agent image and with the image pull secrets of the Agent, and returns its
// name. Kubernetes checks the credentials of a pod even for an image the node
// holds (KEP-2535). The pod goes away with the test.
func startHostShell(t *testing.T, env *environments.Kubernetes) string {
	ctx := t.Context()
	client := env.KubernetesCluster.Client()
	agent := nodeAgent(ctx, t, env)

	privileged := true
	pod, err := client.CoreV1().Pods(hostShellNamespace).Create(ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "sbom-host-shell-"},
		Spec: corev1.PodSpec{
			NodeName:         agent.Spec.NodeName,
			HostPID:          true,
			ImagePullSecrets: agent.Spec.ImagePullSecrets,
			Containers: []corev1.Container{{
				Name:    hostShellContainer,
				Image:   agent.Spec.Containers[0].Image,
				Command: []string{"sleep", "infinity"},
				// Prevent jemalloc workers from making nsenter multithreaded.
				Env: []corev1.EnvVar{
					{Name: "MALLOC_CONF", Value: "background_thread:false"},
				},
				SecurityContext: &corev1.SecurityContext{Privileged: &privileged},
			}},
			RestartPolicy: corev1.RestartPolicyNever,
			Tolerations:   []corev1.Toleration{{Operator: corev1.TolerationOpExists}},
		},
	}, metav1.CreateOptions{})
	require.NoError(t, err, "failed to create the host shell pod")
	t.Cleanup(func() {
		_ = client.CoreV1().Pods(hostShellNamespace).Delete(context.Background(), pod.Name, metav1.DeleteOptions{})
	})

	require.EventuallyWithTf(t, func(c *assert.CollectT) {
		p, err := client.CoreV1().Pods(hostShellNamespace).Get(ctx, pod.Name, metav1.GetOptions{})
		require.NoError(c, err)
		assert.Equal(c, corev1.PodRunning, p.Status.Phase)
	}, 2*time.Minute, 5*time.Second, "host shell pod %s never ran", pod.Name)

	return pod.Name
}

func (s *packageInUseSuite) startHostShell() string {
	return startHostShell(s.T(), s.Env())
}

// nodeAgent returns the Agent pod of the node.
func nodeAgent(ctx context.Context, t require.TestingT, env *environments.Kubernetes) corev1.Pod {
	agents, err := env.KubernetesCluster.Client().CoreV1().Pods("datadog").List(ctx, metav1.ListOptions{
		LabelSelector: fields.OneTermEqualSelector("app", env.Agent.LinuxNodeAgent.LabelSelectors["app"]).String(),
	})
	require.NoError(t, err, "failed to list the Agent pods")
	require.NotEmpty(t, agents.Items, "no Agent pod on the node")
	return agents.Items[0]
}

func (s *packageInUseSuite) nodeAgent(t require.TestingT) corev1.Pod {
	return nodeAgent(s.T().Context(), t, s.Env())
}

// hostExec runs script on the node from shell, as a transient systemd unit
// started in the mount namespace of init, and returns its output. The unit runs
// as root in a cgroup of the host, so its processes are host processes. Most
// opens made in the first second of the unit never reach system-probe, so a
// script whose opens a subtest checks makes them later.
func hostExec(t require.TestingT, env *environments.Kubernetes, shell, script string) string {
	cmd := []string{"nsenter", "-t", "1", "-m", "--", "systemd-run", "--wait", "--pipe", "--quiet", "--collect", "/bin/sh", "-c", script}
	stdout, stderr, err := env.KubernetesCluster.KubernetesClient.PodExec(hostShellNamespace, shell, hostShellContainer, cmd)
	require.NoErrorf(t, err, "host exec %q failed: %s", script, stderr)
	return stdout
}

func (s *packageInUseSuite) hostExec(t require.TestingT, shell, script string) string {
	return hostExec(t, s.Env(), shell, script)
}

// containerLog returns the log of container, a container of the Agent pod,
// since since, a Unix time of the node, with the timestamps of the kubelet.
func containerLog(ctx context.Context, t require.TestingT, env *environments.Kubernetes, container string, since int64) string {
	sinceTime := metav1.NewTime(time.Unix(since, 0))
	logs, err := env.KubernetesCluster.Client().CoreV1().Pods("datadog").GetLogs(nodeAgent(ctx, t, env).Name, &corev1.PodLogOptions{
		Container:  container,
		SinceTime:  &sinceTime,
		Timestamps: true,
	}).DoRaw(ctx)
	require.NoErrorf(t, err, "failed to read the %s log", container)
	return string(logs)
}

// systemProbeLog returns the log of system-probe since since.
func (s *packageInUseSuite) systemProbeLog(t require.TestingT, since int64) string {
	return containerLog(s.T().Context(), t, s.Env(), "system-probe", since)
}

// hostEpoch returns the wall clock of the node (Unix seconds), the clock that
// stamps LastSeenRunning and the kubelet logs.
func hostEpoch(t require.TestingT, env *environments.Kubernetes, shell string) int64 {
	stdout, stderr, err := env.KubernetesCluster.KubernetesClient.PodExec(hostShellNamespace, shell, hostShellContainer, []string{"date", "+%s"})
	require.NoErrorf(t, err, "date failed: %s", stderr)
	n, err := strconv.ParseInt(strings.TrimSpace(stdout), 10, 64)
	require.NoError(t, err, "date printed %q", stdout)
	return n
}

func (s *packageInUseSuite) hostEpoch(shell string) int64 {
	return hostEpoch(s.T(), s.Env(), shell)
}

// fetchSBOMs returns the SBOMs intake holds, parsed from one fetch of its SBOM
// history. Each FilterSBOMs call fetches that whole history again.
func fetchSBOMs(c require.TestingT, intake *fakeintakeclient.Client) *aggregator.SBOMAggregator {
	payloads, err := intake.GetRawPayloads("/api/v2/sbom")
	require.NoErrorf(c, err, "Failed to query fake intake")
	agg := aggregator.NewSBOMAggregator()
	require.NoErrorf(c, agg.UnmarshallPayloads(payloads), "Failed to parse the SBOMs of fake intake")
	return &agg
}

// newestHostSBOM returns the components of the newest full host SBOM intake
// collected after after.
func newestHostSBOM(c require.TestingT, intake *fakeintakeclient.Client, after time.Time) []*cyclonedx_v1_4.Component {
	return newestHostBOM(c, intake, after).GetComponents()
}

// newestHostBOM returns the newest full host SBOM intake collected after
// after.
func newestHostBOM(c require.TestingT, intake *fakeintakeclient.Client, after time.Time) *cyclonedx_v1_4.Bom {
	agg := fetchSBOMs(c, intake)

	newest := after
	var bom *cyclonedx_v1_4.Bom
	for _, id := range agg.GetNames() {
		for _, p := range agg.GetPayloadsByName(id) {
			if p.GetType() != sbom.SBOMSourceType_HOST_FILE_SYSTEM || p.Status != sbom.SBOMStatus_SUCCESS || p.GetCyclonedx() == nil {
				continue
			}
			if p.GetCollectedTime().Before(newest) {
				continue
			}
			newest = p.GetCollectedTime()
			bom = p.GetCyclonedx()
		}
	}
	require.NotEmptyf(c, bom.GetComponents(), "no host SBOM with a body collected after %s in fake intake yet", after)
	return bom
}

// usageSBOM is an SBOM with a body as the fake intake received it, with the
// start of the usage it carries, if it holds one.
type usageSBOM struct {
	collected  time.Time
	since      time.Time
	components []*cyclonedx_v1_4.Component
}

func newUsageSBOM(collected time.Time, bom *cyclonedx_v1_4.Bom) usageSBOM {
	return usageSBOM{collected: collected, since: usageObservedSince(bom), components: bom.GetComponents()}
}

// usageObservedSince returns the start of the usage bom carries, or the zero
// time.
func usageObservedSince(bom *cyclonedx_v1_4.Bom) time.Time {
	for _, p := range bom.GetMetadata().GetProperties() {
		if p.GetName() != propUsageObservedSince {
			continue
		}
		if seconds, err := strconv.ParseInt(p.GetValue(), 10, 64); err == nil {
			return time.Unix(seconds, 0)
		}
	}
	return time.Time{}
}

// isEnriched reports whether bom went through the runtime enrichment merge: it
// holds the start of its usage, or a component carries its usage. In the usage
// window of its workload, an SBOM whose packages are all unseen holds the start
// alone.
func isEnriched(bom *cyclonedx_v1_4.Bom) bool {
	return !usageObservedSince(bom).IsZero() || lo.SomeBy(bom.GetComponents(), func(comp *cyclonedx_v1_4.Component) bool {
		_, ok := lastSeenRunning(comp)
		return ok
	})
}

// usageWindowOf tells whether sb went out while the usage window of its
// workload, window long, was open, or once it had closed. Around the end of the
// window, which the latency of the sends and the skew of the clocks blur, both
// read false.
func usageWindowOf(sb usageSBOM, window time.Duration) (open, closed bool) {
	if sb.since.IsZero() {
		return false, false
	}
	return sb.collected.Before(sb.since.Add(window - 10*time.Second)), !sb.collected.Before(sb.since.Add(window + 30*time.Second))
}

// hostUsageSBOMs returns the host SBOMs with a body the fake intake holds.
func hostUsageSBOMs(c require.TestingT, intake *fakeintakeclient.Client) []usageSBOM {
	agg := fetchSBOMs(c, intake)

	var sboms []usageSBOM
	for _, id := range agg.GetNames() {
		for _, p := range agg.GetPayloadsByName(id) {
			if p.GetType() != sbom.SBOMSourceType_HOST_FILE_SYSTEM || p.Status != sbom.SBOMStatus_SUCCESS || p.GetCyclonedx() == nil {
				continue
			}
			sboms = append(sboms, newUsageSBOM(p.GetCollectedTime(), p.GetCyclonedx()))
		}
	}
	return sboms
}

// repoUsageSBOMs returns the successful SBOMs with a body of the images of repo.
func (s *packageInUseSuite) repoUsageSBOMs(c require.TestingT, repo string) []usageSBOM {
	agg := fetchSBOMs(c, s.Fakeintake)

	var sboms []usageSBOM
	for _, id := range agg.GetNames() {
		if !strings.Contains(id, repo+"@") {
			continue
		}
		for _, p := range agg.GetPayloadsByName(id) {
			if p.GetType() != sbom.SBOMSourceType_CONTAINER_IMAGE_LAYERS || p.Status != sbom.SBOMStatus_SUCCESS || p.GetCyclonedx() == nil {
				continue
			}
			sboms = append(sboms, newUsageSBOM(p.GetCollectedTime(), p.GetCyclonedx()))
		}
	}
	return sboms
}

// isOSPackage reports whether comp is a package of the dpkg, rpm or apk
// databases, the packages runtime usage covers.
func isOSPackage(comp *cyclonedx_v1_4.Component) bool {
	for _, prefix := range []string{"pkg:deb/", "pkg:rpm/", "pkg:apk/"} {
		if strings.HasPrefix(comp.GetPurl(), prefix) {
			return true
		}
	}
	return false
}

// assertUsageUnknown checks that sb, sent in the usage window of its workload,
// leaves the usage of the unseen packages unknown: every LastSeenRunning it
// holds is a positive timestamp, and a package carries its other runtime
// properties with LastSeenRunning alone.
func assertUsageUnknown(c assert.TestingT, sb usageSBOM) {
	for _, comp := range sb.components {
		if ts, ok := lastSeenRunning(comp); ok {
			assert.Positivef(c, ts, "%s reads %s 0 in the usage window, in the SBOM of %s", comp.GetName(), propLastSeenRunning, sb.collected)
			continue
		}
		assert.Emptyf(c, propertyValues(comp.GetProperties(), propHasSetSuidBit), "%s carries %s without %s, in the SBOM of %s", comp.GetName(), propHasSetSuidBit, propLastSeenRunning, sb.collected)
		assert.Emptyf(c, propertyValues(comp.GetProperties(), propRunningAsRoot), "%s carries %s without %s, in the SBOM of %s", comp.GetName(), propRunningAsRoot, propLastSeenRunning, sb.collected)
	}
}

// assertUsageDefaulted checks that sb, a host SBOM sent past the usage window,
// gives most OS packages their usage, some of them "0". A package carries all
// three runtime properties, or none when the index of the SBOM holds no file of
// it.
func assertUsageDefaulted(c assert.TestingT, sb usageSBOM) {
	carried, unknown, unused := 0, 0, 0
	for _, comp := range sb.components {
		if !isOSPackage(comp) {
			continue
		}
		n := 0
		for _, name := range []string{propLastSeenRunning, propHasSetSuidBit, propRunningAsRoot} {
			if len(propertyValues(comp.GetProperties(), name)) > 0 {
				n++
			}
		}
		switch n {
		case 0:
			unknown++
		case 3:
			carried++
			if ts, _ := lastSeenRunning(comp); ts == 0 {
				unused++
			}
		default:
			assert.Failf(c, "partial usage", "%s carries %d of the 3 runtime properties past the usage window, in the SBOM of %s", comp.GetName(), n, sb.collected)
		}
	}
	assert.Greaterf(c, carried, unknown, "%d OS packages carry their usage and %d none past the usage window, in the SBOM of %s", carried, unknown, sb.collected)
	assert.Positivef(c, unused, "no package reads %s 0 past the usage window, in the SBOM of %s", propLastSeenRunning, sb.collected)
}

// oldestHostSBOM returns the components of the first host SBOM with a body the
// fake intake received, and how many host SBOMs with a body it holds.
func oldestHostSBOM(c require.TestingT, intake *fakeintakeclient.Client) ([]*cyclonedx_v1_4.Component, int) {
	agg := fetchSBOMs(c, intake)

	var oldest time.Time
	var components []*cyclonedx_v1_4.Component
	bodies := 0
	for _, id := range agg.GetNames() {
		for _, p := range agg.GetPayloadsByName(id) {
			if p.GetType() != sbom.SBOMSourceType_HOST_FILE_SYSTEM || p.Status != sbom.SBOMStatus_SUCCESS || p.GetCyclonedx() == nil {
				continue
			}
			bodies++
			if components != nil && !p.GetCollectedTime().Before(oldest) {
				continue
			}
			oldest = p.GetCollectedTime()
			components = p.GetCyclonedx().Components
		}
	}
	require.NotEmptyf(c, components, "no host SBOM with a body in fake intake yet")
	return components, bodies
}

// runOutOfScopeComponents asserts the runtime properties the components beyond
// the OS packages carry. The operating-system component of an image holds no
// file, and carries none of them. An application package carries the three, with
// a positive LastSeenRunning, once a file of it ran, and none before: its usage
// comes from its runs alone.
//
// Every image SBOM holds one operating-system component, so every enriched image
// exercises this. The phase stands alone, which suits the leaf-test retry loop in
// tasks/new_e2e_tests.py: it reads whatever enriched payloads the fake intake
// holds, and the Agent's own containers and the control plane keep it supplied.
func (s *packageInUseSuite) runOutOfScopeComponents() {
	s.EventuallyWithTf(func(collect *assert.CollectT) {
		c := &myCollectT{CollectT: collect, errors: []error{}}
		collect = nil //nolint:ineffassign

		images := s.enrichedImages(c)
		require.NotEmptyf(c, images, "no runtime-enriched container SBOM in fake intake")

		for _, img := range images {
			apps := applicationComponents(img.components)
			s.T().Logf("PKG-IN-USE[scope] id=%q components=%d application=%d", img.id, len(img.components), len(apps))

			if osComp := findOSComponent(img.components); osComp != nil {
				assertNoRuntimeProperties(c, img.id, osComp)
			}
			for _, comp := range apps {
				assertApplicationUsage(c, img.id, comp)
			}
		}
		// 15m: run on its own, the phase waits out the first enrichment, which
		// lands ~10-15m in, once the overlayfs Trivy SBOMs reach workloadmeta.
	}, 15*time.Minute, 15*time.Second, "runtime properties kept landing on components the recorder cannot observe")
}

func assertNoRuntimeProperties(c assert.TestingT, id string, comp *cyclonedx_v1_4.Component) {
	for _, name := range []string{propLastSeenRunning, propHasSetSuidBit, propRunningAsRoot} {
		assert.Emptyf(c, propertyValues(comp.GetProperties(), name),
			"%s %q carries %s in %s, but holds no file", comp.GetType(), comp.GetName(), name, id)
	}
}

// assertApplicationUsage checks that comp, an application package, carries the
// three runtime properties with a positive LastSeenRunning, or none.
func assertApplicationUsage(c assert.TestingT, id string, comp *cyclonedx_v1_4.Component) {
	carried := 0
	for _, name := range []string{propLastSeenRunning, propHasSetSuidBit, propRunningAsRoot} {
		if len(propertyValues(comp.GetProperties(), name)) > 0 {
			carried++
		}
	}
	if carried == 0 {
		return
	}
	assert.Equalf(c, 3, carried, "%s %q carries %d of the 3 runtime properties in %s", comp.GetType(), comp.GetName(), carried, id)
	ts, _ := lastSeenRunning(comp)
	assert.Positivef(c, ts, "%s %q reads %s %d in %s, while its usage comes from its runs", comp.GetType(), comp.GetName(), propLastSeenRunning, ts, id)
}

// enrichedImage holds the components of one image's newest enriched payload.
type enrichedImage struct {
	id         string
	components []*cyclonedx_v1_4.Component
}

// enrichedImages returns, for every container image in the fake intake, the
// components of its newest payload carrying a LastSeenRunning property. That
// property marks the payloads the enrichment merge has been through, which are
// the ones worth asserting on.
func (s *packageInUseSuite) enrichedImages(c *myCollectT) []enrichedImage {
	agg := fetchSBOMs(c, s.Fakeintake)

	var images []enrichedImage
	for _, id := range agg.GetNames() {
		var newest time.Time
		var components []*cyclonedx_v1_4.Component
		for _, p := range agg.GetPayloadsByName(id) {
			if p.GetType() != sbom.SBOMSourceType_CONTAINER_IMAGE_LAYERS || p.Status != sbom.SBOMStatus_SUCCESS || p.GetCyclonedx() == nil {
				continue
			}
			if p.GetCollectedTime().Before(newest) {
				continue
			}
			comps := p.GetCyclonedx().Components
			if !lo.SomeBy(comps, func(comp *cyclonedx_v1_4.Component) bool {
				_, enriched := lastSeenRunning(comp)
				return enriched
			}) {
				continue
			}
			newest = p.GetCollectedTime()
			components = comps
		}

		if len(components) > 0 {
			images = append(images, enrichedImage{id: id, components: components})
		}
	}
	return images
}

// packageUsage returns, across every successful container-image SBOM payload for
// the given repo retained by fakeintake, the highest LastSeenRunning timestamp
// reported for the named package's component (newest access wins), whether that
// property was present on any payload, and the names of all components currently
// reported as in use (a diagnostic for when the targeted package is not the one
// that flipped).
func (s *packageInUseSuite) packageUsage(c *myCollectT, repo, pkg string) (maxTS int64, present bool, inUse []string) {
	agg := fetchSBOMs(c, s.Fakeintake)
	ids := lo.Filter(agg.GetNames(), func(id string, _ int) bool { return strings.Contains(id, repo+"@") })
	if len(ids) == 0 {
		s.dumpSBOMInventory(agg)
	}
	require.NotEmptyf(c, ids, "No SBOM id for %s yet", repo)

	payloads := lo.FlatMap(ids, func(id string, _ int) []*aggregator.SBOMPayload {
		return agg.GetPayloadsByName(id)
	})
	payloads = lo.Filter(payloads, func(p *aggregator.SBOMPayload, _ int) bool {
		return p.GetType() == sbom.SBOMSourceType_CONTAINER_IMAGE_LAYERS &&
			p.Status == sbom.SBOMStatus_SUCCESS && p.GetCyclonedx() != nil
	})
	require.NotEmptyf(c, payloads, "No successful container SBOM for %s yet", repo)

	seen := map[string]struct{}{}
	for _, p := range payloads {
		for _, comp := range p.GetCyclonedx().Components {
			ts, ok := lastSeenRunning(comp)
			if !ok {
				continue
			}
			if comp.GetName() == pkg {
				present = true
				if ts > maxTS {
					maxTS = ts
				}
			}
			if ts > 0 {
				if _, dup := seen[comp.GetName()]; !dup {
					seen[comp.GetName()] = struct{}{}
					inUse = append(inUse, comp.GetName())
				}
			}
		}
	}
	return maxTS, present, inUse
}

// packageProperty returns the value of the named runtime property on the given
// package's component from the most recently collected SBOM payload for the
// repo, or "" if absent.
func (s *packageInUseSuite) packageProperty(c require.TestingT, repo, pkg, name string) string {
	agg := fetchSBOMs(c, s.Fakeintake)
	ids := lo.Filter(agg.GetNames(), func(id string, _ int) bool { return strings.Contains(id, repo+"@") })
	var value string
	var newest time.Time
	for _, id := range ids {
		for _, p := range agg.GetPayloadsByName(id) {
			if p.GetType() != sbom.SBOMSourceType_CONTAINER_IMAGE_LAYERS || p.Status != sbom.SBOMStatus_SUCCESS || p.GetCyclonedx() == nil {
				continue
			}
			if comp := findComponent(p.GetCyclonedx().Components, pkg); comp != nil {
				if vals := propertyValues(comp.GetProperties(), name); len(vals) > 0 && !p.GetCollectedTime().Before(newest) {
					newest = p.GetCollectedTime()
					value = vals[len(vals)-1]
				}
			}
		}
	}
	return value
}

// imagePayloads summarises, for one container image, what the fake intake holds:
// the newest enriched payload, and the largest component count seen on a payload
// the enrichment had yet to touch.
type imagePayloads struct {
	id           string
	rootRef      string // bom-ref of the image itself, the root of the dependency graph
	components   []*cyclonedx_v1_4.Component
	dependencies []*cyclonedx_v1_4.Dependency
	rawCount     int
}

// danglingRefs returns the dependency refs of the payload that resolve to no
// component. The image itself roots the dependency graph and rides in the BOM
// metadata, so its ref resolves too, as do those of nested components.
func danglingRefs(img imagePayloads) []string {
	refs := make(map[string]struct{}, len(img.components)+1)
	if img.rootRef != "" {
		refs[img.rootRef] = struct{}{}
	}
	collectBomRefs(refs, img.components)

	var dangling []string
	for _, dep := range img.dependencies {
		if _, ok := refs[dep.GetRef()]; !ok {
			dangling = append(dangling, dep.GetRef())
		}
	}
	return dangling
}

func collectBomRefs(refs map[string]struct{}, comps []*cyclonedx_v1_4.Component) {
	for _, comp := range comps {
		refs[comp.GetBomRef()] = struct{}{}
		collectBomRefs(refs, comp.GetComponents())
	}
}

// runComponentListPreserved asserts the enrichment merge annotates the image SBOM
// and leaves its shape alone. The merge rebuilds the component list every round,
// so a component dropped there vanishes from the payload the backend sees while
// the dependency graph, carried over as it stands, goes on referencing it.
//
// The phase stands alone, which suits the leaf-test retry loop in
// tasks/new_e2e_tests.py: it reads whatever enriched payloads the fake intake
// holds, and the Agent's own containers and the control plane keep it supplied
// with the richest ones on the node.
func (s *packageInUseSuite) runComponentListPreserved() {
	s.EventuallyWithTf(func(collect *assert.CollectT) {
		c := &myCollectT{CollectT: collect, errors: []error{}}
		collect = nil //nolint:ineffassign

		images := s.imagePayloads(c)
		require.NotEmptyf(c, images, "no runtime-enriched container SBOM in fake intake")

		for _, img := range images {
			// Components sharing a name and version are what a merge keyed on those
			// two collapses, so log how many groups this image holds: that says how
			// much bite the assertions below have here.
			groups := map[string]int{}
			for _, comp := range img.components {
				groups[comp.GetName()+"@"+comp.GetVersion()]++
			}
			repeated := lo.CountBy(lo.Values(groups), func(n int) bool { return n > 1 })
			dangling := danglingRefs(img)
			s.T().Logf("PKG-IN-USE[shape] id=%q components=%d raw=%d dependencies=%d repeated_name_version=%d dangling_refs=%d",
				img.id, len(img.components), img.rawCount, len(img.dependencies), repeated, len(dangling))

			assert.GreaterOrEqualf(c, len(img.components), img.rawCount,
				"enriched %s has %d components, fewer than the %d of its un-enriched payload", img.id, len(img.components), img.rawCount)
			assert.Emptyf(c, dangling,
				"dependency refs of %s resolve to no component, the merge dropped them: %v", img.id, dangling)
		}
		// 15m: run on its own, the phase waits out the first enrichment, which
		// lands ~10-15m in, once the overlayfs Trivy SBOMs reach workloadmeta.
	}, 15*time.Minute, 15*time.Second, "the enrichment merge kept reshaping the component list")
}

// imagePayloads walks every container image payload in the fake intake and returns
// one entry per image whose SBOM has been enriched. isEnriched marks the payloads
// the merge has been through, which leaves the raw Trivy ones as the baseline to
// compare against.
func (s *packageInUseSuite) imagePayloads(c *myCollectT) []imagePayloads {
	agg := fetchSBOMs(c, s.Fakeintake)

	var images []imagePayloads
	for _, id := range agg.GetNames() {
		img := imagePayloads{id: id}
		var newest time.Time
		for _, p := range agg.GetPayloadsByName(id) {
			if p.GetType() != sbom.SBOMSourceType_CONTAINER_IMAGE_LAYERS || p.Status != sbom.SBOMStatus_SUCCESS || p.GetCyclonedx() == nil {
				continue
			}
			comps := p.GetCyclonedx().Components
			if !isEnriched(p.GetCyclonedx()) {
				img.rawCount = max(img.rawCount, len(comps))
				continue
			}
			if p.GetCollectedTime().Before(newest) {
				continue
			}
			newest = p.GetCollectedTime()
			img.components = comps
			img.dependencies = p.GetCyclonedx().Dependencies
			img.rootRef = p.GetCyclonedx().GetMetadata().GetComponent().GetBomRef()
		}

		if len(img.components) > 0 {
			images = append(images, img)
		}
	}
	return images
}

// repoPayloads counts the successful SBOM payloads of the images of repo sent
// in use, enriched with runtime usage and raw.
func (s *packageInUseSuite) repoPayloads(c require.TestingT, repo string) (enriched, raw int) {
	agg := fetchSBOMs(c, s.Fakeintake)

	for _, id := range agg.GetNames() {
		if !strings.Contains(id, repo+"@") {
			continue
		}
		for _, p := range agg.GetPayloadsByName(id) {
			if p.GetType() != sbom.SBOMSourceType_CONTAINER_IMAGE_LAYERS || p.Status != sbom.SBOMStatus_SUCCESS || p.GetCyclonedx() == nil || !p.GetInUse() {
				continue
			}
			if isEnriched(p.GetCyclonedx()) {
				enriched++
			} else {
				raw++
			}
		}
	}
	return enriched, raw
}

// startInUseService launches, inside the workload pod, a detached loop that
// repeatedly executes the in-use binary so the package is continuously seen
// running. The loop's pid is recorded so stopInUseService can stop it.
func (s *packageInUseSuite) startInUseService(d pkgInUseDistro) {
	// Run the binary every 15s, past the 10s enrichment interval, so that the
	// recorder reports each run and LastSeenRunning follows them.
	script := fmt.Sprintf(`nohup sh -c 'echo $$ > /tmp/inuse.pid; while true; do %s --version >/dev/null 2>&1; sleep 15; done' </dev/null >/dev/null 2>&1 &`, d.inUseBin)
	stdout, stderr := s.podExec(d, "sh", "-c", script)
	s.T().Logf("PKG-IN-USE[%s] start service: stdout=%q stderr=%q", d.name, stdout, stderr)
}

// stopInUseService stops the in-use loop started by startInUseService.
func (s *packageInUseSuite) stopInUseService(d pkgInUseDistro) {
	stdout, stderr := s.podExec(d, "sh", "-c", `kill "$(cat /tmp/inuse.pid)" 2>/dev/null; rm -f /tmp/inuse.pid; echo stopped`)
	s.T().Logf("PKG-IN-USE[%s] stop service: stdout=%q stderr=%q", d.name, stdout, stderr)
}

// startSecurityProbes launches, inside the workload pod, a detached loop that
// exercises the security properties the in-use phases leave uncovered:
//   - suidCmd execs the distro's setuid-root binary as root, so the recorder
//     records HasSetSuidBit on suidPkg;
//   - stickyCmd, when set, execs a NON-setuid binary of the SAME suidPkg, so a
//     correct (sticky) stamp keeps HasSetSuidBit true rather than clearing it;
//   - nonRootCmd runs a nonRootPkg binary as the unprivileged nobody user, so its
//     RunningAsRoot stays false.
func (s *packageInUseSuite) startSecurityProbes(d pkgInUseDistro) {
	body := d.suidCmd + "; "
	if d.stickyCmd != "" {
		body += d.stickyCmd + "; "
	}
	body += d.nonRootCmd + "; "
	script := `nohup sh -c 'echo $$ > /tmp/secprobe.pid; while true; do ` + body + `sleep 15; done' </dev/null >/dev/null 2>&1 &`
	stdout, stderr := s.podExec(d, "sh", "-c", script)
	s.T().Logf("PKG-IN-USE[%s] start security probes: stdout=%q stderr=%q", d.name, stdout, stderr)
}

// stopSecurityProbes stops the loop started by startSecurityProbes.
func (s *packageInUseSuite) stopSecurityProbes(d pkgInUseDistro) {
	stdout, stderr := s.podExec(d, "sh", "-c", `kill "$(cat /tmp/secprobe.pid)" 2>/dev/null; rm -f /tmp/secprobe.pid; echo stopped`)
	s.T().Logf("PKG-IN-USE[%s] stop security probes: stdout=%q stderr=%q", d.name, stdout, stderr)
}

// triggerSBOMRefresh writes the package database so the bundled need_refresh_sbom
// / refresh_sbom rules fire and the workload is re-scanned. The rules match a
// write to an existing file under the package DB dir but not the O_CREAT of a
// brand-new file (its path is not resolved at the open probe), so the probe file
// is created first and then written: the second open, on the now-existing path,
// is what fires the rule.
func (s *packageInUseSuite) triggerSBOMRefresh(d pkgInUseDistro) {
	s.podExec(d, "touch", d.dbProbe)
	stdout, stderr := s.podExec(d, "sh", "-c", "echo probe >> "+d.dbProbe)
	s.T().Logf("PKG-IN-USE[%s] refresh trigger: stdout=%q stderr=%q", d.name, stdout, stderr)
}

// nodeEpoch returns the workload node's wall clock (Unix seconds), read from the
// pod so it shares the clock that stamps LastSeenRunning.
func (s *packageInUseSuite) nodeEpoch(d pkgInUseDistro) int64 {
	stdout, _ := s.podExec(d, "date", "+%s")
	n, _ := strconv.ParseInt(strings.TrimSpace(stdout), 10, 64)
	return n
}

// podExec runs cmd in the given workload pod's container and returns stdout/stderr.
func (s *packageInUseSuite) podExec(d pkgInUseDistro, cmd ...string) (string, string) {
	return s.workloadExec(s.T(), d.workload, cmd...)
}

// workloadExec runs cmd in the container of the pod of workload and returns its
// stdout and stderr.
func (s *packageInUseSuite) workloadExec(t require.TestingT, workload string, cmd ...string) (string, string) {
	pods, err := s.Env().KubernetesCluster.Client().CoreV1().Pods(sbomtargets.Namespace).List(context.Background(), metav1.ListOptions{
		LabelSelector: fields.OneTermEqualSelector("app", workload).String(),
	})
	require.NoErrorf(t, err, "failed to list %s workload pods", workload)
	require.NotEmptyf(t, pods.Items, "no %s workload pod found in namespace %s", workload, sbomtargets.Namespace)

	stdout, stderr, err := s.Env().KubernetesCluster.KubernetesClient.PodExec(sbomtargets.Namespace, pods.Items[0].Name, "main", cmd)
	require.NoErrorf(t, err, "pod exec failed: %s", stderr)
	return stdout, stderr
}

// stopSystemProbe stops system-probe on the node, found by the name of its
// process, and fails when no process has that name.
const stopSystemProbe = "pkill -x system-probe"

// idleWorkloads are the SBOM workloads whose main process is tail, with the
// package of their tail, and latch, a command of another package, whose run
// makes system-probe send the SBOM of the workload again. The suite runs other
// commands in some of them, which leave the package of tail alone.
var idleWorkloads = []struct {
	workload, repo, pkg string
	latch               []string
}{
	{"sbom-python", "python", "coreutils", []string{"getent", "hosts", "localhost"}},
	{"sbom-node", "node", "coreutils", []string{"getent", "hosts", "localhost"}},
	{"sbom-ruby", "ruby", "coreutils", []string{"getent", "hosts", "localhost"}},
	{"sbom-golang", "golang", "busybox", []string{"apk", "--version"}},
}

// TestRepoTagsOfEnrichedImage names an image whose SBOM carries runtime usage,
// then removes the name, and checks that every SBOM the Agent sends for the
// image lists in its CycloneDX metadata the repo tags it reports. Its name runs
// it before the TestZZ tests, which restart system-probe and flush the fake
// intake.
func (s *packageInUseSuite) TestRepoTagsOfEnrichedImage() {
	t := s.T()
	d, found := lo.Find(pkgInUseDistros, func(d pkgInUseDistro) bool { return d.name == "ubi9" })
	s.Require().True(found, "no ubi9 workload")
	const alias = "sbom-e2e-alias"
	name := d.repo + ":" + alias
	s.keepActive(d)

	payloads := func(c require.TestingT) []*aggregator.SBOMPayload {
		agg := fetchSBOMs(c, s.Fakeintake)
		var ps []*aggregator.SBOMPayload
		for _, id := range agg.GetNames() {
			if !strings.HasPrefix(id, d.repo+"@") {
				continue
			}
			for _, p := range agg.GetPayloadsByName(id) {
				if p.GetType() == sbom.SBOMSourceType_CONTAINER_IMAGE_LAYERS && p.Status == sbom.SBOMStatus_SUCCESS && p.GetCyclonedx() != nil {
					ps = append(ps, p)
				}
			}
		}
		return ps
	}
	enriched := func(p *aggregator.SBOMPayload) bool {
		return lo.ContainsBy(p.GetCyclonedx().GetComponents(), func(comp *cyclonedx_v1_4.Component) bool {
			_, ok := lastSeenRunning(comp)
			return ok
		})
	}

	// start is the newest SBOM of the image fakeintake holds when the test
	// starts, so that the checks below read the SBOMs sent during the test.
	var start time.Time
	for _, p := range payloads(t) {
		if p.GetCollectedTime().After(start) {
			start = p.GetCollectedTime()
		}
	}
	var repoDigest string
	s.Require().EventuallyWithTf(func(c *assert.CollectT) {
		repoDigest = ""
		for _, p := range payloads(c) {
			if p.GetCollectedTime().After(start) && enriched(p) && len(p.GetRepoDigests()) > 0 {
				repoDigest = p.GetRepoDigests()[0]
			}
		}
		assert.NotEmptyf(c, repoDigest, "no %s SBOM with usage since %s yet", d.name, start)
	}, 14*time.Minute, 15*time.Second, "%s SBOMs never carried usage", d.name)

	// consistent returns the SBOMs of the image collected after start, and
	// checks that each lists in its metadata the tags of the repo it reports.
	consistent := func(c *assert.CollectT) []*aggregator.SBOMPayload {
		var later []*aggregator.SBOMPayload
		for _, p := range payloads(c) {
			if !p.GetCollectedTime().After(start) {
				continue
			}
			later = append(later, p)
			var listed []string
			for _, repoTag := range propertyValues(p.GetCyclonedx().GetMetadata().GetComponent().GetProperties(), propRepoTag) {
				if tag, ok := strings.CutPrefix(repoTag, d.repo+":"); ok {
					listed = append(listed, tag)
				}
			}
			assert.ElementsMatchf(c, p.GetRepoTags(), listed, "the %s SBOM collected at %s reports the tags %v and lists %v", d.name, p.GetCollectedTime(), p.GetRepoTags(), listed)
		}
		return later
	}

	shell := s.startHostShell()
	t.Cleanup(func() {
		s.hostExec(t, shell, "ctr -n k8s.io images rm "+name+" >/dev/null 2>&1 || true")
	})
	s.hostExec(t, shell, "ctr -n k8s.io images tag "+repoDigest+" "+name)
	if !s.EventuallyWithTf(func(c *assert.CollectT) {
		named := lo.Filter(consistent(c), func(p *aggregator.SBOMPayload, _ int) bool {
			return enriched(p) && slices.Contains(p.GetRepoTags(), alias)
		})
		assert.NotEmptyf(c, named, "no %s SBOM with usage and the tag %s yet", d.name, alias)
	}, 5*time.Minute, 10*time.Second, "%s SBOMs never listed %s", d.name, name) {
		return
	}

	s.hostExec(t, shell, "ctr -n k8s.io images rm "+name)
	var removed time.Time
	for _, p := range payloads(t) {
		if p.GetCollectedTime().After(removed) {
			removed = p.GetCollectedTime()
		}
	}
	s.EventuallyWithTf(func(c *assert.CollectT) {
		unnamed := lo.Filter(consistent(c), func(p *aggregator.SBOMPayload, _ int) bool {
			return enriched(p) && p.GetCollectedTime().After(removed) && !slices.Contains(p.GetRepoTags(), alias)
		})
		assert.NotEmptyf(c, unnamed, "no %s SBOM with usage since the removal of %s yet", d.name, name)
	}, 5*time.Minute, 10*time.Second, "%s SBOMs never dropped %s", d.name, name)
}

// TestZZRunningBeforeSystemProbe checks that system-probe credits the packages
// of the containers running when it starts. It stops system-probe in the Agent
// pod, which the kubelet restarts while the core agent keeps the SBOMs of the
// images, and checks that the package of tail, the only process of the idle
// workloads, reads in use from then on. The restart fails the restart count
// check of WaitForAgentReady, so the test runs last, after
// TestZZDumpAgentDiagnostics, and deletes the Agent pod when it ends, for a
// later run on the same stack to start from a new pod. A suite that collects
// coverage keeps the pod for its teardown.
func (s *packageInUseSuite) TestZZRunningBeforeSystemProbe() {
	t := s.T()
	shell := s.startHostShell()
	agent := s.nodeAgent(t)
	restarts := systemProbeStatus(t, agent).RestartCount

	// The restart resets the coverage counters of system-probe, so a suite
	// that collects coverage saves them first, and its teardown saves those of
	// the new process next to them.
	on, _ := runner.GetProfile().ParamStore().GetBoolWithDefault(parameters.CoveragePipeline, false)
	dir, _ := runner.GetProfile().ParamStore().GetWithDefault(parameters.CoverageOutDir, "")
	if on && dir != "" {
		s.Require().NoError(s.SaveCoverage(dir), "save the coverage before the restart of system-probe")
	} else {
		t.Cleanup(func() {
			if err := s.Env().KubernetesCluster.Client().CoreV1().Pods(agent.Namespace).Delete(context.Background(), agent.Name, metav1.DeleteOptions{}); err != nil {
				t.Logf("failed to delete the Agent pod %s: %v", agent.Name, err)
			}
		})
	}

	// The fake intake holds the reports of every test of the suite by now, and
	// its queries slow down with them. Only the reports sent after the restart
	// count here.
	s.Require().EventuallyWithTf(func(c *assert.CollectT) {
		require.NoError(c, s.Fakeintake.FlushServerAndResetAggregators(), "flush the fake intake")
	}, 2*time.Minute, 10*time.Second, "the fake intake never flushed its payloads")

	stoppedAt := s.hostEpoch(shell)
	s.hostExec(t, shell, stopSystemProbe)

	// Usage recorded from restartedAt on comes from the new system-probe.
	var restartedAt int64
	s.Require().EventuallyWithTf(func(c *assert.CollectT) {
		status := systemProbeStatus(c, s.nodeAgent(c))
		require.Greaterf(c, status.RestartCount, restarts, "system-probe restarted %d times", status.RestartCount)
		require.NotNilf(c, status.State.Running, "system-probe waits to run again")
		restartedAt = status.State.Running.StartedAt.Unix()
	}, 5*time.Minute, 5*time.Second, "the kubelet never restarted system-probe")

	// The workloads share one deadline, so the test waits ten minutes at most
	// for all of them.
	deadline := time.Now().Add(10 * time.Minute)
	for _, w := range idleWorkloads {
		s.Run(w.repo, func() {
			s.Require().Lessf(s.workloadStart(w.workload), stoppedAt, "%s started after system-probe stopped", w.workload)

			s.EventuallyWithTf(func(collect *assert.CollectT) {
				c := &myCollectT{CollectT: collect, errors: []error{}}
				collect = nil //nolint:ineffassign

				s.workloadExec(c, w.workload, w.latch...)
				ts, present, _ := s.packageUsage(c, w.repo, w.pkg)
				require.Truef(c, present, "%s carries no %s property", w.pkg, propLastSeenRunning)
				s.T().Logf("PKG-IN-USE[%s] restart: %s LastSeenRunning=%d restartedAt=%d", w.repo, w.pkg, ts, restartedAt)
				assert.GreaterOrEqualf(c, ts, restartedAt, "%s LastSeenRunning %d predates the restart of system-probe at %d", w.pkg, ts, restartedAt)
			}, max(time.Until(deadline), 30*time.Second), 15*time.Second, "the %s SBOM never reported %s in use after the restart of system-probe", w.repo, w.pkg)
		})
	}
}

// systemProbeStatus returns the status of the system-probe container of agent.
func systemProbeStatus(t require.TestingT, agent corev1.Pod) corev1.ContainerStatus {
	status, ok := lo.Find(agent.Status.ContainerStatuses, func(status corev1.ContainerStatus) bool {
		return status.Name == "system-probe"
	})
	require.Truef(t, ok, "the Agent pod %s runs no system-probe", agent.Name)
	return status
}

// assertWorkloadRuns checks that the main container of workload runs from its
// first start, as an application that fails, or that the memory limit kills,
// restarts its container.
func (s *packageInUseSuite) assertWorkloadRuns(c *assert.CollectT, workload string) {
	pods, err := s.Env().KubernetesCluster.Client().CoreV1().Pods(sbomtargets.Namespace).List(s.T().Context(), metav1.ListOptions{
		LabelSelector: fields.OneTermEqualSelector("app", workload).String(),
	})
	if !assert.NoErrorf(c, err, "failed to list the %s pods", workload) || !assert.NotEmptyf(c, pods.Items, "no %s pod", workload) {
		return
	}
	status, ok := lo.Find(pods.Items[0].Status.ContainerStatuses, func(status corev1.ContainerStatus) bool {
		return status.Name == "main"
	})
	assert.Truef(c, ok && status.State.Running != nil, "the %s container waits to run", workload)
	assert.Zerof(c, status.RestartCount, "the %s container restarted %d times", workload, status.RestartCount)
}

// workloadStart returns the Unix time at which the container of workload
// started.
func (s *packageInUseSuite) workloadStart(workload string) int64 {
	pods, err := s.Env().KubernetesCluster.Client().CoreV1().Pods(sbomtargets.Namespace).List(s.T().Context(), metav1.ListOptions{
		LabelSelector: fields.OneTermEqualSelector("app", workload).String(),
	})
	s.Require().NoErrorf(err, "failed to list the %s pods", workload)
	s.Require().NotEmptyf(pods.Items, "no %s pod", workload)
	status, ok := lo.Find(pods.Items[0].Status.ContainerStatuses, func(status corev1.ContainerStatus) bool {
		return status.Name == "main"
	})
	s.Require().Truef(ok && status.State.Running != nil, "the %s container waits to run", workload)
	return status.State.Running.StartedAt.Unix()
}

// Test01DumpSystemProbe waits for the first forwards of the usage recorder,
// then dumps the goroutines of system-probe into the test trace.
func (s *packageInUseSuite) Test01DumpSystemProbe() {
	time.Sleep(4 * time.Minute)
	s.dumpSystemProbe("early")
}

// TestZYDumpSystemProbe dumps the goroutines of system-probe after the
// package-in-use tests.
func (s *packageInUseSuite) TestZYDumpSystemProbe() {
	s.dumpSystemProbe("late")
}

// dumpSystemProbe logs the goroutines of system-probe that its pprof endpoint
// gives, those of the usage recorder and the SBOM server first.
func (s *packageInUseSuite) dumpSystemProbe(label string) {
	pods, err := s.Env().KubernetesCluster.Client().CoreV1().Pods("datadog").List(context.Background(), metav1.ListOptions{
		LabelSelector: fields.OneTermEqualSelector("app", s.Env().Agent.LinuxNodeAgent.LabelSelectors["app"]).String(),
	})
	if err != nil || len(pods.Items) == 0 {
		s.T().Logf("DIAG: could not list agent pods: %v", err)
		return
	}
	script := `f=/tmp/spg-$$.txt
if command -v curl >/dev/null; then
	curl -s --max-time 60 --unix-socket /var/run/sysprobe/sysprobe.sock 'http://sysprobe/debug/pprof/goroutine?debug=2' >$f
else
	/opt/datadog-agent/embedded/bin/python3 -c 'import socket,sys
c=socket.socket(socket.AF_UNIX); c.settimeout(60); c.connect("/var/run/sysprobe/sysprobe.sock")
c.sendall(b"GET /debug/pprof/goroutine?debug=2 HTTP/1.0\r\nHost: sysprobe\r\n\r\n")
d=b""
while True:
	b=c.recv(65536)
	if not b: break
	d+=b
sys.stdout.write(d.decode("utf-8","replace"))' >$f
fi
echo "goroutine dump lines: $(wc -l <$f)"
awk 'BEGIN{RS=""} /inuse|sbomStreams|sbomQueue|GetSBOMStream|SBOMAPIServer|UsageConsumer|sbomcollector/' $f | head -800
echo "== blocked for minutes:"
grep -E '^goroutine [0-9]+ \[.*minutes\]' $f | sort | uniq -c | sort -rn | head -40`
	for _, c := range []string{"agent", "system-probe"} {
		stdout, stderr, err := s.Env().KubernetesCluster.KubernetesClient.PodExec("datadog", pods.Items[0].Name, c, []string{"sh", "-c", script})
		s.T().Logf("DIAG[system-probe goroutines %s, from %s] err=%v\n%s\n%s", label, c, err, stdout, stderr)
		if err == nil && strings.Contains(stdout, "goroutine ") {
			return
		}
	}
}

// TestZZDumpAgentDiagnostics runs after the package-in-use tests, the ZZ prefix
// sorting it after them, and before TestZZRunningBeforeSystemProbe restarts
// system-probe. It dumps the SBOM and CWS settings of the Agent and the sockets
// of system-probe into the test trace, as they otherwise live in the flare
// artifact alone. It is a debugging aid and always passes.
func (s *packageInUseSuite) TestZZDumpAgentDiagnostics() {
	pods, err := s.Env().KubernetesCluster.Client().CoreV1().Pods("datadog").List(context.Background(), metav1.ListOptions{
		LabelSelector: fields.OneTermEqualSelector("app", s.Env().Agent.LinuxNodeAgent.LabelSelectors["app"]).String(),
	})
	if err != nil || len(pods.Items) == 0 {
		s.T().Logf("DIAG: could not list agent pods: %v", err)
		return
	}
	pod := pods.Items[0].Name

	// Best-effort probes confirming the enrichment is wired up: the usage flag on
	// the agent, the resolved runtime_security_config, and the shared
	// runtime-security command socket the core agent's collector connects to.
	for _, step := range []struct {
		label string
		cmd   []string
	}{
		{"agent-env", []string{"sh", "-c", "env | grep -iE 'DD_SBOM|DD_RUNTIME_SECURITY' | sort"}},
		{"agent-config", []string{"sh", "-c", "agent config 2>/dev/null | grep -iE 'enrichment|runtime_security_config' | head -40"}},
		{"agent-sockets", []string{"sh", "-c", "ls -la /var/run/sysprobe/ 2>&1"}},
	} {
		stdout, stderr, err := s.Env().KubernetesCluster.KubernetesClient.PodExec("datadog", pod, "agent", step.cmd)
		s.T().Logf("DIAG[%s] err=%v\n%s\n%s", step.label, err, stdout, stderr)
	}
}

// keepActive starts, inside the workload pod, a detached loop that continuously
// accesses a non-in-use file. An idle container (its entrypoint is
// `tail -f /dev/null`) reports its usage only a handful of times. Keeping it
// active makes the recorder report steadily, the way the always-busy Agent
// containers do. The in-use binary is never touched here, so
// it stays not-in-use until the in-use phase. `cat` is owned by the distro's
// controlPkg (the positive control).
func (s *packageInUseSuite) keepActive(d pkgInUseDistro) {
	script := `nohup sh -c 'while true; do cat /etc/os-release >/dev/null 2>&1; sleep 12; done' </dev/null >/dev/null 2>&1 &`
	stdout, stderr := s.podExec(d, "sh", "-c", script)
	s.T().Logf("PKG-IN-USE[%s] keepalive: stdout=%q stderr=%q", d.name, stdout, stderr)
}

// pkgInUseInventoryOnce guards dumpSBOMInventory so the inventory is logged at
// most once even though it is called from a retry loop.
var pkgInUseInventoryOnce sync.Once

// dumpSBOMInventory logs every SBOM id of agg with its type and status once, to
// diagnose a missing payload (e.g. the image was never scanned or never enriched).
func (s *packageInUseSuite) dumpSBOMInventory(agg *aggregator.SBOMAggregator) {
	pkgInUseInventoryOnce.Do(func() {
		for _, id := range agg.GetNames() {
			for _, p := range agg.GetPayloadsByName(id) {
				s.T().Logf("PKG-IN-USE inventory id=%q type=%v status=%v", id, p.GetType(), p.Status)
			}
		}
	})
}

// lastSeenRunning parses the LastSeenRunning property of a component into a Unix
// timestamp. The second return is false when the component carries no such
// property (i.e. the runtime enrichment has not been merged onto it yet).
func lastSeenRunning(comp *cyclonedx_v1_4.Component) (int64, bool) {
	vals := propertyValues(comp.GetProperties(), propLastSeenRunning)
	if len(vals) == 0 {
		return 0, false
	}
	var maxTS int64
	for _, v := range vals {
		if ts, err := strconv.ParseInt(v, 10, 64); err == nil && ts > maxTS {
			maxTS = ts
		}
	}
	return maxTS, true
}
