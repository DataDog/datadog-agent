// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && functionaltests

// Package tests holds tests related files
package tests

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cenkalti/backoff/v7"
	"golang.org/x/sys/unix"

	"github.com/DataDog/datadog-agent/pkg/security/ebpf/kernel"
	"github.com/DataDog/datadog-agent/pkg/security/events"
	sprobe "github.com/DataDog/datadog-agent/pkg/security/probe"
	cgroupModel "github.com/DataDog/datadog-agent/pkg/security/resolvers/cgroup/model"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/secl/rules"
	securityprofile "github.com/DataDog/datadog-agent/pkg/security/security_profile"
	activity_tree "github.com/DataDog/datadog-agent/pkg/security/security_profile/activity_tree"
	"github.com/DataDog/datadog-agent/pkg/security/security_profile/profile"
)

// dedicatedWorkloadProfileNodeEnv is set by the KMT job dedicated to the workload profile tests
const dedicatedWorkloadProfileNodeEnv = "DEDICATED_WORKLOAD_PROFILE_NODE"

// IsDedicatedNodeForWorkloadProfile returns true when the tests run on the node dedicated to the workload profile tests
func IsDedicatedNodeForWorkloadProfile() bool {
	_, present := os.LookupEnv(dedicatedWorkloadProfileNodeEnv)
	return present
}

// skipIfNoWorkloadProfileEnv skips the test unless it runs on the dedicated node, with docker available
func skipIfNoWorkloadProfileEnv(t *testing.T) {
	t.Helper()
	SkipIfNotAvailable(t)

	// skip test that are about to be run on docker (to avoid trying spawning docker in docker)
	if testEnvironment == DockerEnvironment {
		t.Skip("Skip test spawning docker containers on docker")
	}
	if _, err := whichNonFatal("docker"); err != nil {
		t.Skip("Skip test where docker is unavailable")
	}
	if !IsDedicatedNodeForWorkloadProfile() {
		t.Skip("Skip test when not run in dedicated env")
	}
}

// workloadProfileTestOpts returns the static options shared by the workload profile tests: profiles and anomaly
// detection enabled, anomalies sent as soon as a profile starts, a storage directory dedicated to the test and a
// tagger that lets the test pick the image name and tag of each container.
func workloadProfileTestOpts(storageDir string, tagger *FakeManualTagger) testOpts {
	return testOpts{
		enableSecurityProfile:     true,
		enableAnomalyDetection:    true,
		workloadProfileStorageDir: storageDir,
		tagger:                    tagger,
	}
}

// getProfileManager returns the workload profile manager of the test module
func getProfileManager(test *testModule) (*securityprofile.Manager, error) {
	p, ok := test.probe.PlatformProbe.(*sprobe.EBPFProbe)
	if !ok {
		return nil, errors.New("not supported")
	}
	m, ok := p.GetProfileManager().(*securityprofile.Manager)
	if !ok {
		return nil, errors.New("the workload profile manager isn't running")
	}
	return m, nil
}

var workloadProfileImageCounter atomic.Uint64

// newWorkloadProfileImage returns an image name that no other container of the test suite uses
func newWorkloadProfileImage() string {
	return fmt.Sprintf("workload-profile-image-%d", workloadProfileImageCounter.Add(1))
}

const (
	// workloadProfileSyscallTester is the path of the syscall tester inside the containers
	workloadProfileSyscallTester = "/usr/local/bin/wp-syscall-tester"
)

// workloadProfileExecVariants lists the variants of workloadProfileExecPath copied in each container
var workloadProfileExecVariants = []string{"known", "new", "alive", "args", "syscalls", "capabilities"}

// workloadProfileExecPath returns the path, inside the containers, of the copy of the syscall tester dedicated to
// the variant: a dedicated binary per variant gives a dedicated process node per variant
func workloadProfileExecPath(variant string) string {
	return "/usr/local/bin/wp-exec-" + variant
}

// startWorkloadProfileContainer starts a container that the tagger resolves to the provided image name and tag,
// and returns the selector of the profile of this image: a profile is shared by all the tags of an image.
// The binaries used by the activities are copied inside the container, so that their paths don't depend on the
// test module and stay the same across module restarts.
func startWorkloadProfileContainer(t *testing.T, test *testModule, tagger *FakeManualTagger, syscallTester string, image string, tag string) (*dockerCmdWrapper, cgroupModel.WorkloadSelector) {
	t.Helper()
	return startWorkloadProfileContainerWithRunArgs(t, test, tagger, syscallTester, image, tag, nil)
}

