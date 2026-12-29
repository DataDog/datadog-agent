// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package resources

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/util/jsonquery"
)

// The testdata/*_contract.json fixtures are generated from the dd-source UDM specs by
// `dda inv gpu.sync-redapl-contract`; never edit them by hand.

// contractProperty mirrors a UDM spec property, as pinned in testdata.
type contractProperty struct {
	Type       string                      `json:"type"`
	Required   bool                        `json:"required"`
	Enum       []string                    `json:"enum"`
	Items      *contractProperty           `json:"items"`
	Properties map[string]contractProperty `json:"properties"`
}

// contractRelationship mirrors a UDM spec relationship: Source is the jq expression UDM runs on
// the published fields to find the keys of the referenced resources.
type contractRelationship struct {
	Cardinality string `json:"cardinality"`
	References  string `json:"references"`
	Type        string `json:"type"`
	Direction   string `json:"direction"`
	Source      string `json:"source"`
}

type contract struct {
	DDSourceRef   string                      `json:"dd_source_ref"`
	SchemaPath    string                      `json:"schema_path"`
	ResourceType  string                      `json:"resource_type"`
	Relationships []contractRelationship      `json:"relationships"`
	Properties    map[string]contractProperty `json:"properties"`
}

func (c contract) source() string { return "dd-source " + c.DDSourceRef + ":" + c.SchemaPath }

// loadContract reads a generated fixture and fails if it was edited by hand.
func loadContract(t *testing.T, path string) contract {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, verifyContentHash(data), "%s was edited by hand; regenerate it with `dda inv gpu.sync-redapl-contract`", path)
	var c contract
	require.NoError(t, json.Unmarshal(data, &c))
	require.NotEmpty(t, c.DDSourceRef, path)
	require.NotEmpty(t, c.Properties, path)
	return c
}

// verifyContentHash recomputes content_sha256 the way tasks/libs/gpu/redapl_contract.py does:
// SHA-256 of the fixture without content_sha256, as JSON with sorted keys and no whitespace.
func verifyContentHash(data []byte) error {
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		return err
	}
	want, ok := doc["content_sha256"].(string)
	if !ok || want == "" {
		return errors.New("content_sha256 is missing")
	}
	delete(doc, "content_sha256")
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(doc); err != nil {
		return err
	}
	sum := sha256.Sum256(bytes.TrimSuffix(buf.Bytes(), []byte("\n")))
	if got := hex.EncodeToString(sum[:]); got != want {
		return fmt.Errorf("content_sha256 is %s, content hashes to %s", want, got)
	}
	return nil
}

// relationshipRefs returns the keys a relationship references in published fields, following
// UDM's JqExtractor.Extract and Relationship.transform in dd-source: a jq runtime error or a null
// result references nothing, more than one result is an error; a single relationship takes a
// string, a many relationship takes an array whose null and empty items are skipped.
func relationshipRefs(rel contractRelationship, fieldsJSON []byte) ([]string, error) {
	code, err := jsonquery.Parse(rel.Source)
	if err != nil {
		return nil, err
	}
	var fields any
	if err := json.Unmarshal(fieldsJSON, &fields); err != nil {
		return nil, err
	}
	var result any
	found := false
	iter := code.Run(fields)
	for {
		value, ok := iter.Next()
		if !ok {
			break
		}
		if _, isErr := value.(error); isErr {
			return []string{}, nil
		}
		if found {
			return nil, fmt.Errorf("%s returns multiple values", rel.Source)
		}
		result, found = value, true
	}
	refs := []string{}
	if !found || result == nil {
		return refs, nil
	}
	switch rel.Cardinality {
	case "single":
		key, ok := result.(string)
		if !ok {
			return nil, fmt.Errorf("%s yields %T, not a string", rel.Source, result)
		}
		if key != "" {
			refs = append(refs, key)
		}
	case "many":
		items, ok := result.([]any)
		if !ok {
			return nil, fmt.Errorf("%s yields %T, not an array", rel.Source, result)
		}
		for _, item := range items {
			if item == nil {
				continue
			}
			key, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("%s yields item %v, not a string", rel.Source, item)
			}
			if key != "" {
				refs = append(refs, key)
			}
		}
	default:
		return nil, fmt.Errorf("unknown cardinality %q", rel.Cardinality)
	}
	return refs, nil
}

