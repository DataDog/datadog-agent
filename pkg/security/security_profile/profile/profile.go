// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package profile holds profile related files
package profile

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/DataDog/datadog-go/v5/statsd"
	"go.uber.org/atomic"

	"github.com/DataDog/datadog-agent/pkg/security/config"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers"
	cgroupModel "github.com/DataDog/datadog-agent/pkg/security/resolvers/cgroup/model"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/securitycontext"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/tags"
	"github.com/DataDog/datadog-agent/pkg/security/secl/containerutils"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/utils"

	activity_tree "github.com/DataDog/datadog-agent/pkg/security/security_profile/activity_tree"
	mtdt "github.com/DataDog/datadog-agent/pkg/security/security_profile/activity_tree/metadata"
)

// VersionContext holds the context of one version (defined by its image tag)
type VersionContext struct {
	FirstSeenNano uint64
	LastSeenNano  uint64

	EventTypeState map[model.EventType]*EventTypeState

	// Syscalls is the syscalls profile
	Syscalls []uint32

	// Tags defines the tags used to compute this profile, for each present profile versions
	Tags []string
}

// AddTags adds to the version context the non-instance tags it doesn't hold yet.
// Instance-specific tags (e.g. pod_name, container_id) are attached to live Instances
// rather than persisted on the VersionContext.
func (ctx *VersionContext) AddTags(tags []string) {
	ctx.Tags = appendMissingNonInstanceTags(ctx.Tags, tags)
}

func appendMissingTagsWithSet(dst []string, seen map[string]struct{}, tags []string) []string {
	for _, tag := range tags {
		if tag == "" {
			continue
		}
		if _, ok := seen[tag]; !ok {
			seen[tag] = struct{}{}
			dst = append(dst, tag)
		}
	}
	return dst
}

func effectiveInstanceImageTag(tag string) string {
	if tag == "" {
		return "latest"
	}
	return tag
}

// EventTypeState defines an event type state
type EventTypeState struct {
	LastAnomalyNano uint64
	State           model.EventFilteringProfileState
}

type activityTreeOpts struct {
	pathsReducer      *activity_tree.PathsReducer
	differentiateArgs bool
	dnsMatchMaxDepth  int
	pathPatterns      activity_tree.PathPatternConfig

	unattributedActivity bool
}

// Profile represents a security profile
type Profile struct {
	// common to ActivityDump and SecurityProfile
	sync.Mutex
	ActivityTree *activity_tree.ActivityTree
	treeOpts     activityTreeOpts

	Header   ActivityDumpHeader
	Metadata mtdt.Metadata
	// SecurityContexts holds the declared SecurityContexts observed for this
	// image, keyed by workload-template slot.
	SecurityContexts map[securitycontext.Key]*securitycontext.SecurityContext
	selector         cgroupModel.WorkloadSelector
	tags             []string
	// tagsHeapSize tracks the estimated heap bytes of p.tags, all VersionContext.Tags,
	// and all live Instances' Tags so ComputeHeapSize() stays O(1). Protected by p.Mutex.
	tagsHeapSize int64

	versionContexts map[string]*VersionContext
	// shortImage is the first workload short_image learned from version-context tags.
	// It does not change for the life of the profile, so later tags are not scanned again.
	shortImage string

	eventTypes []model.EventType

	// fields from SecurityProfile
	// TODO: move the following fields to a dedicated "WorkloadProfileGroup" struct responsible for managing the profile instances
	profileCookie  uint64
	LoadedInKernel *atomic.Bool
	LoadedNano     *atomic.Uint64
	// Instances is the list of workload instances to witch the profile should apply
	InstancesLock sync.Mutex
	Instances     []*tags.Workload

	// V2
	// First has been sent
	hasAlreadyBeenSent *atomic.Bool
	isEnabled          bool
	// observedRollups makes the encoder derive per-version syscall/capability lists from the tree.
	observedRollups bool
	// insertingContainerID and insertingCGroupID hold the workload ID of the event
	// being inserted under p.Mutex so MatchesSelector accepts its process lineage
	// even if the container or cgroup already exited and is not in Instances.
	insertingContainerID containerutils.ContainerID
	insertingCGroupID    containerutils.CGroupID

	baseMountNSByCgroup map[uint64]baseMountNSPin
}

// baseMountNSPin is a workload's base mount namespace. A pin is provisional when it was
// derived from the namespace of the event itself because the workload's root process was
// not resolvable: that event may come from a process that has setns'd away from the base,
// so the value is replaced as soon as an authoritative one is available.
type baseMountNSPin struct {
	nsID          uint32
	authoritative bool
}

// IsEnabled returns true if the profile is enabled
func (p *Profile) IsEnabled() bool {
	p.Lock()
	defer p.Unlock()

	return p.isEnabled
}

// SaveSecurityContext stores sc under key. Zero-value keys and nil values
// are dropped. Last write wins per key.
func (p *Profile) SaveSecurityContext(key securitycontext.Key, sc *securitycontext.SecurityContext) {
	if sc == nil || key.IsZero() {
		return
	}
	p.Lock()
	defer p.Unlock()
	if p.SecurityContexts == nil {
		p.SecurityContexts = make(map[securitycontext.Key]*securitycontext.SecurityContext, 1)
	}
	p.SecurityContexts[key] = sc
}

