"""Shared ELF dynamic-metadata constraints for Linux system-probe binaries.

Consumed by both //cmd/system-probe:system_probe_elf_test and the packaging
validation gate //packages/agent/product:system_probe_binary so the two cannot
drift apart.
"""

# Matches the Linux glibc toolchain floors (2.17 on x86_64/armv7, 2.23 on arm64;
# see bazel/toolchains/glibc_static/BUILD.bazel).
SYSTEM_PROBE_MAX_GLIBC = select({
    "@platforms//cpu:arm64": "2.23",
    "//conditions:default": "2.17",
})

# embedded/lib is owned by dd-agent while system-probe runs as root, so
# non-FIPS builds must not carry DT_RPATH/DT_RUNPATH. FIPS builds keep it
# to dlopen the embedded OpenSSL.
SYSTEM_PROBE_FORBID_RPATH = select({
    "//packages/agent:linux_fips": False,
    "//conditions:default": True,
})