func startWorkloadProfileContainerWithRunArgs(t *testing.T, test *testModule, tagger *FakeManualTagger, syscallTester string, image string, tag string, extraRunArgs []string) (*dockerCmdWrapper, cgroupModel.WorkloadSelector) {
	t.Helper()
	tagger.SpecifyNextSelector(&cgroupModel.WorkloadSelector{Image: image, Tag: tag})

	dockerInstance, err := test.startADocker(extraRunArgs)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = dockerInstance.stop()
	})

	copyToContainer := func(dst string) {
		cmd := exec.Command(dockerInstance.executable, "cp", syscallTester, dockerInstance.containerName+":"+dst)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("couldn't copy %s to %s: %v (%s)", syscallTester, dst, err, string(out))
		}
	}
	copyToContainer(workloadProfileSyscallTester)
	for _, variant := range workloadProfileExecVariants {
		copyToContainer(workloadProfileExecPath(variant))
	}

	return dockerInstance, cgroupModel.WorkloadSelector{Image: image, Tag: "*"}
}

// waitForWorkloadProfile waits until the profile of the selector satisfies check, and returns its snapshot
func waitForWorkloadProfile(t *testing.T, test *testModule, selector cgroupModel.WorkloadSelector, check func(p *profile.Profile) bool) (*profile.Profile, error) {
	t.Helper()
	m, err := getProfileManager(test)
	if err != nil {
		return nil, err
	}

	var snapshot *profile.Profile
	err = retry(t, func() error {
		snapshot, err = m.GetProfileSnapshot(selector)
		if err != nil {
			return backoff.Permanent(err)
		}
		if snapshot == nil {
			return fmt.Errorf("no profile for selector %s", selector.String())
		}
		if !check(snapshot) {
			return fmt.Errorf("the profile of selector %s doesn't match the expected content", selector.String())
		}
		return nil
	}, backoff.WithBackOff(backoff.NewConstantBackOff(time.Second)), backoff.WithMaxTries(15))
	return snapshot, err
}