// Disable disables the profile and drops its activity tree and tags to free the memory it held.
func (p *Profile) Disable() {
	p.Lock()
	defer p.Unlock()

	p.isEnabled = false
	p.resetActivityTreeLocked()
	p.tags = nil
	for _, ctx := range p.versionContexts {
		ctx.Tags = nil
	}
	p.InstancesLock.Lock()
	for _, inst := range p.Instances {
		inst.Lock()
		inst.Tags = nil
		inst.Unlock()
	}
	p.InstancesLock.Unlock()
	p.tagsHeapSize = 0
}

// resetActivityTreeLocked replaces the activity tree with a fresh, empty one. The caller must hold p.Lock().
func (p *Profile) resetActivityTreeLocked() {
	p.ActivityTree = activity_tree.NewActivityTree(p, p.treeOpts.pathsReducer, "security_profile")
	p.ActivityTree.DNSMatchMaxDepth = p.treeOpts.dnsMatchMaxDepth
	p.ActivityTree.KeepUnattributedActivity = p.treeOpts.unattributedActivity
	if p.treeOpts.differentiateArgs {
		p.ActivityTree.DifferentiateArgs()
	}
}

// HasAlreadyBeenSent returns true if the profile has already been sent
func (p *Profile) HasAlreadyBeenSent() bool {
	return p.hasAlreadyBeenSent.Load()
}

// SetHasAlreadyBeenSent sets the hasAlreadyBeenSent flag to true
func (p *Profile) SetHasAlreadyBeenSent() {
	p.hasAlreadyBeenSent.Store(true)
}

// Opts defines the options to create a new profile
type Opts func(*Profile)

// WithWorkloadSelector sets the workload selector of a new profile
func WithWorkloadSelector(selector cgroupModel.WorkloadSelector) Opts {
	return func(p *Profile) {
		p.selector = selector
	}
}

// WithEventTypes sets the event types of a new profile
func WithEventTypes(eventTypes []model.EventType) Opts {
	return func(p *Profile) {
		p.eventTypes = eventTypes
	}
}

// WithObservedRollups makes the encoder derive per-version syscall/capability
// lists from the activity tree (V2 only; V1 keeps the backend-supplied list).
func WithObservedRollups() Opts {
	return func(p *Profile) {
		p.observedRollups = true
	}
}

// WithUnattributedActivity keeps the activity of the processes that can't be placed in the activity tree
func WithUnattributedActivity() Opts {
	return func(p *Profile) {
		p.treeOpts.unattributedActivity = true
	}
}

// WithPathsReducer sets the path reducer of a new profile
func WithPathsReducer(pathsReducer *activity_tree.PathsReducer) Opts {
	return func(p *Profile) {
		p.treeOpts.pathsReducer = pathsReducer
	}
}

// WithDifferentiateArgs sets whether arguments should be used to differentiate processes in the new profile
func WithDifferentiateArgs(differentiateArgs bool) Opts {
	return func(p *Profile) {
		p.treeOpts.differentiateArgs = differentiateArgs
	}
}

// WithDNSMatchMaxDepth sets the maximum depth used to compare domain names in the new profile
func WithDNSMatchMaxDepth(dnsMatchMaxDepth int) Opts {
	return func(p *Profile) {
		p.treeOpts.dnsMatchMaxDepth = dnsMatchMaxDepth
	}
}

// WithPathPatterns enables path-pattern merging on the profile's
// ActivityTree with the provided configuration.
func WithPathPatterns(cfg activity_tree.PathPatternConfig) Opts {
	return func(p *Profile) {
		p.treeOpts.pathPatterns = cfg
	}
}

// New returns a new profile
func New(opts ...Opts) *Profile {
	p := &Profile{
		Header: ActivityDumpHeader{
			DNSNames: utils.NewStringKeys(nil),
		},
		LoadedInKernel:     atomic.NewBool(false),
		LoadedNano:         atomic.NewUint64(0),
		hasAlreadyBeenSent: atomic.NewBool(false),
		versionContexts:    make(map[string]*VersionContext),
		profileCookie:      utils.RandNonZeroUint64(),
		isEnabled:          true,
	}

	for _, opt := range opts {
		opt(p)
	}

	p.ActivityTree = activity_tree.NewActivityTree(p, p.treeOpts.pathsReducer, "security_profile")
	p.ActivityTree.DNSMatchMaxDepth = p.treeOpts.dnsMatchMaxDepth
	p.ActivityTree.KeepUnattributedActivity = p.treeOpts.unattributedActivity
	if p.treeOpts.differentiateArgs {
		p.ActivityTree.DifferentiateArgs()
	}
	if p.treeOpts.pathPatterns.Enabled {
		p.ActivityTree.Stats.SetPathPatternConfig(p.treeOpts.pathPatterns)
	}

	if p.selector.Tag != "" && p.selector.Tag != "*" {
		p.versionContexts[p.selector.Tag] = &VersionContext{
			EventTypeState: make(map[model.EventType]*EventTypeState),
		}
	}

	return p
}

// SetTreeType updates the type and owner of the ActivityTree of this profile
func (p *Profile) SetTreeType(validator activity_tree.Owner, treeType string) {
	p.Lock()
	defer p.Unlock()
	p.ActivityTree.SetType(treeType, validator)
}

// GetSelectorStr returns the string representation of the profile selector
func (p *Profile) GetSelectorStr() string {
	p.Lock()
	defer p.Unlock()
	return p.getSelectorStr()
}

// getSelectorStr internal, thread-unsafe version of GetSelectorStr
func (p *Profile) getSelectorStr() string {
	if p.selector.IsReady() {
		return p.selector.String()
	}
	return "empty_selector"
}

