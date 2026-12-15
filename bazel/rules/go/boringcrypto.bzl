"""BoringCrypto configuration-transition wrappers for Go packaging and test targets."""

load("@rules_pkg//pkg:install.bzl", "pkg_install")
load("@with_cfg.bzl", "with_cfg")
load("//bazel/rules/check_for_symbols:check_for_symbols.bzl", "check_for_symbols_test")

boringcrypto_pkg_install, _boringcrypto_pkg_install_internal = with_cfg(
    pkg_install,
    executable = True,
).set(
    Label("@rules_go//go/toolchain:sdk_name"),
    "boringcrypto",
).build()

boringcrypto_check_for_symbols_test, _boringcrypto_check_for_symbols_test_internal = with_cfg(
    check_for_symbols_test,
).set(
    Label("@rules_go//go/toolchain:sdk_name"),
    "boringcrypto",
).build()
