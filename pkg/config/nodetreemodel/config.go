// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package nodetreemodel defines a model for the config using a tree of nodes
package nodetreemodel

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"go.uber.org/atomic"

	"github.com/DataDog/datadog-agent/pkg/config/basic"
	"github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/util/defaultpaths"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// sources lists the known sources, following the order of hierarchy between them
var sources = []model.Source{
	model.SourceDefault,
	model.SourceUnknown,
	model.SourceInfraMode,
	model.SourceFile,
	model.SourceAdditionalConfigFile,
	model.SourceEnvVar,
	model.SourceFleetPolicies,
	model.SourceConfigPostInit,
	model.SourceSecret,
	model.SourceLocalConfigProcess,
	model.SourceAgentRuntime,
	model.SourceRC,
	model.SourceCLI,
}

type deprecation struct {
	oldNames   []string
	oldEnvVars []string
	newEnvVar  string
}

var splitKeyFunc = splitKey

// ntmConfig implements Config
// - wraps a tree of node that represent config data
// - uses a lock to synchronize all methods
// - contains metadata about known keys, env var support
type ntmConfig struct {
	sync.RWMutex

	// ready is whether the schema has been built, which marks the config as ready for use
	ready *atomic.Bool

	// Bellow are all the different configuration layers. Each layers represents a source for our configuration.
	// They are merge into the 'root' tree following order of importance (see pkg/model/viper.go:sourcesPriority).

	// flag only used by tests, allows tests to treat the config as though its schema was dynamic
	// - it's okay to read the config before its schema is built
	// - it's okay to modify the config schema after it gets built
	// - unknown keys can be assigned and retrieved
	allowDynamicSchema *atomic.Bool
	// state of env vars, only used by tests to decide when to rebuild the env var layer. Necessary because
	// viper would lookup env vars at runtime, instead of storing them, and many many tests rely on this behavior
	lastRawEnv []string

	// tree debugger is used by the Stringify method, useful for debugging and test assertions
	td *treeDebugger

	// defaults contains the settings with a default value
	defaults *nodeImpl
	// unknown contains the settings set at runtime from unknown source. This should only evey be used by tests.
	unknown *nodeImpl
	// infraMode contains the settings set by infrastructure mode configurations
	infraMode *nodeImpl
	// file contains the settings pulled from YAML files
	file *nodeImpl
	// envs contains config settings created by environment variables
	envs *nodeImpl
	// configPostInit contains values computed during initial config setup.
	configPostInit *nodeImpl
	// secrets contains values resolved from secrets (ENC[...] placeholders).
	secrets *nodeImpl
	// localConfigProcess contains the settings pulled from the config process (process owning the source of truth
	// for the coniguration and mirrored by other processes).
	localConfigProcess *nodeImpl
	// runtime contains the settings set from the agent code itself at runtime (self configured values).
	runtime *nodeImpl
	// remoteConfig contains the settings pulled from Remote Config.
	remoteConfig *nodeImpl
	// fleetPolicies contains the settings pulled from fleetPolicies.
	fleetPolicies *nodeImpl
	// additionalConfigFiles contains the settings merged from additional configuration files (MergeConfig).
	additionalConfigFiles *nodeImpl
	// cli contains the settings set by users at runtime through the CLI.
	cli *nodeImpl

	// root contains the final configuration, it's the result of merging all other tree by ordre of priority
	root *nodeImpl

	envPrefix    string
	envTransform map[string]func(string) interface{}

	notificationReceivers []model.NotificationReceiver
	sequenceID            uint64

	// Proxy settings
	proxies *model.Proxy

	configName string
	configFile string
	configType string

	// configPaths is the set of path to look for the configuration file
	configPaths []string

	// configEnvVars is the set of env vars that are consulted for
	// any given configuration key. Multiple env vars can be associated with one key
	configEnvVars map[string][]string

	// when true, buildEnvVars produces an empty env layer instead of reading os.LookupEnv
	envVarsCleared atomic.Bool

	// known keys are the set of valid keys to get either leaf or inner node values
	// the map value represents `isLeaf` for each key
	knownKeys map[string]bool

	// sensitiveKeys are the settings that hold credentials
	sensitiveKeys map[string]struct{}
	// sensitiveEnvVars are the env vars bound to sensitiveKeys, computed when the schema is built
	sensitiveEnvVars map[string]struct{}

	// keys that are unknown, but are used by either the file or SetInTest
	// used to warn (a single time) on use.
	// sync.Map is used because checkKnownKey writes to this map while callers
	// only hold an RLock, so a plain map would cause concurrent map writes.
	unknownKeys sync.Map

	// All the keys for which we emitted a warnings upon calling `Set`. We don't want to flood the logs with the same
	// message. This map is used to keep track of already emitted errors
	setWarnings map[string]bool

	// Tracks whether the int64<->int Set() conversion has already warned once; later keys hitting it
	// log at DEBUG instead. Scoped to int64<->int since that's the conversion dominating fleet-wide
	// noise; other conversions still warn every time.
	setTypeWarnings map[string]bool

	// extraConfigFilePaths represents additional configuration file paths that will be merged into the main configuration when ReadInConfig() is called.
	extraConfigFilePaths []string

	// warnings contains a list of warnings about the config.
	warnings []string
	// configFileErrors holds one entry per config file with a parse problem, so
	// status and the GUI can surface them without string-matching warnings. A
	// later source must not mask an earlier one.
	configFileErrors []string

	// deprecation maps setting to their deprecated names
	deprecations map[string]deprecation

	// deprecatedNames map all deprecated setting to their new name
	deprecatedNames map[string]string

	startTime time.Time

	schemaID model.SchemaID
}

// NodeTreeConfig is an interface that gives access to nodes
type NodeTreeConfig interface {
	GetNode(string) (Node, error)
}

// OnUpdate adds a callback to the list of receivers to be called each time a value is changed in the configuration
// by a call to the 'Set' method.
// Callbacks are only called if the value is effectively changed.
func (c *ntmConfig) OnUpdate(callback model.NotificationReceiver) {
	c.Lock()
	defer c.Unlock()
	c.notificationReceivers = append(c.notificationReceivers, callback)
}