// Encode encodes an activity dump in the provided format
func (p *Profile) Encode(format config.StorageFormat) (*bytes.Buffer, error) {
	switch format {
	case config.JSON:
		return p.EncodeJSON("")
	case config.Protobuf:
		return p.EncodeSecDumpProtobuf()
	case config.Dot:
		return p.EncodeDOT()
	case config.Profile:
		return p.EncodeSecurityProfileProtobuf()
	default:
		return nil, fmt.Errorf("couldn't encode activity dump [%s] as [%s]: unknown format", p.GetSelectorStr(), format)
	}
}

// Decode decodes an activity dump from a file; a ".gz" file is decompressed in memory.
func (p *Profile) Decode(inputFile string) error {
	ext := filepath.Ext(inputFile)
	compressed := ext == ".gz"
	if compressed {
		ext = filepath.Ext(strings.TrimSuffix(inputFile, ext))
	}

	format, err := config.ParseStorageFormat(ext)
	if err != nil {
		return err
	}

	f, err := os.Open(inputFile)
	if err != nil {
		return fmt.Errorf("couldn't open activity dump file: %w", err)
	}
	defer f.Close()

	if !compressed {
		return p.DecodeFromReader(f, format)
	}

	gzipReader, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("couldn't create gzip reader: %w", err)
	}
	defer gzipReader.Close()

	return p.DecodeFromReader(gzipReader, format)
}

// DecodeFromReader decodes an activity dump from a reader with the provided format
func (p *Profile) DecodeFromReader(reader io.Reader, format config.StorageFormat) error {
	switch format {
	case config.Protobuf:
		return p.DecodeSecDumpProtobuf(reader)
	case config.Profile:
		return p.DecodeSecurityProfileProtobuf(reader)
	case config.JSON:
		return p.DecodeJSON(reader)
	default:
		return fmt.Errorf("unsupported input format: %s", format)
	}
}

// IsEmpty return true if the dump did not contain any nodes
func (p *Profile) IsEmpty() bool {
	p.Lock()
	defer p.Unlock()
	return p.ActivityTree.IsEmpty()
}

// InsertAndGetSize inserts an event in the profile and returns the new size of the profile if the event was inserted
func (p *Profile) InsertAndGetSize(event *model.Event, insertMissingProcesses bool, imageTag string, generationType activity_tree.NodeGenerationType, resolvers *resolvers.EBPFResolvers) (bool, int64, error) {
	p.Lock()
	defer p.Unlock()

	ok, _, _, err := p.ActivityTree.Insert(event, insertMissingProcesses, imageTag, generationType, resolvers)
	if !ok || err != nil {
		return ok, 0, err
	}

	return ok, p.ActivityTree.Stats.ApproximateSize(), nil
}

// Insert inserts an event in the profile and returns the matched or created process node
// and the activity nodes that correspond to the event.
func (p *Profile) Insert(event *model.Event, insertMissingProcesses bool, imageTag string, generationType activity_tree.NodeGenerationType, resolvers *resolvers.EBPFResolvers) (bool, *activity_tree.ProcessNode, []*activity_tree.NodeBase, error) {
	p.Lock()
	defer p.Unlock()

	return p.InsertLocked(event, insertMissingProcesses, imageTag, generationType, resolvers)
}

// InsertLocked inserts an event in the profile while the caller already holds p's lock
func (p *Profile) InsertLocked(event *model.Event, insertMissingProcesses bool, imageTag string, generationType activity_tree.NodeGenerationType, resolvers *resolvers.EBPFResolvers) (bool, *activity_tree.ProcessNode, []*activity_tree.NodeBase, error) {
	if p.observedRollups && event != nil && event.ProcessCacheEntry != nil {
		if id := event.ProcessCacheEntry.ContainerContext.ContainerID; id != "" {
			p.insertingContainerID = id
		} else {
			p.insertingCGroupID = event.ProcessCacheEntry.CGroup.CGroupID
		}
		defer func() {
			p.insertingContainerID = ""
			p.insertingCGroupID = ""
		}()
	}

	return p.ActivityTree.Insert(event, insertMissingProcesses, imageTag, generationType, resolvers)
}

// PinBaseMountNamespace records the base mount namespace of the workload identified by
// cgroupInode and reports whether the caller should seed the mount table for it. It
// returns true only on the first pin and when a provisional pin is replaced by a
// differing authoritative one, so callers can gate the cost of seeding on it.
func (p *Profile) PinBaseMountNamespace(cgroupInode uint64, nsID uint32, authoritative bool) bool {
	p.Lock()
	defer p.Unlock()

	if cgroupInode == 0 || nsID == 0 {
		return false
	}
	if p.baseMountNSByCgroup == nil {
		p.baseMountNSByCgroup = make(map[uint64]baseMountNSPin)
	}

	if cur, pinned := p.baseMountNSByCgroup[cgroupInode]; pinned {
		if cur.authoritative || !authoritative {
			return false
		}
		if cur.nsID == nsID {
			// the provisional pin guessed right, so promote it without seeding again
			p.baseMountNSByCgroup[cgroupInode] = baseMountNSPin{nsID: nsID, authoritative: true}
			return false
		}
	}

	p.baseMountNSByCgroup[cgroupInode] = baseMountNSPin{nsID: nsID, authoritative: authoritative}
	p.ActivityTree.SetBaseMountNamespace(cgroupInode, nsID)
	return true
}

