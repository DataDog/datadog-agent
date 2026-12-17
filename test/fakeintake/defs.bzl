"""A filegroup meant to provide identical files on any platform, as CI publishes the image from Linux.

It only resets the settings known to change the output, so add any missing ones.
"""

load("@with_cfg.bzl", "with_cfg")

config_neutral_filegroup, _ = (
    with_cfg(native.filegroup)
        .set("collect_code_coverage", False)  # neutralize `common:e2e-coverage --collect_code_coverage`
        .set("strip", "never")  # neutralize `common:macos --strip=always`
        .set(Label("@rules_go//go/config:race"), False)  # neutralize `common:gorace --@rules_go//go/config:race`
        .set(Label("@rules_go//go/toolchain:sdk_name"), "")  # neutralize `sdk_name=go_civisibility_sdk`
        .build()
)