func (c *ntmConfig) getTreeBySource(source model.Source) (*nodeImpl, error) {
	switch source {
	case "root":
		return c.root, nil
	case model.SourceDefault:
		return c.defaults, nil
	case model.SourceUnknown:
		return c.unknown, nil
	case model.SourceInfraMode:
		return c.infraMode, nil
	case model.SourceFile:
		return c.file, nil
	case model.SourceAdditionalConfigFile:
		return c.additionalConfigFiles, nil
	case model.SourceEnvVar:
		return c.envs, nil
	case model.SourceConfigPostInit:
		return c.configPostInit, nil
	case model.SourceSecret:
		return c.secrets, nil
	case model.SourceLocalConfigProcess:
		return c.localConfigProcess, nil
	case model.SourceAgentRuntime:
		return c.runtime, nil
	case model.SourceRC:
		return c.remoteConfig, nil
	case model.SourceFleetPolicies:
		return c.fleetPolicies, nil
	case model.SourceCLI:
		return c.cli, nil
	}
	return nil, fmt.Errorf("invalid source: %s", source)
}

// SetTestOnlyDynamicSchema allows more flexible usage of the config, should only be used by tests
func (c *ntmConfig) SetTestOnlyDynamicSchema(allow bool) {
	c.allowDynamicSchema.Store(allow)
}

// RevertFinishedBackToBuilder returns an interface that can build more on the current
// config, instead of treating it as sealed
// NOTE: Only used by OTel, no new uses please!
func (c *ntmConfig) RevertFinishedBackToBuilder() model.BuildableConfig {
	c.Lock()
	defer c.Unlock()
	c.root = newInnerNode(nil) // invalidated with ready becoming false
	c.ready.Store(false)
	return c
}

// Set assigns the newValue to the given key and marks it as originating from the given source
func (c *ntmConfig) Set(key string, newValue interface{}, source model.Source) {
	c.set(key, newValue, source, nil)
}

// SetWithLock computes and writes a setting while holding the config write lock.
func (c *ntmConfig) SetWithLock(key string, source model.Source, update func(interface{}, model.Source) (interface{}, bool)) bool {
	if update == nil {
		panicInTest("SetWithLock callback must not be nil")
		return false
	}
	return c.set(key, nil, source, update)
}

func (c *ntmConfig) set(key string, newValue interface{}, source model.Source, update func(interface{}, model.Source) (interface{}, bool)) bool {
	if source == model.SourceEnvVar {
		panicInTest("Writing to env var layers is not allowed, use SourceAgentRuntime instead.")
	}
	c.maybeRebuild()

	c.Lock()
	locked := true
	defer func() {
		if locked {
			c.Unlock()
		}
	}()

	if !c.isKnownKey(key) {
		if c.allowDynamicSchema.Load() {
			_ = log.ErrorfStackDepth(3, "set value for unknown key '%s'", key)
		} else {
			_ = log.ErrorfStackDepth(3, "could not set '%s' unknown key", key)
			return false
		}
	}
	declaredNode := c.nodeAtPathFromNode(key, c.defaults)
	if declaredNode.IsInnerNode() {
		panicInTest("Key '%s' is partial path of a setting. 'Set' does not allow configuring multiple settings at once using maps", key)
		return false
	}
	previousValue := c.leafAtPathFromNode(strings.ToLower(key), c.root).Get()
	if update != nil {
		// Walk down from source to the first layer holding the key, so the callback never
		// receives a value from a higher-priority layer.
		lookupSource := source
		current, inLayer := c.valueInSource(strings.ToLower(key), lookupSource)
		for !inLayer && lookupSource.IsGreaterThan(model.SourceDefault) {
			lookupSource = lookupSource.PreviousSource()
			current, inLayer = c.valueInSource(strings.ToLower(key), lookupSource)
		}
		var apply bool
		newValue, apply = update(copyIfNeeded(current), lookupSource)
		if !apply {
			return false
		}
	}

	// convert the value to the type of the default
	if declaredNode.IsLeafNode() {
		if converted, err := basic.ConvertToDefaultType(newValue, declaredNode.Get(), false); err == nil {
			if ok := c.setWarnings[key]; !ok && reflect.TypeOf(converted) != reflect.TypeOf(newValue) {
				typePair := fmt.Sprintf("%T->%T", newValue, converted)
				isIntWidthConversion := typePair == "int64->int" || typePair == "int->int64"
				if isIntWidthConversion && c.setTypeWarnings[typePair] {
					log.DebugfStackDepth(3, "Set('%s'): converting value from %T to %T to match default type", key, newValue, converted)
				} else {
					log.WarnfStackDepth(3, "Set('%s'): converting value from %T to %T to match default type", key, newValue, converted)
					if isIntWidthConversion {
						c.setTypeWarnings[typePair] = true
					}
				}
				c.setWarnings[key] = true
			}
			newValue = converted
		}
	}

	// convert the key to lower case for the logs line and the notification
	key = strings.ToLower(key)

	newTree, err := c.insertValueIntoTree(key, newValue, source)
	if err != nil {
		_ = log.ErrorfStackDepth(3, "could not insert value: %s", err)
		return false
	} else if newTree != nil {
		// a new node was allocated, merge it into root
		c.root, _ = c.root.Merge(newTree)
	}

	receivers := slices.Clone(c.notificationReceivers)

	// Read back rather than trusting newValue: a write to a layer that loses the merge changes
	// nothing that resolves, and receivers are told what the setting is, not what was stored.
	resolved := c.leafAtPathFromNode(key, c.root)
	resolvedValue := resolved.Get()
	resolvedSource := resolved.Source()
	updateApplied := resolvedSource == source

	// if no value has changed we don't notify
	if reflect.DeepEqual(previousValue, resolvedValue) {
		return updateApplied
	}

	c.sequenceID++
	// Capture the sequenceID here whilst locked to send to the receivers
	// after unlocking.
	sequenceID := c.sequenceID
	c.Unlock()
	locked = false

	// notifying all receiver about the updated setting
	for _, receiver := range receivers {
		receiver(key, resolvedSource, previousValue, resolvedValue, sequenceID, "")
	}
	return updateApplied
}

func (c *ntmConfig) insertValueIntoTree(key string, value interface{}, source model.Source) (*nodeImpl, error) {
	tree, err := c.getTreeBySource(source)
	if err != nil {
		return nil, log.Errorf("Set invalid source: %s", source)
	}

	err = tree.setAt(key, value, source, copyOnWrite)
	return tree, err
}