// RemoveBaseMountNamespace drops the base mount namespace recorded for the workload
// identified by cgroupInode.
func (p *Profile) RemoveBaseMountNamespace(cgroupInode uint64) {
	p.Lock()
	defer p.Unlock()

	if _, ok := p.baseMountNSByCgroup[cgroupInode]; !ok {
		return
	}
	delete(p.baseMountNSByCgroup, cgroupInode)
	p.ActivityTree.RemoveBaseMountNamespace(cgroupInode)
}

func (p *Profile) ClaimMountNamespaceSeed(cgroupInode uint64, nsID uint32, imageTag string) bool {
	p.Lock()
	defer p.Unlock()

	if cgroupInode == 0 || nsID == 0 {
		return false
	}
	if pin, ok := p.baseMountNSByCgroup[cgroupInode]; ok && pin.nsID == nsID {
		return false
	}
	imageTagID := p.ActivityTree.GetOrInsertImageTag(imageTag)
	return p.ActivityTree.ClaimMountNamespaceSeed(imageTagID, nsID)
}

func (p *Profile) ReleaseMountNamespaceSeed(nsID uint32, imageTag string) {
	p.Lock()
	defer p.Unlock()

	if nsID == 0 {
		return
	}
	imageTagID := p.ActivityTree.GetImageTagID(imageTag)
	p.ActivityTree.ReleaseMountNamespaceSeed(imageTagID, nsID)
}

// InsertMount inserts a mount into the profile's deduplicated mount table
func (p *Profile) InsertMount(mnt *model.Mount, cgroupInode uint64, imageTag string, generationType activity_tree.NodeGenerationType, timestamp time.Time) bool {
	p.Lock()
	defer p.Unlock()

	imageTagID := p.ActivityTree.GetOrInsertImageTag(imageTag)
	return p.ActivityTree.InsertMount(cgroupInode, mnt.NamespaceInode, mnt.Path, mnt.RootStr, mnt.FSType, mnt.MountFlags, imageTagID, generationType, timestamp, false)
}

// ComputeInMemorySize returns the legacy shallow size estimate of the profile in memory
// (node counts × struct header sizes). Kept for V1 (legacy Manager / ActivityDump) which
// has tuned its thresholds against this number — do not change its semantics.
func (p *Profile) ComputeInMemorySize() int64 {
	p.Lock()
	defer p.Unlock()
	return p.ActivityTree.Stats.ApproximateSize()
}

// ComputeHeapSize returns the profile's incrementally-tracked real heap footprint in bytes:
// the activity tree plus the tags held by its version contexts and active instances (zero when disabled).
// V2 uses this for its max-size check and the profile_size metric.
func (p *Profile) ComputeHeapSize() int64 {
	p.Lock()
	defer p.Unlock()

	if !p.isEnabled {
		return 0
	}
	return p.ActivityTree.Stats.HeapSize() + max(0, p.tagsHeapSize)
}

func (p *Profile) recomputeTagsHeapSizeLocked() {
	p.tagsHeapSize = p.tagsHeapSizeLocked()
}

func (p *Profile) tagsHeapSizeLocked() int64 {
	var total int64
	total += stringSliceBytes(p.tags)
	for _, ctx := range p.versionContexts {
		total += stringSliceBytes(ctx.Tags)
	}
	p.InstancesLock.Lock()
	for _, inst := range p.Instances {
		inst.RLock()
		total += stringSliceBytes(inst.Tags)
		inst.RUnlock()
	}
	p.InstancesLock.Unlock()
	return total
}

// AddOrUpdateInstance adds cacheEntry to p.Instances if not already tracked, or merges its
// selector tag and instance tags into the existing entry, updating tagsHeapSize incrementally.
// Returns true when a new instance was added.
func (p *Profile) AddOrUpdateInstance(cacheEntry *cgroupModel.CacheEntry, selector cgroupModel.WorkloadSelector, rawTags []string) bool {
	if cacheEntry == nil {
		return false
	}

	p.Lock()
	defer p.Unlock()
	if !p.isEnabled {
		return false
	}

	p.InstancesLock.Lock()
	defer p.InstancesLock.Unlock()

	workloadID := workloadIDFromCacheEntry(cacheEntry)
	for _, w := range p.Instances {
		if w.GetWorkloadID() == workloadID {
			p.updateInstanceTagsLocked(w, selector, rawTags)
			return false
		}
	}

	instTags := FilterInstanceTags(rawTags)
	w := &tags.Workload{
		GCroupCacheEntry: cacheEntry,
		Selector:         selector,
		Tags:             instTags,
	}
	p.Instances = append(p.Instances, w)
	p.tagsHeapSize += stringSliceBytes(instTags)
	p.Metadata.ContainerID = cacheEntry.GetContainerID()
	p.Metadata.CGroupContext = cacheEntry.GetCGroupContext()
	return true
}

// UpdateInstanceTags updates the selector tag and merges rawTags into the already-tracked
// instance matching workloadID, updating tagsHeapSize incrementally.
func (p *Profile) UpdateInstanceTags(workloadID containerutils.WorkloadID, selector cgroupModel.WorkloadSelector, rawTags []string) {
	if workloadID == nil {
		return
	}

	p.Lock()
	defer p.Unlock()
	if !p.isEnabled {
		return
	}

	p.InstancesLock.Lock()
	defer p.InstancesLock.Unlock()

	for _, w := range p.Instances {
		if w.GetWorkloadID() == workloadID {
			p.updateInstanceTagsLocked(w, selector, rawTags)
			return
		}
	}
}

