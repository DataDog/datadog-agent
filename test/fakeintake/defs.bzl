load("@with_cfg.bzl", "with_cfg")

stripped_filegroup, _stripped_filegroup = with_cfg(native.filegroup).set("strip", "always").build()