// DirectBulkSet implements model.Writer. shouldNotify if true will send notifications for settings that
// change values.
func (c *ntmConfig) DirectBulkSet(settings []model.DirectSetting, shouldNotify bool) {
	c.Lock()

	// Previous values are read before any merge, so they all reflect the pre-snapshot state.
	type change struct {
		key      string
		source   model.Source
		previous interface{}
	}
	var changes []change

	for _, setting := range settings {
		key := setting.Key
		// Stored anyway, as the YAML loader does, so the client mirrors the sender. Reconnects
		// resend the whole snapshot, hence warn once.
		if !c.isKnownKey(key) {
			if _, alreadySeen := c.unknownKeys.LoadOrStore(key, struct{}{}); !alreadySeen {
				log.Warnf("unknown key from config stream: %s", key)
			}
		}

		declaredNode := c.nodeAtPathFromNode(key, c.defaults)
		if declaredNode.IsInnerNode() {
			log.Errorf("could not set '%s': partial path of a setting", key)
			continue
		}

		// structpb collapses every number to float64, so a value still needs coercing back to the
		// declared type. Unknown keys have no default, for which this is a no-op.
		value := setting.Value
		if converted, err := basic.ConvertToDefaultType(value, declaredNode.Get(), false); err == nil {
			value = converted
		}

		if shouldNotify {
			changes = append(changes, change{key: key, source: setting.Source, previous: c.leafAtPathFromNode(key, c.root).Get()})
		}

		if _, err := c.insertValueIntoTree(key, value, setting.Source); err != nil {
			log.Errorf("could not insert value for '%s': %s", key, err)
		}
	}

	// Set merges per write; rebuilding the root once at the end is equivalent because Merge
	// ranks conflicting leaves by source, not by merge order.
	if err := c.mergeAllLayers(); err != nil {
		log.Errorf("could not merge config layers: %s", err)
	}

	if !shouldNotify {
		c.Unlock()
		return
	}

	receivers := slices.Clone(c.notificationReceivers)
	type notification struct {
		change
		newValue   interface{}
		sequenceID uint64
	}
	pending := make([]notification, 0, len(changes))
	for _, ch := range changes {
		newValue := c.leafAtPathFromNode(ch.key, c.root).Get()
		if reflect.DeepEqual(ch.previous, newValue) {
			continue
		}
		c.sequenceID++
		pending = append(pending, notification{change: ch, newValue: newValue, sequenceID: c.sequenceID})
	}
	c.Unlock()

	for _, n := range pending {
		for _, receiver := range receivers {
			receiver(n.key, n.source, n.previous, n.newValue, n.sequenceID, "")
		}
	}
}

// SetInTest assigns the value to the given key using source Unknown, may only be called from tests
func (c *ntmConfig) SetInTest(key string, value interface{}) {
	c.assertIsTest("SetInTest")
	if !basic.ValidateBasicTypes(value) {
		panic(fmt.Errorf("SetInTest can only be called with basic types (int, string, slice, map, etc), got %v", value))
	}
	c.Set(key, value, model.SourceUnknown)
	c.Lock()
	defer c.Unlock()
	if !c.isKnownKey(key) {
		c.unknownKeys.Store(key, struct{}{})
	}
}

// SetDefault assigns the value to the given key using source Default
func (c *ntmConfig) SetDefault(key string, value interface{}) {
	c.Lock()
	defer c.Unlock()

	if c.isReady() && !c.allowDynamicSchema.Load() {
		panic("cannot SetDefault() once the config has been marked as ready for use")
	}

	key = strings.ToLower(key)
	c.setDefault(key, value)
	c.addToKnownKeys(key)
}

func (c *ntmConfig) setDefault(key string, value interface{}) {
	mode := copyOnWrite
	if !c.isReady() {
		mode = mutateInPlace // still being initialized
	}
	_ = c.defaults.setAt(key, value, model.SourceDefault, mode)
}

func (c *ntmConfig) findPreviousSourceNode(key string, source model.Source) (*nodeImpl, error) {
	iter := source
	for iter != model.SourceDefault {
		iter = iter.PreviousSource()
		tree, err := c.getTreeBySource(iter)
		if err != nil {
			return nil, err
		}
		node := c.leafAtPathFromNode(key, tree)
		if node != missingLeaf {
			return node, nil
		}
	}
	return nil, ErrNotFound
}

// valueInSource returns source's own value for key and whether that layer sets it. Must be called
// with the lock held.
func (c *ntmConfig) valueInSource(key string, source model.Source) (interface{}, bool) {
	tree, err := c.getTreeBySource(source)
	if err != nil {
		// Not a writable layer (e.g. SourceSchema); the write fails later anyway.
		return nil, false
	}
	leaf := c.leafAtPathFromNode(key, tree)
	if leaf == missingLeaf {
		return nil, false
	}
	return leaf.Get(), true
}