// getWorkloadProfile returns the current snapshot of the profile of the selector, or nil if the manager has none
func getWorkloadProfile(t *testing.T, test *testModule, selector cgroupModel.WorkloadSelector) *profile.Profile {
	t.Helper()
	m, err := getProfileManager(test)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := m.GetProfileSnapshot(selector)
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

// workloadProfileAnomaly is an anomaly detection event sent while running an action
type workloadProfileAnomaly struct {
	eventType model.EventType
	json      string
}

// workloadProfileDNSQueryTypeRe extracts the query type of the DNS question of an anomaly
var workloadProfileDNSQueryTypeRe = regexp.MustCompile(`"question":\{[^}]*"type":"([^"]+)"`)

// workloadProfileAnomalyNode returns the key of the profile node an anomaly was sent for, among the nodes of its
// activity: the query type for a DNS request, as each query type is a node of its own, and "" otherwise
func workloadProfileAnomalyNode(anomaly workloadProfileAnomaly) string {
	if anomaly.eventType != model.DNSEventType {
		return ""
	}
	if match := workloadProfileDNSQueryTypeRe.FindStringSubmatch(anomaly.json); match != nil {
		return match[1]
	}
	return ""
}

var sentinelCounter atomic.Uint64

// runUntilSentinel runs action, then executes a sentinel command in the container and returns once the sentinel
// exec event reaches the probe event handlers. Events are dispatched sequentially, so once the sentinel is seen,
// every event of the action (along with its workload profile processing and any anomaly it triggered) has already
// been processed.
// onProbeEvent, if not nil, is called for each dispatched event until the sentinel.
// await, when non-nil, matches a probe event the action reports asynchronously. The handler stays registered
// and the sentinel is held until that event arrives: a report that lands after the sentinel is no longer collected.
func runUntilSentinel(t *testing.T, test *testModule, dockerInstance *dockerCmdWrapper, action func() error, onProbeEvent func(event *model.Event), await ...func(*model.Event) bool) {
	t.Helper()

	var awaitEvent func(*model.Event) bool
	if len(await) > 0 {
		awaitEvent = await[0]
	}

	token := fmt.Sprintf("test-sentinel-%d", sentinelCounter.Add(1))
	seen := make(chan struct{})
	var once sync.Once
	awaited := make(chan struct{})
	var awaitOnce sync.Once
	test.RegisterProbeEventHandler(func(event *model.Event) {
		if onProbeEvent != nil {
			onProbeEvent(event)
		}
		if awaitEvent != nil && awaitEvent(event) {
			awaitOnce.Do(func() { close(awaited) })
		}
		if event.GetEventType() != model.ExecEventType {
			return
		}
		if args, _ := event.GetFieldValue("exec.args"); args == token {
			once.Do(func() { close(seen) })
		}
	})
	defer test.RegisterProbeEventHandler(nil)

	if err := action(); err != nil {
		t.Fatal(err)
	}

	if awaitEvent != nil {
		select {
		case <-awaited:
		case <-time.After(getEventTimeout):
			t.Fatalf("the expected probe event wasn't received within %s", getEventTimeout)
		}
	}

	if out, err := dockerInstance.Command("echo", []string{token}, []string{}).CombinedOutput(); err != nil {
		t.Fatalf("couldn't run the sentinel: %v (%s)", err, string(out))
	}
	select {
	case <-seen:
	case <-time.After(getEventTimeout):
		t.Fatalf("the sentinel exec event %s wasn't received within %s", token, getEventTimeout)
	}
}

// collectAnomalies runs action in the container and returns the anomaly detection events it triggered.
// await, when set, is forwarded to the sentinel collector: it waits for that probe event before stopping.
func collectAnomalies(t *testing.T, test *testModule, action func() error, dockerInstance *dockerCmdWrapper, await ...func(*model.Event) bool) []workloadProfileAnomaly {
	t.Helper()
	anomalies, _ := collectAnomaliesAndRuleEvents(t, test, action, dockerInstance, await...)
	return anomalies
}

func collectAnomaliesAndRuleEvents(t *testing.T, test *testModule, action func() error, dockerInstance *dockerCmdWrapper, await ...func(*model.Event) bool) ([]workloadProfileAnomaly, []string) {
	t.Helper()

	var (
		lock      sync.Mutex
		anomalies []workloadProfileAnomaly
		ruleIDs   []string
	)
	test.RegisterCustomSendEventHandler(func(rule *rules.Rule, event *events.CustomEvent) {
		if rule.ID != events.AnomalyDetectionRuleID {
			return
		}
		data, err := event.MarshalJSON()
		if err != nil {
			t.Errorf("couldn't marshal anomaly detection event: %v", err)
			return
		}
		lock.Lock()
		anomalies = append(anomalies, workloadProfileAnomaly{eventType: event.GetEventType(), json: string(data)})
		lock.Unlock()
	})
	defer test.RegisterCustomSendEventHandler(nil)

	test.RegisterSendEventHandler(func(rule *rules.Rule, _ *model.Event) {
		lock.Lock()
		ruleIDs = append(ruleIDs, rule.ID)
		lock.Unlock()
	})
	defer test.RegisterSendEventHandler(nil)

	runUntilSentinel(t, test, dockerInstance, action, nil, await...)

	lock.Lock()
	defer lock.Unlock()
	return append([]workloadProfileAnomaly(nil), anomalies...), append([]string(nil), ruleIDs...)
}

// workloadProfileEventType describes how to produce, in a container, an activity of a given event type, and how to
// find it back in a profile and in an anomaly detection event. An activity is identified by a variant name: the same
// variant always produces the same activity, and two variants produce two distinct entries in a profile.
type workloadProfileEventType struct {
	name      string
	eventType model.EventType
	// unsupported returns true on the kernels where the event type can't be captured
	unsupported func(kv *kernel.Version) bool
	// trigger produces the activity of the variant in the container
	trigger func(t *testing.T, dockerInstance *dockerCmdWrapper, variant string)
	// matchProbeEvent, when set, reports whether a probe event is the one this activity produces.
	// The sentinel collector waits for it before stopping. The report can arrive after the syscall
	// returns, and a report that lands after the sentinel is dropped with the collector.
	matchProbeEvent func(event *model.Event) bool
	// containerRunArgs are extra docker run arguments the container needs to produce the activity
	containerRunArgs []string
	// hasNode returns true if the profile contains the entry of the variant
	hasNode        func(p *profile.Profile, variant string) bool
	hasMatchedRule func(p *profile.Profile, variant string, ruleID string) bool
	ruleExpression func(variant string) string
	// matchAnomaly returns true if the anomaly was triggered by the activity of the variant
	matchAnomaly func(anomaly workloadProfileAnomaly, variant string) bool
}

// skipIfUnsupported skips the test on the kernels where the event type can't be captured
func (et workloadProfileEventType) skipIfUnsupported(t *testing.T) {
	t.Helper()
	if et.unsupported != nil {
		checkKernelCompatibility(t, et.name+" events not supported", et.unsupported)
	}
}

// supportedWorkloadProfileEventTypes returns the event types of workloadProfileEventTypes that the kernel supports
func supportedWorkloadProfileEventTypes(t *testing.T) []workloadProfileEventType {
	t.Helper()
	kv, err := kernel.NewKernelVersion()
	if err != nil {
		t.Fatal(err)
	}
	var supported []workloadProfileEventType
	for _, et := range workloadProfileEventTypes() {
		if et.unsupported != nil && et.unsupported(kv) {
			t.Logf("%s events not supported on this kernel", et.name)
			continue
		}
		supported = append(supported, et)
	}
	return supported
}

// hasAnomalyFor returns true if one of the anomalies was triggered by the activity of the variant
func (et workloadProfileEventType) hasAnomalyFor(anomalies []workloadProfileAnomaly, variant string) bool {
	for _, anomaly := range anomalies {
		if anomaly.eventType == et.eventType && et.matchAnomaly(anomaly, variant) {
			return true
		}
	}
	return false
}

// workloadProfileDNSDomains maps each variant to a domain name. The domains don't share any label so that they
// can't be merged by the profile DNS matching depth.
var workloadProfileDNSDomains = map[string]string{
	"known": "one.one.one.one",
	"new":   "dns.google",
}

// workloadProfilePorts maps each variant to the port used by the bind and connect activities
var workloadProfilePorts = map[string]int{
	"known": 4251,
	"new":   4252,
}

// workloadProfileEventTypes returns the event types supported by default by the workload profiles
func workloadProfileEventTypes() []workloadProfileEventType {
	runInContainer := func(t *testing.T, dockerInstance *dockerCmdWrapper, bin string, args ...string) {
		t.Helper()
		cmd := dockerInstance.Command(bin, args, []string{})
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Logf("%s %v: %v (%s)", bin, args, err, string(out))
		}
	}

	return []workloadProfileEventType{
		{
			name:      "open",
			eventType: model.FileOpenEventType,
			trigger: func(t *testing.T, dockerInstance *dockerCmdWrapper, variant string) {
				// busybox touch doesn't open a file that already exists, the syscall tester always does
				runInContainer(t, dockerInstance, workloadProfileSyscallTester, "open", "/tmp/wp-open-"+variant)
			},
			hasNode: func(p *profile.Profile, variant string) bool {
				return profileHasFile(p, "wp-open-"+variant)
			},
			hasMatchedRule: func(p *profile.Profile, variant string, ruleID string) bool {
				return profileFileHasMatchedRule(p, "wp-open-"+variant, ruleID)
			},
			ruleExpression: func(variant string) string {
				return fmt.Sprintf(`open.file.path == "/tmp/wp-open-%s"`, variant)
			},
			matchAnomaly: func(anomaly workloadProfileAnomaly, variant string) bool {
				return strings.Contains(anomaly.json, `"wp-open-`+variant+`"`)
			},
		},
		{
			name:      "exec",
			eventType: model.ExecEventType,
			trigger: func(t *testing.T, dockerInstance *dockerCmdWrapper, variant string) {
				runInContainer(t, dockerInstance, workloadProfileExecPath(variant), "sleep", "0")
			},
			hasNode: func(p *profile.Profile, variant string) bool {
				return profileHasProcess(p, "wp-exec-"+variant)
			},
			hasMatchedRule: func(p *profile.Profile, variant string, ruleID string) bool {
				return profileProcessHasMatchedRule(p, "wp-exec-"+variant, ruleID)
			},
			ruleExpression: func(variant string) string {
				return fmt.Sprintf(`exec.file.name == "wp-exec-%s"`, variant)
			},
			matchAnomaly: func(anomaly workloadProfileAnomaly, variant string) bool {
				return strings.Contains(anomaly.json, `"wp-exec-`+variant+`"`)
			},
		},
		{
			name:      "dns",
			eventType: model.DNSEventType,
			unsupported: func(kv *kernel.Version) bool {
				// TODO: Oracle because we are missing offsets. See dns_test.go
				return kv.IsRH7Kernel() || kv.IsOracleUEKKernel() || kv.IsSLESKernel()
			},
			trigger: func(t *testing.T, dockerInstance *dockerCmdWrapper, variant string) {
				runInContainer(t, dockerInstance, "nslookup", workloadProfileDNSDomains[variant])
			},
			hasNode: func(p *profile.Profile, variant string) bool {
				return profileHasDNS(p, workloadProfileDNSDomains[variant])
			},
			hasMatchedRule: func(p *profile.Profile, variant string, ruleID string) bool {
				return profileDNSHasMatchedRule(p, workloadProfileDNSDomains[variant], ruleID)
			},
			ruleExpression: func(variant string) string {
				return fmt.Sprintf(`dns.question.name == "%s"`, workloadProfileDNSDomains[variant])
			},
			matchAnomaly: func(anomaly workloadProfileAnomaly, variant string) bool {
				return strings.Contains(anomaly.json, `"`+workloadProfileDNSDomains[variant]+`"`)
			},
		},
		{
			name:      "bind",
			eventType: model.BindEventType,
			trigger: func(t *testing.T, dockerInstance *dockerCmdWrapper, variant string) {
				runInContainer(t, dockerInstance, workloadProfileSyscallTester, "bind", "AF_INET", "any", "udp", strconv.Itoa(workloadProfilePorts[variant]))
			},
			hasNode: func(p *profile.Profile, variant string) bool {
				return profileHasSocket(p, uint16(workloadProfilePorts[variant]), true)
			},
			hasMatchedRule: func(p *profile.Profile, variant string, ruleID string) bool {
				return profileSocketHasMatchedRule(p, uint16(workloadProfilePorts[variant]), true, ruleID)
			},
			ruleExpression: func(variant string) string {
				return fmt.Sprintf(`bind.addr.port == %d`, workloadProfilePorts[variant])
			},
			matchAnomaly: func(anomaly workloadProfileAnomaly, variant string) bool {
				return strings.Contains(anomaly.json, fmt.Sprintf(`"port":%d`, workloadProfilePorts[variant]))
			},
		},
		{
			name:      "connect",
			eventType: model.ConnectEventType,
			trigger: func(t *testing.T, dockerInstance *dockerCmdWrapper, variant string) {
				// a UDP connect succeeds without any listener, a failed connect isn't added to the profile
				runInContainer(t, dockerInstance, workloadProfileSyscallTester, "connect", "AF_INET", "any", "udp", strconv.Itoa(workloadProfilePorts[variant]))
			},
			hasNode: func(p *profile.Profile, variant string) bool {
				return profileHasSocket(p, uint16(workloadProfilePorts[variant]), false)
			},
			hasMatchedRule: func(p *profile.Profile, variant string, ruleID string) bool {
				return profileSocketHasMatchedRule(p, uint16(workloadProfilePorts[variant]), false, ruleID)
			},
			ruleExpression: func(variant string) string {
				return fmt.Sprintf(`connect.addr.port == %d`, workloadProfilePorts[variant])
			},
			matchAnomaly: func(anomaly workloadProfileAnomaly, variant string) bool {
				return strings.Contains(anomaly.json, fmt.Sprintf(`"port":%d`, workloadProfilePorts[variant]))
			},
		},
	}
}

