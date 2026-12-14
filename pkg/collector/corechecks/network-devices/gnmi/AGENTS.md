# gNMI core check

Experimental NDM check that collects OpenConfig telemetry over gNMI and reports
`snmp.*` metrics, interface metadata, and topology payloads compatible with the
SNMP integration.

## Package layout

```
pkg/collector/corechecks/network-devices/gnmi/
├── gnmi.go              # Check implementation (Configure, Run, Cancel)
├── internal/gnmitest/   # Real gNMI component for tests
├── config/              # Instance YAML parsing, profiles, metadata paths
├── client/              # gNMI subscribe client, cache, transport
├── report/              # Snapshot → metrics, metadata, topology
├── status/              # Agent status provider (renders comp/networkdevices/gnmi device status)
├── admission/           # Process-wide connection admission gate (used by client dial)
├── integrationtests/    # Agent-level integration tests
└── internal/fakeserver/ # Test gNMI server

cmd/agent/subcommands/gnmi/   # `agent gnmi` troubleshooting CLI
cmd/agent/dist/conf.d/gnmi.d/  # Shipped config templates and profiles
```

### Data flow

1. `Configure` registers the device with `comp/networkdevices/gnmi`, which owns the long-lived `client.Client`.
2. `Run` snapshots the device cache and reads its derived status on each collection interval.
3. `report` translates cached values into Datadog metrics and metadata events.
4. The client maintains a background gNMI subscribe stream between runs.

## Configuration

| File | Purpose |
|------|---------|
| `conf.d/gnmi.d/conf.yaml` | Per-device instances (address, credentials, profile) |
| `conf.d/gnmi.d/profiles/*.yaml` | Metric paths, metadata mappings, topology paths |

Instance fields are documented in `cmd/agent/dist/conf.d/gnmi.d/conf.yaml.default`.

Profiles support `extends` for shared metadata and topology fragments (for example
`_openconfig-metadata.yaml`, `_openconfig-lldp.yaml`).

## Troubleshooting CLI

Implementation: `cmd/agent/subcommands/gnmi/`.

User-facing guide: `doc/how-to/test/gnmi-troubleshooting.md`.

| Command | Purpose |
|---------|---------|
| `agent gnmi subscribe` | Live stream; print cached path values |
| `agent gnmi subscribe --list-paths` | Print resolved subscription paths (no subscribe stream) |
| `agent gnmi preview-metrics` | Print metrics and tags the check would emit |

These commands do not require the check to be scheduled. They reuse
`resolveSubscribeTarget` to load instances from `conf.d/gnmi.d/conf.yaml` or CLI
flags.

### Config resolution

- `-c` / `--cfgpath`: directory containing `datadog.yaml` (sets `confd_path`
  unless overridden).
- `--conf-file`: load a specific `conf.d/gnmi.d/conf.yaml`; also sets
  `confd_path` to the parent `conf.d` so profiles resolve correctly.
- `--instance N`: pick instance index from the conf file.

### `preview-metrics` internals

`report.PreviewCollection` and `Check.Run` both use `report.CollectSnapshot` for emission:

- `ReportHealth` → `datadog.gnmi.*`
- `ReportMetrics` → profile `snmp.*` metrics
- `ReportDerivedMetrics` → bandwidth and memory usage (stateful across ticks), and
  device uptime (`snmp.sysUpTimeInstance`)
- `ReportInterfaceStatus` → `snmp.interface.status` when inventory is ready
- `ReportMetadata` (optional via `--include-metadata`) → `network-devices-metadata`
  JSON printed to stdout

Metrics are captured by `report.CaptureSender` (a `sender.Sender` implementation)
and formatted to stdout. Metadata event platform payloads are captured the same way
and pretty-printed as JSON.

## Other Agent commands

| Command | Purpose |
|---------|---------|
| `agent check gnmi` | Run the check once via the collector |
| `agent status` | gNMI section shown when instances are configured |

Filter check instances with `--instance-filter` (jq syntax on instance fields).

## Tagging conventions

Aligned with SNMP NDM for UI compatibility:

| Tag / field | Source |
|-------------|--------|
| `snmp_device` | Config `address` (verbatim; hostname or IP, never DNS-resolved) |
| `snmp_host` | Telemetry hostname |
| `device_namespace` | Instance `namespace`, else `network_devices.namespace`, else `default` |
| `device_ip` / metadata `ip_address` | Address of `device_ip_interface`, else of the softwareLoopback interfaces (oper-up, then name); IPv4 first, IPv6 only when no IPv4 exists; else config `address`. Resolved once per collection in `CollectSnapshot` (pinned on `CheckConfig.DeviceIP`) so all series of a run agree; series use `address` until the loopback is first received. See `report/device_ip.go` |
| `device_id` | `<namespace>:<address>` (same verbatim config value as `snmp_device`) |
| Device resource tag | `dd.internal.resource:ndm_device:<device_id>` |
| `integration_source:gnmi` | Always set on metrics |
| Interface resource tag | `dd.internal.resource:ndm_interface:<device_id>:gnmi-<interface_name>` |

