# Windows PAR executor sandbox

In split mode, `dd-procmgrd` starts the Windows PAR executor through
`Experimental_CreateProcessInSandbox` from the system `processmodel.dll`.
The privileged process catalog still validates the executable, arguments,
environment, and working directory before launch. Runtime-created processes do
not acquire this privileged catalog profile by using the executor's name.

The default compiled sandbox policy enables Win32k system-call lockdown and all
eight job UI restrictions: creating or switching desktops, display changes, exiting Windows,
global atoms, USER handles outside the job, reading and writing the clipboard,
and changing system parameters. The executor also joins its process-manager
supervision job at creation time, so process-tree cleanup remains in effect.

The executor retains the supervisor's LocalSystem identity and integrity level.
This preserves native Windows service-control permissions for PowerShell scripts.
AppContainer is disabled: enabling it would change those permissions. Consequently,
this policy **does not restrict filesystem or network access**. The native API
requires AppContainer for its filesystem grants, network policy, and capabilities;
those fields cannot be enabled independently in this launch mode. GUI-dependent
commands can fail under Win32k lockdown and the UI restrictions.

The split executor is not currently network-independent. Although the Rust control
plane handles task polling and result submission, the Go executor still initializes
Remote Config, obtains its identity (including enrollment when necessary), sends
telemetry, and uses Agent gRPC IPC. Blocking all network traffic would require
moving or mediating those dependencies first.

## Configuration

The Windows `processes.d/datadog-agent-action-executor.yaml` entry accepts:

```yaml
windows_sandbox:
  disallow_win32k_system_calls: true
  ui_restrictions: 255
```

These are also the defaults when the section is absent or empty. The UI mask is
the bitwise combination of `JOB_OBJECT_UILIMIT_*` values (`0xff` enables all of
them). Unknown policy fields and unsupported mask bits are rejected. An
administrator can reduce these mitigations explicitly for a workload that needs
Windows UI functionality. Omitting the section never selects an unsandboxed launch.
The section is rejected on other catalog entries and platforms.

The sandbox API does not support handle inheritance. Standard I/O is not forwarded;
use the executor's `private_action_runner.log_file` configuration for logs.

## Platform requirements and failures

Microsoft documents this API as experimental, with Windows 11 as the minimum
supported client and no public SDK header. A Windows version number alone does
not establish availability: `processmodel.dll` must export the API, and the call
must accept the requested policy. If loading the DLL, resolving the export, or
creating the sandbox fails, the executor does not start. The supervisor records
the error; it never retries through ordinary `CreateProcessW`.

See Microsoft's [API documentation](https://learn.microsoft.com/en-us/windows/win32/secauthz/createprocessinsandbox).

## Verification

The process-manager unit tests cover policy encoding, invalid configuration,
catalog routing, and rejection without a fallback launch. Cross-compilation checks
the Windows ABI binding but cannot prove that a host applies the restrictions.

On an elevated Windows host with the experimental API, run the native probe:

```shell
bazel test //pkg/procmgr/rust:dd-procmgrd_test --test_arg=native_sandbox_preserves_service_control --test_arg=--ignored --test_output=all
```

This launches PowerShell through the same sandbox creation path, queries its
effective Win32k and job UI restrictions, and opens `W32Time` with query/start/stop
rights. It repeats the checks in a child PowerShell process. It does not start or
stop that service. Diagnostics are included in an
assertion failure. The existing Windows PAR split lifecycle E2E suite covers the
installed process catalog, signed work, named-pipe permissions, and shutdown;
its successful-action path requires a host supporting the experimental API. On
hosts without the export, it checks that startup fails with no executor PID and
an explanatory error, and skips the successful-action tests.
