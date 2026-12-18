"""Aspects that record the package_metadata and license() declarations behind each target.

Run them from the command line on the inventory roots, in this order:

    bazel build <roots> \\
        --aspects=//compliance/license_inventory:declared.bzl%gather_declarations,//compliance/license_inventory:declared.bzl%write_declarations \\
        --output_groups=declared_licenses

gather_declarations walks the same edges as license_csv's gather_metadata_info (see
//compliance:license_csv.bzl), using supply_chain_tools' traversal. The aspect sees
the package_metadata attribute that cquery --noimplicit_deps leaves out, and resolves
it in the configuration that is built, so it is authoritative where a query is not.

write_declarations runs only on the roots. It writes <root>.declared_licenses.json:

    {
      "root": "@@//packages/agent:everything",
      "targets": {"@@+_repo_rules+zstd//:zstd": ["bazel-out/.../package_metadata.package-metadata.json"]},
      "kinds": {"bazel-out/.../package_metadata.package-metadata.json": "package_metadata"}
    }

Paths are relative to the execution root. A kind is "package_metadata" for a
PackageMetadataInfo file, otherwise the kind of a PackageAttributeInfo. The output
group also holds those files and the license texts they name, so they are built.
"""

load("@package_metadata//:defs.bzl", "PackageAttributeInfo", "PackageMetadataInfo")
load("@supply_chain_tools//gather_metadata:core.bzl", "gather_metadata_info_common", "should_traverse")

PACKAGE_METADATA_KIND = "package_metadata"

DeclaredLicensesInfo = provider(
    doc = "The targets below a root that have package_metadata, as supply_chain_tools' TargetWithMetadataInfo.",
    fields = {
        "transitive": "depset of TargetWithMetadataInfo",
        "top_level_target": "Label of the target the aspect ran on",
    },
)

_NULL_INFO = DeclaredLicensesInfo(transitive = depset(), top_level_target = None)

def _gather_declarations_impl(target, ctx):
    return gather_metadata_info_common(
        target,
        ctx,
        want_providers = [PackageAttributeInfo, PackageMetadataInfo],
        provider_factory = DeclaredLicensesInfo,
        null_provider_instance = _NULL_INFO,
        filter_func = should_traverse,
    )

gather_declarations = aspect(
    doc = "Collects the package_metadata of a target and everything it depends on.",
    implementation = _gather_declarations_impl,
    attr_aspects = ["*"],
    provides = [DeclaredLicensesInfo],
    apply_to_generating_rules = True,
)

def _write_declarations_impl(target, ctx):
    info = target[DeclaredLicensesInfo]
    targets = {}
    kinds = {}
    files = []
    for twmi in info.transitive.to_list():
        paths = targets.setdefault(str(twmi.target), [])
        for provider in twmi.metadata.to_list():
            if hasattr(provider, "metadata"):
                f, kind = provider.metadata, PACKAGE_METADATA_KIND
            else:
                f, kind = provider.attributes, provider.kind
            if f.path not in paths:
                paths.append(f.path)
            kinds[f.path] = kind
            files.append(provider.files)

    out = ctx.actions.declare_file(target.label.name + ".declared_licenses.json")
    ctx.actions.write(out, json.encode_indent({
        "kinds": kinds,
        "root": str(target.label),
        "targets": targets,
    }, indent = " "))
    return [OutputGroupInfo(declared_licenses = depset([out], transitive = files))]

write_declarations = aspect(
    doc = "Writes the declarations gather_declarations found below a root. Does not propagate.",
    implementation = _write_declarations_impl,
    required_aspect_providers = [DeclaredLicensesInfo],
)