// walkProfileProcesses returns the process nodes of the profile matching the filter
func walkProfileProcesses(p *profile.Profile, filter func(node *activity_tree.ProcessNode) bool) []*activity_tree.ProcessNode {
	return WalkActivityTree(p.ActivityTree, func(node *ProcessNodeAndParent) bool {
		return filter(node.Node)
	})
}

// profileHasProcess returns true if the profile contains a process node executing a file with the provided name
func profileHasProcess(p *profile.Profile, basename string) bool {
	return len(walkProfileProcesses(p, func(node *activity_tree.ProcessNode) bool {
		return filepath.Base(node.Process.FileEvent.PathnameStr) == basename
	})) > 0
}

// profileHasFile returns true if the profile contains a file node with the provided name
func profileHasFile(p *profile.Profile, basename string) bool {
	var hasFile func(files map[string]*activity_tree.FileNode) bool
	hasFile = func(files map[string]*activity_tree.FileNode) bool {
		for name, file := range files {
			if name == basename || hasFile(file.Children) {
				return true
			}
		}
		return false
	}
	return len(walkProfileProcesses(p, func(node *activity_tree.ProcessNode) bool {
		return hasFile(node.Files)
	})) > 0
}

// profileHasFileOpenedBy returns true if the profile contains a file node with the provided name under a process
// node with the provided argv0
func profileHasFileOpenedBy(p *profile.Profile, argv0 string, basename string) bool {
	var hasFile func(files map[string]*activity_tree.FileNode) bool
	hasFile = func(files map[string]*activity_tree.FileNode) bool {
		for name, file := range files {
			if name == basename || hasFile(file.Children) {
				return true
			}
		}
		return false
	}
	return len(walkProfileProcesses(p, func(node *activity_tree.ProcessNode) bool {
		return node.Process.Argv0 == argv0 && hasFile(node.Files)
	})) > 0
}