// UnsetForSource unsets a config entry for a given source
func (c *ntmConfig) UnsetForSource(key string, source model.Source) {
	c.maybeRebuild()

	var (
		previousValue  interface{}
		resolvedValue  interface{}
		resolvedSource model.Source
		receivers      []model.NotificationReceiver
		sequenceID     uint64
	)

	func() {
		c.Lock()
		defer c.Unlock()

		key = strings.ToLower(key)
		previousValue = c.leafAtPathFromNode(key, c.root).Get()

		// Remove it from the original source tree
		tree, err := c.getTreeBySource(source)
		if err != nil {
			log.Errorf("%s", err)
			return
		}
		parentNode, childName, err := c.parentOfNode(tree, key)
		if err != nil {
			return
		}
		// Only remove if the setting is a leaf
		removed := false
		if child, err := parentNode.GetChild(childName); err == nil {
			if child.IsLeafNode() {
				parentNode.RemoveChild(childName)
				removed = true
			} else {
				log.Errorf("cannot remove setting %q, not a leaf", key)
				return
			}
		}
		// Nothing left the layer, so root cannot name this source as its winner either.
		if !removed {
			return
		}

		// Allocated on removal, not on value change: a mirror drops the entry either way.
		c.sequenceID++
		sequenceID = c.sequenceID
		receivers = slices.Clone(c.notificationReceivers)

		// The merged tree only needs mending when the layer we cleared was the one winning in it.
		if c.leafAtPathFromNode(key, c.root).Source() == source {
			prevNode, findPreviousSourceError := c.findPreviousSourceNode(key, source)
			if rootParent, rootChild, err := c.parentOfNode(c.root, key); err == nil {
				if findPreviousSourceError != nil {
					// No lower layer holds this key, so it leaves the merged tree entirely.
					rootParent.RemoveChild(rootChild)
				} else {
					rootParent.InsertChildNode(rootChild, prevNode)
				}
			}
		}

		// Read once the merged tree has settled, so every removal path reports the same thing: what
		// the key resolves to now. missingLeaf reports SourceUnknown, meaning nothing is left.
		resolved := c.leafAtPathFromNode(key, c.root)
		resolvedValue = resolved.Get()
		resolvedSource = resolved.Source()
	}()

	if receivers == nil {
		return
	}

	// Notify receivers outside the lock. Subscribers commonly read the
	// config from within their callback, and doing so while the write
	// lock is still held deadlocks them against this goroutine.
	// Unlike Set, every removal notifies: a config mirroring the layers has to drop the entry even
	// when a lower layer resolves to the same value.
	for _, receiver := range receivers {
		receiver(key, resolvedSource, previousValue, resolvedValue, sequenceID, source)
	}
}

func (c *ntmConfig) parentOfNode(node *nodeImpl, key string) (*nodeImpl, string, error) {
	parts := splitKey(key)
	lastPart := parts[len(parts)-1]
	parts = parts[:len(parts)-1]
	var err error
	for _, p := range parts {
		node, err = node.GetChild(p)
		if err != nil {
			return nil, "", err
		}
	}
	if node.IsLeafNode() {
		return nil, "", ErrNotFound
	}
	return node, lastPart, nil
}

func (c *ntmConfig) addToKnownKeys(key string) {
	if _, ok := c.knownKeys[key]; ok {
		return
	}
	base := ""
	keyParts := splitKey(key)
	for i, part := range keyParts {
		base = joinKey(base, part)
		// Set true if leaf, false for inner nodes
		c.knownKeys[base] = i == len(keyParts)-1
	}
}

// IsKnown returns whether a key is in the set of "known keys", which is a legacy feature from Viper
func (c *ntmConfig) IsKnown(key string) bool {
	c.maybeRebuild()

	c.RLock()
	defer c.RUnlock()
	return c.isKnownKey(key)
}

// SetSensitive marks a setting as holding a credential
func (c *ntmConfig) SetSensitive(key string) {
	c.Lock()
	defer c.Unlock()

	if c.isReady() && !c.allowDynamicSchema.Load() {
		panic("cannot SetSensitive() once the config has been marked as ready for use")
	}
	c.sensitiveKeys[strings.ToLower(key)] = struct{}{}
}

// IsSensitive returns whether the setting holds a credential
func (c *ntmConfig) IsSensitive(key string) bool {
	c.RLock()
	defer c.RUnlock()
	_, found := c.sensitiveKeys[strings.ToLower(key)]
	return found
}

// IsSetting returns true for leaf nodes
func (c *ntmConfig) IsSetting(key string) bool {
	n, err := c.GetNode(key)
	if err != nil {
		return false
	}
	return n.IsLeafNode()
}

// isKnownKey returns whether the key is known.
// Must be called with the lock read-locked.
func (c *ntmConfig) isKnownKey(key string) bool {
	key = strings.ToLower(key)
	_, found := c.knownKeys[key]
	return found
}

func (c *ntmConfig) maybeRebuild() {
	if c.allowDynamicSchema.Load() {
		// Avoid taking the write lock and sorting in the common case where the raw
		// environment snapshot is identical to the previous one.
		rawEnv := os.Environ()
		c.RLock()
		unchanged := slices.Equal(c.lastRawEnv, rawEnv)
		c.RUnlock()
		if unchanged {
			return
		}

		sortedEnv := slices.Clone(rawEnv)
		slices.Sort(sortedEnv)

		// Write-lock because the root will be written to in order to rebuild the state
		c.Lock()
		defer c.Unlock()

		// Avoid an expensive rebuild if only the environment order changed while the
		// environment content stayed the same.
		slices.Sort(c.lastRawEnv)
		unchanged = slices.Equal(c.lastRawEnv, sortedEnv)
		c.lastRawEnv = rawEnv
		if unchanged {
			return
		}

		// building the schema may access data from the config, disable the dynamic schema
		// flag to prevent recursive rebuilds
		c.allowDynamicSchema.Store(false)
		defer func() { c.allowDynamicSchema.Store(true) }()

		c.buildSchema()
	}
}

// checkKnownKey checks if a key is known, and if not logs a warning
// Only a single warning will be logged per unknown key.
//
// Must be called with the lock read-locked.
func (c *ntmConfig) checkKnownKey(key string) {
	if c.isKnownKey(key) || c.allowDynamicSchema.Load() {
		return
	}

	key = strings.ToLower(key)
	if _, loaded := c.unknownKeys.LoadOrStore(key, struct{}{}); !loaded {
		log.Warnf("config key %v is unknown", key)
	}
}

// layerList returns all config layers in ascending priority order.
func (c *ntmConfig) layerList() []*nodeImpl {
	return []*nodeImpl{
		c.defaults,
		c.unknown,
		c.infraMode,
		c.file,
		c.additionalConfigFiles,
		c.envs,
		c.fleetPolicies,
		c.configPostInit,
		c.secrets,
		c.localConfigProcess,
		c.runtime,
		c.remoteConfig,
		c.cli,
	}
}

// mergeLayers merges all layers except those in exclude.
func (c *ntmConfig) mergeLayers(exclude ...*nodeImpl) (*nodeImpl, error) {
	excludeSet := make(map[*nodeImpl]struct{}, len(exclude))
	for _, e := range exclude {
		excludeSet[e] = struct{}{}
	}
	merged := newInnerNode(nil)
	for _, tree := range c.layerList() {
		if _, skip := excludeSet[tree]; skip {
			continue
		}
		next, err := merged.Merge(tree)
		if err != nil {
			return nil, err
		}
		merged = next
	}
	return merged, nil
}