func (p *Profile) updateInstanceTagsLocked(w *tags.Workload, selector cgroupModel.WorkloadSelector, rawTags []string) {
	w.Lock()
	if (w.Selector.Tag == "" || w.Selector.Tag == "*") && selector.Tag != "" && selector.Tag != "*" {
		w.Selector.Tag = selector.Tag
	}
	if len(rawTags) > 0 {
		before := stringSliceBytes(w.Tags)
		w.Tags = MergeInstanceTags(w.Tags, rawTags)
		p.tagsHeapSize += stringSliceBytes(w.Tags) - before
	}
	w.Unlock()
}

// RemoveInstance removes the instance matching workloadID from p.Instances, subtracting its
// tag heap footprint and refreshing profile metadata if instances remain.
// Returns whether an instance was removed and the remaining instance count.
func (p *Profile) RemoveInstance(workloadID containerutils.WorkloadID) (bool, int) {
	p.Lock()
	defer p.Unlock()
	p.InstancesLock.Lock()
	defer p.InstancesLock.Unlock()

	removed := false
	for i, w := range p.Instances {
		if w.GetWorkloadID() == workloadID {
			w.RLock()
			removedBytes := stringSliceBytes(w.Tags)
			w.RUnlock()
			p.tagsHeapSize -= removedBytes
			p.Instances = slices.Delete(p.Instances, i, i+1)
			removed = true
			if n := len(p.Instances); n > 0 {
				activeEntry := p.Instances[n-1].GCroupCacheEntry
				p.Metadata.ContainerID = activeEntry.GetContainerID()
				p.Metadata.CGroupContext = activeEntry.GetCGroupContext()
			}
			break
		}
	}
	return removed, len(p.Instances)
}

func workloadIDFromCacheEntry(cacheEntry *cgroupModel.CacheEntry) containerutils.WorkloadID {
	if id := cacheEntry.GetContainerID(); id != "" {
		return id
	}
	if id := cacheEntry.GetCGroupID(); id != "" {
		return id
	}
	return nil
}

// FakeOverweight fakes an overweight profile
func (p *Profile) FakeOverweight() {
	p.Lock()
	defer p.Unlock()
	p.ActivityTree.Stats.ProcessNodes = 99999
}

// AddTags adds tags to the profile
func (p *Profile) AddTags(tags []string) {
	p.Lock()
	defer p.Unlock()

	before := stringSliceBytes(p.tags)
	existingTagNames := make([]string, 0, len(p.tags))
	for _, tag := range p.tags {
		existingTagNames = append(existingTagNames, utils.GetTagName(tag))
	}

	for _, tag := range tags {
		tagName := utils.GetTagName(tag)
		if !slices.Contains(existingTagNames, tagName) {
			p.tags = append(p.tags, tag)
		}
	}
	p.tagsHeapSize += stringSliceBytes(p.tags) - before
}

// GetTagValue returns the value of the given tag name
func (p *Profile) GetTagValue(tagName string) string {
	p.Lock()
	defer p.Unlock()

	return utils.GetTagValue(tagName, p.tags)
}

// HasTag returns true if the profile has the given tag
func (p *Profile) HasTag(tag string) bool {
	p.Lock()
	defer p.Unlock()

	return slices.Contains(p.tags, tag)
}

// GetTags returns a copy of the profile tags
func (p *Profile) GetTags() []string {
	p.Lock()
	defer p.Unlock()

	tags := make([]string, len(p.tags))
	copy(tags, p.tags)
	return tags
}

// GetDumpTags returns the tags sent with a dump of the profile: the tags of each retained
// version context plus the instance tags of currently running instances attached to those
// versions, each distinct tag once.
func (p *Profile) GetDumpTags() []string {
	p.Lock()
	defer p.Unlock()

	return p.getDumpTags()
}

func (p *Profile) getDumpTags() []string {
	ordered := p.getTimeOrderedVersionContexts()
	p.InstancesLock.Lock()
	defer p.InstancesLock.Unlock()

	capacity := len(p.Instances) * 4
	for _, ctx := range ordered {
		capacity += len(ctx.Tags)
	}
	if capacity == 0 {
		return nil
	}
	seen := make(map[string]struct{}, capacity)
	tags := make([]string, 0, capacity)
	for _, ctx := range ordered {
		tags = appendMissingTagsWithSet(tags, seen, ctx.Tags)
	}
	for _, inst := range p.Instances {
		inst.RLock()
		if _, ok := p.versionContexts[effectiveInstanceImageTag(inst.Selector.Tag)]; ok {
			tags = appendMissingTagsWithSet(tags, seen, inst.Tags)
		}
		inst.RUnlock()
	}
	return tags
}

// Snapshot collects procfs data for all the processes in the activity tree
func (p *Profile) Snapshot(newEvent func() *model.Event) {
	p.Lock()
	defer p.Unlock()

	p.ActivityTree.Snapshot(newEvent, p.Metadata.ContainerID)
}