// checkRelationships checks that every relationship of c resolves, on the published fields, to
// exactly the expected keys, and that every expected relationship is in c. A relationship without
// an expectation fails, so a new one in the schema has to be covered here; an expectation without
// a relationship fails too, so a relationship the schema drops is noticed.
func checkRelationships(c contract, fieldsJSON []byte, want map[string][]string) error {
	seen := make(map[string]bool, len(c.Relationships))
	for _, rel := range c.Relationships {
		seen[rel.References] = true
		expected, ok := want[rel.References]
		if !ok {
			return fmt.Errorf("add an expectation for the %s relationship (%s) of %s", rel.References, rel.Source, c.source())
		}
		refs, err := relationshipRefs(rel, fieldsJSON)
		if err != nil {
			return fmt.Errorf("%s relationship %s: %w", rel.References, rel.Source, err)
		}
		if !sameKeys(expected, refs) {
			return fmt.Errorf("%s relationship %s yields %v, want %v", rel.References, rel.Source, refs, expected)
		}
	}
	for references := range want {
		if !seen[references] {
			return fmt.Errorf("%s has no %s relationship; REDAPL would not create that link", c.source(), references)
		}
	}
	return nil
}

// sameKeys reports whether a and b hold the same keys with the same multiplicity, in any order.
func sameKeys(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	counts := make(map[string]int, len(a))
	for _, k := range a {
		counts[k]++
	}
	for _, k := range b {
		counts[k]--
		if counts[k] < 0 {
			return false
		}
	}
	return true
}

func requireRelationships(t *testing.T, c contract, fieldsJSON []byte, want map[string][]string) {
	t.Helper()
	require.NoError(t, checkRelationships(c, fieldsJSON, want))
}