func (c *ntmConfig) mergeAllLayers() error {
	merged, err := c.mergeLayers()
	if err != nil {
		return err
	}
	c.root = merged
	return nil
}

// BuildSchema is called when Setup is complete, and the config is ready to be used
func (c *ntmConfig) BuildSchema() {
	c.Lock()
	defer c.Unlock()
	c.buildSchema()
}

func (c *ntmConfig) buildSchema() {
	// First resolve all relative path in the defaults (ie: path like '${conf_path}/datadog.yaml'
	err := c.resolveRelativePath(
		defaultpaths.GetDefaultConfPath(),
		defaultpaths.GetInstallPath(),
		defaultpaths.GetDefaultRunPath(),
		defaultpaths.GetDefaultLogPath(),
	)
	if err != nil {
		log.Errorf("error resolving default relative path: %s", err)
	}

	c.buildEnvVars()
	c.sensitiveEnvVars = c.computeSensitiveEnvVars()
	c.ready.Store(true)
	if err := c.mergeAllLayers(); err != nil {
		c.warnings = append(c.warnings, err.Error())
	}
}

// Stringify stringifies the config, but only with the test build tag
func (c *ntmConfig) Stringify(source model.Source, opts ...model.StringifyOption) string {
	c.Lock()
	defer c.Unlock()
	// only does anything if the build tag "test" is enabled
	text, err := c.toDebugString(source, opts...)
	if err != nil {
		return fmt.Sprintf("Stringify error: %s", err)
	}
	return text
}

func (c *ntmConfig) isReady() bool {
	return c.ready.Load()
}

func (c *ntmConfig) buildEnvVars() {
	if c.envVarsCleared.Load() {
		c.envs = newInnerNode(nil)
		return
	}

	root := newInnerNode(nil)
	envWarnings := []string{}

	for configKey, listEnvVars := range c.configEnvVars {
		for _, envVar := range listEnvVars {
			if value, ok := os.LookupEnv(envVar); ok && value != "" {
				if err := c.insertNodeFromString(root, configKey, value); err != nil {
					envWarnings = append(envWarnings, err.Error())
				} else {
					// Stop looping since we set the config key with the value of the highest precedence env var
					if slices.Contains(c.deprecations[configKey].oldEnvVars, envVar) {
						c.warnings = append(c.warnings,
							fmt.Sprintf("env var '%s' is deprecated, use '%s' instead", envVar, c.deprecations[configKey].newEnvVar),
						)
					}
					break
				}
			}
		}
	}
	c.envs = root
	c.warnings = append(c.warnings, envWarnings...)
}

// ClearEnvVars empties the env layer and re-merges. The envVarsCleared flag guards against
// repopulation if a test rebuilds the schema (production never rebuilds — see allowDynamicSchema).
func (c *ntmConfig) ClearEnvVars() {
	c.Lock()
	defer c.Unlock()
	c.envVarsCleared.Store(true)
	c.envs = newInnerNode(nil)
	if c.isReady() {
		if err := c.mergeAllLayers(); err != nil {
			c.warnings = append(c.warnings, err.Error())
		}
	}
}

func (c *ntmConfig) insertNodeFromString(curr *nodeImpl, key string, envvar string) error {
	var actualValue interface{} = envvar
	if transformer, found := c.envTransform[key]; found {
		actualValue = transformer(envvar)
	} else if defaultNode := c.leafAtPathFromNode(key, c.defaults); defaultNode != missingLeaf {
		if decoded, ok := decodeJSONEnv(envvar, defaultNode.Get()); ok {
			actualValue = decoded
		} else if converted, err := basic.ConvertToDefaultType(actualValue, defaultNode.Get(), false); err == nil {
			actualValue = converted
		}
	}
	return curr.setAt(key, actualValue, model.SourceEnvVar, mutateInPlace) // still being initialized
}

// ParseEnvAsStringSlice registers a transform function to parse an environment variable as a []string.
func (c *ntmConfig) ParseEnvAsStringSlice(key string, fn func(string) []string) {
	c.Lock()
	defer c.Unlock()
	if _, exists := c.envTransform[strings.ToLower(key)]; exists {
		panic(fmt.Sprintf("env transform for %s already exists", key))
	}
	c.envTransform[strings.ToLower(key)] = func(k string) interface{} { return fn(k) }
}

// ParseEnvAsMapStringInterface registers a transform function to parse an environment variable as a map[string]interface{}
func (c *ntmConfig) ParseEnvAsMapStringInterface(key string, fn func(string) map[string]interface{}) {
	c.Lock()
	defer c.Unlock()
	if _, exists := c.envTransform[strings.ToLower(key)]; exists {
		panic(fmt.Sprintf("env transform for %s already exists", key))
	}
	c.envTransform[strings.ToLower(key)] = func(k string) interface{} { return fn(k) }
}

// ParseEnvSplitComma registers a transform function to parse an environment variable as a comma-separated list of strings.
func (c *ntmConfig) ParseEnvSplitComma(key string) {
	c.Lock()
	defer c.Unlock()
	if _, exists := c.envTransform[strings.ToLower(key)]; exists {
		panic(fmt.Sprintf("env transform for %s already exists", key))
	}
	c.envTransform[strings.ToLower(key)] = func(s string) interface{} {
		if s == "" {
			return []string{}
		}
		return strings.Split(s, ",")
	}
}

// ParseEnvSplitSpace registers a transform function to parse an environment variable as a space-separated list of strings.
func (c *ntmConfig) ParseEnvSplitSpace(key string) {
	c.Lock()
	defer c.Unlock()
	if _, exists := c.envTransform[strings.ToLower(key)]; exists {
		panic(fmt.Sprintf("env transform for %s already exists", key))
	}
	c.envTransform[strings.ToLower(key)] = func(s string) interface{} {
		if s == "" {
			return []string{}
		}
		return strings.Split(s, " ")
	}
}