// profileDirChildren returns the file nodes below the directory dir, in the first process node of the profile that
// holds files in it
func profileDirChildren(p *profile.Profile, dir string) map[string]*activity_tree.FileNode {
	components := strings.Split(strings.Trim(dir, "/"), "/")
	for _, node := range walkProfileProcesses(p, func(*activity_tree.ProcessNode) bool { return true }) {
		children := node.Files
		for _, component := range components {
			file, ok := children[component]
			if !ok {
				children = nil
				break
			}
			children = file.Children
		}
		if len(children) > 0 {
			return children
		}
	}
	return nil
}

// profileSyscallSeenTimes returns the seen timestamps of a syscall node, for the image tag, under the process node of argv0
func profileSyscallSeenTimes(p *profile.Profile, argv0 string, syscall model.Syscall, imageTag string) (firstSeen time.Time, lastSeen time.Time, found bool) {
	imageTagID := p.ActivityTree.GetImageTagID(imageTag)
	if imageTagID == 0 {
		return time.Time{}, time.Time{}, false
	}

	for _, node := range walkProfileProcesses(p, func(node *activity_tree.ProcessNode) bool {
		return node.Process.Argv0 == argv0
	}) {
		syscallNode, ok := node.Syscalls[int(syscall)]
		if !ok {
			continue
		}
		if first, last, ok := syscallNode.GetSeenTimes(imageTagID); ok {
			return time.Unix(0, first), time.Unix(0, last), true
		}
	}
	return time.Time{}, time.Time{}, false
}

