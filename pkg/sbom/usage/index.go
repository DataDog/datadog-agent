// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package usage

import (
	"cmp"
	"slices"
	"strings"
	"time"
)

// Class says what the absence of usage of a component of an index tells.
type Class uint8

const (
	// ClassOS is an OS package. The index holds the files its package
	// database lists, so a package that no key of a complete report, one
	// with Truncated unset, reaches did not run. A file whose key another
	// path shares, which the builder drops, is the exception.
	ClassOS Class = iota + 1
	// ClassLanguage is an application package, which the index knows by
	// some of its files alone.
	ClassLanguage
)

// A Component is a component of the SBOM that an Index describes.
type Component struct {
	BOMRef string
	Class  Class
	PURL   string
}

// An Index maps the keys of the files of an SBOM to the components that own
// them. It is immutable and safe for concurrent use.
type Index struct {
	serial    string
	scanStart time.Time
	scanEnd   time.Time

	// keys holds the anchors in increasing order, a key once per owner, and
	// owners[i] is the index in components of the owner of keys[i].
	keys       []uint64
	owners     []uint32
	components []Component
}

// DeepCopy returns x itself, which is immutable. workloadmeta deep copies the
// entities it hands out, and the SBOM of an image holds its index.
func (x *Index) DeepCopy() interface{} {
	return x
}

// Serial returns the serial number of the BOM that x describes.
func (x *Index) Serial() string {
	return x.serial
}

// ScanStart returns the time the scan that built x started.
func (x *Index) ScanStart() time.Time {
	return x.scanStart
}

// ScanEnd returns the time the scan that built x ended.
func (x *Index) ScanEnd() time.Time {
	return x.scanEnd
}

// Len returns the number of components of x.
func (x *Index) Len() int {
	return len(x.components)
}

// Component returns the component i of x.
func (x *Index) Component(i int) Component {
	return x.components[i]
}

// Anchors returns the number of keys of x, a key counted once per owner.
func (x *Index) Anchors() int {
	return len(x.keys)
}

// Size returns the bytes x holds.
func (x *Index) Size() int {
	n := len(x.serial) + 12*len(x.keys)
	for _, c := range x.components {
		n += len(c.BOMRef) + len(c.PURL) + 1
	}
	return n
}

// A Usage is the usage of a component that a report gives.
type Usage struct {
	LastSeen int64 // unix seconds, 0 when no key of the report reaches the component
	Flags    uint8
}

// Owners returns the components of x that own key, by index.
func (x *Index) Owners(key uint64) []int {
	var owners []int
	j, _ := slices.BinarySearch(x.keys, key)
	for ; j < len(x.keys) && x.keys[j] == key; j++ {
		owners = append(owners, int(x.owners[j]))
	}
	return owners
}

// A build names the build of a replaced file that an index lists.
type build int

const (
	buildCurrent  build = iota // the build that replaced the file
	buildReplaced              // the build that was replaced
	buildUnknown               // either, the scan having run across the replacement
)

// buildOf returns the build of a file replaced at replacedAt, in unix seconds,
// that x lists: the current one when its scan started after the replacement,
// the replaced one when its scan ended before it. An index without the times
// of its scan lists the current build.
func (x *Index) buildOf(replacedAt int64) build {
	switch {
	case x.scanStart.IsZero() || x.scanStart.Unix() > replacedAt:
		return buildCurrent
	case x.scanEnd.Unix() < replacedAt:
		return buildReplaced
	}
	return buildUnknown
}

// Owns reports whether a component of x owns key. x may be nil.
func (x *Index) Owns(key uint64) bool {
	return x != nil && len(x.Owners(key)) > 0
}