// ParseEnvJSON registers a transform function to parse an environment variable as a JSON payload into varType.
func (c *ntmConfig) ParseEnvJSON(key string, varType any) {
	t := reflect.TypeOf(varType)
	c.Lock()
	defer c.Unlock()
	if _, exists := c.envTransform[strings.ToLower(key)]; exists {
		panic(fmt.Sprintf("env transform for %s already exists", key))
	}
	c.envTransform[strings.ToLower(key)] = func(in string) interface{} {
		res := reflect.New(t).Interface()
		if err := json.Unmarshal([]byte(in), res); err != nil {
			log.Errorf(`"%s" can not be parsed: %v`, key, err)
		}
		return reflect.ValueOf(res).Elem().Interface()
	}
}

func hasNonDefaultLeaf(node *nodeImpl) bool {
	// We're on an InnerNode, we need to check if any child leaf are not defaults
	for _, name := range node.ChildrenKeys() {
		child, _ := node.GetChild(name)
		if child.IsLeafNode() {
			// Leaf has to be on a non-default layer and have a non-nil value
			if child.Source().IsGreaterThan(model.SourceDefault) && child.Get() != nil {
				return true
			}
			continue
		}
		if hasNonDefaultLeaf(child) {
			return true
		}
	}
	return false
}

// IsConfigured checks if a key is set in the config but not from the defaults
func (c *ntmConfig) IsConfigured(key string) bool {
	c.maybeRebuild()

	c.RLock()
	defer c.RUnlock()

	if !c.isReady() && !c.allowDynamicSchema.Load() {
		log.Errorf("attempt to read key before config is constructed: %s", key)
		return false
	}

	pathParts := splitKey(key)
	curr := c.root
	for _, part := range pathParts {
		next, err := curr.GetChild(part)
		if err != nil {
			return false
		}
		curr = next
	}
	// if key is a leaf, we just check the source
	if curr.IsLeafNode() {
		return curr.Source().IsGreaterThan(model.SourceDefault) && curr.Get() != nil
	}

	// if the key was an InnerNode we need to check all the inner leaf node to check if one was set by the user
	return hasNonDefaultLeaf(curr)
}

func isInnerOrLeafWithNilValue(node *nodeImpl) bool {
	if node == missingLeaf {
		return false
	}
	if node.IsInnerNode() {
		return true
	}
	if node.IsLeafNode() {
		return node.Get() == nil
	}
	return false
}

// HasSection returns true if the setting is either an inner node,
// or a leaf node with a nil value
func (c *ntmConfig) HasSection(key string) bool {
	c.maybeRebuild()

	c.RLock()
	defer c.RUnlock()

	for _, src := range model.Sources {
		if src == model.SourceDefault {
			continue
		}
		tree, _ := c.getTreeBySource(src)
		if isInnerOrLeafWithNilValue(c.nodeAtPathFromNode(key, tree)) {
			return true
		}
	}
	return false
}

// collectFlattenedKeys returns all flattened keys without acquiring a lock.
// Must be called while holding at least a read lock.
func (c *ntmConfig) collectFlattenedKeys() []string {
	// collect keys from known set
	allKeys := map[string]struct{}{}
	for k, isLeaf := range c.knownKeys {
		if isLeaf {
			allKeys[k] = struct{}{}
		}
	}
	// collect keys from unknown set
	c.unknownKeys.Range(func(k, _ any) bool {
		allKeys[k.(string)] = struct{}{}
		return true
	})

	return slices.Collect(maps.Keys(allKeys))
}

// AllKeysLowercased returns all keys, including unknown keys
func (c *ntmConfig) AllKeysLowercased() []string {
	c.maybeRebuild()

	c.RLock()
	defer c.RUnlock()

	keylist := c.collectFlattenedKeys()
	sort.Strings(keylist)
	return keylist
}

func (c *ntmConfig) leafAtPathFromNode(key string, curr *nodeImpl) *nodeImpl {
	node := c.nodeAtPathFromNode(key, curr)
	if node.IsLeafNode() {
		return node
	}
	return missingLeaf
}

func (c *ntmConfig) nodeAtPathFromNode(key string, curr *nodeImpl) *nodeImpl {
	pathParts := splitKey(key)
	for _, part := range pathParts {
		next, err := curr.GetChild(part)
		if err != nil {
			return missingLeaf
		}
		curr = next
	}
	return curr
}

// GetNode returns a *nodeImpl for the given key
func (c *ntmConfig) GetNode(key string) (Node, error) {
	c.RLock()
	defer c.RUnlock()

	if !c.isReady() && !c.allowDynamicSchema.Load() {
		return nil, log.Errorf("attempt to read key before config is constructed: %s", key)
	}
	return getNodeFromtree(key, c.root)
}

// SetEnvPrefix sets the environment variable prefix to use
func (c *ntmConfig) SetEnvPrefix(in string) {
	c.Lock()
	defer c.Unlock()
	c.envTransform = make(map[string]func(string) interface{})
	c.envPrefix = in
}

// mergeWithEnvPrefix derives the environment variable to use for a given key.
func (c *ntmConfig) mergeWithEnvPrefix(key string) string {
	return strings.ReplaceAll(strings.Join([]string{c.envPrefix, strings.ToUpper(key)}, "_"), ".", "_")
}

func (c *ntmConfig) bindEnv(key string, envvars []string) {
	// If only a key was given, with no associated envvars, then derive
	// an envvar from the key name
	if len(envvars) == 0 {
		envvars = []string{c.mergeWithEnvPrefix(key)}
	}
	c.configEnvVars[key] = append(c.configEnvVars[key], envvars...)
	registerKnownEnvVars(envvars...)
}

// MergeConfig merges in another config, at SourceAdditionalConfigFile, above datadog.yaml
func (c *ntmConfig) MergeConfig(in io.Reader) error {
	c.Lock()
	defer c.Unlock()

	if !c.isReady() && !c.allowDynamicSchema.Load() {
		return errors.New("attempt to MergeConfig before config is constructed")
	}

	content, err := io.ReadAll(in)
	if err != nil {
		return err
	}

	// A layer of its own, unlike a merge into root, survives later rebuilds of root such as DirectBulkSet's.
	if err = c.readConfigurationContent(c.additionalConfigFiles, model.SourceAdditionalConfigFile, content, ""); err != nil {
		return err
	}
	return c.mergeAllLayers()
}

