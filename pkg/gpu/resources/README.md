# GPU resources

Builds and publishes static GPU inventory. `Snapshot` creates device fields; `NewPublisher` configures publication and `Publisher.Publish` sends updates.

`Snapshot` reads only facts cached in `safenvml.DeviceInfo` when the device is constructed (identity, PCI IDs, PCIe path, NUMA node, placement, host-link maxima); it makes no NVML or sysfs calls. Unknown values are omitted. Slot, tray, module and `platform.host_id` are only published with an identified chassis, like the matching metric tags. `host_link` carries maximum capabilities only; negotiated link state stays in metrics.

## REDAPL contract

`testdata/<type>_contract.json` pins, for each published resource type, the property types and relationship sources of the dd-source UDM spec (`domains/redapl/shared/udm/specs/resources/generic/<type>.yaml`) at one commit. `contract_test.go` checks every published payload against it, including that each relationship source resolves to the expected keys, evaluated as UDM does.

**Never edit these files by hand.** Change the schema in dd-source first, then regenerate:

```bash
dda inv gpu.sync-redapl-contract              # from dd-source main
dda inv gpu.sync-redapl-contract --ref <sha>  # from another commit, branch or tag
```

The task reads the specs through `gh api`, so `gh` must be authenticated with an account that can read `ddoghq/dd-source`. It regenerates every type listed in `RESOURCE_TYPES` (`tasks/libs/gpu/redapl_contract.py`); add a type there when the Agent starts publishing it. A fixture whose contract is unchanged keeps its pinned commit, so `git diff` after a run shows only schema changes.

The contract test recomputes `content_sha256` and fails on a hand edit. CI cannot read dd-source, so it does not detect a schema that moved on after the pinned commit: run the task before changing a published shape.