func TestPublishedDeviceMatchesREDAPLSchema(t *testing.T) {
	contract := loadContract(t, "testdata/gpu_device_contract.json")
	require.Contains(t, contract.Properties, "gpu_nvlink_partition")
	require.Equal(t, "string", contract.Properties["gpu_nvlink_partition"].Type)
	require.False(t, contract.Properties["gpu_nvlink_partition"].Required)
	require.NotContains(t, contract.Properties, "nvlink_domain")
	clique := uint32(math.MaxUint32)
	zeroClique := uint32(0)
	numa, slot, tray, module := 0, uint8(0), uint8(255), uint8(7)
	remotePort := int32(0)
	yes, no := true, false
	for _, tc := range []struct {
		name     string
		device   Device
		peers    []string // expected gpu_device references
		switches []string // expected gpu_fabric_switch references
	}{
		{name: "required fields", device: Device{UUID: testUUID}},
		{name: "clique zero", device: Device{
			UUID: testUUID, FabricClusterUUID: "01020304-0506-0708-090a-0b0c0d0e0f10", FabricCliqueID: &zeroClique,
			NVLinkPartition: "01020304-0506-0708-090a-0b0c0d0e0f10:0",
		}},
		{name: "all collected fields", device: Device{
			UUID: testUUID, Vendor: "nvidia", Model: "tesla_t4", Architecture: "turing",
			BoardPartNumber: "900-2g183-0000-000", ComputeCapability: "7.5", CoreCount: 2560,
			MemoryTotalBytes: 16 << 30, MemoryBusWidth: 256, BAR1TotalBytes: 256 << 20,
			DriverVersion: "580.1", VirtualizationMode: "none",
			PCIBusID: "0000:01:00.0", PCIDeviceID: "1eb810de", PCISubsystemID: "12a210de",
			PCIePath: &[]string{"0000:00:01.0"}, NUMANode: &numa,
			FabricGUID: "0x0123456789abcdef", FabricClusterUUID: "01020304-0506-0708-090a-0b0c0d0e0f10",
			FabricCliqueID: &clique, NVLinkPartition: "01020304-0506-0708-090a-0b0c0d0e0f10:4294967295",
			NVLinkLinkCount: 18, BoardSerial: "board", ChassisSerial: "chassis",
			SlotNumber: &slot, TrayIndex: &tray, ModuleID: &module, Platform: &Platform{HostID: 1},
			HostLink: &HostLink{
				Protocol: "nvlink_c2c", PCIeMaxGeneration: 6, PCIeGPUMaxGeneration: 6, PCIeMaxWidth: 16,
				PCIeMaxBandwidthBytesPerSecond: 121000000000, C2CLinkCount: 10, C2CMaxBandwidthMbps: 357696,
			},
			GPUPeers: []GPUPeer{{
				UUID:            "gpu-00000000-0000-0000-0000-000000000002",
				P2PCapabilities: &P2PCapabilities{Read: &yes, Write: &no, Atomics: &yes, NVLink: &yes, PCI: &no},
			}},
			Links: []Link{{
				Protocol:       "nvlink",
				Port:           1,
				Version:        "4.0",
				RemoteType:     "switch",
				RemoteGPUUUID:  "gpu-00000000-0000-0000-0000-000000000002",
				RemoteSwitchID: "swx-00000000-0000-0000-0000-000000000000",
				RemotePort:     &remotePort,
				RemotePCIBusID: "0000:cf:00.0",
			}},
		}, peers: []string{"gpu-00000000-0000-0000-0000-000000000002"}, switches: []string{"swx-00000000-0000-0000-0000-000000000000"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sender := &recordingSender{}
			device := tc.device
			device.Hostname = "canonical-host"
			device.UUID = strings.ToLower(device.UUID)
			bp, err := NewBaseProvider[Device](TypeGPUDevice, Options{TTL: 15 * time.Minute, MaxPerRun: 64}, nil)
			require.NoError(t, err)
			require.NoError(t, bp.Submit([]Device{device}, true))
			pub := newTestPublisher(t)
			pub.RegisterProvider(PriorityGPUDevice, bp)
			require.NoError(t, pub.Publish(time.Unix(1700000000, 0), sender))
			require.Len(t, sender.payloads, 1)
			event, _ := decodeEvent(t, sender.payloads[0])
			require.Equal(t, contract.ResourceType, event.Resource.Type)
			var fields map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(event.Resource.FieldsJson, &fields))
			require.NotContains(t, fields, "nvlink_domain")
			if tc.device.NVLinkPartition == "" {
				require.NotContains(t, fields, "gpu_nvlink_partition")
			} else {
				require.JSONEq(t, strconv.Quote(tc.device.NVLinkPartition), string(fields["gpu_nvlink_partition"]))
			}
			if tc.name == "all collected fields" {
				require.Len(t, fields, reflect.TypeFor[Device]().NumField(), "exercise every published field")
				var hostLink map[string]json.RawMessage
				require.NoError(t, json.Unmarshal(fields["host_link"], &hostLink))
				require.Len(t, hostLink, reflect.TypeFor[HostLink]().NumField(), "exercise every host_link field")
			}
			requireMatchesContract(t, contract.source(), contract.Properties, fields)
			require.JSONEq(t, strconv.Quote(event.Resource.Key), string(fields["gpu_uuid"]))
			require.Equal(t, strings.ToLower(testUUID), event.Resource.Key)
			requireRelationships(t, contract, event.Resource.FieldsJson, map[string][]string{
				"host_v2":           {"canonical-host"},
				"gpu_device":        tc.peers,
				"gpu_fabric_switch": tc.switches,
			})
		})
	}
}

func TestPublishedFabricSwitchMatchesREDAPLSchema(t *testing.T) {
	contract := loadContract(t, "testdata/gpu_fabric_switch_contract.json")

	const testSwitchUUID = "SWX-179F3529-BB47-9286-9084-5EFCD1CD5E00"
	physicalID := int32(0)
	for _, tc := range []struct {
		name         string
		fabricSwitch FabricSwitch
	}{
		{name: "required fields", fabricSwitch: FabricSwitch{ID: testSwitchUUID, IdentityKind: "nvswitch_uuid"}},
		{name: "all collected fields", fabricSwitch: FabricSwitch{
			ID:              testSwitchUUID,
			IdentityKind:    "nvswitch_uuid",
			FirmwareVersion: "96.10.6d.00.01",
			PhysicalID:      &physicalID,
			PCIBusID:        "0000:cf:00.0",
			PCIDeviceID:     "22a310de",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sender := &recordingSender{}
			sw := tc.fabricSwitch
			sw.Hostname = "canonical-host"
			sw.ID = strings.ToLower(sw.ID)
			bp, err := NewBaseProvider[FabricSwitch](TypeFabricSwitch, Options{TTL: 15 * time.Minute, MaxPerRun: 64}, nil)
			require.NoError(t, err)
			require.NoError(t, bp.Submit([]FabricSwitch{sw}, true))
			pub := newTestPublisher(t)
			pub.RegisterProvider(PriorityFabricSwitch, bp)
			require.NoError(t, pub.Publish(time.Unix(1700000000, 0), sender))
			require.Len(t, sender.payloads, 1)
			event, _ := decodeEvent(t, sender.payloads[0])
			require.Equal(t, contract.ResourceType, event.Resource.Type)
			var fields map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(event.Resource.FieldsJson, &fields))
			if tc.name == "all collected fields" {
				require.Len(t, fields, reflect.TypeFor[FabricSwitch]().NumField(), "exercise every published field")
			}
			requireMatchesContract(t, contract.source(), contract.Properties, fields)
			require.JSONEq(t, strconv.Quote(event.Resource.Key), string(fields["id"]))
			require.Equal(t, strings.ToLower(testSwitchUUID), event.Resource.Key)
			requireRelationships(t, contract, event.Resource.FieldsJson, map[string][]string{
				"host_v2":           {"canonical-host"},
				"gpu_fabric_switch": {},
			})
		})
	}
}

