"""Datadog Agent wrapper around rules_go go_binary.

Injects standard version x_defs and linker flags into every agent binary so
callers don't have to repeat them.  The x_defs at binary level
override the placeholder values set in //pkg/version:version (x_defs there
default to "0.0.0-dev").

Version string strategy:
- Build default version based on release.json values
- The agent_version parameter, when passed, overrides both AgentVersion and AgentVersionURLSafe
  so the two stay in sync. Used by callers that compute their own version outside of
  PACKAGE_VERSION, e.g. host-profiler's nightly/dev-branch build.

x_defs values may reference any of the common variables Python-style format
placeholders, e.g. {"some/pkg.appVersion": "{agent_version}"}.

The Go run directory (pkg/util/defaultpaths.runPath) is not set here: it is
binary-specific, so callers that need it pass their own x_defs.

Commit and FullCommit come from CI_COMMIT_SHA in package builds only (see
compute_version_variables); elsewhere the //pkg/version placeholders remain.
AgentPackageVersion and, on Linux, defaultpaths.defaultInstallPath follow
//:install_dir, as invoke's --install-path does.
"""

load("@rules_go//go:def.bzl", "go_binary")
load("@with_cfg.bzl", "with_cfg")
load("//bazel/rules/variables:variables.bzl", "compute_version_variables", "standard_to_url_safe")
load(
    "//tasks:build_tags.bzl",
    "AIX_EXCLUDED_TAGS",
    "COMMON_TAGS",
    "DARWIN_EXCLUDED_TAGS",
    "FIPS_TAGS",
    "LINUX_ONLY_TAGS",
    "WINDOWS_EXCLUDED_TAGS",
)

_REPO = "github.com/DataDog/datadog-agent"
_VERSION_PKG = _REPO + "/pkg/version"
_DEFAULTPATHS_PKG = _REPO + "/pkg/util/defaultpaths"

# Linux FIPS flavors disable X25519 and X25519MLKEM768 (Microsoft Go's ms_tlsx25519 setting): Go computes the X25519
# half of X25519MLKEM768 outside the OpenSSL FIPS provider, which only allows X25519 inside its own hybrid. They offer
# the NIST-curve hybrids (SecP384r1MLKEM1024, SecP256r1MLKEM768) and P-curves instead, which the FIPS provider computes.
# Keep in sync with LINUX_FIPS_GODEBUG_DEFAULT in tasks/libs/common/go.py.
_LINUX_FIPS_X_DEFS = {"runtime.godebugDefault": "ms_tlsx25519=0"}

# Windows FIPS flavors keep post-quantum key exchange disabled. Their FIPS module is CNG, and no FIPS-validated CNG
# release includes ML-KEM yet. On Windows versions whose CNG lacks ML-KEM, Microsoft Go still offers the hybrids and
# computes ML-KEM itself. Keep in sync with WINDOWS_FIPS_GODEBUG_DEFAULT in tasks/libs/common/go.py.
_WINDOWS_FIPS_X_DEFS = {"runtime.godebugDefault": "tlsmlkem=0"}