// profileFileSeenTimes returns the seen timestamps of a file node, for the image tag, under the process node of execBasename
func profileFileSeenTimes(p *profile.Profile, execBasename string, basename string, imageTag string) (firstSeen time.Time, lastSeen time.Time, found bool) {
	imageTagID := p.ActivityTree.GetImageTagID(imageTag)
	if imageTagID == 0 {
		return time.Time{}, time.Time{}, false
	}

	var findFile func(files map[string]*activity_tree.FileNode) *activity_tree.FileNode
	findFile = func(files map[string]*activity_tree.FileNode) *activity_tree.FileNode {
		for name, file := range files {
			if name == basename {
				return file
			}
			if child := findFile(file.Children); child != nil {
				return child
			}
		}
		return nil
	}

	for _, node := range walkProfileProcesses(p, func(node *activity_tree.ProcessNode) bool {
		return filepath.Base(node.Process.FileEvent.PathnameStr) == execBasename
	}) {
		file := findFile(node.Files)
		if file == nil {
			continue
		}
		if first, last, ok := file.GetSeenTimes(imageTagID); ok {
			return time.Unix(0, first), time.Unix(0, last), true
		}
	}
	return time.Time{}, time.Time{}, false
}

// profileHasDNS returns true if the profile contains a DNS node for the provided domain
func profileHasDNS(p *profile.Profile, domain string) bool {
	return len(walkProfileProcesses(p, func(node *activity_tree.ProcessNode) bool {
		_, ok := node.DNSNames[domain]
		return ok
	})) > 0
}

// profileHasSocket returns true if the profile contains an AF_INET bind (or connect) node on the provided port
func profileHasSocket(p *profile.Profile, port uint16, bind bool) bool {
	return len(walkProfileProcesses(p, func(node *activity_tree.ProcessNode) bool {
		for _, sock := range node.Sockets {
			if sock.Family != "AF_INET" {
				continue
			}
			if bind {
				for _, b := range sock.Bind {
					if b.Port == port {
						return true
					}
				}
				continue
			}
			for _, c := range sock.Connect {
				if c.Port == port {
					return true
				}
			}
		}
		return false
	})) > 0
}

func matchedRulesContain(rules []*model.MatchedRule, ruleID string) bool {
	return slices.ContainsFunc(rules, func(r *model.MatchedRule) bool {
		return r.RuleID == ruleID
	})
}

func profileProcessHasMatchedRule(p *profile.Profile, basename string, ruleID string) bool {
	return len(walkProfileProcesses(p, func(node *activity_tree.ProcessNode) bool {
		return filepath.Base(node.Process.FileEvent.PathnameStr) == basename && matchedRulesContain(node.MatchedRules, ruleID)
	})) > 0
}

func profileFileHasMatchedRule(p *profile.Profile, basename string, ruleID string) bool {
	var checkFiles func(files map[string]*activity_tree.FileNode) bool
	checkFiles = func(files map[string]*activity_tree.FileNode) bool {
		for name, file := range files {
			if (name == basename && matchedRulesContain(file.MatchedRules, ruleID)) || checkFiles(file.Children) {
				return true
			}
		}
		return false
	}
	return len(walkProfileProcesses(p, func(node *activity_tree.ProcessNode) bool {
		return checkFiles(node.Files)
	})) > 0
}

func profileDNSHasMatchedRule(p *profile.Profile, domain string, ruleID string) bool {
	return len(walkProfileProcesses(p, func(node *activity_tree.ProcessNode) bool {
		dnsNode, ok := node.DNSNames[domain]
		return ok && matchedRulesContain(dnsNode.MatchedRules, ruleID)
	})) > 0
}

