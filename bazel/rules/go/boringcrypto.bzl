"""BoringCrypto configuration-transition wrapper for Go packaging targets."""

load("@rules_pkg//pkg:install.bzl", "pkg_install")
load("@with_cfg.bzl", "with_cfg")

boringcrypto_pkg_install, _boringcrypto_pkg_install_internal = with_cfg(
    pkg_install,
    executable = True,
).set(
    Label("@rules_go//go/toolchain:sdk_name"),
    "boringcrypto",
).build()
