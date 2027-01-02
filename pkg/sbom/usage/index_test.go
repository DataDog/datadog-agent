// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package usage

import (
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"
)

var (
	bash  = Component{BOMRef: "pkg:deb/debian/bash@5.2.15-2", Class: ClassOS, PURL: "pkg:deb/debian/bash@5.2.15-2"}
	coreu = Component{BOMRef: "pkg:deb/debian/coreutils@9.1-1", Class: ClassOS, PURL: "pkg:deb/debian/coreutils@9.1-1"}
	expr  = Component{BOMRef: "pkg:npm/express@4.18.2", Class: ClassLanguage, PURL: "pkg:npm/express@4.18.2"}
)

// owners returns the components of x that the file at p credits.
func owners(x *Index, p string) []string {
	r := &Report{}
	for _, key := range AppendKeys(nil, Clean(p)) {
		r.Keys = append(r.Keys, key)
		r.LastSeen = append(r.LastSeen, 1)
		r.Flags = append(r.Flags, 0)
	}
	var refs []string
	for i, u := range Join(x, r) {
		if u.LastSeen != 0 {
			refs = append(refs, x.Component(i).BOMRef)
		}
	}
	return refs
}

func TestBuild(t *testing.T) {
	b := Builder{MergedSbin: true}
	b.Add(bash, "bin/bash", "/usr/share/doc/bash/copyright", "/usr/share/man/man1/bash.1.gz")
	b.Add(coreu, "/usr/bin/ls", "/bin/ls", "/usr/bin/env")
	b.Add(expr, "app/node_modules/express/package.json")
	// A second package claims /usr/bin/env.
	b.Add(Component{BOMRef: "env", Class: ClassOS}, "/usr/bin/env")
	// A package that /usr/sbin, merged into /usr/bin, still lists in.
	sshd := Component{BOMRef: "openssh-server", Class: ClassOS}
	b.Add(sshd, "/usr/sbin/sshd")
	start := time.Unix(1000, 0)
	x := b.Build("urn:uuid:1", start, start.Add(time.Second))

	if x.Serial() != "urn:uuid:1" || !x.ScanStart().Equal(start) || x.Len() != 5 {
		t.Fatalf("Build = serial %q, start %v, %d components", x.Serial(), x.ScanStart(), x.Len())
	}
	for _, tc := range []struct {
		path string
		want []string
	}{
		{"/bin/bash", []string{bash.BOMRef}},
		// The alias of /bin/bash, which no component claims.
		{"/usr/bin/bash", []string{bash.BOMRef}},
		// Both forms are claimed, so neither gets an alias.
		{"/usr/bin/ls", []string{coreu.BOMRef}},
		{"/bin/ls", []string{coreu.BOMRef}},
		{"/usr/bin/env", []string{coreu.BOMRef, "env"}},
		{"/bin/env", []string{coreu.BOMRef, "env"}},
		{"/usr/share/doc/bash/copyright", nil},
		{"/app/node_modules/express/lib/router/index.js", []string{expr.BOMRef}},
		{"/usr/bin/zsh", nil},
		{"/usr/sbin/sshd", []string{sshd.BOMRef}},
		{"/usr/bin/sshd", []string{sshd.BOMRef}},
		{"/sbin/sshd", []string{sshd.BOMRef}},
	} {
		if got := owners(x, tc.path); !slices.Equal(got, tc.want) {
			t.Errorf("owners of %s = %q, want %q", tc.path, got, tc.want)
		}
	}
}

// TestBuildSbinAliases checks that the sbin directories alias /usr/bin on a
// root that merges them alone, and that an alias of paths of two components
// credits neither.
func TestBuildSbinAliases(t *testing.T) {
	tool := Component{BOMRef: "tool", Class: ClassOS}
	admin := Component{BOMRef: "admin-tool", Class: ClassOS}
	both := Component{BOMRef: "both", Class: ClassOS}
	for _, mergedSbin := range []bool{false, true} {
		b := Builder{MergedSbin: mergedSbin}
		b.Add(tool, "/bin/tool")
		b.Add(admin, "/sbin/tool")
		// One component that lists a file at both of its sbin paths.
		b.Add(both, "/sbin/x", "/usr/sbin/x")
		x := b.Build("", time.Time{}, time.Time{})

		toolBin, bothX := []string{tool.BOMRef}, []string(nil)
		if mergedSbin {
			toolBin, bothX = nil, []string{both.BOMRef}
		}
		for _, tc := range []struct {
			path string
			want []string
		}{
			{"/bin/tool", []string{tool.BOMRef}},
			{"/sbin/tool", []string{admin.BOMRef}},
			{"/usr/sbin/tool", []string{admin.BOMRef}},
			// The alias of /bin/tool and, merged, of /sbin/tool.
			{"/usr/bin/tool", toolBin},
			{"/usr/bin/x", bothX},
		} {
			if got := owners(x, tc.path); !slices.Equal(got, tc.want) {
				t.Errorf("merged sbin %t: owners of %s = %q, want %q", mergedSbin, tc.path, got, tc.want)
			}
		}
	}
}

