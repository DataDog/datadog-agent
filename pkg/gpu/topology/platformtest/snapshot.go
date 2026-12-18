// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml

package platformtest

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
)

// A capture snapshot is a directory written on a GPU host by the capture tool.
// It holds raw answers only, never derived ones, and is parsed here, at import,
// so that a field nobody parsed yet is recovered by re-importing rather than
// re-capturing:
//
//	manifest.json        what, where and when; see Manifest
//	raw/nvml.json        the output of `mokka-capture dump`, verbatim
//	raw/nvml-pairs.json  the pairwise getters dump skips (GetP2PStatus)
//	raw/sys/...          the captured subset of /sys, symbolic links kept
//	raw/proc/...         the captured subset of /proc
//	raw/cmd/...          tool output (nvidia-smi topo -m, ...), for people only
//
// Snapshots carry host identity and are never committed: they live in a
// directory outside the repository, named by CapturesEnv, on the machine
// that uses them.
const (
	ManifestFile  = "manifest.json"
	NVMLDumpFile  = "raw/nvml.json"
	NVMLPairsFile = "raw/nvml-pairs.json"
	SysDir        = "raw/sys"
	ProcDir       = "raw/proc"
	CommandsDir   = "raw/cmd"

	// SnapshotFormat and SnapshotVersion identify the layout above.
	SnapshotFormat  = "datadog-gpu-topology-capture"
	SnapshotVersion = 1
)

// Manifest describes a capture. A snapshot is one (platform, driver, firmware)
// tuple, so the versions are part of its identity.
type Manifest struct {
	Format  string `json:"format"`
	Version int    `json:"version"`
	// Platform names the synthetic this capture is compared with.
	Platform   string    `json:"platform"`
	CapturedAt time.Time `json:"captured_at"`

	Tool     ToolInfo     `json:"tool"`
	Host     HostInfo     `json:"host"`
	Software SoftwareInfo `json:"software"`

	// Unavailable lists what the host could not provide, so that a gap is
	// distinguishable from an oversight.
	Unavailable []Unavailable `json:"unavailable,omitempty"`
}

// ToolInfo identifies the capture tool.
type ToolInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	// MokkaCommit is the k8s-test-infra commit mokka-capture was built from.
	MokkaCommit string `json:"mokka_commit,omitempty"`
}

// HostInfo describes the capture host, without identifying it.
type HostInfo struct {
	Arch   string `json:"arch"`
	Kernel string `json:"kernel,omitempty"`
}

// SoftwareInfo holds the versions that shape what the host answers.
type SoftwareInfo struct {
	Driver        string `json:"driver,omitempty"`
	NVML          string `json:"nvml,omitempty"`
	CUDA          string `json:"cuda,omitempty"`
	FabricManager string `json:"fabric_manager,omitempty"`
	OFED          string `json:"ofed,omitempty"`
}

// Unavailable is one surface the capture could not record, and why.
type Unavailable struct {
	Surface string `json:"surface"`
	Reason  string `json:"reason"`
}

// DumpCall is one recorded NVML call, as mokka-capture dump writes it.
type DumpCall struct {
	Ret   string          `json:"ret"`
	Value json.RawMessage `json:"value,omitempty"`
}

// NVMLDump is the document `mokka-capture dump` writes.
type NVMLDump struct {
	System  map[string]DumpCall `json:"system"`
	Devices []DumpDevice        `json:"devices"`
	Skipped []string            `json:"skipped,omitempty"`
}

// DumpDevice is one device of an NVMLDump. Calls are keyed by getter name, with
// integer arguments in parentheses: GetPciInfo, GetNvLinkState(3),
// GetFieldValues(id=60).
type DumpDevice struct {
	Index int                 `json:"index"`
	Calls map[string]DumpCall `json:"calls"`
}

// PairsDump holds the getters that take a second device, which dump skips.
type PairsDump struct {
	Pairs []DumpPair `json:"pairs"`
}

// DumpPair is the calls from one device towards another, keyed like
// DumpDevice.Calls, e.g. GetP2PStatus(0) for P2P_CAPS_INDEX_READ.
type DumpPair struct {
	From  int                 `json:"from"`
	To    int                 `json:"to"`
	Calls map[string]DumpCall `json:"calls"`
}