def dd_agent_go_binary(
        name,
        gotags = None,
        agent_version = None,
        x_defs = None,
        disable_inlining = False,
        **kwargs):
    """Wrapper around go_binary that injects Datadog Agent version x_defs.

    Accepts all go_binary attributes.  x_defs are merged with
    the version definitions; caller-supplied values take precedence over the
    defaults provided here.

    Defaults applied automatically (override by passing the attribute explicitly):
      cgo: True on Windows (required to link .syso resource files), False elsewhere.

    Args:
      name: target name
      gotags: Base set of gotags for this binary. COMMON tags are added, and
              per-platform adjustments are made.
      agent_version: overrides pkg/version.AgentVersion and AgentVersionURLSafe (URL-safe
                     encoded) instead of deriving them from PACKAGE_VERSION/release.json.
      x_defs: Additional x_defs. The values undergo variable expansion.
      disable_inlining: If True, compile the binary and all of its transitive Go
                        dependencies (including stdlib) with `-l` (`-gcflags=all=-l`)
                        to reduce binary size.
      **kwargs: arguments to be forwarded to go_binary.
    """
    common = compute_version_variables()
    if agent_version:
        agent_version_url_safe = standard_to_url_safe(agent_version)
    else:
        agent_version = common["agent_version"]
        agent_version_url_safe = common["agent_version_url_safe"]

    subs = dict(common)
    subs["agent_version"] = agent_version
    subs["agent_version_url_safe"] = agent_version_url_safe

    all_x_defs = {
        _VERSION_PKG + ".AgentPackageVersion": "$(AGENT_PACKAGE_VERSION)",
        _VERSION_PKG + ".AgentPayloadVersion": common["agent_payload_version"],
        _VERSION_PKG + ".AgentVersion": agent_version,
        _VERSION_PKG + ".AgentVersionURLSafe": agent_version_url_safe,
    }
    if common["full_commit"]:
        all_x_defs[_VERSION_PKG + ".Commit"] = common["commit"]
        all_x_defs[_VERSION_PKG + ".FullCommit"] = common["full_commit"]
    all_x_defs.update({k: v.format(**subs) for k, v in (x_defs or {}).items()})
    linux_x_defs = {_DEFAULTPATHS_PKG + ".defaultInstallPath": "$(INSTALL_DIR)"} | all_x_defs

    # cgo must be enabled on Windows to link the .syso resource file produced by win_resource().
    # Callers that need additional conditions should pass an explicit cgo = select({...}) which replaces this default.
    if "cgo" not in kwargs:
        kwargs["cgo"] = select({
            "@platforms//os:windows": True,
            "//conditions:default": False,
        })

    gotags = gotags or set()
    kwargs["gotags"] = select({
        # Python isn't supported by the Bazel AIX build yet.
        "@platforms//os:aix": sorted((COMMON_TAGS | gotags) - LINUX_ONLY_TAGS - AIX_EXCLUDED_TAGS - set(["python"])),
        "@platforms//os:macos": sorted((COMMON_TAGS | gotags) - LINUX_ONLY_TAGS - DARWIN_EXCLUDED_TAGS),
        "//packages/agent:linux_fips": sorted(COMMON_TAGS | gotags | FIPS_TAGS),
        "//packages/agent:windows_x86_64_fips": sorted((COMMON_TAGS | gotags | FIPS_TAGS) - LINUX_ONLY_TAGS - WINDOWS_EXCLUDED_TAGS),
        "//:windows_x86_64": sorted((COMMON_TAGS | gotags) - LINUX_ONLY_TAGS - WINDOWS_EXCLUDED_TAGS),
        "//conditions:default": sorted(COMMON_TAGS | gotags),
    }) + select({
        "//bazel/rules/go:e2e_coverage_enabled": ["e2ecoverage"],
        "//conditions:default": [],
    })

    binary_rule = _no_inline_go_binary if disable_inlining else go_binary
    binary_rule(
        name = name,
        gc_linkopts = kwargs.pop("gc_linkopts", []) + select({
            # Set at link time, unlike the rpaths that packaging rewrites with patchelf: a pure-Go binary, from Go's
            # internal linker, has no rpath, so adding one grows .dynamic, which patchelf 0.18.0 then moves into the
            # read-only text segment, making ld.so segfault at startup on writing DT_DEBUG there: NixOS/patchelf#146,
            # #152, #446 and #674, partly addressed by 0.19.3's #672 and the still unmerged #623.
            "//packages/agent:linux_fips": ["-r", "$(EMBEDDED_LIB_DIRS)"],  # where msgo dlopens OpenSSL from
            "//conditions:default": [],
        }) + select({
            "@platforms//os:aix": ["-w"],
            "//conditions:default": [],
        }),
        toolchains = kwargs.pop("toolchains", []) + [
            "//:install_dir",
            "//bazel/rules/variables",
        ],
        x_defs = select({
            "//packages/agent:linux_fips": linux_x_defs | _LINUX_FIPS_X_DEFS,
            "//packages/agent:windows_x86_64_fips": all_x_defs | _WINDOWS_FIPS_X_DEFS,
            "@platforms//os:linux": linux_x_defs,
            "//conditions:default": all_x_defs,
        }),
        **kwargs
    )

# Bazel's default --strip=sometimes strips rules_go binaries in fastbuild mode.
# We have cases (like fixture binaries for tests) that rely on having
# unconditionally unstripped binaries. This creates a target with a transition
# that enforces that.
unstripped_go_binary, _unstripped_go_binary_internal = with_cfg(
    go_binary,
).set(
    "strip",
    "never",
).build()

_no_inline_go_binary, _ = with_cfg(
    go_binary,
).extend(
    Label("@rules_go//go/config:gc_goopts"),
    ["-l"],
).build()