// ReplacedPurls returns the purls of the components of x that own the file of
// rb, when x lists the build that a package replaced, its scan having ended
// before the replacement, and reports whether it does. x may be nil.
func (x *Index) ReplacedPurls(rb Replaced) ([]string, bool) {
	if x == nil || x.buildOf(rb.ReplacedAt) != buildReplaced {
		return nil, false
	}
	var purls []string
	for _, o := range x.Owners(rb.Key) {
		if purl := x.Component(o).PURL; purl != "" && !slices.Contains(purls, purl) {
			purls = append(purls, purl)
		}
	}
	slices.Sort(purls)
	return purls, true
}

// Join returns the usage that the keys of r give each component of x, by the
// index of the component: the latest time one of its keys ran, and the flags
// of all of them. A key with several owners credits each. It is JoinBuilds
// with no replaced build known.
func Join(x *Index, r *Report) []Usage {
	return JoinBuilds(x, r, nil)
}

// JoinBuilds returns the usage that the keys of r give each component of x,
// as Join does. A key of a host file that a package replaced credits the
// build x lists: the runs since the replacement when x lists the build that
// replaced the file, and the runs of the replaced build when x lists that one.
// When x was scanned across the replacement, or replaced, the purls of the
// replaced builds by key, holds no purl of the key that x leaves out, as for a
// build of the same version, the runs credit x either way.
func JoinBuilds(x *Index, r *Report, replaced map[uint64][]string) []Usage {
	if x == nil {
		return nil
	}
	u := make([]Usage, len(x.components))
	credit := func(key uint64, lastSeen int64, flags uint8) {
		for _, o := range x.Owners(key) {
			u[o].LastSeen = max(u[o].LastSeen, lastSeen)
			u[o].Flags |= flags
		}
	}
	listedSince := make(map[uint64]bool, len(r.Replaced))
	for _, rb := range r.Replaced {
		switch x.buildOf(rb.ReplacedAt) {
		case buildReplaced:
			// The runs since the replacement are of a build x leaves out.
			listedSince[rb.Key] = false
			credit(rb.Key, rb.LastSeen, rb.Flags)
		case buildCurrent:
			listedSince[rb.Key] = true
			if !x.otherBuild(rb.Key, replaced[rb.Key]) {
				credit(rb.Key, rb.LastSeen, rb.Flags)
			}
		default:
			credit(rb.Key, rb.LastSeen, rb.Flags)
		}
	}
	for i, key := range r.Keys {
		if listed, ok := listedSince[key]; ok && !listed {
			continue
		}
		credit(key, r.LastSeen[i], r.Flags[i])
	}
	return u
}

// otherBuild reports whether purls, those of a replaced build of the file of
// key, name a build of the file that x leaves out.
func (x *Index) otherBuild(key uint64, purls []string) bool {
	owners := x.Owners(key)
	return slices.ContainsFunc(purls, func(purl string) bool {
		return !slices.ContainsFunc(owners, func(o int) bool { return x.Component(o).PURL == purl })
	})
}

// RunningReplaced returns, by the index of a component of x, the purls of the
// replaced builds of its files that processes still run, as replaced, the
// purls of the replaced builds by key, names them: the other versions of the
// package of the component, for x lists the build that replaced them.
func RunningReplaced(x *Index, r *Report, replaced map[uint64][]string) map[int][]string {
	if x == nil {
		return nil
	}
	var running map[int][]string
	for _, rb := range r.Replaced {
		if !rb.StillRunning || x.buildOf(rb.ReplacedAt) != buildCurrent {
			continue
		}
		for _, o := range x.Owners(rb.Key) {
			own := x.Component(o).PURL
			for _, purl := range replaced[rb.Key] {
				if purl == own || purlName(purl) != purlName(own) || slices.Contains(running[o], purl) {
					continue
				}
				if running == nil {
					running = make(map[int][]string)
				}
				running[o] = append(running[o], purl)
			}
		}
	}
	for _, purls := range running {
		slices.Sort(purls)
	}
	return running
}

// purlName returns purl without its version, qualifiers and subpath: the
// package it names.
func purlName(purl string) string {
	if i := strings.IndexAny(purl, "@?#"); i >= 0 {
		return purl[:i]
	}
	return purl
}

