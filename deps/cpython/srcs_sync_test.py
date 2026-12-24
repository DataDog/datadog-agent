"""Tests for deps/cpython/srcs_sync.py and live sync verification against @cpython."""

from __future__ import annotations

import contextlib
import io
import os
import shutil
import stat
import tempfile
import unittest
from pathlib import Path

from python.runfiles import runfiles

from deps.cpython import srcs_sync


def _run_main(cpython_root: Path, srcs_bzl: Path, windows_bzl: Path, cpython_build: Path) -> tuple[int, str]:
    buf = io.StringIO()
    with contextlib.redirect_stderr(buf):
        rc = srcs_sync.main(
            [
                "--cpython-root",
                str(cpython_root),
                "--srcs-bzl",
                str(srcs_bzl),
                "--windows-bzl",
                str(windows_bzl),
                "--cpython-build",
                str(cpython_build),
            ]
        )
    return rc, buf.getvalue()


def _live_paths() -> tuple[Path, Path, Path, Path]:
    r = runfiles.Create()
    assert r is not None, "Bazel runfiles library unavailable"

    def _rloc(env_var: str) -> Path:
        resolved = r.Rlocation(os.environ[env_var])
        assert resolved is not None, f"failed to resolve runfile for {env_var}"
        return Path(resolved)

    return _rloc("CPYTHON_MAKEFILE").parent, _rloc("SRCS_BZL"), _rloc("WINDOWS_BZL"), _rloc("CPYTHON_BUILD")


class _MutatedLiveCopy:
    """Copy-on-write symlink overlay of the pinned @cpython tree and Bazel files for negative controls."""

    def __init__(self, tmp: Path) -> None:
        live_cpython, live_srcs, live_win, live_build = _live_paths()
        self.cpython = tmp / "cpython"
        self.cpython.mkdir()
        for child in live_cpython.iterdir():
            (self.cpython / child.name).symlink_to(child)
        self.srcs_bzl = tmp / "srcs.bzl"
        self.windows_bzl = tmp / "windows.bzl"
        self.cpython_build = tmp / "cpython.BUILD.bazel"
        shutil.copyfile(live_srcs, self.srcs_bzl)
        shutil.copyfile(live_win, self.windows_bzl)
        shutil.copyfile(live_build, self.cpython_build)

    def _materialize_parent(self, rel: str) -> Path:
        """Replace symlinked ancestor directories with real directories containing symlinks to siblings."""
        cur = self.cpython
        parts = Path(rel).parts
        for part in parts[:-1]:
            nxt = cur / part
            if nxt.is_symlink():
                target = nxt.resolve()
                nxt.unlink()
                nxt.mkdir()
                for child in target.iterdir():
                    (nxt / child.name).symlink_to(child)
            elif not nxt.exists():
                nxt.mkdir()
            cur = nxt
        return cur / parts[-1]

    def write_cpython(self, rel: str, text: str) -> Path:
        dst = self._materialize_parent(rel)
        if dst.is_symlink() or dst.exists():
            dst.unlink()
        dst.write_text(text, encoding="utf-8")
        return dst

    def edit_cpython(self, rel: str, old: str, new: str) -> Path:
        dst = self._materialize_parent(rel)
        content = dst.read_text(encoding="utf-8")
        assert old in content, f"{old!r} not found in {rel}"
        return self.write_cpython(rel, content.replace(old, new, 1))

    def remove_cpython(self, rel: str) -> None:
        dst = self._materialize_parent(rel)
        dst.unlink()

    def run(self) -> tuple[int, str]:
        return _run_main(self.cpython, self.srcs_bzl, self.windows_bzl, self.cpython_build)