// TestBuildDropsCollisions checks that a key two paths share credits nothing,
// and that a path listed twice keeps its key.
func TestBuildDropsCollisions(t *testing.T) {
	var b Builder
	a := b.Add(bash)
	c := b.Add(coreu)
	b.add(1, "/opt/a", uint32(a))
	b.add(1, "/opt/b", uint32(c))
	b.add(2, "/opt/c", uint32(a))
	b.add(2, "/opt/c", uint32(a))
	x := b.Build("", time.Time{}, time.Time{})
	if want := []uint64{2}; !slices.Equal(x.keys, want) {
		t.Errorf("keys = %v, want %v", x.keys, want)
	}
}

func TestJoin(t *testing.T) {
	var b Builder
	b.Add(bash, "/usr/bin/bash", "/usr/lib/bash/libbash.so")
	b.Add(coreu, "/usr/bin/ls")
	x := b.Build("", time.Time{}, time.Time{})

	r := &Report{}
	for _, k := range []struct {
		path     string
		lastSeen int64
		flags    uint8
	}{
		{"/usr/bin/bash", 10, FlagRoot},
		{"/usr/lib/bash/libbash.so", 20, 0},
		{"/usr/bin/su", 30, FlagSetuid | FlagRoot},
	} {
		r.Keys = append(r.Keys, Key(k.path))
		r.LastSeen = append(r.LastSeen, k.lastSeen)
		r.Flags = append(r.Flags, k.flags)
	}
	sortReport(r)

	got := Join(x, r)
	want := []Usage{{LastSeen: 20, Flags: FlagRoot}, {}}
	if !slices.Equal(got, want) {
		t.Errorf("Join = %+v, want %+v", got, want)
	}
	if got := Join(nil, r); got != nil {
		t.Errorf("Join(nil) = %+v, want nil", got)
	}
}

// TestJoinReplaced checks that a key of a replaced host file credits the build
// that the index lists, as the scan started after the replacement or ended
// before it, and both builds when the scan ran across the replacement, when no
// earlier scan named the replaced build, or when it was of the same version.
func TestJoinReplaced(t *testing.T) {
	installed := Component{BOMRef: "bash", Class: ClassOS, PURL: "pkg:deb/debian/bash@5.2.21-1"}
	indexed := func(start, end time.Time) *Index {
		var b Builder
		b.Add(installed, "/usr/bin/bash")
		return b.Build("", start, end)
	}
	scanned := func(start, end int64) *Index {
		return indexed(time.Unix(start, 0), time.Unix(end, 0))
	}
	key := Key("/usr/bin/bash")
	report := func(replacedAt int64) *Report {
		return &Report{
			Keys:     []uint64{key},
			LastSeen: []int64{200},
			Flags:    []uint8{0},
			KeyKind:  KeyHost,
			Replaced: []Replaced{{Key: key, ReplacedAt: replacedAt, LastSeen: 90, Flags: FlagRoot}},
		}
	}

	older := map[uint64][]string{key: {"pkg:deb/debian/bash@5.2.15-2"}}
	for _, tc := range []struct {
		name       string
		x          *Index
		replaced   map[uint64][]string
		replacedAt int64
		want       Usage
	}{
		{"scan after the replacement", scanned(100, 110), older, 50, Usage{LastSeen: 200}},
		{"scan after the replacement of an unknown build", scanned(100, 110), nil, 50, Usage{LastSeen: 200, Flags: FlagRoot}},
		{"scan after the replacement by the same version", scanned(100, 110), map[uint64][]string{key: {installed.PURL}}, 50, Usage{LastSeen: 200, Flags: FlagRoot}},
		{"scan before the replacement", scanned(100, 110), older, 150, Usage{LastSeen: 90, Flags: FlagRoot}},
		{"scan across the replacement", scanned(100, 110), older, 105, Usage{LastSeen: 200, Flags: FlagRoot}},
		{"scan from the replacement on", scanned(100, 110), older, 100, Usage{LastSeen: 200, Flags: FlagRoot}},
		{"index without scan times", indexed(time.Time{}, time.Time{}), older, 150, Usage{LastSeen: 200}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := JoinBuilds(tc.x, report(tc.replacedAt), tc.replaced); len(got) != 1 || got[0] != tc.want {
				t.Errorf("JoinBuilds = %+v, want [%+v]", got, tc.want)
			}
		})
	}
}