// A Builder builds an Index. The zero value is ready to use.
type Builder struct {
	// MergedSbin gives a path under /usr/sbin or /sbin the key of its
	// /usr/bin form as well, for a root that links /usr/sbin to bin.
	MergedSbin bool

	components []Component
	keys       []uint64
	owners     []uint32
	// paths holds the path of each key added, and "" for a key two paths
	// share.
	paths map[uint64]string
}

// Add adds c with the paths through which a process uses it, and returns the
// index of c. It cleans the paths and leaves out documentation.
func (b *Builder) Add(c Component, paths ...string) int {
	owner := uint32(len(b.components))
	b.components = append(b.components, c)
	for _, p := range paths {
		p = Clean(p)
		if !isDoc(p) {
			b.add(Key(p), p, owner)
		}
	}
	return int(owner)
}

func (b *Builder) add(key uint64, p string, owner uint32) {
	if b.paths == nil {
		b.paths = make(map[uint64]string)
	}
	if prev, ok := b.paths[key]; !ok {
		b.paths[key] = p
	} else if prev != p {
		b.paths[key] = ""
	}
	b.keys = append(b.keys, key)
	b.owners = append(b.owners, owner)
}

// Build returns the index of the components added, for the BOM with the serial
// number serial that a scan from scanStart to scanEnd produced. It leaves out
// a key that two paths share, which would credit a component for the run of
// another path. A path under one of mergedDirs also gets the keys of its
// usr-merged aliases, under /usr and back, and from sbin to /usr/bin with
// MergedSbin, when no component claims them, since processes reach either
// through the other on a usr-merged root. An alias of paths of two
// components, as /usr/bin/X is of /bin/X and /sbin/X, credits neither.
func (b *Builder) Build(serial string, scanStart, scanEnd time.Time) *Index {
	// alias is what an alias key stands for: its first path and owner, and
	// whether others differ.
	type alias struct {
		path                  string
		owner                 uint32
		morePaths, moreOwners bool
	}
	aliases := make(map[uint64]*alias)
	var aliasKeys []uint64
	var aliasOwners []uint32
	for i := range b.keys {
		p := b.paths[b.keys[i]]
		if p == "" {
			continue
		}
		for _, other := range pathAliases(p, b.MergedSbin) {
			key := Key(other)
			if _, claimed := b.paths[key]; claimed {
				continue
			}
			if a, ok := aliases[key]; !ok {
				aliases[key] = &alias{path: p, owner: b.owners[i]}
			} else {
				a.morePaths = a.morePaths || a.path != p
				a.moreOwners = a.moreOwners || a.owner != b.owners[i]
			}
			aliasKeys = append(aliasKeys, key)
			aliasOwners = append(aliasOwners, b.owners[i])
		}
	}
	for i, key := range aliasKeys {
		if a := aliases[key]; !a.morePaths || !a.moreOwners {
			b.keys = append(b.keys, key)
			b.owners = append(b.owners, aliasOwners[i])
		}
	}

	type anchor struct {
		key   uint64
		owner uint32
	}
	anchors := make([]anchor, 0, len(b.keys))
	for i, key := range b.keys {
		if p, ok := b.paths[key]; ok && p == "" {
			continue
		}
		anchors = append(anchors, anchor{key, b.owners[i]})
	}
	slices.SortFunc(anchors, func(a, b anchor) int {
		return cmp.Or(cmp.Compare(a.key, b.key), cmp.Compare(a.owner, b.owner))
	})
	anchors = slices.Compact(anchors)

	x := &Index{
		serial:     serial,
		scanStart:  scanStart,
		scanEnd:    scanEnd,
		keys:       make([]uint64, len(anchors)),
		owners:     make([]uint32, len(anchors)),
		components: slices.Clip(b.components),
	}
	for i, a := range anchors {
		x.keys[i], x.owners[i] = a.key, a.owner
	}
	*b = Builder{}
	return x
}