// GetWorkloadSelector returns the workload selector
func (p *Profile) GetWorkloadSelector() *cgroupModel.WorkloadSelector {
	p.Lock()
	defer p.Unlock()

	if p.selector.IsReady() {
		return &p.selector
	}

	var selector cgroupModel.WorkloadSelector
	var err error
	if p.Metadata.ContainerID != "" {
		imageTag := utils.GetTagValue("image_tag", p.tags)
		selector, err = cgroupModel.NewWorkloadSelector(utils.GetTagValue("image_name", p.tags), imageTag)
		if err != nil {
			return nil
		}
	} else if p.Metadata.CGroupContext.CGroupID != "" {
		selector, err = cgroupModel.NewWorkloadSelector(utils.GetTagValue("service", p.tags), utils.GetTagValue("version", p.tags))
		if err != nil {
			return nil
		}
	} else {
		return nil
	}

	p.selector = selector
	// Once per workload, when tags are resolved and the first time we successfully get the selector, tag all the existing nodes
	p.ActivityTree.TagAllNodes(selector.Tag, time.Now())

	return &p.selector
}

// SendStats sends stats for this profile's activity tree. extraTags are added to the per-profile v2 metrics.
func (p *Profile) SendStats(statsdClient statsd.ClientInterface, extraTags ...string) error {
	p.Lock()
	defer p.Unlock()

	return p.ActivityTree.SendStats(statsdClient, extraTags...)
}

// AddSnapshotAncestors adds the given process branch to the profile, calling the callback for each process cache entry which resulted in a new node insertion
func (p *Profile) AddSnapshotAncestors(ancestors []*model.ProcessCacheEntry, resolvers *resolvers.EBPFResolvers, callback func(*model.ProcessCacheEntry)) {
	p.Lock()
	defer p.Unlock()

	imageTag := utils.GetTagValue("image_tag", p.tags)

	for _, process := range ancestors {
		node, _, err := p.ActivityTree.CreateProcessNode(process, imageTag, activity_tree.Snapshot, false, resolvers)
		if err != nil {
			continue
		}
		if node != nil && callback != nil {
			callback(process)
		}
	}
}

// Contains checks if the profile contains the given event
func (p *Profile) Contains(event *model.Event, insertMissingProcesses bool, imageTag string, generationType activity_tree.NodeGenerationType, resolvers *resolvers.EBPFResolvers) (bool, error) {
	p.Lock()
	defer p.Unlock()

	return p.ActivityTree.Contains(event, insertMissingProcesses, imageTag, generationType, resolvers)
}

// SecurityProfile funcs

// GetProfileCookie returns the profile cookie
func (p *Profile) GetProfileCookie() uint64 {
	p.Lock()
	defer p.Unlock()

	return p.profileCookie
}

// GenerateSyscallsFilters generates the syscall filters for the profile
func (p *Profile) GenerateSyscallsFilters() [64]byte {
	p.Lock()
	defer p.Unlock()

	var output [64]byte
	for _, pCtxt := range p.versionContexts {
		for _, syscall := range pCtxt.Syscalls {
			if syscall/8 < 64 && (1<<(syscall%8) < 256) {
				output[syscall/8] |= 1 << (syscall % 8)
			}
		}
	}
	return output
}

// GetState returns the state of a profile for a given imageTag
func (p *Profile) getState(imageTag string) model.EventFilteringProfileState {
	pCtx, ok := p.versionContexts[imageTag]
	if !ok {
		return model.NoProfile
	}
	if len(pCtx.EventTypeState) == 0 {
		return model.AutoLearning
	}
	state := model.StableEventType
	for _, et := range p.eventTypes {
		s, ok := pCtx.EventTypeState[et]
		if !ok {
			continue
		}
		if s.State == model.UnstableEventType {
			return model.UnstableEventType
		} else if s.State != model.StableEventType {
			state = model.AutoLearning
		}
	}
	return state
}

func (p *Profile) getGlobalState() model.EventFilteringProfileState {
	globalState := model.AutoLearning
	for imageTag := range p.versionContexts {
		state := p.getState(imageTag)
		if state == model.UnstableEventType {
			return model.UnstableEventType
		} else if state == model.StableEventType {
			globalState = model.StableEventType
		}
	}
	return globalState // AutoLearning or StableEventType
}

// GetVersionContext returns the context of the given version if any
func (p *Profile) GetVersionContext(imageTag string) (*VersionContext, bool) {
	p.Lock()
	defer p.Unlock()

	ctx, ok := p.versionContexts[imageTag]
	return ctx, ok
}

// GetVersionContextTags returns a copy of the tags of the given version if any, including the
// instance tags of currently running instances attached to that version.
func (p *Profile) GetVersionContextTags(imageTag string) ([]string, bool) {
	p.Lock()
	defer p.Unlock()

	return p.versionTagsLocked(imageTag)
}

// versionTagsLocked returns a fresh slice with the persisted version tags of imageTag
// followed by the instance tags of all currently running instances attached to imageTag,
// each distinct tag once. Callers must hold p.Lock() and must not hold p.InstancesLock.
func (p *Profile) versionTagsLocked(imageTag string) ([]string, bool) {
	ctx, ok := p.versionContexts[imageTag]
	if !ok {
		return nil, false
	}
	p.InstancesLock.Lock()
	defer p.InstancesLock.Unlock()

	if len(p.Instances) == 0 {
		return slices.Clone(ctx.Tags), true
	}
	capacity := len(ctx.Tags) + len(p.Instances)*4
	seen := make(map[string]struct{}, capacity)
	tags := make([]string, 0, capacity)
	tags = appendMissingTagsWithSet(tags, seen, ctx.Tags)
	for _, inst := range p.Instances {
		inst.RLock()
		if effectiveInstanceImageTag(inst.Selector.Tag) == imageTag {
			tags = appendMissingTagsWithSet(tags, seen, inst.Tags)
		}
		inst.RUnlock()
	}
	return tags, true
}