// TestJoinReplacedModules checks that the runs of a replaced binary credit the
// modules of the installed binary that the replaced one held in the same
// version, and leave out those it held in another version.
func TestJoinReplacedModules(t *testing.T) {
	app := Component{BOMRef: "app", Class: ClassLanguage, PURL: "pkg:golang/example.com/app@v2.0.0"}
	lib := Component{BOMRef: "lib", Class: ClassLanguage, PURL: "pkg:golang/example.com/lib@v1.0.0"}
	var b Builder
	b.Add(app, "/usr/bin/app")
	b.Add(lib, "/usr/bin/app")
	x := b.Build("", time.Unix(100, 0), time.Unix(110, 0))
	key := Key("/usr/bin/app")
	r := &Report{KeyKind: KeyHost, Replaced: []Replaced{{Key: key, ReplacedAt: 50, LastSeen: 90, Flags: FlagRoot}}}
	got := JoinBuilds(x, r, map[uint64][]string{key: {"pkg:golang/example.com/app@v1.0.0", lib.PURL}})
	byRef := make(map[string]Usage)
	for i, u := range got {
		byRef[x.Component(i).BOMRef] = u
	}
	want := map[string]Usage{"app": {}, "lib": {LastSeen: 90, Flags: FlagRoot}}
	if !maps.Equal(byRef, want) {
		t.Errorf("JoinBuilds = %+v, want %+v", byRef, want)
	}

	var b2 Builder
	b2.Add(lib, "/usr/bin/app", "/usr/lib/libapp.so")
	x = b2.Build("", time.Unix(100, 0), time.Unix(110, 0))
	so := Key("/usr/lib/libapp.so")
	r = &Report{KeyKind: KeyHost, Replaced: []Replaced{
		{Key: key, ReplacedAt: 50, LastSeen: 90, Flags: FlagRoot},
		{Key: so, ReplacedAt: 50, LastSeen: 80, Flags: FlagSetuid},
	}}
	got = JoinBuilds(x, r, map[uint64][]string{key: {lib.PURL}, so: {lib.PURL}})
	if want := []Usage{{LastSeen: 90, Flags: FlagRoot | FlagSetuid}}; !slices.Equal(got, want) {
		t.Errorf("JoinBuilds of two replaced files of a component = %+v, want %+v", got, want)
	}
}