func profileSocketHasMatchedRule(p *profile.Profile, port uint16, bind bool, ruleID string) bool {
	return len(walkProfileProcesses(p, func(node *activity_tree.ProcessNode) bool {
		for _, sock := range node.Sockets {
			if sock.Family != "AF_INET" {
				continue
			}
			if bind {
				for _, b := range sock.Bind {
					if b.Port == port && matchedRulesContain(b.MatchedRules, ruleID) {
						return true
					}
				}
				continue
			}
			for _, c := range sock.Connect {
				if c.Port == port && matchedRulesContain(c.MatchedRules, ruleID) {
					return true
				}
			}
		}
		return false
	})) > 0
}

func anomalyMatchedRuleIDs(t *testing.T, anomaly workloadProfileAnomaly) []string {
	t.Helper()
	var payload struct {
		Evt struct {
			MatchedRules []struct {
				ID string `json:"id"`
			} `json:"matched_rules"`
		} `json:"evt"`
	}
	if err := json.Unmarshal([]byte(anomaly.json), &payload); err != nil {
		t.Fatalf("couldn't unmarshal the anomaly detection event: %v", err)
	}
	var ids []string
	for _, r := range payload.Evt.MatchedRules {
		ids = append(ids, r.ID)
	}
	return ids
}

// profileSyscalls holds the syscalls of the process nodes of a profile, by argv0
type profileSyscalls map[string]map[int]bool

// expect returns an error unless the process node of argv0 holds all the syscalls
func (ps profileSyscalls) expect(argv0 string, syscalls ...model.Syscall) error {
	got, ok := ps[argv0]
	if !ok {
		return fmt.Errorf("no process node for %s", argv0)
	}
	for _, s := range syscalls {
		if !got[int(s)] {
			return fmt.Errorf("%s missing from the syscalls of %s", s, argv0)
		}
	}
	return nil
}

// expectProfileSyscalls waits until check accepts the syscalls of the profile of the selector
func expectProfileSyscalls(t *testing.T, test *testModule, selector cgroupModel.WorkloadSelector, check func(profileSyscalls) error) {
	t.Helper()
	var checkErr error
	_, err := waitForWorkloadProfile(t, test, selector, func(p *profile.Profile) bool {
		syscalls := make(profileSyscalls)
		for _, node := range walkProfileProcesses(p, func(*activity_tree.ProcessNode) bool { return true }) {
			ids := syscalls[node.Process.Argv0]
			if ids == nil {
				ids = make(map[int]bool)
				syscalls[node.Process.Argv0] = ids
			}
			for id := range node.Syscalls {
				ids[id] = true
			}
		}
		checkErr = check(syscalls)
		return checkErr == nil
	})
	if err != nil {
		if checkErr != nil {
			err = checkErr
		}
		t.Error(err)
	}
}

// mountContainerRunArgs returns the docker run arguments a container needs to bind-mount inside itself
func mountContainerRunArgs() []string {
	return []string{"--cap-add", "SYS_ADMIN"}
}