// ShortImage returns the cached workload short_image, or empty if none was learned.
// It is not part of the profile selector.
func (p *Profile) ShortImage() string {
	p.Lock()
	defer p.Unlock()
	return p.shortImage
}

// learnShortImage keeps the first short_image found in tags. The caller must hold p.Lock.
func (p *Profile) learnShortImage(tags []string) {
	if p.shortImage != "" {
		return
	}
	if shortImage := utils.GetTagValue("short_image", tags); shortImage != "" {
		p.shortImage = shortImage
	}
}

// UpdateVersionContextLastSeen refreshes an existing version's last seen timestamp.
// It returns false if the version has already been evicted.
func (p *Profile) UpdateVersionContextLastSeen(imageTag string, nowTimestamp uint64) bool {
	p.Lock()
	defer p.Unlock()

	ctx, ok := p.versionContexts[imageTag]
	if ok {
		ctx.LastSeenNano = nowTimestamp
	}
	return ok
}

// GetVersions returns the versions stored in the profile (debug purpose only)
func (p *Profile) GetVersions() []string {
	p.Lock()
	defer p.Unlock()
	versions := []string{}
	for version := range p.versionContexts {
		versions = append(versions, version)
	}
	return versions
}

// SetVersionState force a state for a given version (debug purpose only)
func (p *Profile) SetVersionState(imageTag string, state model.EventFilteringProfileState, lastAnomalyNano uint64) error {
	p.Lock()
	defer p.Unlock()

	ctx, found := p.versionContexts[imageTag]
	if !found {
		return errors.New("profile version not found")
	}
	for _, et := range p.eventTypes {
		if eventState, ok := ctx.EventTypeState[et]; ok {
			eventState.State = state
		} else {
			ctx.EventTypeState[et] = &EventTypeState{
				LastAnomalyNano: lastAnomalyNano,
				State:           state,
			}
		}
	}
	return nil
}

// IsEventTypeValid returns true if the event type is valid for the profile
func (p *Profile) IsEventTypeValid(evtType model.EventType) bool {
	return slices.Contains(p.eventTypes, evtType)
}

// GetGlobalEventTypeState returns the global state of a profile for a given event type: AutoLearning, StableEventType or UnstableEventType
func (p *Profile) GetGlobalEventTypeState(et model.EventType) model.EventFilteringProfileState {
	p.Lock()
	defer p.Unlock()

	globalState := model.AutoLearning
	for _, ctx := range p.versionContexts {
		s, ok := ctx.EventTypeState[et]
		if !ok {
			continue
		}
		if s.State == model.UnstableEventType {
			return model.UnstableEventType
		} else if s.State == model.StableEventType {
			globalState = model.StableEventType
		}
	}
	return globalState // AutoLearning or StableEventType
}

// PrepareNewVersion creates a version context or refreshes its last seen timestamp, and
// adds to it the tags it doesn't hold yet.
// It evicts the least recently seen versions to enforce maxImageTags, retaining at
// least one version and never evicting the version being observed.
func (p *Profile) PrepareNewVersion(imageTag string, tags []string, maxImageTags int, nowTimestamp uint64) []string {
	p.Lock()
	defer p.Unlock()

	ctx, ok := p.versionContexts[imageTag]
	if !ok {
		ctx = &VersionContext{
			EventTypeState: make(map[model.EventType]*EventTypeState),
			FirstSeenNano:  nowTimestamp,
		}
		p.versionContexts[imageTag] = ctx
	}
	beforeLen, beforeCap := len(ctx.Tags), cap(ctx.Tags)
	ctx.AddTags(tags)
	if len(ctx.Tags) != beforeLen {
		p.tagsHeapSize += stringSliceAppendBytes(ctx.Tags, beforeLen, beforeCap)
	}
	p.learnShortImage(tags)
	ctx.LastSeenNano = nowTimestamp

	// Also trim profiles loaded from disk with more versions than the current limit.
	var evictedVersions []string
	for len(p.versionContexts) > max(1, maxImageTags) {
		evictedVersions = append(evictedVersions, p.evictProfileVersion(imageTag))
	}
	return evictedVersions
}

// AddVersionContext adds a new version context to the profile
func (p *Profile) AddVersionContext(version string, ctx *VersionContext) {
	p.Lock()
	defer p.Unlock()

	if prev, ok := p.versionContexts[version]; ok && prev != nil {
		p.tagsHeapSize -= stringSliceBytes(prev.Tags)
	}
	p.versionContexts[version] = ctx
	if ctx != nil {
		p.tagsHeapSize += stringSliceBytes(ctx.Tags)
		p.learnShortImage(ctx.Tags)
	}
}

func (p *Profile) evictProfileVersion(retainedImageTag string) string {
	if len(p.versionContexts) <= 0 {
		return "" // should not happen
	}

	oldest := uint64(math.MaxUint64)
	oldestImageTag := ""

	// Select the least recently seen image tag other than the current version.
	for imageTag, profileCtx := range p.versionContexts {
		if imageTag == retainedImageTag {
			continue
		}
		if oldestImageTag == "" || profileCtx.LastSeenNano < oldest {
			oldest = profileCtx.LastSeenNano
			oldestImageTag = imageTag
		}
	}
	// delete image context
	if evictedCtx := p.versionContexts[oldestImageTag]; evictedCtx != nil {
		p.tagsHeapSize -= stringSliceBytes(evictedCtx.Tags)
	}
	delete(p.versionContexts, oldestImageTag)

	// then, remove every trace of this version from the tree
	p.ActivityTree.EvictImageTag(oldestImageTag)
	return oldestImageTag
}