// Snapshot is a capture loaded from disk.
type Snapshot struct {
	Dir      string
	Manifest Manifest
	NVML     NVMLDump
	Pairs    PairsDump
	Sys      Tree
	Proc     Tree
}

// Load reads and validates the snapshot in dir.
func Load(dir string) (*Snapshot, error) {
	b := &Snapshot{Dir: dir}
	if err := readJSON(filepath.Join(dir, ManifestFile), &b.Manifest); err != nil {
		return nil, err
	}
	if err := b.Manifest.validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", ManifestFile, err)
	}
	if err := readJSON(filepath.Join(dir, filepath.FromSlash(NVMLDumpFile)), &b.NVML); err != nil {
		return nil, err
	}
	if err := readJSON(filepath.Join(dir, filepath.FromSlash(NVMLPairsFile)), &b.Pairs); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	var err error
	if b.Sys, err = ReadTree(filepath.Join(dir, filepath.FromSlash(SysDir))); err != nil {
		return nil, fmt.Errorf("%s: %w", SysDir, err)
	}
	if b.Proc, err = ReadTree(filepath.Join(dir, filepath.FromSlash(ProcDir))); err != nil {
		return nil, fmt.Errorf("%s: %w", ProcDir, err)
	}
	if err := b.Validate(); err != nil {
		return nil, fmt.Errorf("snapshot %s: %w", dir, err)
	}
	return b, nil
}

