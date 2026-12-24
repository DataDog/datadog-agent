<p align="center">
  <img src="assets/rshell-logo-text.png" alt="rshell" width="420">
</p>

# rshell

[![License](https://img.shields.io/badge/license-Apache%202.0-blue.svg)](LICENSE)

A default-deny shell interpreter for Go, built for AI agents that need a bounded Bash/POSIX-like command surface.

rshell is maintained in the Datadog Agent repository as an independently
importable Go module. Agent releases tag it as `pkg/rshell/v0.X.Y` for Agent
`7.X.Y`; other projects can also pin an Agent commit before a tagged release.
Agent builds use the source in this checkout.

The initial import is from
[DataDog/rshell commit df8b6056](https://github.com/DataDog/rshell/tree/df8b6056e01c5739d64c3d19538bcf15f9bd40cc).

> [!IMPORTANT]
> The CLI is a development and local-validation tool, not a production security boundary. Production integrations should embed the Go package and explicitly configure commands, paths, environment, timeouts, and execution mode.

## Install

```bash
go get github.com/DataDog/datadog-agent/pkg/rshell/interp
```

For the optional development CLI, run from an Agent checkout:

```bash
bazel run //pkg/rshell/cmd/rshell -- --allowed-commands rshell:echo -c 'echo hello'
```

## Quick start

A minimal embedded runner (imports omitted):

```go
func runScript(ctx context.Context) error {
	program, err := interp.ParseScript(`echo "hello from rshell"`, "")
	if err != nil {
		return err
	}

	runner, err := interp.New(
		interp.StdIO(nil, os.Stdout, os.Stderr),
		interp.AllowedCommands([]string{"rshell:echo"}),
		interp.MaxExecutionTime(5*time.Second),
	)
	if err != nil {
		return err
	}
	defer runner.Close()

	return runner.Run(ctx, program)
}
```

See the [`interp` package API](interp/api.go) for runner options and lifecycle details.

The same command through the development CLI:

```bash
rshell --allowed-commands rshell:echo --timeout 5s -c 'echo "hello from rshell"'
```

## Restricted usermod POC (Linux)

The only supported mutation is `sudo usermod -aG docker dd-agent` (also
`--append --groups docker dd-agent`). It requires remediation mode,
`rshell:usermod` in both command and elevation grants, and a writable
AllowedPaths root covering `/etc` (normally `/etc:rw`). Existing signed helper
policy, elevation, Landlock and seccomp checks are unchanged. There is no
external command or trusted-path bypass. Docker membership grants substantial,
usually root-equivalent access; authorize it deliberately.

The builtin validates the local passwd record, preserves existing memberships,
and updates group and an existing matching gshadow record **in place**, gshadow
first. Missing gshadow is supported; a malformed existing database is not.
Already-present membership is a no-op, and a rerun repairs membership divergence.
Only regular, single-linked, effective-user-owned files in a trusted directory
are accepted; production elevation therefore requires root-owned account files.
File inodes, ownership and mode are retained. Reads are limited to 1 MiB per file
and 64 KiB per record; unsupported layouts/control bytes are refused.

**This is a POC, not a crash-atomic account editor.** It serializes rshell runners
and takes the persistent `.pwd.lock` POSIX lock used by `lckpwdf`. It refuses
existing passwd/group/gshadow PID locks but does not publish them. This does not
serialize tools using only PID/link locks, or writers ignoring account locks:
run only while other account editors are idle. Identity and content are checked
before writes, but cannot eliminate a privileged concurrent writer's final race.
Synchronous regular-file I/O is intended for local filesystems; cancellation is
checked between chunks, not a hard interrupt of blocked kernel I/O.

Before any database write, complete original contents are saved and synced to
exclusive mode-0600 `/etc/{group,gshadow}.rshell-usermod-<random>` recovery copies.
These sensitive copies are retained on success as well as failure and require
operator cleanup. Failed writes can leave a partial file or partial two-file
update; errors identify the affected file and recovery copy. Do not blindly
restore a copy over later account edits. Original files are never truncated
before validation, and no automatic rollback overwrites concurrent state.
No ACL/SELinux relabeling, NSS/cache refresh, general account management or
production crash-recovery guarantee is supplied. A subsequent
`sudo systemctl restart datadog-agent.service` requires its own existing grant;
file-level success is not proof that a running Agent has refreshed its groups.

## Check a script without executing it

For checks against the **local execution host**, call `runner.Check(ctx, script)`
on a runner configured with the same options you would use for execution.
Integrations that decode a protobuf request can pass its script and effective
policies through the existing runner options. For grants intended for another
host, use `CheckRemote` below: constructing a runner opens local sandbox roots.

```go
runner, err := interp.New(
	interp.AllowedCommands([]string{"rshell:cat", "rshell:grep"}),
	interp.AllowedPaths([]string{"/var/log:ro"}),
)
if err != nil {
	return err
}
defer runner.Close()

report, err := runner.Check(ctx, `cat /var/log/app.log | grep ERROR`)
if err != nil {
	return err // cancellation, timeout, or invalid runner
}
// report.Allowed: all command sites passed the static authorization check.
// report.Commands: per-command allowed/status, source line/column, and issues.
// report.Issues: script-wide parse errors or unsupported shell features.
// report.Warnings: configuration warnings, including skipped AllowedPaths.
```

The JSON-compatible report distinguishes `allowed`, `denied`, and
`indeterminate`. Both the report and each command have an `Allowed` boolean,
which is true only for `allowed`. Issues have stable codes such as
`command_not_allowed`, `unknown_command`, `path_not_allowed`,
`remediation_required`, and `requires_execution`; path issues include the
requested path. A denial takes precedence over an indeterminate check.

Checking uses the shell parser, builtin flag parser, current runner environment
and directory, and the configured command, path, mode, elevation, and systemd
policies. It never executes commands or substitutions, consumes stdin, writes
redirects, or calls elevation/systemd backends. It may inspect sandboxed
filesystem metadata. The runner's state and output streams are unchanged.

This is a conservative authorization preview. Every syntactic branch is checked,
even one that might not run, and loops are inspected once. Simple assignments
and environment values are resolved. Globs, command substitutions, paths after
`cd`, and operations whose operands depend on file contents can be
`indeterminate`; see the [coverage details](SHELL_FEATURES.md#library-policy-checks).
An allowed report does not promise an exit code of zero, file existence, valid
embedded programs, sufficient OS privileges, or termination. Always execute
through `Run`, which enforces policy again against the state at execution time.

### Preview authorization for a remote host

```go
func CheckRemote(ctx context.Context, script string, policy interp.RemotePolicy) (*interp.CheckResult, error)
```

Call `interp.CheckRemote` after your application authenticates the caller,
resolves the target, authorizes persisted policies, and computes effective
grants. It shares the local checker's parsing, syntax and flag validation,
command traversal, policies, limits, and complete `CheckResult` envelope.
It does not construct a runner, read the embedding application's filesystem
or environment, look up its working directory, consume streams, or invoke
systemd/elevation backends. Remote grant roots need not exist locally.

```go
report, err := interp.CheckRemote(ctx, `echo checking; cat "$LOG"`, interp.RemotePolicy{
	AllowedCommands: []string{"rshell:echo", "rshell:cat"},
	AllowedPaths:    []string{"/var/log:ro"},
	Mode:            interp.ModeReadOnly,
	Env:             []string{"LOG=/var/log/app.log"},
	Dir:             "/var/log", // optional remote cwd; never inferred locally
	Timeout:         5 * time.Second,
})
if err != nil {
	return err // invalid configuration, cancellation, or timeout
}
// echo: allowed. cat: indeterminate/requires_execution, with Path=/var/log/app.log.
// Overall: Status=indeterminate, Allowed=false. Nothing executes.
```

`RemotePolicy` fields:

| Field | Meaning / default |
|---|---|
| `AllowedCommands []string` | Exact `rshell:<command>` grants; empty denies all commands |
| `AllowedPaths []string` | Absolute remote roots with optional `:ro` (default) or `:rw`; empty denies filesystem access |
| `Mode interp.Mode` | Empty or `ModeReadOnly` blocks remediation; `ModeRemediation` still requires the relevant grants |
| `AllowedSystemServices []interp.SystemServiceControlGrant` | Exact `Service` names and `Actions`; empty denies all service actions |
| `ElevatableCommands []string` | Additional `rshell:<command>` grants for the `sudo` marker; no callback; command grants are still required |
| `Env []string` | Explicit `KEY=value` pairs; empty by default, plus normal shell defaults |
| `Dir string` | Optional absolute remote cwd; without it, relative paths and `$PWD` are indeterminate |
| `Timeout time.Duration` | Fresh deadline per call; zero defaults to five seconds, negative is invalid; an earlier context deadline wins |

Malformed configuration is an error. Path grants reserve colons for one terminal
`:ro`/`:rw` suffix and Windows volume prefixes. Matching uses execution's lexical
containment and most-specific access-mode rules; read-only aliases cannot widen
writes. A terminal `:ro`/`:rw` is always an access mode, so a directory whose
real name ends in one cannot be granted. `$ALLOWED_PATHS` is indeterminate when grants are configured,
because the target determines which roots actually open. Use the same rshell
version and platform conventions on the checking service and target; this API
does not translate Windows paths or builtin availability for a different OS.

Known missing grants produce `denied`. A lexically permitted file operation
produces `indeterminate`/`requires_execution`, because remote root existence,
symlink containment, file types, hard-link restrictions, and OS access still need
checking. There are no local "missing root" warnings. A denial takes precedence
over uncertainty. This is an **authorization preview, not an execution-success
guarantee**: actual execution must reauthorize against the target's current
policies and filesystem using the normal runner and sandbox.

## Security model

Policy is layered and default-deny:

| Surface | Default | Explicit opt-in |
|---|---|---|
| Commands | Denied | `AllowedCommands` with namespaced entries such as `rshell:cat` |
| Filesystem | Denied | `AllowedPaths` roots, optionally suffixed with `:ro` or `:rw` |
| Environment | Empty; the host environment is not inherited | `Env` |
| Writes and remediation commands | Disabled | `WithMode(ModeRemediation)` plus a matching `:rw` path or capability grant |
| Systemd | All units and actions denied | Exact unit/action grants through `AllowedSystemServices`; `systemctl` also requires remediation mode |

A terminal `:ro` or `:rw` on an `AllowedPaths` entry is always the access mode,
never part of the directory name, on every platform: `/srv/app:rw` always means
`/srv/app`, read-write. A directory whose real name ends in `:ro` or `:rw`
therefore cannot be allowed. Suffix parsing never consults the filesystem, so
files created by a script cannot change which roots a later runner opens or
their modes. If an entry's full text, suffix included, names an existing path on
Linux or macOS, the runner warns:

```
AllowedPaths: existing path "/srv/app:rw" is not granted; the ":rw" suffix is read as the access mode for "/srv/app" (paths ending in :ro or :rw cannot be allowed)
```

The warning is informational and does not fail runner construction, so a
planted file cannot prevent later runs. The privileged helper's Landlock policy
applies the same rule.

The Linux Private Action Runner integration adds a separate production boundary:
the socket-facing privileged helper verifies the signed task, then dispatches it
to a fresh one-shot worker. That worker derives Landlock rules from the verified
effective path, command, and system-service policies and installs the reviewed
seccomp denylist before executing the script. The signed action selects read-only
or remediation mode; either action may selectively elevate explicitly authorized
commands, while read-only actions receive no Landlock write rights. See [Privileged helper](docs/PRIVILEGED_HELPER.md)
for the lifecycle, kernel requirements, fixed builtin path grants, and syscall policy.

Only registered rshell builtins are executable through the public API; host binaries and unknown commands are rejected. Read-only mode is the default; remediation mode enables only the separately authorized write and host-remediation surfaces.

Sed selects the longest regex match at the leftmost position, including for in-place edits. Remediation-mode `sed -i` uses bounded, non-atomic writes with best-effort restoration. It rejects known oversized input before reading and caps each input/output buffer's capacity at 256 MiB. It reserves time within the write budget to resolve an abandoned writer; if the writer remains active, it reports an unknown outcome and skips restoration rather than racing it. Partial changes can remain; see the [feature reference](SHELL_FEATURES.md) for timeout and recovery limits.

For simple commands, rshell expands only enough words to identify the command, then applies command, elevation, and mode policy before expanding the remaining arguments, inline assignments, or redirects. A rejected command therefore cannot trigger command substitutions or redirect side effects through its unused arguments. Once a command is authorized, redirects retain normal shell semantics: they are established before execution and remain effective even if the command later exits nonzero. Because an input redirect (`< file`) reads a file without invoking a command, it is authorized as an implicit `cat file`: it is refused unless `rshell:cat` is allowed (the platform's null device, `/dev/null` on Unix or `NUL` on Windows, is exempt), so allowing a stdin filter such as `tr` does not by itself grant file reads.

Script text is bounded before and during parsing: at most 5 MiB of source; at most 2048 parser call frames, measured each time the parser reads up to 1 KiB of input (roughly 260 levels of nested command substitutions, 340 levels of nested subshells, brace groups or `if`/`while`/`for`/`case` compounds, and 80 levels of nested arithmetic parentheses or array indexes; nesting within the last 1 KiB read is not yet counted, so the exact level varies); and a parsed AST nesting depth of at most 5000, which also bounds long pipelines and logical lists. AST validation enforces the AST limit on ASTs that did not come from `ParseScript`. Together they keep a deeply nested but sub-5-MiB script from overflowing the parser's or interpreter's recursion and crashing the embedding process.

Commands run by `find -exec`, `find -execdir`, and `xargs` may themselves run commands, up to 16 levels deep (`interp.MaxNestedCommandDepth`). A command past that depth is refused instead of running (with `nested command depth exceeds maximum of 16` unless an earlier command or mode check refuses it first), and the builtin that tried to run it reports the failure as it would any other refused command.

Shell expansion is bounded independently of the execution timeout: a command may receive at most 16,384 expanded arguments totaling 10 MiB, a word is rejected before brace expansion when its `{` nesting depth beyond the first level times its size (literal bytes plus other parts) exceeds 1,048,576, or when the brace expressions on one alternative's path times that alternative's parts exceeds 1,048,576, or when that product, plus the expanded size of its largest alternative, all times the number of words brace expansion would build (counted up to 16,385), exceeds 33,554,432, and one `Run` may produce at most 64 MiB of expanded argument, assignment, redirect, and heredoc text across all loops, subshells, and pipeline stages. The argument cap is enforced before an unquoted variable or command substitution is field-split, not after the fields are built. Individual variable values remain capped at 1 MiB and heredocs at 10 MiB. The variables a script holds at once are capped at 1 MiB of values plus 1 MiB of names and fixed per-variable overhead (about 16k variables), shared by every concurrently running subshell and pipeline stage; a subshell that overrides or clears an inherited variable is still charged for the copy its parent holds.

Redirect targets undergo shell expansion and must resolve to exactly one field; ambiguous targets fail before the file is opened. Quoting preserves literal spaces and wildcard characters.

On Linux, `ss` treats absent IPv6 socket tables as empty, including for `-6`; other read errors still fail the command.

Some inspection builtins read fixed kernel interfaces outside `AllowedPaths`, and trusted systemd target paths intentionally bypass the filesystem sandbox. Their platform limits, data exposure, and authorization rules are documented in the [feature reference](SHELL_FEATURES.md).

## Features and platforms

Allow `rshell:help`, then run `help` to distinguish commands available now, allowlisted commands that require remediation mode, and commands disabled by policy; it also always shows an `Elevatable commands` section listing commands that may be prefixed with `sudo`, or an explicit notice when none qualify. Use `help <command>` for command-specific details. See [SHELL_FEATURES.md](SHELL_FEATURES.md) for the complete supported and blocked feature matrix.

The interpreter supports Linux, macOS, and Windows. Some host-inspection builtins are platform-specific; the feature reference calls those out individually.

## Development

See [CONTRIBUTING.md](CONTRIBUTING.md) for setup, testing, and pull request guidance. Security-sensitive builtin implementation rules live in [docs/RULES.md](docs/RULES.md).

## License

[Apache License 2.0](LICENSE)