// MergeFleetPolicy merges the configuration from the reader given with an existing config
// it overrides the existing values with the new ones in the FleetPolicies source, and updates the main config
// according to sources priority order.
//
// Note: this should only be called at startup, as notifiers won't receive a notification when this loads
func (c *ntmConfig) MergeFleetPolicy(configPath string) error {
	c.Lock()
	defer c.Unlock()

	// Check file existence & open it
	_, err := os.Stat(configPath)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("unable to open config file %s: %w", configPath, err)
	} else if err != nil && os.IsNotExist(err) {
		return nil
	}
	in, err := os.Open(configPath)
	if err != nil {
		return fmt.Errorf("unable to open config file %s: %w", configPath, err)
	}
	defer in.Close()

	content, err := io.ReadAll(in)
	if err != nil {
		return err
	}

	other := newInnerNode(nil)
	if err = c.readConfigurationContent(other, model.SourceFleetPolicies, content, configPath); err != nil {
		return err
	}

	merged, err := c.root.Merge(other)
	if err != nil {
		return err
	}
	c.root = merged
	return nil
}

// AllSettings returns all settings from the config
func (c *ntmConfig) AllSettings() map[string]interface{} {
	c.maybeRebuild()

	c.RLock()
	defer c.RUnlock()

	return c.root.dumpSettings(true)
}

// AllSettingsWithoutDefault returns a copy of the all the settings in the configuration without defaults
func (c *ntmConfig) AllSettingsWithoutDefault() map[string]interface{} {
	c.maybeRebuild()

	c.RLock()
	defer c.RUnlock()

	// Dump settings but don't include defaults
	return c.root.dumpSettings(false)
}

// AllSettingsWithoutSecrets returns all settings excluding the secrets layer
func (c *ntmConfig) AllSettingsWithoutSecrets() map[string]interface{} {
	c.maybeRebuild()
	c.RLock()
	defer c.RUnlock()

	merged, err := c.mergeLayers(c.secrets)
	if err != nil {
		log.Errorf("error merging config layers without secrets: %v", err)
		return map[string]interface{}{}
	}
	return merged.dumpSettings(true)
}

// AllSettingsWithoutDefaultOrSecrets returns settings excluding both defaults and secrets
func (c *ntmConfig) AllSettingsWithoutDefaultOrSecrets() map[string]interface{} {
	c.maybeRebuild()
	c.RLock()
	defer c.RUnlock()

	merged, err := c.mergeLayers(c.defaults, c.secrets)
	if err != nil {
		log.Errorf("error merging config layers without defaults or secrets: %v", err)
		return map[string]interface{}{}
	}
	return merged.dumpSettings(false)
}

// AllSettingsBySource returns the settings from each source (file, env vars, ...)
func (c *ntmConfig) AllSettingsBySource() map[model.Source]interface{} {
	c.maybeRebuild()

	c.RLock()
	defer c.RUnlock()

	// SourceProvided excludes secrets so resolved values don't leak in metadata payloads.
	providedWithoutSecrets, err := c.mergeLayers(c.defaults, c.secrets)
	if err != nil {
		log.Errorf("error building provided configuration without secrets: %v", err)
		providedWithoutSecrets = newInnerNode(nil)
	}

	return map[model.Source]interface{}{
		model.SourceDefault:              c.defaults.dumpSettings(true),
		model.SourceUnknown:              c.unknown.dumpSettings(true),
		model.SourceInfraMode:            c.infraMode.dumpSettings(true),
		model.SourceFile:                 c.file.dumpSettings(true),
		model.SourceAdditionalConfigFile: c.additionalConfigFiles.dumpSettings(true),
		model.SourceEnvVar:               c.envs.dumpSettings(true),
		model.SourceFleetPolicies:        c.fleetPolicies.dumpSettings(true),
		model.SourceConfigPostInit:       c.configPostInit.dumpSettings(true),
		model.SourceLocalConfigProcess:   c.localConfigProcess.dumpSettings(true),
		model.SourceAgentRuntime:         c.runtime.dumpSettings(true),
		model.SourceRC:                   c.remoteConfig.dumpSettings(true),
		model.SourceCLI:                  c.cli.dumpSettings(true),
		model.SourceProvided:             providedWithoutSecrets.dumpSettings(false),
	}
}

// AllFlattenedSettingsWithSequenceID returns all settings as a flattened map of schema leaf keys
// along with the sequence ID.
// Keys are flattened (e.g., "logs_config.enabled" instead of nested {"logs_config": {"enabled": ...}}).
// This provides atomic access to flattened keys, values, and sequence ID under a single lock.
func (c *ntmConfig) AllFlattenedSettingsWithSequenceID() (map[string]interface{}, uint64) {
	c.maybeRebuild()

	c.RLock()
	defer c.RUnlock()

	keys := c.collectFlattenedKeys()
	settings := make(map[string]interface{}, len(keys))
	for _, key := range keys {
		settings[key] = c.getNodeValue(key)
	}
	return settings, c.sequenceID
}

// AddConfigPath adds another config for the given path
func (c *ntmConfig) AddConfigPath(in string) {
	c.Lock()
	defer c.Unlock()

	if !filepath.IsAbs(in) {
		var err error
		in, err = filepath.Abs(in)
		if err != nil {
			log.Errorf("could not get absolute path for configuration %q: %s", in, err)
			return
		}
	}

	in = filepath.Clean(in)
	if !slices.Contains(c.configPaths, in) {
		c.configPaths = append(c.configPaths, in)
	}
}

// AddExtraConfigPaths allows adding additional configuration files
// which will be merged into the main configuration during the ReadInConfig call.
// Configuration files are merged sequentially. If a key already exists and the foreign value type matches the existing one, the foreign value overrides it.
// If both the existing value and the new value are nested configurations, they are merged recursively following the same principles.
func (c *ntmConfig) AddExtraConfigPaths(ins []string) error {
	if len(ins) == 0 {
		return nil
	}
	c.Lock()
	defer c.Unlock()
	var pathsToAdd []string
	var errs []error
	for _, in := range ins {
		in, err := filepath.Abs(in)
		if err != nil {
			errs = append(errs, fmt.Errorf("could not get absolute path of extra config file '%s': %s", in, err))
			continue
		}
		if slices.Index(c.extraConfigFilePaths, in) == -1 && slices.Index(pathsToAdd, in) == -1 {
			pathsToAdd = append(pathsToAdd, in)
		}
	}
	err := errors.Join(errs...)
	if err == nil {
		c.extraConfigFilePaths = append(c.extraConfigFilePaths, pathsToAdd...)
	}
	return err
}

