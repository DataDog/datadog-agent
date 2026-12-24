# generatedsettings (committed snapshot)

<!-- agent-version:start -->
This snapshot was last regenerated from the config schema of Agent `7.88.0-rc.1`.
<!-- agent-version:end -->

This directory is a committed snapshot of the Go module
`github.com/DataDog/datadog-agent/pkg/config/setup/generatedsettings`. That
module registers every Agent setting declared in the config schema
(`pkg/config/schema/yaml/`).

This is used by outside repository relying on the Agent.

## Do not edit or refresh this snapshot

**Do not edit these files by hand, and do not commit a refreshed snapshot in
your PRs.** Release automation regenerates this directory for every RC and final
Agent version, before the version is tagged: the agentrelease worker dispatches
the `update-generatedsettings` workflow on the version's release branch
(`7.X.x`), which runs `dda inv release.update-generatedsettings`, and commits
the resulting snapshot to the version's release.json PR. Every module tag
therefore ships a snapshot that matches the schema of its Agent version, and the
block at the top of this README names that version.

In-repo builds never use this snapshot. `go.work`, every in-repo `replace`
directive, and Bazel point to `../generatedsettings_local`, which is regenerated
from the schema on every build. As a result, a schema change takes effect in the
repository right away. This snapshot exists only for external consumers of
`pkg/config/setup`, such as the OTel Collector. They download it at a released
tag and have no codegen step.

To change a setting, edit the schema (see
`doc/impl/framework/config/setting.md`). The snapshot picks up the change in the
next RC cut from a release branch that contains it.
