# Generate Kubernetes private actions

Run the generator from the repository root to generate typed Kubernetes handlers and entrypoints using the repository's pinned SDK sources.

```sh
bazel run //tools/privateactionrunner/kubernetes-generator
bazel run //tools/privateactionrunner/kubernetes-generator -- --bundle=core
bazel run //tools/privateactionrunner/kubernetes-generator -- --check
```

Edit <<<repo("tools/privateactionrunner/kubernetes-generator/config.yaml", "`config.yaml`")>>> to select resources and API versions. Edit the <<<repo("tools/privateactionrunner/kubernetes-generator/templates", "generator templates")>>> to change generated handlers. Generated files include the command to regenerate them.

The generator shortens long resource names in filenames with `hpa`, `vap`, and `webhook` to fit the Windows checkout path limit. Public action names keep their full resource names. The generator registers handwritten `New…Handler` constructors alongside generated actions.

The generator replaces and removes `*.gen.go` files only in selected bundles. Use `--check` to report stale files without modifying them, or `--out=/tmp/kubernetes-actions` to inspect output separately.