// TestRunningReplaced checks that the component of a host file gets the purl
// of its replaced build while a process still runs it, once the index lists
// the replacement, and that an index scanned before the replacement gives the
// purls of the replaced build.
func TestRunningReplaced(t *testing.T) {
	old := Component{BOMRef: "bash-old", Class: ClassOS, PURL: "pkg:deb/debian/bash@5.2.15-2"}
	installed := Component{BOMRef: "bash-new", Class: ClassOS, PURL: "pkg:deb/debian/bash@5.2.21-1"}
	scanned := func(c Component, start int64) *Index {
		var b Builder
		b.Add(coreu, "/usr/bin/ls")
		b.Add(c, "/usr/bin/bash")
		return b.Build("", time.Unix(start, 0), time.Unix(start+10, 0))
	}
	key := Key("/usr/bin/bash")
	report := func(replacedAt int64, running bool) *Report {
		return &Report{
			KeyKind:  KeyHost,
			Replaced: []Replaced{{Key: key, ReplacedAt: replacedAt, LastSeen: 40, StillRunning: running}},
		}
	}

	purls, ok := scanned(old, 10).ReplacedPurls(report(50, true).Replaced[0])
	if !ok || !slices.Equal(purls, []string{old.PURL}) {
		t.Errorf("ReplacedPurls of a scan before the replacement = %v, %v", purls, ok)
	}
	if _, ok := scanned(installed, 100).ReplacedPurls(report(50, true).Replaced[0]); ok {
		t.Errorf("ReplacedPurls of a scan after the replacement gave the replaced build")
	}

	replaced := map[uint64][]string{key: {old.PURL}}
	got := RunningReplaced(scanned(installed, 100), report(50, true), replaced)
	if want := map[int][]string{1: {old.PURL}}; !maps.EqualFunc(got, want, slices.Equal) {
		t.Errorf("RunningReplaced = %v, want %v", got, want)
	}
	for name, got := range map[string]map[int][]string{
		"the replaced build exited":          RunningReplaced(scanned(installed, 100), report(50, false), replaced),
		"the index lists the replaced build": RunningReplaced(scanned(old, 10), report(50, true), replaced),
		"no purl of the replaced build":      RunningReplaced(scanned(installed, 100), report(50, true), nil),
		"the same version":                   RunningReplaced(scanned(installed, 100), report(50, true), map[uint64][]string{key: {installed.PURL}}),
		"another package":                    RunningReplaced(scanned(installed, 100), report(50, true), map[uint64][]string{key: {"pkg:deb/debian/zsh@5.9-4"}}),
	} {
		if len(got) != 0 {
			t.Errorf("%s: RunningReplaced = %v, want none", name, got)
		}
	}
}

// sortReport sorts the keys of r, moving their times and flags with them.
func sortReport(r *Report) {
	order := make([]int, len(r.Keys))
	for i := range order {
		order[i] = i
	}
	slices.SortFunc(order, func(a, b int) int {
		switch {
		case r.Keys[a] < r.Keys[b]:
			return -1
		case r.Keys[a] > r.Keys[b]:
			return 1
		}
		return 0
	})
	keys, lastSeen, flags := slices.Clone(r.Keys), slices.Clone(r.LastSeen), slices.Clone(r.Flags)
	for i, j := range order {
		r.Keys[i], r.LastSeen[i], r.Flags[i] = keys[j], lastSeen[j], flags[j]
	}
}

func TestIndexDeepCopy(t *testing.T) {
	var b Builder
	b.Add(bash, "/usr/bin/bash")
	x := b.Build("", time.Time{}, time.Time{})
	if got := x.DeepCopy(); got != x {
		t.Errorf("DeepCopy() = %p, want %p", got, x)
	}
	var none *Index
	if got := none.DeepCopy(); got.(*Index) != nil {
		t.Errorf("DeepCopy() of nil = %v, want nil", got)
	}
}

func ExampleJoin() {
	var b Builder
	b.Add(Component{BOMRef: "pkg:deb/debian/bash@5.2.15-2", Class: ClassOS}, "/bin/bash")
	b.Add(Component{BOMRef: "pkg:npm/express@4.18.2", Class: ClassLanguage}, "/app/node_modules/express/package.json")
	x := b.Build("urn:uuid:3e671687-395b-41f5-a30f-a58921a69b79", time.Unix(1700000000, 0), time.Unix(1700000010, 0))

	// system-probe saw a process run /usr/bin/bash as root, and node load
	// a file of express.
	ran := map[uint64]Usage{}
	for _, run := range []struct {
		path  string
		at    int64
		flags uint8
	}{
		{"/usr/bin/bash", 1700000100, FlagRoot},
		{"/app/node_modules/express/lib/router/index.js", 1700000200, 0},
	} {
		for _, key := range AppendKeys(nil, Clean(run.path)) {
			ran[key] = Usage{LastSeen: run.at, Flags: run.flags}
		}
	}
	r := &Report{KeyKind: KeyImage, ImageID: "sha256:abc"}
	for _, key := range slices.Sorted(maps.Keys(ran)) {
		r.Keys = append(r.Keys, key)
		r.LastSeen = append(r.LastSeen, ran[key].LastSeen)
		r.Flags = append(r.Flags, ran[key].Flags)
	}
	if err := r.Validate(); err != nil {
		fmt.Println(err)
		return
	}

	for i, u := range Join(x, r) {
		fmt.Printf("%s last seen %d, root %v\n", x.Component(i).BOMRef, u.LastSeen, u.Flags&FlagRoot != 0)
	}
	// Output:
	// pkg:deb/debian/bash@5.2.15-2 last seen 1700000100, root true
	// pkg:npm/express@4.18.2 last seen 1700000200, root false
}