func readJSON(path string, v any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// platformNamePattern is what a snapshot's platform name may look like.
var platformNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]*$`)

func (m *Manifest) validate() error {
	switch {
	case m.Format != SnapshotFormat:
		return fmt.Errorf("format %q is not %q", m.Format, SnapshotFormat)
	case m.Version != SnapshotVersion:
		return fmt.Errorf("version %d is not supported, only %d is", m.Version, SnapshotVersion)
	case !platformNamePattern.MatchString(m.Platform):
		return fmt.Errorf("platform %q must match %s", m.Platform, platformNamePattern)
	case m.CapturedAt.IsZero():
		return errors.New("captured_at is missing")
	case m.Host.Arch == "":
		return errors.New("host.arch is missing")
	}
	return nil
}

// Validate checks that the recorded NVML answers are consistent with each
// other, so that a truncated or hand-edited capture fails at import instead of
// as a puzzling reader result.
func (b *Snapshot) Validate() error {
	var errs []error
	count, err := b.deviceCount()
	if err != nil {
		errs = append(errs, err)
	}
	if err == nil && count != len(b.NVML.Devices) {
		errs = append(errs, fmt.Errorf("DeviceGetCount is %d but %d devices are recorded", count, len(b.NVML.Devices)))
	}
	for i, dev := range b.NVML.Devices {
		if dev.Index != i {
			errs = append(errs, fmt.Errorf("device %d is recorded at position %d", dev.Index, i))
		}
		for _, name := range requiredDeviceCalls {
			if _, ok := dev.Calls[name]; !ok {
				errs = append(errs, fmt.Errorf("device %d: %s is not recorded", i, name))
			}
		}
		errs = append(errs, checkReturns(fmt.Sprintf("device %d", i), dev.Calls)...)
		for _, name := range slices.Sorted(maps.Keys(dev.Calls)) {
			peer, _, ok, err := parseDumpP2PKey(name)
			if !ok {
				continue
			}
			if err != nil {
				errs = append(errs, fmt.Errorf("device %d: %s: %w", i, name, err))
				continue
			}
			if !b.hasDevice(peer) {
				errs = append(errs, fmt.Errorf("device %d: %s does not name a recorded device", i, name))
			}
		}
	}
	seen := map[PairKey]bool{}
	for _, pair := range b.Pairs.Pairs {
		key := PairKey{From: pair.From, To: pair.To}
		where := fmt.Sprintf("pair %d->%d", pair.From, pair.To)
		switch {
		case pair.From == pair.To || !b.hasDevice(pair.From) || !b.hasDevice(pair.To):
			errs = append(errs, fmt.Errorf("%s does not name two distinct recorded devices", where))
		case seen[key]:
			errs = append(errs, fmt.Errorf("%s is recorded twice", where))
		}
		seen[key] = true
		errs = append(errs, checkReturns(where, pair.Calls)...)
	}
	if len(errs) == 0 {
		// Decoding is the last check: every value the readers use must parse.
		if _, err := b.Platform(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// requiredDeviceCalls are the answers without which a capture cannot stand
// for a platform at all.
var requiredDeviceCalls = []string{"GetUUID", "GetPciInfo", fieldKey(nvml.FI_DEV_NVLINK_LINK_COUNT)}

func (b *Snapshot) hasDevice(index int) bool {
	return index >= 0 && index < len(b.NVML.Devices)
}

func (b *Snapshot) deviceCount() (int, error) {
	call, ok := b.NVML.System["DeviceGetCount"]
	if !ok {
		return 0, errors.New("DeviceGetCount is not recorded")
	}
	if call.Ret != "SUCCESS" {
		return 0, fmt.Errorf("DeviceGetCount answered %s", call.Ret)
	}
	var count int
	if err := json.Unmarshal(call.Value, &count); err != nil {
		return 0, fmt.Errorf("DeviceGetCount: %w", err)
	}
	return count, nil
}

func checkReturns(where string, calls map[string]DumpCall) []error {
	var errs []error
	for _, name := range slices.Sorted(maps.Keys(calls)) {
		ret := calls[name].Ret
		// mokka-capture dump writes "NONE" for go-nvml Handler[T] methods that
		// have no nvml.Return; decoded getters still reject it in recordedReturn.
		if ret == "NONE" {
			continue
		}
		if _, err := recordedReturn(ret); err != nil {
			errs = append(errs, fmt.Errorf("%s: %s: %w", where, name, err))
		}
	}
	return errs
}

// Platform decodes the snapshot into the model the replay serves.
func (b *Snapshot) Platform() (*Platform, error) {
	p := &Platform{
		Name:  b.Manifest.Platform,
		Pairs: map[PairKey]Pair{},
		Sys:   b.Sys.Clone(),
		Proc:  b.Proc.Clone(),
	}
	var errs []error
	if call, ok := b.NVML.System["SystemGetDriverVersion"]; ok {
		answer, err := decode[string](call)
		errs = append(errs, err)
		p.DriverVersion = answer
	} else {
		p.DriverVersion = Fail[string](nvml.ERROR_FUNCTION_NOT_FOUND)
	}
	for _, dev := range b.NVML.Devices {
		gpu, err := decodeGPU(dev.Calls)
		if err != nil {
			errs = append(errs, fmt.Errorf("device %d: %w", dev.Index, err))
		}
		p.GPUs = append(p.GPUs, gpu)
		for _, name := range slices.Sorted(maps.Keys(dev.Calls)) {
			peer, capability, ok, err := parseDumpP2PKey(name)
			if !ok {
				continue
			}
			if err != nil {
				errs = append(errs, fmt.Errorf("device %d: %s: %w", dev.Index, name, err))
				continue
			}
			if peer == dev.Index {
				continue
			}
			answer, err := decode[nvml.GpuP2PStatus](dev.Calls[name])
			if err != nil {
				errs = append(errs, fmt.Errorf("device %d: %s: %w", dev.Index, name, err))
				continue
			}
			key := PairKey{From: dev.Index, To: peer}
			pair, exists := p.Pairs[key]
			if !exists {
				pair = Pair{P2P: map[nvml.GpuP2PCapsIndex]Answer[nvml.GpuP2PStatus]{}}
			}
			pair.P2P[capability] = answer
			p.Pairs[key] = pair
		}
	}
	for _, pair := range b.Pairs.Pairs {
		key := PairKey{From: pair.From, To: pair.To}
		decoded, exists := p.Pairs[key]
		if !exists {
			decoded = Pair{P2P: map[nvml.GpuP2PCapsIndex]Answer[nvml.GpuP2PStatus]{}}
		}
		for _, capability := range P2PCapabilities {
			call, ok := pair.Calls[p2pKey(capability)]
			if !ok {
				continue
			}
			answer, err := decode[nvml.GpuP2PStatus](call)
			if err != nil {
				errs = append(errs, fmt.Errorf("pair %d->%d: %s: %w", pair.From, pair.To, p2pKey(capability), err))
			}
			decoded.P2P[capability] = answer
		}
		p.Pairs[key] = decoded
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return p, nil
}

func decodeGPU(calls map[string]DumpCall) (GPU, error) {
	var gpu GPU
	var errs []error
	get := func(name string, into func(DumpCall) error) {
		call, ok := calls[name]
		if !ok {
			call = DumpCall{Ret: ReturnName(nvml.ERROR_FUNCTION_NOT_FOUND)}
		}
		if err := into(call); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
		}
	}
	get("GetUUID", into(&gpu.UUID))
	get("GetName", into(&gpu.Name))
	get("GetArchitecture", into(&gpu.Architecture))
	get("GetPciInfo", into(&gpu.PCI))
	get("GetCudaComputeCapability", into(&gpu.ComputeCapability))
	get("GetVirtualizationMode", into(&gpu.VirtualizationMode))
	get(fieldKey(nvml.FI_DEV_NVLINK_LINK_COUNT), func(call DumpCall) (err error) {
		gpu.NVLinkCount, err = decodeFieldValue(call)
		return err
	})

	// dump probes ports 0-39, past any real port count; the first port that
	// answers INVALID_ARGUMENT to everything is where the device stops.
	ports := 0
	for port := 0; ; port++ {
		names := linkKeys(port)
		recorded, valid := false, false
		for _, name := range names {
			if call, ok := calls[name]; ok {
				recorded = true
				valid = valid || call.Ret != ReturnName(nvml.ERROR_INVALID_ARGUMENT)
			}
		}
		if !recorded {
			break
		}
		if valid {
			ports = port + 1
		}
	}
	gpu.Links = make([]Link, ports)
	for port := range gpu.Links {
		link := &gpu.Links[port]
		names := linkKeys(port)
		get(names[0], into(&link.State))
		get(names[1], into(&link.RemoteType))
		get(names[2], into(&link.RemotePCI))
		get(names[3], into(&link.Version))
		if call, ok := calls[remoteLinkIDKey(port)]; ok {
			val, err := decodeFieldValue(call)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", remoteLinkIDKey(port), err))
			} else {
				link.RemoteLinkID = Answer[uint32]{Value: uint32(val.Value), Ret: val.Ret}
			}
		} else {
			link.RemoteLinkID = Fail[uint32](nvml.ERROR_NOT_SUPPORTED)
		}
	}
	return gpu, errors.Join(errs...)
}

// parseDumpP2PKey parses mokka-capture dump's "GetP2PStatus(peer=<to>,cap=<cap>)" key.
func parseDumpP2PKey(name string) (int, nvml.GpuP2PCapsIndex, bool, error) {
	const prefix = "GetP2PStatus(peer="
	if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, ")") {
		return 0, 0, false, nil
	}
	inner := strings.TrimSuffix(strings.TrimPrefix(name, prefix), ")")
	peerStr, capStr, found := strings.Cut(inner, ",cap=")
	if !found {
		return 0, 0, true, errors.New("expected GetP2PStatus(peer=<idx>,cap=<cap>)")
	}
	peer, err := strconv.Atoi(peerStr)
	if err != nil {
		return 0, 0, true, fmt.Errorf("peer %q: %w", peerStr, err)
	}
	capVal, err := strconv.Atoi(capStr)
	if err != nil || capVal < 0 {
		return 0, 0, true, fmt.Errorf("cap %q is not a valid capability index", capStr)
	}
	return peer, nvml.GpuP2PCapsIndex(capVal), true, nil
}

// recordedReturn parses a recorded return code. dump records a getter that
// panicked as "PANIC: <reason>" instead of stopping; go-nvml panics when the
// library lacks the symbol, which safenvml reports as FUNCTION_NOT_FOUND.
func recordedReturn(name string) (nvml.Return, error) {
	if strings.HasPrefix(name, "PANIC") {
		return nvml.ERROR_FUNCTION_NOT_FOUND, nil
	}
	return ParseReturn(name)
}

func into[T any](answer *Answer[T]) func(DumpCall) error {
	return func(call DumpCall) (err error) {
		*answer, err = decode[T](call)
		return err
	}
}

// decode reads a recorded answer. A failed call keeps the value it came with,
// which matters for the calls that answer SUCCESS with a placeholder.
func decode[T any](call DumpCall) (Answer[T], error) {
	var answer Answer[T]
	ret, err := recordedReturn(call.Ret)
	if err != nil {
		return answer, err
	}
	answer.Ret = ret
	if len(call.Value) == 0 || string(call.Value) == "null" {
		if ret == nvml.SUCCESS {
			// A truncated dump; replaying the zero value would make, say, a
			// link look successfully queried and disabled.
			return answer, errors.New("SUCCESS without a value")
		}
		return answer, nil
	}
	if err := json.Unmarshal(call.Value, &answer.Value); err != nil {
		if ret != nvml.SUCCESS {
			// A failed call's value is whatever the library left behind.
			var zero T
			answer.Value = zero
			return answer, nil
		}
		return answer, err
	}
	return answer, nil
}

// decodeFieldValue reads a GetFieldValues answer as an integer.
func decodeFieldValue(call DumpCall) (Answer[int], error) {
	var answer Answer[int]
	ret, err := recordedReturn(call.Ret)
	if err != nil {
		return answer, err
	}
	answer.Ret = ret
	if len(call.Value) == 0 || string(call.Value) == "null" {
		if ret == nvml.SUCCESS {
			return answer, errors.New("SUCCESS without a value")
		}
		return answer, nil
	}
	var fv struct {
		ValueType nvml.ValueType `json:"valueType"`
		Value     string         `json:"value"`
	}
	if err := json.Unmarshal(call.Value, &fv); err != nil {
		if ret != nvml.SUCCESS {
			return answer, nil
		}
		return answer, err
	}
	raw, err := hex.DecodeString(fv.Value)
	if err != nil || len(raw) != 8 {
		if ret != nvml.SUCCESS {
			return answer, nil
		}
		return answer, fmt.Errorf("field value %q is not 8 hex-encoded bytes", fv.Value)
	}
	var u uint64
	for i := 7; i >= 0; i-- {
		u = u<<8 | uint64(raw[i])
	}
	switch fv.ValueType {
	case nvml.VALUE_TYPE_UNSIGNED_INT:
		answer.Value = int(uint32(u))
	case nvml.VALUE_TYPE_SIGNED_INT:
		answer.Value = int(int32(uint32(u)))
	case nvml.VALUE_TYPE_UNSIGNED_LONG, nvml.VALUE_TYPE_UNSIGNED_LONG_LONG, nvml.VALUE_TYPE_SIGNED_LONG_LONG:
		answer.Value = int(u)
	default:
		if ret != nvml.SUCCESS {
			return answer, nil
		}
		return answer, fmt.Errorf("field value type %d is not an integer", fv.ValueType)
	}
	return answer, nil
}

func encodeFieldValue(value uint64) json.RawMessage {
	raw := make([]byte, 8)
	for i := range raw {
		raw[i] = byte(value >> (8 * i))
	}
	out, _ := json.Marshal(map[string]any{
		"valueType": nvml.VALUE_TYPE_UNSIGNED_INT,
		"value":     hex.EncodeToString(raw),
	})
	return out
}

func fieldKey(id uint32) string {
	return fmt.Sprintf("GetFieldValues(id=%d)", id)
}

func p2pKey(capability nvml.GpuP2PCapsIndex) string {
	return "GetP2PStatus(" + strconv.Itoa(int(capability)) + ")"
}

func remoteLinkIDKey(port int) string {
	return fmt.Sprintf("GetFieldValues(id=%d,scope=%d)", nvml.FI_DEV_NVLINK_REMOTE_NVLINK_ID, port)
}

// linkKeys are the dump keys of the per-port getters: state, remote type,
// remote PCI info and version.
func linkKeys(port int) [4]string {
	arg := "(" + strconv.Itoa(port) + ")"
	return [4]string{
		"GetNvLinkState" + arg,
		"GetNvLinkRemoteDeviceType" + arg,
		"GetNvLinkRemotePciInfo" + arg,
		"GetNvLinkVersion" + arg,
	}
}

// Export writes p as a snapshot in dir, in the layout the capture tool writes.
// Tests use it to round-trip the importer without a committed capture.
func Export(p *Platform, dir string, manifest Manifest) error {
	manifest.Format, manifest.Version, manifest.Platform = SnapshotFormat, SnapshotVersion, p.Name
	if err := manifest.validate(); err != nil {
		return err
	}
	dump := NVMLDump{System: map[string]DumpCall{
		"SystemGetDriverVersion": encode(p.DriverVersion),
		"DeviceGetCount":         encode(OK(len(p.GPUs))),
	}}
	for i, gpu := range p.GPUs {
		calls := map[string]DumpCall{
			"GetUUID":                  encode(gpu.UUID),
			"GetName":                  encode(gpu.Name),
			"GetArchitecture":          encode(gpu.Architecture),
			"GetPciInfo":               encode(gpu.PCI),
			"GetCudaComputeCapability": encode(gpu.ComputeCapability),
			"GetVirtualizationMode":    encode(gpu.VirtualizationMode),
		}
		count := DumpCall{Ret: ReturnName(gpu.NVLinkCount.Ret)}
		if gpu.NVLinkCount.Ret == nvml.SUCCESS || gpu.NVLinkCount.Value != 0 {
			count.Value = encodeFieldValue(uint64(gpu.NVLinkCount.Value))
		}
		calls[fieldKey(nvml.FI_DEV_NVLINK_LINK_COUNT)] = count
		// Like dump, record one port past the last, so the end is explicit.
		for port := 0; port <= len(gpu.Links); port++ {
			link := Link{
				State:        Fail[nvml.EnableState](nvml.ERROR_INVALID_ARGUMENT),
				RemoteType:   Fail[nvml.IntNvLinkDeviceType](nvml.ERROR_INVALID_ARGUMENT),
				RemotePCI:    Fail[nvml.PciInfo](nvml.ERROR_INVALID_ARGUMENT),
				RemoteLinkID: Fail[uint32](nvml.ERROR_INVALID_ARGUMENT),
				Version:      Fail[uint32](nvml.ERROR_INVALID_ARGUMENT),
			}
			if port < len(gpu.Links) {
				link = gpu.Links[port]
			}
			names := linkKeys(port)
			calls[names[0]] = encode(link.State)
			calls[names[1]] = encode(link.RemoteType)
			calls[names[2]] = encode(link.RemotePCI)
			calls[names[3]] = encode(link.Version)
			remoteLinkCall := DumpCall{Ret: ReturnName(link.RemoteLinkID.Ret)}
			if link.RemoteLinkID.Ret == nvml.SUCCESS {
				remoteLinkCall.Value = encodeFieldValue(uint64(link.RemoteLinkID.Value))
			}
			calls[remoteLinkIDKey(port)] = remoteLinkCall
		}
		dump.Devices = append(dump.Devices, DumpDevice{Index: i, Calls: calls})
	}
	var pairs PairsDump
	for _, key := range sortedPairKeys(p.Pairs) {
		calls := map[string]DumpCall{}
		for capability, answer := range p.Pairs[key].P2P {
			calls[p2pKey(capability)] = encode(answer)
		}
		pairs.Pairs = append(pairs.Pairs, DumpPair{From: key.From, To: key.To, Calls: calls})
	}

	for name, v := range map[string]any{ManifestFile: manifest, NVMLDumpFile: dump, NVMLPairsFile: pairs} {
		if err := writeJSON(filepath.Join(dir, filepath.FromSlash(name)), v); err != nil {
			return err
		}
	}
	for name, tree := range map[string]Tree{SysDir: p.Sys, ProcDir: p.Proc} {
		root := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(root, 0o755); err != nil {
			return err
		}
		if err := tree.WriteTo(root); err != nil {
			return err
		}
	}
	return nil
}

func encode[T any](answer Answer[T]) DumpCall {
	call := DumpCall{Ret: ReturnName(answer.Ret)}
	if answer.Ret == nvml.SUCCESS || !reflect.ValueOf(answer.Value).IsZero() {
		call.Value, _ = json.Marshal(answer.Value)
	}
	return call
}

func writeJSON(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0o644)
}

func sortedPairKeys(pairs map[PairKey]Pair) []PairKey {
	keys := slices.Collect(maps.Keys(pairs))
	slices.SortFunc(keys, func(a, b PairKey) int {
		if a.From != b.From {
			return a.From - b.From
		}
		return a.To - b.To
	})
	return keys
}

// CapturesEnv names the directory holding local captures, one snapshot per
// subdirectory. It is read by the gated comparison test only.
const CapturesEnv = "GPU_TOPOLOGY_CAPTURES"

// FindSnapshots returns the snapshot directories under root: every directory that
// holds a manifest.json.
func FindSnapshots(root string) ([]string, error) {
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, err
	}
	var dirs []string
	err = filepath.WalkDir(resolved, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && d.Name() == ManifestFile {
			dirs = append(dirs, filepath.Dir(path))
		}
		return nil
	})
	return dirs, err
}

// Import validates the capture in src and copies it, byte for byte, into
// capturesDir/<platform>/<capture time>. It returns the new snapshot directory.
// capturesDir must be outside the repository or gitignored.
func Import(src, capturesDir string) (string, error) {
	b, err := Load(src)
	if err != nil {
		return "", err
	}
	dst := filepath.Join(capturesDir, b.Manifest.Platform, b.Manifest.CapturedAt.UTC().Format("20060102T150405Z"))
	resolvedSrc, err := resolvePath(src)
	if err != nil {
		return "", err
	}
	resolvedCaptures, err := resolvePath(capturesDir)
	if err != nil {
		return "", err
	}
	resolvedDstDir, err := resolvePath(filepath.Dir(dst))
	if err != nil {
		return "", err
	}
	if isSameOrSubpath(resolvedSrc, resolvedCaptures) || isSameOrSubpath(resolvedSrc, resolvedDstDir) {
		return "", fmt.Errorf("captures directory %s cannot be inside source %s", capturesDir, src)
	}
	if _, err := os.Lstat(dst); err == nil {
		return "", fmt.Errorf("%s already exists", dst)
	}
	// Copy next to dst and rename, so that a failed copy leaves nothing that
	// blocks a retry.
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return "", err
	}
	staging, err := os.MkdirTemp(filepath.Dir(dst), ".import-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(staging)
	if err := copyDir(resolvedSrc, staging); err != nil {
		return "", err
	}
	if err := os.Rename(staging, dst); err != nil {
		return "", err
	}
	return dst, nil
}

// resolvePath returns the absolute path of p with symlinks resolved on its
// longest existing prefix (including dangling symlink targets).
func resolvePath(p string) (string, error) {
	return resolvePathDepth(p, 0)
}

func resolvePathDepth(p string, depth int) (string, error) {
	if depth > maxSymlinkDepth {
		return "", fmt.Errorf("resolving %s: too many levels of symbolic links", p)
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	var tail []string
	cur := abs
	for {
		resolved, err := filepath.EvalSymlinks(cur)
		if err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return resolved, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		if info, lerr := os.Lstat(cur); lerr == nil && info.Mode()&os.ModeSymlink != 0 {
			target, rerr := os.Readlink(cur)
			if rerr != nil {
				return "", rerr
			}
			if !filepath.IsAbs(target) {
				target = filepath.Join(filepath.Dir(cur), target)
			}
			resolved, rerr := resolvePathDepth(target, depth+1)
			if rerr != nil {
				return "", rerr
			}
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return resolved, nil
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs, nil
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

func isSameOrSubpath(base, target string) bool {
	rel, err := filepath.Rel(base, target)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func copyDir(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		switch {
		case d.IsDir():
			return os.MkdirAll(target, 0o755)
		case d.Type()&os.ModeSymlink != 0:
			// Materialize symlinked metadata files so Import does not copy a
			// relative link that breaks at the destination; sys/proc symlinks
			// are preserved verbatim.
			switch filepath.ToSlash(rel) {
			case ManifestFile, NVMLDumpFile, NVMLPairsFile:
				data, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				return os.WriteFile(target, data, 0o644)
			}
			link, err := os.Readlink(path)
			if err != nil {
				return err
			}
			return os.Symlink(link, target)
		case d.Type().IsRegular():
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			return os.WriteFile(target, data, 0o644)
		default:
			return fmt.Errorf("%s: not a regular file, directory or symbolic link", rel)
		}
	})
}

// IsCaptureShaped reports whether a file looks like part of a capture: a
// snapshot's own file names, an archive, or JSON in the manifest or dump format.
// The testdata guard uses it, since captures carry host identity and must not
// be committed.
func IsCaptureShaped(name string, data []byte) bool {
	base := strings.ToLower(path.Base(filepath.ToSlash(name)))
	switch base {
	case ManifestFile, path.Base(NVMLDumpFile), path.Base(NVMLPairsFile):
		return true
	}
	for _, ext := range []string{".tar", ".tgz", ".tar.gz", ".tar.zst", ".zip"} {
		if strings.HasSuffix(base, ext) {
			return true
		}
	}
	if strings.Contains(base, "capture") {
		return true
	}
	var doc struct {
		Format  string            `json:"format"`
		Devices []json.RawMessage `json:"devices"`
		Pairs   []json.RawMessage `json:"pairs"`
	}
	if json.Unmarshal(data, &doc) != nil {
		return false
	}
	return doc.Format == SnapshotFormat || len(doc.Devices) > 0 || len(doc.Pairs) > 0
}