// GetEventTypes returns the event types of the profile
func (p *Profile) GetEventTypes() []model.EventType {
	return p.eventTypes
}

// LoadFromNewProfile loads a new profile into the current profile
func (p *Profile) LoadFromNewProfile(newProfile *Profile) {
	p.Lock()
	defer p.Unlock()

	p.Metadata = newProfile.Metadata
	p.selector = newProfile.selector
	p.ActivityTree = newProfile.ActivityTree
	p.ActivityTree.SetType("security_profile", p)
	// patternCfg is not serialized; re-apply on reload
	if p.treeOpts.pathPatterns.Enabled {
		p.ActivityTree.Stats.SetPathPatternConfig(p.treeOpts.pathPatterns)
	}
	p.ActivityTree.KeepUnattributedActivity = p.treeOpts.unattributedActivity
	p.Header = newProfile.Header
	p.tags = newProfile.tags
	p.versionContexts = newProfile.versionContexts
	p.recomputeTagsHeapSizeLocked()

	p.LoadedInKernel.Store(false)
	p.ActivityTree.ComputeActivityTreeStats()

	// if the input is an activity dump then change the selector to a profile selector
	if newProfile.selector.Tag != "*" {
		p.selector.Tag = "*"
	}
}

// Reset empties all internal fields so that this profile can be used again in the future
func (p *Profile) Reset() {
	p.LoadedInKernel.Store(false)
	p.LoadedNano.Store(0)
	p.Instances = nil
	// keep the profileCookie in case we end up reloading the profile from the cache
}

// ComputeSyscallsList computes the top level list of syscalls
func (p *Profile) ComputeSyscallsList() []uint32 {
	p.Lock()
	defer p.Unlock()

	return p.ActivityTree.ComputeSyscallsList()
}

// MatchesSelector is used to control how an event should be added to a profile
func (p *Profile) MatchesSelector(entry *model.ProcessCacheEntry) bool {
	if entry == nil {
		return false
	}
	if (p.insertingContainerID != "" && p.insertingContainerID == entry.ContainerContext.ContainerID) ||
		(p.insertingCGroupID != "" && p.insertingCGroupID == entry.CGroup.CGroupID) {
		return true
	}

	p.InstancesLock.Lock()
	defer p.InstancesLock.Unlock()

	for _, workload := range p.Instances {
		// Check if the workload IDs match
		workloadID := workload.GetWorkloadID()
		if workloadID != nil && (workloadID == entry.ContainerContext.ContainerID || workloadID == entry.CGroup.CGroupID) {
			return true
		}
	}
	return false
}

// NewProcessNodeCallback is called when a new process node is created
func (p *Profile) NewProcessNodeCallback(_ *activity_tree.ProcessNode) {}

// GetImageNameTag returns the image name and tag for the profiled container
func (p *Profile) GetImageNameTag() (string, string) {
	p.Lock()
	defer p.Unlock()

	return p.selector.Image, p.selector.Tag
}

func (p *Profile) getTimeOrderedVersionContexts() []*VersionContext {
	var orderedVersions []*VersionContext

	for _, version := range p.versionContexts {
		orderedVersions = append(orderedVersions, version)
	}
	slices.SortFunc(orderedVersions, func(a, b *VersionContext) int {
		if a.FirstSeenNano == b.FirstSeenNano {
			return 0
		} else if a.FirstSeenNano < b.FirstSeenNano {
			return -1
		}
		return 1
	})
	return orderedVersions
}

// GetVersionContextIndex returns the context of the given version if any
func (p *Profile) GetVersionContextIndex(index int) *VersionContext {
	p.Lock()
	orderedVersions := p.getTimeOrderedVersionContexts()
	p.Unlock()

	if index >= len(orderedVersions) {
		return nil
	}
	return orderedVersions[index]
}

// ListAllVersionStates prints the state of all versions of the profile
func (p *Profile) ListAllVersionStates() {
	p.Lock()
	defer p.Unlock()

	if len(p.versionContexts) > 0 {
		fmt.Printf("### Profile: %+v\n", p.GetSelectorStr())
		orderedVersions := p.getTimeOrderedVersionContexts()

		var versionsBuilder strings.Builder
		for version := range p.versionContexts {
			versionsBuilder.WriteString(version)
			versionsBuilder.WriteString(" ")
		}
		fmt.Printf("Versions: %s\n", versionsBuilder.String())

		fmt.Printf("Global state: %s\n", p.getGlobalState().String())
		for i, version := range orderedVersions {
			fmt.Printf("Version %d:\n", i)
			fmt.Printf("  - Tags: %+v\n", version.Tags)
			fmt.Printf("  - First seen: %v\n", time.Unix(0, int64(version.FirstSeenNano)))
			fmt.Printf("  - Last seen: %v\n", time.Unix(0, int64(version.LastSeenNano)))
			fmt.Printf("  - Event types:\n")
			for et, ets := range version.EventTypeState {
				fmt.Printf("    . %s: %+v\n", et, ets.State.String())
			}
		}
		fmt.Printf("Instances:\n")
		p.InstancesLock.Lock()
		defer p.InstancesLock.Unlock()
		for _, instance := range p.Instances {
			fmt.Printf("  - %+v\n", instance.GCroupCacheEntry.GetContainerID())
		}

	}
}