class SrcsSyncTest(unittest.TestCase):
    """Live verification plus planted negative controls exercising srcs_sync.main()."""

    def _clone(self) -> _MutatedLiveCopy:
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        return _MutatedLiveCopy(Path(tmp.name))

    def test_live_cpython_sources_in_sync(self) -> None:
        rc, stderr = _run_main(*_live_paths())
        self.assertEqual(rc, 0, stderr)
        self.assertEqual(stderr, "")

    def test_windows_missing_source_in_pythoncore_rejected(self) -> None:
        fx = self._clone()
        fx.write_cpython("PC/new_core.c", "")
        fx.edit_cpython(
            "PCbuild/pythoncore.vcxproj",
            r'<ClCompile Include="..\PC\config.c" />',
            r'<ClCompile Include="..\PC\config.c" />' + "\n" + r'    <ClCompile Include="..\PC\new_core.c" />',
        )
        rc, stderr = fx.run()
        self.assertEqual(rc, 1)
        self.assertIn("[windows: pythoncore (ClCompile)]", stderr)
        self.assertIn("PC/new_core.c", stderr)

    def test_windows_stale_source_in_shared_module_rejected(self) -> None:
        fx = self._clone()
        fx.write_cpython("Modules/_bz2_stale.c", "")
        fx.windows_bzl.write_text(
            fx.windows_bzl.read_text(encoding="utf-8").replace(
                '"Modules/_bz2module.c"', '"Modules/_bz2module.c", "Modules/_bz2_stale.c"', 1
            ),
            encoding="utf-8",
        )
        rc, stderr = fx.run()
        self.assertEqual(rc, 1)
        self.assertIn("[windows: _bz2 (ClCompile)]", stderr)
        self.assertIn("Modules/_bz2_stale.c", stderr)

    def test_windows_resource_compile_mismatch_rejected(self) -> None:
        fx = self._clone()
        fx.write_cpython("PC/new_exe.rc", "")
        fx.edit_cpython("PCbuild/python.vcxproj", r"..\PC\python_exe.rc", r"..\PC\new_exe.rc")
        rc, stderr = fx.run()
        self.assertEqual(rc, 1)
        self.assertIn("[windows: python (ResourceCompile)]", stderr)
        self.assertIn("PC/new_exe.rc", stderr)

    def test_windows_unhandled_new_vcxproj_and_stale_allowlist_rejected(self) -> None:
        fx = self._clone()
        fx.write_cpython(
            "PCbuild/_newmod.vcxproj",
            '<Project xmlns="http://schemas.microsoft.com/developer/msbuild/2003"></Project>',
        )
        fx.remove_cpython("PCbuild/_tkinter.vcxproj")
        rc, stderr = fx.run()
        self.assertEqual(rc, 1)
        self.assertIn("PCbuild/_newmod.vcxproj", stderr)
        self.assertIn("stale allowlist entries", stderr)
        self.assertIn("_tkinter", stderr)

    def test_windows_exact_external_macro_allowlist_rejected_on_add_and_remove(self) -> None:
        fx = self._clone()
        fx.edit_cpython(
            "PCbuild/_bz2.vcxproj",
            r'<ClCompile Include="$(bz2Dir)\bzlib.c" />',
            r'<ClCompile Include="$(bz2Dir)\bzlib.c" />' + "\n" + r'    <ClCompile Include="$(bz2Dir)\extra.c" />',
        )
        fx.edit_cpython("PCbuild/pythoncore.vcxproj", r'<ClCompile Include="$(zlibDir)\adler32.c" />', "")
        rc, stderr = fx.run()
        self.assertEqual(rc, 1)
        self.assertIn("$(bz2Dir)/extra.c", stderr)
        self.assertIn("$(zlibDir)/adler32.c", stderr)

    def test_unix_library_objs_and_plus_equals_drift_rejected(self) -> None:
        fx = self._clone()
        fx.edit_cpython(
            "Makefile.pre.in",
            "LIBRARY_OBJS_OMIT_FROZEN=\t\\\n",
            "LIBRARY_OBJS_OMIT_FROZEN=\t\\\n\t\tPython/extra_omit.o \\\n",
        )
        fx.edit_cpython(
            "Makefile.pre.in",
            "LIBRARY_OBJS=\t\\\n",
            "LIBRARY_OBJS=\t\\\n\t\tPython/extra_lib.o \\\n",
        )
        mf = fx.cpython / "Makefile.pre.in"
        mf.write_text(
            mf.read_text(encoding="utf-8")
            + "\nPARSER_OBJS += Parser/extra_parser.o\n  PYTHON_OBJS += Modules/getpath_noop.o\n",
            encoding="utf-8",
        )
        rc, stderr = fx.run()
        self.assertEqual(rc, 1)
        self.assertIn("LIBRARY_OBJS_OMIT_FROZEN", stderr)
        self.assertIn("Python/extra_omit.c", stderr)
        self.assertIn("LIBRARY_OBJS", stderr)
        self.assertIn("Python/extra_lib.c", stderr)
        self.assertIn("Parser/extra_parser.c", stderr)
        self.assertIn("Modules/getpath_noop.c", stderr)

    def test_unix_unsupported_makefile_assignment_fails_closed(self) -> None:
        fx = self._clone()
        mf = fx.cpython / "Makefile.pre.in"
        fx.write_cpython("Makefile.pre.in", mf.read_text(encoding="utf-8") + "\nPARSER_OBJS := Parser/token.o\n")
        rc, stderr = fx.run()
        self.assertEqual(rc, 2)
        self.assertIn("unsupported assignment PARSER_OBJS :=", stderr)

    def test_unix_select_branch_and_target_attribution_drift_rejected(self) -> None:
        fx = self._clone()
        # Move _ctypes malloc_closure.c off the macOS select() branch onto default.
        fx.srcs_bzl.write_text(
            fx.srcs_bzl.read_text(encoding="utf-8").replace(
                '"@platforms//os:macos": ["Modules/_ctypes/malloc_closure.c"],\n            "//conditions:default": [],',
                '"@platforms//os:macos": [],\n            "//conditions:default": ["Modules/_ctypes/malloc_closure.c"],',
                1,
            ),
            encoding="utf-8",
        )
        # Drop OBJECT_SRCS from core, drop asm_trampoline.S from core's default branch,
        # and break macos_modules target_compatible_with in cpython.BUILD.bazel.
        build_txt = fx.cpython_build.read_text(encoding="utf-8")
        build_txt = build_txt.replace(
            "srcs = PARSER_SRCS + OBJECT_SRCS + PYTHON_SRCS + MODULE_SRCS",
            "srcs = PARSER_SRCS + PYTHON_SRCS + MODULE_SRCS",
            1,
        )
        build_txt = build_txt.replace('"Python/asm_trampoline.S",\n', "", 1)
        build_txt = build_txt.replace(
            'modules = MACOS_SHARED_MODULES,\n    target_compatible_with = ["@platforms//os:macos"],',
            'modules = MACOS_SHARED_MODULES,\n    target_compatible_with = ["@platforms//os:linux"],',
            1,
        )
        fx.cpython_build.write_text(build_txt, encoding="utf-8")
        rc, stderr = fx.run()
        self.assertEqual(rc, 1)
        self.assertIn("[unix: _ctypes select() branches]", stderr)
        self.assertIn("[unix: core unconditional srcs vs srcs.bzl]", stderr)
        self.assertIn("[unix: core select() branches]", stderr)
        self.assertIn("[unix: macos_modules]", stderr)

    def test_unix_swapped_getpath_and_frozen_srcs_rejected(self) -> None:
        fx = self._clone()
        build_txt = fx.cpython_build.read_text(encoding="utf-8")
        build_txt = build_txt.replace(
            'name = "getpath",\n    srcs = ["Modules/getpath.c"],',
            'name = "getpath",\n    srcs = ["Python/frozen.c"],',
            1,
        )
        build_txt = build_txt.replace(
            'name = "frozen",\n    srcs = ["Python/frozen.c"],',
            'name = "frozen",\n    srcs = ["Modules/getpath.c"],',
            1,
        )
        fx.cpython_build.write_text(build_txt, encoding="utf-8")
        rc, stderr = fx.run()
        self.assertEqual(rc, 1)
        self.assertIn("[unix: getpath srcs]", stderr)
        self.assertIn("[unix: frozen srcs]", stderr)

    def test_unix_setup_and_freeze_drift_rejected(self) -> None:
        fx = self._clone()
        fx.edit_cpython(
            "Modules/Setup.bootstrap.in", "atexit atexitmodule.c", "atexit atexitmodule.c\nnewboot newboot.c"
        )
        fx.edit_cpython("Modules/Setup.stdlib.in", "_bz2 _bz2module.c", "_bz2 _bz2module.c _bz2_extra.c")
        fx.edit_cpython("Modules/Setup.stdlib.in", "@MODULE__TKINTER_TRUE@_tkinter _tkinter.c tkappinit.c", "")
        fx.edit_cpython("Tools/build/freeze_modules.py", "'abc',", "'abc', 'new_frozen',")
        rc, stderr = fx.run()
        self.assertEqual(rc, 1)
        self.assertIn("newboot", stderr)
        self.assertIn("Modules/_bz2_extra.c", stderr)
        self.assertIn("_tkinter", stderr)
        self.assertIn("new_frozen -> Lib/new_frozen.py", stderr)

    def test_unix_setup_o_token_and_unrecognized_token_rejected(self) -> None:
        # Relative .o token is treated by Modules/makesetup as a C source.
        fx_o = self._clone()
        fx_o.edit_cpython("Modules/Setup.stdlib.in", "_bz2 _bz2module.c", "_bz2 _bz2module.c getpath_noop.o")
        rc, stderr = fx_o.run()
        self.assertEqual(rc, 1)
        self.assertIn("[unix: _bz2]", stderr)
        self.assertIn("Modules/getpath_noop.c", stderr)

        # Unrecognized token fails closed with input error.
        fx_bad = self._clone()
        fx_bad.edit_cpython(
            "Modules/Setup.stdlib.in", "_bz2 _bz2module.c", "_bz2 _bz2module.c not-a-setup-source.invalid"
        )
        rc, stderr = fx_bad.run()
        self.assertEqual(rc, 2)
        self.assertIn("unsupported Setup token 'not-a-setup-source.invalid'", stderr)

    def test_unix_setup_inline_comments_accepted(self) -> None:
        fx = self._clone()
        fx.edit_cpython("Modules/Setup.stdlib.in", "_bz2 _bz2module.c", "_bz2 _bz2module.c  # inline comment")
        fx.edit_cpython(
            "Modules/Setup.bootstrap.in",
            "atexit atexitmodule.c",
            "atexit \\\n# continued comment\natexitmodule.c # trailing",
        )
        rc, stderr = fx.run()
        self.assertEqual(rc, 0, stderr)
        self.assertEqual(stderr, "")

    def test_missing_file_on_disk_rejected(self) -> None:
        fx = self._clone()
        fx.remove_cpython("Parser/token.c")
        rc, stderr = fx.run()
        self.assertEqual(rc, 1)
        self.assertIn("[missing files in @cpython]", stderr)
        self.assertIn("Parser/token.c", stderr)

    def test_fail_closed_on_invalid_vcxproj_items_and_malformed_inputs(self) -> None:
        # Well-formed XML with <ClCompile /> missing Include attribute.
        fx = self._clone()
        fx.edit_cpython("PCbuild/python.vcxproj", r'<ClCompile Include="..\Programs\python.c" />', "<ClCompile />")
        rc, stderr = fx.run()
        self.assertEqual(rc, 2)
        self.assertIn("missing or empty Include attribute on <ClCompile>", stderr)

        # Well-formed XML with malformed <ClCompile> even when ExcludedFromBuild=true.
        fx_ex = self._clone()
        fx_ex.edit_cpython(
            "PCbuild/python.vcxproj",
            r'<ClCompile Include="..\Programs\python.c" />',
            "<ClCompile><ExcludedFromBuild>true</ExcludedFromBuild></ClCompile>",
        )
        rc, stderr = fx_ex.run()
        self.assertEqual(rc, 2)
        self.assertIn("missing or empty Include attribute on <ClCompile>", stderr)

        # Well-formed XML with nested Choose/When/ItemGroup source item.
        fx_nested = self._clone()
        fx_nested.edit_cpython(
            "PCbuild/python.vcxproj",
            "\n</Project>",
            '\n  <Choose><When Condition="true"><ItemGroup><ClCompile Include="..\\Programs\\extra.c" /></ItemGroup></When></Choose>\n</Project>',
        )
        rc, stderr = fx_nested.run()
        self.assertEqual(rc, 2)
        self.assertIn("unsupported nested <ClCompile> at Project/Choose/When/ItemGroup/ClCompile", stderr)

        # Well-formed XML with empty ResourceCompile Include attribute.
        fx2 = self._clone()
        fx2.edit_cpython(
            "PCbuild/python.vcxproj",
            r'<ResourceCompile Include="..\PC\python_exe.rc" />',
            '<ResourceCompile Include="" />',
        )
        rc, stderr = fx2.run()
        self.assertEqual(rc, 2)
        self.assertIn("missing or empty Include attribute on <ResourceCompile>", stderr)

        # Malformed XML.
        fx3 = self._clone()
        fx3.write_cpython("PCbuild/python.vcxproj", "<Project><broken")
        rc, stderr = fx3.run()
        self.assertEqual(rc, 2)
        self.assertIn("invalid XML", stderr)

        # Missing root dir, malformed Starlark, unreadable file.
        rc, stderr = _run_main(fx3.cpython / "missing", fx3.srcs_bzl, fx3.windows_bzl, fx3.cpython_build)
        self.assertEqual(rc, 2)
        self.assertIn("ERROR:", stderr)

        fx4 = self._clone()
        fx4.srcs_bzl.write_text("PARSER_SRCS = [unclosed\n", encoding="utf-8")
        rc, stderr = fx4.run()
        self.assertEqual(rc, 2)
        self.assertIn("invalid Starlark syntax", stderr)

        fx5 = self._clone()
        makefile = fx5.write_cpython("Makefile.pre.in", "")
        if os.geteuid() != 0:
            makefile.chmod(0)
            self.addCleanup(lambda: makefile.chmod(stat.S_IRUSR | stat.S_IWUSR))
            rc, stderr = fx5.run()
            self.assertEqual(rc, 2)
            self.assertIn("cannot read", stderr)


if __name__ == "__main__":
    unittest.main()