// workloadProfileEventCooldownTypes returns the activities whose anomaly detection event cooldown is tested.
// The same variant is produced three times: to learn it, during the cooldown, and after the cooldown.
func workloadProfileEventCooldownTypes() []workloadProfileEventType {
	byName := make(map[string]workloadProfileEventType, len(workloadProfileEventTypes()))
	for _, et := range workloadProfileEventTypes() {
		byName[et.name] = et
	}

	runInContainer := func(t *testing.T, dockerInstance *dockerCmdWrapper, bin string, args ...string) {
		t.Helper()
		if out, err := dockerInstance.Command(bin, args, []string{}).CombinedOutput(); err != nil {
			t.Logf("%s %v: %v (%s)", bin, args, err, string(out))
		}
	}

	return []workloadProfileEventType{
		byName["open"],
		byName["exec"],
		byName["bind"],
		byName["connect"],
		byName["dns"],
		{
			name:      "capabilities",
			eventType: model.CapabilitiesEventType,
			unsupported: func(kv *kernel.Version) bool {
				return !kv.HasBPFForEachMapElemHelper() || !sprobe.IsCapabilitiesMonitoringSupported(kv)
			},
			// The capability is reported by the monitoring ticker, after the syscall returns.
			trigger: func(t *testing.T, dockerInstance *dockerCmdWrapper, _ string) {
				runInContainer(t, dockerInstance, workloadProfileExecPath("capabilities"), "chroot", "/tmp")
			},
			matchProbeEvent: func(event *model.Event) bool {
				if event.GetEventType() != model.CapabilitiesEventType || event.ProcessContext == nil {
					return false
				}
				file := event.ProcessContext.FileEvent
				if file.BasenameStr != "wp-exec-capabilities" && !strings.HasSuffix(file.PathnameStr, "/wp-exec-capabilities") {
					return false
				}
				mask := uint64(1) << unix.CAP_SYS_CHROOT
				usage := event.CapabilitiesUsage
				return usage.Used&mask != 0 || usage.Attempted&mask != 0
			},
			matchAnomaly: func(anomaly workloadProfileAnomaly, _ string) bool {
				return strings.Contains(anomaly.json, "wp-exec-capabilities") && strings.Contains(anomaly.json, "CAP_SYS_CHROOT")
			},
		},
		{
			name:      "syscalls",
			eventType: model.SyscallsEventType,
			// The syscalls of the process are sent when it exits
			trigger: func(t *testing.T, dockerInstance *dockerCmdWrapper, _ string) {
				runInContainer(t, dockerInstance, workloadProfileExecPath("syscalls"), "sleep", "1")
			},
			matchAnomaly: func(anomaly workloadProfileAnomaly, _ string) bool {
				return strings.Contains(anomaly.json, "wp-exec-syscalls")
			},
		},
		{
			name:             "mount",
			eventType:        model.FileMountEventType,
			containerRunArgs: mountContainerRunArgs(),
			trigger: func(t *testing.T, dockerInstance *dockerCmdWrapper, variant string) {
				src, dst := "/tmp/wp-mount-src-"+variant, "/tmp/wp-mount-dst-"+variant
				runInContainer(t, dockerInstance, "mkdir", "-p", src, dst)
				// the destination may still be mounted from the previous attempt
				runInContainer(t, dockerInstance, "umount", dst)
				if out, err := dockerInstance.Command("mount", []string{"-o", "bind", src, dst}, []string{}).CombinedOutput(); err != nil {
					t.Fatalf("mount %s on %s: %v (%s)", src, dst, err, out)
				}
			},
			matchAnomaly: func(anomaly workloadProfileAnomaly, variant string) bool {
				return strings.Contains(anomaly.json, "wp-mount-dst-"+variant)
			},
		},
	}
}

// workloadProfileEventTypeByName returns the event type of workloadProfileEventTypes with the provided name
func workloadProfileEventTypeByName(t *testing.T, name string) workloadProfileEventType {
	t.Helper()
	for _, et := range workloadProfileEventTypes() {
		if et.name == name {
			return et
		}
	}
	t.Fatalf("unknown workload profile event type %s", name)
	return workloadProfileEventType{}
}

// tagValues returns all the values of the tags with the provided name
func tagValues(tags []string, name string) []string {
	var values []string
	for _, tag := range tags {
		if value, found := strings.CutPrefix(tag, name+":"); found {
			values = append(values, value)
		}
	}
	return values
}

// anomalySecurityProfileTags returns the tags of the security profile context of an anomaly detection event
func anomalySecurityProfileTags(t *testing.T, anomaly workloadProfileAnomaly) []string {
	t.Helper()
	var payload struct {
		SecurityProfile *struct {
			Tags []string `json:"tags"`
		} `json:"security_profile"`
	}
	if err := json.Unmarshal([]byte(anomaly.json), &payload); err != nil {
		t.Fatalf("couldn't unmarshal the anomaly detection event: %v", err)
	}
	if payload.SecurityProfile == nil {
		t.Fatalf("the anomaly detection event has no security profile context: %s", anomaly.json)
	}
	return payload.SecurityProfile.Tags
}

// startTwoImageTagsWorkload starts a v1 then a v2 container of the same image, runs the same exec in both, and
// returns once the profile holds both versions
func startTwoImageTagsWorkload(t *testing.T, test *testModule, tagger *FakeManualTagger, syscallTester string) (*dockerCmdWrapper, *dockerCmdWrapper, *profile.Profile) {
	t.Helper()
	execType := workloadProfileEventTypeByName(t, "exec")

	image := newWorkloadProfileImage()
	v1Instance, selector := startWorkloadProfileContainer(t, test, tagger, syscallTester, image, "v1")
	execType.trigger(t, v1Instance, "known")
	v2Instance, _ := startWorkloadProfileContainer(t, test, tagger, syscallTester, image, "v2")
	execType.trigger(t, v2Instance, "known")

	p, err := waitForWorkloadProfile(t, test, selector, func(p *profile.Profile) bool {
		versions := p.GetVersions()
		return slices.Contains(versions, "v1") && slices.Contains(versions, "v2")
	})
	if err != nil {
		t.Fatal(err)
	}
	return v1Instance, v2Instance, p
}
