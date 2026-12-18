"""BoringCrypto configuration-transition wrappers for packaging and image targets."""

load("@rules_img//img:image.bzl", "image_manifest")
load("@rules_pkg//pkg:install.bzl", "pkg_install")
load("@with_cfg.bzl", "with_cfg")

boringcrypto_pkg_install, _boringcrypto_pkg_install_internal = with_cfg(
    pkg_install,
    executable = True,
).set(
    Label("@rules_go//go/toolchain:sdk_name"),
    "boringcrypto",
).build()

boringcrypto_image_manifest, _boringcrypto_image_manifest_internal = with_cfg(
    image_manifest,
).set(
    Label("@rules_go//go/toolchain:sdk_name"),
    "boringcrypto",
).build()