func requireMatchesContract(t *testing.T, source string, properties map[string]contractProperty, fields map[string]json.RawMessage) {
	t.Helper()
	for name, property := range properties {
		if property.Required {
			require.Contains(t, fields, name, source)
		}
	}
	for name, value := range fields {
		property, exists := properties[name]
		require.True(t, exists, "field %s missing from %s", name, source)
		requireValueMatches(t, source, name, property, value)
	}
}

func requireValueMatches(t *testing.T, source, name string, property contractProperty, value json.RawMessage) {
	t.Helper()
	switch property.Type {
	case "string":
		var text string
		require.NoError(t, json.Unmarshal(value, &text), name)
		if property.Required {
			require.NotEmpty(t, text, name)
		}
		if len(property.Enum) > 0 {
			require.True(t, slices.Contains(property.Enum, text), "%s=%q is not in %v", name, text, property.Enum)
		}
	case "int32", "int64":
		bits := 64
		if property.Type == "int32" {
			bits = 32
		}
		_, err := strconv.ParseInt(string(value), 10, bits)
		require.NoError(t, err, "%s must fit schema type %s", name, property.Type)
	case "array":
		require.NotNil(t, property.Items, "add item coverage for %s", name)
		var items []json.RawMessage
		require.NoError(t, json.Unmarshal(value, &items), name)
		for _, item := range items {
			requireValueMatches(t, source, name+"[]", *property.Items, item)
		}
	case "object":
		require.NotEmpty(t, property.Properties, "add property coverage for %s", name)
		var nested map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(value, &nested), name)
		requireMatchesContract(t, source, property.Properties, nested)
	case "boolean":
		var flag bool
		require.NoError(t, json.Unmarshal(value, &flag), name)
	default:
		t.Fatalf("add contract coverage for emitted %s of type %s", name, property.Type)
	}
}

func TestContractFixturesAreGenerated(t *testing.T) {
	paths, err := filepath.Glob("testdata/*_contract.json")
	require.NoError(t, err)
	require.NotEmpty(t, paths)
	for _, path := range paths {
		t.Run(path, func(t *testing.T) {
			c := loadContract(t, path)
			require.Equal(t, strings.TrimSuffix(filepath.Base(path), "_contract.json"), c.ResourceType)
		})
	}
}

func TestVerifyContentHashDetectsHandEdit(t *testing.T) {
	data, err := os.ReadFile("testdata/gpu_device_contract.json")
	require.NoError(t, err)
	require.NoError(t, verifyContentHash(data))

	edit := func(change func(doc map[string]any)) []byte {
		var doc map[string]any
		require.NoError(t, json.Unmarshal(data, &doc))
		change(doc)
		out, err := json.MarshalIndent(doc, "", "  ")
		require.NoError(t, err)
		return out
	}
	for name, tampered := range map[string][]byte{
		"property type changed": edit(func(doc map[string]any) {
			doc["properties"].(map[string]any)["hostname"].(map[string]any)["type"] = "int64"
		}),
		"property added": edit(func(doc map[string]any) {
			doc["properties"].(map[string]any)["nvswitch_uuid"] = map[string]any{"type": "string"}
		}),
		"relationship source changed": edit(func(doc map[string]any) {
			doc["relationships"].([]any)[0].(map[string]any)["source"] = ".host"
		}),
		"ref changed":  edit(func(doc map[string]any) { doc["dd_source_ref"] = strings.Repeat("0", 40) }),
		"hash removed": edit(func(doc map[string]any) { delete(doc, "content_sha256") }),
		"not json":     []byte("{"),
	} {
		t.Run(name, func(t *testing.T) {
			require.Error(t, verifyContentHash(tampered))
		})
	}
	t.Run("reformatted", func(t *testing.T) {
		require.NoError(t, verifyContentHash(edit(func(map[string]any) {})), "the hash covers content, not formatting")
	})
}

