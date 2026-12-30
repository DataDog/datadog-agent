---
paths:
  - "tools/windows/DatadogAgentInstaller/**"
---

# Windows MSI — prefer the Go fleet installer before editing the MSI

`tools/windows/DatadogAgentInstaller/` contains the Windows MSI code (WiX, custom
actions, properties). Editing it is more complex than it looks: custom actions,
properties, sequencing, and rollback all have to be managed by hand and are hard
to test.

## Rule: justify MSI changes before making them

**Before changing anything under `tools/windows/DatadogAgentInstaller/`, first
consider whether the change can instead be made in the Go fleet automation
installer at `pkg/fleet/installer`.**

That installer has `postinst` and `prerm` hooks which can perform the large
majority of installation and uninstallation operations. Making the change there
is simpler than editing the MSI and managing custom actions and properties.

The MSI is Windows-specific. The Go fleet installer is cross-platform, so putting
installation logic there consolidates behavior across platforms instead of
duplicating Windows-only logic in the MSI.

Do **not** edit the MSI until you have explicitly justified, in your response,
one of:

1. **Why the change cannot be made in `pkg/fleet/installer`** (e.g. it must run
   before the Go installer exists on disk, or it requires MSI-native behavior
   like file installation/registration, per-machine sequencing, or rollback that
   only the MSI can provide), **or**
2. **Why the change is better made in the MSI** than in the Go installer.

If neither can be justified, make the change in `pkg/fleet/installer` instead.

## What is fine to do in the MSI

Wiring that hands work off to the Go installer is expected and does not need
elaborate justification.

- **Wiring Go installer hooks or MSI-only control properties.** Options passed
  to `datadog-installer.exe` (such as `DD_OTELCOLLECTOR_ENABLED`) do **not**
  need MSI edits — register them in the Go MSI option catalog
  (`pkg/fleet/installer/env/msi_options.go`, see [Adding MSI options](#adding-msi-options))
  and the generated catalog handles authoring and forwarding them to
  `InstallOciPackages` and the installer hooks automatically. Only touch the MSI
  for plumbing that genuinely requires MSI-side handling (e.g. a new hook
  invocation or an MSI-only control property).
- **Adding a new file or directory under `PROJECTLOCATION`** (the install dir,
  i.e. the agent binaries). These are managed only by the MSI today, so adding
  to them in the MSI is fine.

## What is NOT okay in the MSI

- **Writing or formatting Agent YAML, or new config files under
  `APPLICATIONDATADIRECTORY`.** `datadog-installer setup`
  (`pkg/fleet/installer/setup`) is the only code that writes Agent YAML. The MSI
  only checks whether configuration exists, byte-copies packaged `.example` files
  to missing active files, and secures the directory
  (`CustomActions/ConfigFilesCustomActions.cs`). Do not add config handling there.
- **New Windows SCM services must be justified.** Prefer `procmgr` — see
  `pkg/fleet/installer/packages/processmanager`. procmgr already handles
  restart/recovery, dependency ordering, run-as account, and supervision, and
  does them better than SCM. If a native SCM entry is genuinely needed, create
  it from a Go install hook (like APM SSI), not the MSI.

## Rule of thumb

- Installation/uninstallation **operations** → `pkg/fleet/installer` (postinst / prerm hooks).
- **Config files / layout** (`APPLICATIONDATADIRECTORY`) → `pkg/fleet/installer/setup`, not the MSI.
- **Managed processes / services** → `procmgr` (`pkg/fleet/installer/packages/processmanager`), not new SCM services (justify any exception).
- **New installable component (new binary/feature)** → deliver as an **agent extension** (version-locked to the agent, flag-gated; model on DDOT's `ddot` extension) or a **standalone OCI package** (independent version; model on `datadog-apm-inject`).
- **Install-dir binaries/files** (`PROJECTLOCATION`) → MSI is fine.
- **Options passed to `datadog-installer.exe`** (`DD_*`) → add to the Go MSI option catalog (`pkg/fleet/installer/env/msi_options.go`), not `AgentInstaller.cs` or `InstallOciPackages`.
- MSI **plumbing** that cannot live in the Go catalog (MSI-only control properties, invoking Go-installer hooks, etc.) → MSI is fine.

## Adding MSI options

- For an option passed to `datadog-installer.exe`, add it to the appropriate group in `pkg/fleet/installer/env/msi_options.go`: `InstallerMSIOptions` or Windows-specific `MSIParamsOptions`. Mark secrets with `Secret: true`. Add package-specific option families to `MSIOptionFamilies`; registry/auth families use OCI image names (including aliases from `oci.PackageImageName`), while default-package install/version families use installer package names.
- For an MSI-only control property, keep it out of the Go executable catalog; author it in `AgentInstaller.cs` and marshal it explicitly only if a deferred action needs it. Mark UI-sequence properties `Secure=yes` when the execute sequence needs them.
- Do not manually author catalogued properties in `AgentInstaller.cs`. The generated catalog makes every option secure and hides only secret options.
- The internal `dd_msi_options` payload property must stay lowercase (private), hidden, and without a default. Every deferred action receiving it must use `HideTarget=yes`; keep the registered-action guard and MSI-table validation covering every recipient. Any other deferred action whose `CustomActionData` includes a secret MSI property (such as `APIKEY`) must also use `HideTarget=yes`; `MsiHiddenProperties` does not redact custom-action targets.
- In the MSI-to-exe handoff, ignore `DD_PROJECTLOCATION`, `DD_APPLICATIONDATADIRECTORY`, and `DD_AGENT_USER_NAME`/`DD_AGENT_USER_PASSWORD`; the MSI's native properties and GUI are authoritative for those settings.
- `APIKEY`/`SITE` are legacy aliases of `DD_API_KEY`/`DD_SITE`: `DetectConfig` normalizes a non-empty `APIKEY`/`SITE` into `DD_API_KEY`/`DD_SITE` (when `DD_*` is empty) before the dialogs, and the dialogs bind directly to `DD_API_KEY`/`DD_SITE`. Precedence is GUI edit > `DD_*` > legacy property. Values in an existing `datadog.yaml` are never read back into these properties; setup keeps them when nothing is supplied.
- Legacy MSI configuration properties (`HOSTNAME`, `TAGS`, `PROXY_*`, …) are converted to their canonical `DD_*` options in `CustomActions/LegacyMsiOptions.cs`, and only fill an option whose direct `DD_*` value is empty. To support a new setting, add the `DD_*` option to setup and the catalog; do not add a new legacy property.
- Add or update tests for option classification and delivery. For secrets, verify a canary is absent from a standard verbose MSI log.
