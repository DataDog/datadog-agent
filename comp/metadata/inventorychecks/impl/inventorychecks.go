// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package inventorychecksimpl implements the inventorychecks component interface.
package inventorychecksimpl

import (
	"context"
	"encoding/json"
	"expvar"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"sync"
	"time"

	api "github.com/DataDog/datadog-agent/comp/api/api/def"
	collector "github.com/DataDog/datadog-agent/comp/collector/collector/def"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/providers"
	"github.com/DataDog/datadog-agent/comp/core/config"
	flaretypes "github.com/DataDog/datadog-agent/comp/core/flare/types"
	hostnameinterface "github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/def"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	secrets "github.com/DataDog/datadog-agent/comp/core/secrets/def"
	logagent "github.com/DataDog/datadog-agent/comp/logs/agent/def"
	"github.com/DataDog/datadog-agent/comp/metadata/internal/util"
	inventorychecks "github.com/DataDog/datadog-agent/comp/metadata/inventorychecks/def"
	runnerdef "github.com/DataDog/datadog-agent/comp/metadata/runner/def"
	"github.com/DataDog/datadog-agent/pkg/collector/check"
	checkid "github.com/DataDog/datadog-agent/pkg/collector/check/id"
	"github.com/DataDog/datadog-agent/pkg/logs/sources"
	"github.com/DataDog/datadog-agent/pkg/serializer"
	"github.com/DataDog/datadog-agent/pkg/serializer/marshaler"
	httputils "github.com/DataDog/datadog-agent/pkg/util/http"
	"github.com/DataDog/datadog-agent/pkg/util/option"
	"github.com/DataDog/datadog-agent/pkg/util/scrubber"
	"github.com/DataDog/datadog-agent/pkg/util/uuid"
)

type metadata map[string]interface{}
type checksMetadata map[string][]metadata

// Payload handles the JSON unmarshalling of the metadata payload
type Payload struct {
	Hostname      string                `json:"hostname"`
	Timestamp     int64                 `json:"timestamp"`
	Metadata      map[string][]metadata `json:"check_metadata"`
	LogsMetadata  map[string][]metadata `json:"logs_metadata"`
	FilesMetadata metadata              `json:"files_metadata"`
	EncInfo       metadata              `json:"enc_info,omitempty"`
	UUID          string                `json:"uuid"`
	// LogsMetadataTruncated maps a logs source name to the number of its
	// entries dropped from LogsMetadata because of the per-name cap.
	LogsMetadataTruncated map[string]int `json:"logs_metadata_truncated,omitempty"`
}

// PayloadType implements marshaler.TypedJSONMarshaler
func (p *Payload) PayloadType() marshaler.MetadataPayloadType {
	return marshaler.MetadataPayloadTypeCheck
}

// MarshalJSON serialization a Payload to JSON
func (p *Payload) MarshalJSON() ([]byte, error) {
	type PayloadAlias Payload
	return json.Marshal((*PayloadAlias)(p))
}

type instanceMetadata struct {
	LastUpdated time.Time
	instanceID  string
	metadata    metadata
}

type inventorychecksImpl struct {
	util.InventoryPayload

	m sync.Mutex
	// data is a map of instanceID to metadata
	data map[string]instanceMetadata

	log      log.Component
	conf     config.Component
	coll     option.Option[collector.Component]
	sources  option.Option[*sources.LogSources]
	secrets  secrets.Component
	hostname string

	// maxLogsMetadataEntries bounds the number of logs_metadata entries sent for
	// a single logs source name (inventories_checks_max_logs_metadata_entries).
	// Some source names, such as container_collect_all, get one entry per
	// container, so a leak of logs sources (or a host running a very large number
	// of containers) can otherwise grow the payload past the intake limit.
	// A value <= 0 disables the cap.
	maxLogsMetadataEntries int
}

// Requires defines the component dependencies.
type Requires struct {
	Log        log.Component
	Config     config.Component
	Serializer serializer.MetricSerializer
	Coll       option.Option[collector.Component]
	LogAgent   option.Option[logagent.Component]
	Hostname   hostnameinterface.Component
	Secrets    secrets.Component `optional:"true"`
}

// Provides defines the component outputs.
type Provides struct {
	Comp          inventorychecks.Component
	Provider      runnerdef.Provider
	FlareProvider flaretypes.Provider
	Endpoint      api.AgentEndpointProvider
}