func TestCheckRelationshipsRequiresEveryExpectation(t *testing.T) {
	host := contractRelationship{Cardinality: "single", References: "host_v2", Source: ".hostname"}
	peers := contractRelationship{Cardinality: "many", References: "gpu_device", Source: "[.gpu_peers[]?.gpu_uuid] | unique"}
	fields := []byte(`{"hostname": "h1", "gpu_peers": [{"gpu_uuid": "gpu-b"}]}`)
	want := map[string][]string{"host_v2": {"h1"}, "gpu_device": {"gpu-b"}}

	require.NoError(t, checkRelationships(contract{Relationships: []contractRelationship{host, peers}}, fields, want))
	for name, c := range map[string]contract{
		"relationship dropped from the schema": {Relationships: []contractRelationship{host}},
		"relationship without an expectation": {Relationships: []contractRelationship{
			host, peers, {Cardinality: "single", References: "rack", Source: ".rack"},
		}},
		"wrong keys": {Relationships: []contractRelationship{host, {Cardinality: "many", References: "gpu_device", Source: "[]"}}},
	} {
		t.Run(name, func(t *testing.T) {
			require.Error(t, checkRelationships(c, fields, want))
		})
	}
}

func TestRelationshipRefs(t *testing.T) {
	single := func(source string) contractRelationship {
		return contractRelationship{Cardinality: "single", Source: source}
	}
	many := func(source string) contractRelationship {
		return contractRelationship{Cardinality: "many", Source: source}
	}
	switches := many("[.switch_connections[]?.switch_id] | unique")
	for _, tc := range []struct {
		name    string
		rel     contractRelationship
		fields  string
		want    []string
		wantErr bool
	}{
		{name: "single key", rel: single(".hostname"), fields: `{"hostname":"h1"}`, want: []string{"h1"}},
		{name: "absent single key", rel: single(".hostname"), fields: `{}`, want: []string{}},
		{name: "empty single key", rel: single(".hostname"), fields: `{"hostname":""}`, want: []string{}},
		{name: "list of keys", rel: many("[.gpu_peers[]?.gpu_uuid] | unique"), fields: `{"gpu_peers":[{"gpu_uuid":"b"},{"gpu_uuid":"a"},{"gpu_uuid":"a"}]}`, want: []string{"a", "b"}},
		{name: "absent list", rel: many("[.gpu_peers[]?.gpu_uuid] | unique"), fields: `{}`, want: []string{}},
		// The #62488 regression: switch identity published under a name the schema does not read
		// yields [null], which UDM skips, so no GPU-to-switch reference is created.
		{name: "switch key under another name", rel: switches, fields: `{"switch_connections":[{"nvlink_port":1,"nvswitch_uuid":"swx-a"}]}`, want: []string{}},
		{name: "switch key where the schema reads it", rel: switches, fields: `{"switch_connections":[{"switch_id":"swx-a","nvlinks":[{"nvlink_port":1}]}]}`, want: []string{"swx-a"}},
		{name: "jq runtime error references nothing", rel: single(".a | keys"), fields: `{"a":1}`, want: []string{}},
		{name: "single number", rel: single(".hostname"), fields: `{"hostname":3}`, wantErr: true},
		{name: "many not an array", rel: many(".hostname"), fields: `{"hostname":"h1"}`, wantErr: true},
		{name: "many non-string item", rel: many("[.ports[]]"), fields: `{"ports":[1,2]}`, wantErr: true},
		{name: "multiple values", rel: many(".peers[]"), fields: `{"peers":[["a"],["b"]]}`, wantErr: true},
		{name: "invalid source", rel: single("[.a"), fields: `{}`, wantErr: true},
		{name: "unknown cardinality", rel: contractRelationship{Cardinality: "some", Source: ".hostname"}, fields: `{"hostname":"h1"}`, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			refs, err := relationshipRefs(tc.rel, []byte(tc.fields))
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, refs)
		})
	}
}