Topology remote device `dd_id` is set only when LLDP reports a parseable IP
management address (`<namespace>:<ip>`, using the reporting device's namespace), matching SNMP's IPv4-only LLDP management-address
handling. Hostnames are kept on `ip_address` for display but do not produce a `dd_id`
guess; correlate remote devices via chassis ID instead.

Derived `snmp.memory.usage` pairs profile `snmp.memory.used` and `snmp.memory.free` entries
that share the same parent gNMI path and identical path keys (for example the same
`name=ControlA` component key on both `.../memory/utilized` and `.../memory/available`).

Derived `snmp.sysUpTimeInstance` is in hundredths of a second, like SNMP sysUpTime, read
from the profile's `metadata.device.up_time` (nanoseconds) or, when absent, from
`metadata.device.boot_time` measured against that sample's device timestamp. Do not map
these paths as profile metrics: the raw values are in other units. `boot_time` is
unit-normalized by magnitude because IOS-XE reports seconds instead of the specified
nanoseconds.

Device metadata fields mapped under `/components/component/` are read using the same
keyed lookup: resolve the device component (`Chassis` when present), then fetch each
configured path with that exact key set.

Interface inventory (metadata and `snmp.interface.status`) includes interfaces
discovered from profile interface metric paths (metrics tagged with `interface:`)
as well as metadata paths.

Metadata payloads, devices, interfaces and topology links use `Integration: gnmi`,
the NDM backend's gNMI integration. Interface metadata has `RawIDType: gnmi` and
`RawID: <interface_name>`; the backend derives `<device_id>:gnmi-<interface_name>`
only for raw-ID integrations and only from the interface's own `integration`
field (an empty value means `snmp`, keyed by ifIndex). Interface IPs, topology local interface
DDIDs, and metric resource tags must all use that same derived ID, even when
an interface has no ifindex.

## Development

### Build and test

```bash
dda inv agent.build --build-exclude=systemd
dda inv test --targets=./pkg/collector/corechecks/network-devices/gnmi/...
```

### Registration

- Check factory: `pkg/commonchecks/corechecks.go`
- Core check list: `tasks/core_checks.py` and `cmd/agent/dist/core_checks.bzl`
- CLI subcommand: `cmd/agent/subcommands/subcommands.go`

### Adding metrics

1. Add paths and mappings to a profile under `conf.d/gnmi.d/profiles/`.
2. For derived metrics, extend `report/derived_metrics.go`.
3. Validate with `agent gnmi preview-metrics --once`.
4. Add unit tests in `report/*_test.go`.

### Fake server

`pkg/collector/corechecks/network-devices/gnmi/internal/fakeserver` and
`test/new-e2e/tests/ndm/gnmi/` provide test targets for local and E2E testing.

## Pitfalls

- **Staleness**: `Run` filters samples older than `2 * min_collection_interval`.
  The subscribe CLI shows all cached values; preview-metrics applies the same
  staleness filter as the check.
- **Sync gate**: Interface status and metadata require a synchronized stream and
  complete interface inventory in the cache.
- **Derived bandwidth**: Needs two collection intervals with monotonic counter
  deltas; the first `preview-metrics` tick may omit bandwidth usage rates. Counter
  state is pruned after three check intervals without observing a series, even
  while the stream is disconnected.
- **Profile selectors**: Use `config.CompilePath` for every subscription category;
  do not independently split metric, metadata or topology strings into wire paths.
  Legacy `/openconfig/...` syntax is accepted at this configuration boundary and
  produces explicit OpenConfig origin, without a synthetic wire element. Explicit
  native origins and module-qualified names remain intact. There is no dialect
  option or speculative fallback. Cache identity and reporting preserve origins
  and ordered, segment-scoped keys (including literal predicates). Only the finite
  OpenConfig module aliases are shared by selection and cache lookup; explicit
  native origins never gain OpenConfig aliases. Flat keys remain a compatibility
  projection for tags and older, unambiguous snapshots, not canonical identity.
- **Rejected subscriptions**: Explicit gRPC/in-band request rejections trigger
  bounded STREAM bisection, not one permanent stream per metric. Only singleton
  failures with an accepted control are excluded. Keep unknown/silent paths
  enabled; authentication, transport and resource errors must not disable paths.
  Derive rejection identity from `subscribePathFromSpec`, never cache aliases.
  Rejections remain visible after recovery as partial collection and are eligible
  for retry on reconnect after five minutes or when a new client is configured.
- **Profile paths**: Paths in YAML are normalized to start with `/` internally.
- **confd_path**: Wrong `confd_path` breaks both instance and profile loading;
  use `--conf-file` in CLI tools to avoid ambiguity during local dev.