// TestReplacedAtScanEnd checks that an index whose scan ended in the second
// of the replacement lists either build: the runs of both credit it, it gives
// no purls of the replaced build, and it names no running replaced build. A
// component without a purl gives none.
func TestReplacedAtScanEnd(t *testing.T) {
	old := Component{BOMRef: "bash-old", Class: ClassOS, PURL: "pkg:deb/debian/bash@5.2.15-2"}
	installed := Component{BOMRef: "bash-new", Class: ClassOS, PURL: "pkg:deb/debian/bash@5.2.21-1"}
	key := Key("/usr/bin/bash")
	scanned := func(c Component) *Index {
		var b Builder
		b.Add(c, "/usr/bin/bash")
		return b.Build("", time.Unix(100, 0), time.Unix(110, 0))
	}
	rb := Replaced{Key: key, ReplacedAt: 110, LastSeen: 90, Flags: FlagRoot, StillRunning: true}
	r := &Report{Keys: []uint64{key}, LastSeen: []int64{200}, Flags: []uint8{0}, KeyKind: KeyHost, Replaced: []Replaced{rb}}
	replaced := map[uint64][]string{key: {old.PURL}}
	if got, want := JoinBuilds(scanned(installed), r, replaced), []Usage{{LastSeen: 200, Flags: FlagRoot}}; !slices.Equal(got, want) {
		t.Errorf("JoinBuilds = %+v, want %+v", got, want)
	}
	if purls, ok := scanned(old).ReplacedPurls(rb); ok {
		t.Errorf("ReplacedPurls = %v, of a scan that may list either build", purls)
	}
	if got := RunningReplaced(scanned(installed), r, replaced); len(got) != 0 {
		t.Errorf("RunningReplaced = %v, of a scan that may list either build", got)
	}
	if purls, _ := scanned(Component{BOMRef: "tool", Class: ClassOS}).ReplacedPurls(Replaced{Key: key, ReplacedAt: 200}); len(purls) != 0 {
		t.Errorf("ReplacedPurls of a component without a purl = %q", purls)
	}
}

// TestRunningReplacedOfTwoFiles checks that a component names each replaced
// build that a process still runs once, in order, when several of its files
// that upgrades replaced still run.
func TestRunningReplacedOfTwoFiles(t *testing.T) {
	installed := Component{BOMRef: "openssh-server", Class: ClassOS, PURL: "pkg:deb/debian/openssh-server@1:9.7p1-1"}
	var b Builder
	b.Add(installed, "/usr/sbin/sshd", "/usr/lib/openssh/sshd-session", "/usr/lib/openssh/sshd-auth")
	x := b.Build("", time.Unix(100, 0), time.Unix(110, 0))
	const older, old = "pkg:deb/debian/openssh-server@1:9.2p1-2", "pkg:deb/debian/openssh-server@1:9.6p1-3"
	keys := []uint64{Key("/usr/sbin/sshd"), Key("/usr/lib/openssh/sshd-session"), Key("/usr/lib/openssh/sshd-auth")}
	slices.Sort(keys)
	r := &Report{KeyKind: KeyHost}
	for _, key := range keys {
		r.Replaced = append(r.Replaced, Replaced{Key: key, ReplacedAt: 50, LastSeen: 40, StillRunning: true})
	}
	got := RunningReplaced(x, r, map[uint64][]string{keys[0]: {old}, keys[1]: {old}, keys[2]: {older}})
	if want := map[int][]string{0: {older, old}}; !maps.EqualFunc(got, want, slices.Equal) {
		t.Errorf("RunningReplaced = %v, want %v", got, want)
	}
}

// TestPurlName checks that the name of a purl leaves out its version, its
// qualifiers and its subpath, each of which a purl can carry alone.
func TestPurlName(t *testing.T) {
	for purl, want := range map[string]string{
		"pkg:deb/debian/bash@5.2.15-2?arch=amd64": "pkg:deb/debian/bash",
		"pkg:deb/debian/bash?arch=amd64":          "pkg:deb/debian/bash",
		"pkg:golang/example.com/app#cmd/app":      "pkg:golang/example.com/app",
		"pkg:deb/debian/bash":                     "pkg:deb/debian/bash",
	} {
		if got := purlName(purl); got != want {
			t.Errorf("purlName(%q) = %q, want %q", purl, got, want)
		}
	}
}