// NewComponent creates a new inventorychecks component.
func NewComponent(deps Requires) Provides {
	hname, _ := deps.Hostname.Get(context.Background())
	ic := &inventorychecksImpl{
		conf:     deps.Config,
		log:      deps.Log,
		coll:     deps.Coll,
		sources:  option.None[*sources.LogSources](),
		secrets:  deps.Secrets,
		hostname: hname,
		data:     map[string]instanceMetadata{},

		maxLogsMetadataEntries: deps.Config.GetInt("inventories_checks_max_logs_metadata_entries"),
	}
	ic.InventoryPayload = util.CreateInventoryPayload(deps.Config, deps.Log, deps.Serializer, ic.getPayloadWithConfigs, "checks.json")

	// We want to be notified when the collector add or removed a check.
	// TODO: (component) - This entire metadata provider should be part of the collector. Once the collector is a
	// component we can migrate it there and remove the entire logic to emit event from the collector.

	if coll, isSet := ic.coll.Get(); isSet {
		coll.AddEventReceiver(func(_ checkid.ID, _ collector.EventType) { ic.Refresh() })
	}

	if logAgent, isSet := deps.LogAgent.Get(); isSet {
		ic.sources.Set(logAgent.GetSources())
	}

	// Set the expvar callback to the current inventorycheck
	// This should be removed when migrated to collector component
	if icExpvar := expvar.Get("inventories"); icExpvar == nil {
		expvar.Publish("inventories", expvar.Func(func() interface{} {
			return ic.getPayload(false)
		}))
	}

	return Provides{
		Comp:          ic,
		Provider:      ic.MetadataProvider(),
		FlareProvider: ic.FlareProvider(),
		Endpoint:      api.NewAgentEndpointProvider(ic.writePayloadAsJSON, "/metadata/inventory-checks", "GET"),
	}
}

// Set sets a metadata value for one check instance
func (ic *inventorychecksImpl) Set(instanceID string, key string, value interface{}) {
	if !ic.Enabled || instanceID == "" {
		return
	}

	ic.log.Debugf("setting check metadata for check %s, '%s': '%s'", instanceID, key, value)

	ic.m.Lock()
	defer ic.m.Unlock()

	entry, found := ic.data[instanceID]
	if !found {
		entry = instanceMetadata{
			instanceID: instanceID,
			metadata:   map[string]interface{}{},
		}
		ic.data[instanceID] = entry
	}

	if !reflect.DeepEqual(entry.metadata[key], value) {
		entry.LastUpdated = time.Now()
		entry.metadata[key] = value

		ic.Refresh()
	}
}

func (ic *inventorychecksImpl) GetInstanceMetadata(instanceID string) map[string]interface{} {
	ic.m.Lock()
	defer ic.m.Unlock()

	res := map[string]interface{}{}
	if instance, found := ic.data[instanceID]; found {
		maps.Copy(res, instance.metadata)
	}
	return res
}

func (ic *inventorychecksImpl) getPayloadWithConfigs() marshaler.TypedJSONMarshaler {
	return ic.getPayload(true)
}

func (ic *inventorychecksImpl) getPayload(withConfigs bool) marshaler.TypedJSONMarshaler {
	ic.m.Lock()
	defer ic.m.Unlock()

	payloadData := make(checksMetadata)
	invChecksEnabled := ic.conf.GetBool("inventories_checks_configuration_enabled")
	includeCheckConfigs := withConfigs && invChecksEnabled

	if coll, isSet := ic.coll.Get(); isSet {
		foundInCollector := map[string]struct{}{}

		coll.MapOverChecks(func(checks []check.Info) {
			for _, c := range checks {
				cm := check.GetMetadata(c, includeCheckConfigs)

				if checkData, found := ic.data[string(c.ID())]; found {
					maps.Copy(cm, checkData.metadata)
				}

				checkName := c.String()
				payloadData[checkName] = append(payloadData[checkName], cm)

				instanceID := string(c.ID())
				foundInCollector[instanceID] = struct{}{}
			}
		})

		// if metadata were added for a check not in the collector we clear the cache. This can happen when a check
		// submit metadata after being unscheduled but before exiting its last run.
		for instanceID := range ic.data {
			if _, found := foundInCollector[instanceID]; !found {
				delete(ic.data, instanceID)
			}
		}
	}

	logsMetadata := make(map[string][]metadata)
	if sources, isSet := ic.sources.Get(); isSet && invChecksEnabled {
		if sources != nil {
			for _, logSource := range sources.GetSources() {
				if _, found := logsMetadata[logSource.Name]; !found {
					logsMetadata[logSource.Name] = []metadata{}
				}

				parsedJSON, err := logSource.PublicJSON()
				if err != nil {
					ic.log.Debugf("could not parse log configuration for source metadata %s: %v", logSource.Name, err)
					continue
				}

				tags := logSource.Config.Tags
				if tags == nil {
					tags = []string{}
				}
				logsMetadata[logSource.Name] = append(logsMetadata[logSource.Name], metadata{
					"config": string(parsedJSON),
					"state": map[string]string{
						"error":  logSource.Status().GetError(),
						"status": logSource.Status().String(),
					},
					"service":                  logSource.Config.Service,
					"source":                   logSource.Config.Source,
					"integration_name":         logSource.Config.IntegrationName,
					"integration_source":       logSource.Config.IntegrationSource,
					"integration_source_index": logSource.Config.IntegrationSourceIndex,
					"tags":                     tags,
				})
			}
		}
	}

	logsMetadataTruncated := ic.capLogsMetadata(logsMetadata)

	jmxMetadata := ic.getJMXChecksMetadata(withConfigs)
	for checkName, checks := range jmxMetadata {
		if _, ok := payloadData[checkName]; !ok {
			payloadData[checkName] = []metadata{}
		}
		payloadData[checkName] = append(payloadData[checkName], checks...)
	}

	// Never expose config file contents on the unauthenticated expvar payload.
	filesMetadata := metadata{}
	var encInfo metadata
	if withConfigs {
		filesMetadata, encInfo = ic.getFilesMetadata()
	}

	return &Payload{
		Hostname:      ic.hostname,
		Timestamp:     time.Now().UnixNano(),
		Metadata:      payloadData,
		LogsMetadata:  logsMetadata,
		FilesMetadata: filesMetadata,
		EncInfo:       encInfo,
		UUID:          uuid.GetUUID(),

		LogsMetadataTruncated: logsMetadataTruncated,
	}
}