// SetConfigName sets the name of the config
func (c *ntmConfig) SetConfigName(in string) {
	c.Lock()
	defer c.Unlock()
	c.configName = in
	c.configFile = ""
}

// SetConfigFile sets the config file
func (c *ntmConfig) SetConfigFile(in string) {
	c.Lock()
	defer c.Unlock()
	c.configFile = in
}

// SetConfigType sets the type of the config
func (c *ntmConfig) SetConfigType(in string) {
	c.Lock()
	defer c.Unlock()
	c.configType = in
}

// ConfigFileUsed returns the config file
func (c *ntmConfig) ConfigFileUsed() string {
	c.RLock()
	defer c.RUnlock()
	return c.configFile
}

// BindEnvAndSetDefault fully declares a setting with a default value and optional env var overrides
// If no env vars are declared, one will be derived from the key name
func (c *ntmConfig) BindEnvAndSetDefault(key string, defaultVal interface{}, envvars ...string) {
	c.Lock()
	defer c.Unlock()

	if c.isReady() && !c.allowDynamicSchema.Load() {
		panic("cannot SetDefault() once the config has been marked as ready for use")
	}

	c.bindEnv(key, envvars)
	c.setDefault(key, defaultVal)
	c.addToKnownKeys(key)
}

// BindEnvAndSetDefaultWithDeprecation fully declares a setting with a default value, a list of deprecated names and
// optional env var overrides.
// If no env vars are declared, one will be derived from the key name.
// Settings in the deprecated names list take precedence over the official and will automatically generate a warning.
// Name in the list must be sorted by priority (oldest name first).
func (c *ntmConfig) BindEnvAndSetDefaultWithDeprecation(key string, defaultVal interface{}, deprecatedNames []string, envvars ...string) {
	d := deprecation{
		oldNames: deprecatedNames,
	}

	// compute all the known envvars if none are provided
	if len(envvars) == 0 {
		envvars = make([]string, 0, len(deprecatedNames)+1)
		for _, name := range deprecatedNames {
			envvars = append(envvars, c.mergeWithEnvPrefix(name))
		}
		// We'll use this slice to emit a warning when any old env vars are used.
		d.oldEnvVars = slices.Clone(envvars)
		d.newEnvVar = c.mergeWithEnvPrefix(key)

		// We add the new name at the end of the list since it has the lowest priority.
		envvars = append(envvars, d.newEnvVar)
	}
	c.BindEnvAndSetDefault(key, defaultVal, envvars...)

	c.Lock()
	defer c.Unlock()
	c.deprecations[key] = d

	// We mark the deprecated setting and it's entire path as "known" to avoid "unknown setting warnings
	for _, name := range deprecatedNames {
		c.deprecatedNames[name] = key
	}
}

// Warnings just returns nil
func (c *ntmConfig) Warnings() []string {
	return slices.Clone(c.warnings)
}

func (c *ntmConfig) ConfigFileErrors() []string {
	return slices.Clone(c.configFileErrors)
}

func (c *ntmConfig) StartTime() time.Time {
	return c.startTime
}

// Object returns the config as a Reader interface
func (c *ntmConfig) Object() model.Reader {
	return c
}

// NewNodeTreeConfig returns a new Config object.
func NewNodeTreeConfig(name string, schemaType model.SchemaID) model.BuildableConfig {
	return &ntmConfig{
		ready:                 atomic.NewBool(false),
		allowDynamicSchema:    atomic.NewBool(false),
		sequenceID:            0,
		configEnvVars:         map[string][]string{},
		knownKeys:             map[string]bool{},
		sensitiveKeys:         map[string]struct{}{},
		setWarnings:           map[string]bool{},
		setTypeWarnings:       map[string]bool{},
		defaults:              newInnerNode(nil),
		file:                  newInnerNode(nil),
		unknown:               newInnerNode(nil),
		infraMode:             newInnerNode(nil),
		envs:                  newInnerNode(nil),
		configPostInit:        newInnerNode(nil),
		secrets:               newInnerNode(nil),
		localConfigProcess:    newInnerNode(nil),
		runtime:               newInnerNode(nil),
		remoteConfig:          newInnerNode(nil),
		fleetPolicies:         newInnerNode(nil),
		additionalConfigFiles: newInnerNode(nil),
		cli:                   newInnerNode(nil),
		root:                  newInnerNode(nil),
		deprecations:          map[string]deprecation{},
		deprecatedNames:       map[string]string{},
		envTransform:          make(map[string]func(string) interface{}),
		envPrefix:             "DD",
		configName:            name,
		startTime:             time.Now(),
		schemaID:              schemaType,
	}
}

// ExtraConfigFilesUsed returns the additional config files used
func (c *ntmConfig) ExtraConfigFilesUsed() []string {
	c.Lock()
	defer c.Unlock()
	res := make([]string, len(c.extraConfigFilePaths))
	copy(res, c.extraConfigFilePaths)
	return res
}

func (c *ntmConfig) GetSequenceID() uint64 {
	c.RLock()
	defer c.RUnlock()
	return c.sequenceID
}

// GetSchemaID returns the ID of the schema the config follows. It is set at creation and never changes, so it
// doesn't need the lock.
func (c *ntmConfig) GetSchemaID() model.SchemaID {
	return c.schemaID
}

// decodeJSONEnv decodes a JSON env value for a map- or list-of-maps-typed setting, so it is stored in the
// same shape as when read from a config file; ok is false when the value isn't JSON of that shape.
func decodeJSONEnv(envvar string, defaultValue interface{}) (interface{}, bool) {
	switch defaultValue.(type) {
	case map[string]interface{}, map[string]string, map[string][]string:
		var decoded map[string]interface{}
		if err := json.Unmarshal([]byte(envvar), &decoded); err != nil {
			return nil, false
		}
		converted, err := basic.ConvertToDefaultType(decoded, defaultValue, true)
		if err != nil {
			return nil, false
		}
		return converted, true
	case []map[string]interface{}, []map[string]string, []interface{}:
		var decoded []interface{}
		if err := json.Unmarshal([]byte(envvar), &decoded); err != nil {
			return nil, false
		}
		return decoded, true
	}
	return nil, false
}
