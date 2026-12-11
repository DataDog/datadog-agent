# GPU resources

Builds and publishes static GPU inventory. `Snapshot` creates device fields; `NewPublisher` configures publication and `Publisher.Publish` sends updates.

`Snapshot` reads only facts cached in `safenvml.DeviceInfo` when the device is constructed (identity, PCI IDs, PCIe path, NUMA node, placement, host-link maxima); it makes no NVML or sysfs calls. Unknown values are omitted. Slot, tray, module and `platform.host_id` are only published with an identified chassis, like the matching metric tags. `host_link` carries maximum capabilities only; negotiated link state stays in metrics.

## REDAPL contract

`testdata/<type>_contract.json` pins, for each published resource type, the property types and relationship sources of the dd-source UDM spec (`domains/redapl/shared/udm/specs/resources/generic/<type>.yaml`) at one commit. `contract_test.go` checks every published payload against it, including that each relationship source resolves to the expected keys, evaluated as UDM does.

**Never edit these files by hand.** Change the schema in dd-source first, then regenerate from the merged commit:

```bash
dda inv gpu.sync-redapl-contract --ref <dd-source sha>                   # reads the specs through gh api
dda inv gpu.sync-redapl-contract --ref <sha> --dd-source ~/dd-source     # or from a local checkout
dda inv gpu.sync-redapl-contract --ref <sha> --types gpu_nvswitch        # add a type
dda inv gpu.sync-redapl-contract --ref main --check                      # exit 1 if the schema changed since the pin
```

`gh` must be authenticated with an account that can read `ddoghq/dd-source`. The contract test recomputes `content_sha256` and fails on a hand edit. CI cannot read dd-source, so it does not detect a schema that moved on after the pinned commit; run `--check --ref main` before changing a published shape. It ignores the pinned commit and fails only when the contract itself differs.