// capLogsMetadata keeps at most ic.maxLogsMetadataEntries entries per logs
// source name, preferring the entries whose source is not in error, and
// returns the number of dropped entries per source name (nil if none).
func (ic *inventorychecksImpl) capLogsMetadata(logsMetadata map[string][]metadata) map[string]int {
	if ic.maxLogsMetadataEntries <= 0 {
		return nil
	}
	var truncated map[string]int
	for name, entries := range logsMetadata {
		if len(entries) <= ic.maxLogsMetadataEntries {
			continue
		}
		slices.SortStableFunc(entries, func(a, b metadata) int {
			return boolToInt(isErrorEntry(a)) - boolToInt(isErrorEntry(b))
		})
		logsMetadata[name] = entries[:ic.maxLogsMetadataEntries]

		if truncated == nil {
			truncated = map[string]int{}
		}
		truncated[name] = len(entries) - ic.maxLogsMetadataEntries
		ic.log.Warnf("inventory checks metadata: %d logs sources named %q, only reporting %d of them", len(entries), name, ic.maxLogsMetadataEntries)
	}
	return truncated
}

func isErrorEntry(m metadata) bool {
	state, _ := m["state"].(map[string]string)
	return state["status"] == "error"
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (ic *inventorychecksImpl) writePayloadAsJSON(w http.ResponseWriter, _ *http.Request) {
	// Scrub by key name, as the flare does, so that sensitive fields such as the secret hashes are not exposed
	scrubbed, err := ic.GetAsScrubbedJSON()
	if err != nil {
		httputils.SetJSONError(w, err, 500)
		return
	}
	w.Write(scrubbed)
}

// getFilesMetadata returns the metadata of every integration configuration file, along with the enc_info summary
// of the secrets declared across all of them. enc_info is nil when secrets metadata is disabled.
func (ic *inventorychecksImpl) getFilesMetadata() (metadata, metadata) {
	skipSecrets := ic.conf.GetBool("metadata_skip_secrets")
	configFiles := providers.ReadConfigFormats()
	if len(configFiles) == 0 {
		ic.log.Debug("could not read files metadata")
	}

	filesMetadata := metadata{}
	allSecrets := []scrubber.ConfigSecret{}
	for _, configFile := range configFiles {
		// Use the filename as key
		filesMetadata[configFile.Filename] = metadata{
			"raw_config": configFile.ConfigFormat,
			"hash":       configFile.Hash,
		}
		if !skipSecrets {
			filesMetadata[configFile.Filename].(metadata)["secrets"] = configFile.Secrets
			allSecrets = append(allSecrets, configFile.Secrets...)
		}
	}

	if skipSecrets {
		return filesMetadata, nil
	}
	return filesMetadata, ic.buildEncInfo(allSecrets)
}

// buildEncInfo aggregates the secrets declared across all integration configuration files, using the same format as
// the inventoryagent enc_info field. "paths" and "handles" are parallel lists with one entry per ENC declaration,
// "scrubbed" lists the paths of raw credentials and "hash_secret_id" maps each resolved handle to the hash of its
// value. The hashes are stored under a key the default scrubber recognizes as sensitive (*_secret_id), so they
// are scrubbed from flares and from the 'show-metadata' output.
func (ic *inventorychecksImpl) buildEncInfo(configSecrets []scrubber.ConfigSecret) metadata {
	paths, handles, scrubbed := []string{}, []string{}, []string{}
	for _, secret := range configSecrets {
		switch secret.Kind {
		case "enc":
			paths = append(paths, secret.Path)
			handles = append(handles, secret.Handle)
		case "raw":
			scrubbed = append(scrubbed, secret.Path)
		}
	}
	hashes := map[string]string{}
	if ic.secrets != nil {
		hashes = ic.secrets.GetHashValues(handles)
	}
	return metadata{
		"paths":          paths,
		"handles":        handles,
		"scrubbed":       scrubbed,
		"hash_secret_id": hashes,
	}
}
