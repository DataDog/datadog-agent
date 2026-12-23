"""Tests for deps/cpython/srcs_sync.py and live sync verification against @cpython."""

from __future__ import annotations

import contextlib
import io
import os
import stat
import tempfile
import unittest
from pathlib import Path

from python.runfiles import runfiles

from deps.cpython import srcs_sync

_VCXPROJ_TEMPLATE = """<?xml version="1.0" encoding="utf-8"?>
<Project xmlns="http://schemas.microsoft.com/developer/msbuild/2003">
  <ItemGroup>
{cl_items}
  </ItemGroup>
  <ItemGroup>
{rc_items}
  </ItemGroup>
</Project>
"""


def _vcxproj(cl: list[str], rc: list[str]) -> str:
    cl_items = "\n".join(f'    <ClCompile Include="{p}" />' for p in cl)
    rc_items = "\n".join(f'    <ResourceCompile Include="{p}" />' for p in rc)
    return _VCXPROJ_TEMPLATE.format(cl_items=cl_items, rc_items=rc_items)


def _write(path: Path, text: str = "") -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(text, encoding="utf-8")


def _run_main(
    cpython_root: Path,
    srcs_bzl: Path,
    windows_bzl: Path,
    cpython_build: Path,
) -> tuple[int, str]:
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


class _SyntheticFixture:
    """Minimal self-consistent @cpython + Bazel tree exercising the real main() entry point."""

    def __init__(self, tmp: Path) -> None:
        self.cpython = tmp / "cpython"
        self.srcs_bzl = tmp / "srcs.bzl"
        self.windows_bzl = tmp / "windows.bzl"
        self.cpython_build = tmp / "cpython.BUILD.bazel"
        self._build_valid_tree()

    def _build_valid_tree(self) -> None:
        c = self.cpython
        # Touch all source files referenced by the minimal fixture.
        files = [
            "Parser/token.c",
            "Objects/object.c",
            "Python/ceval.c",
            "Python/frozenmain.c",
            "Python/frozen.c",
            "Python/getplatform.c",
            "Python/sysmodule.c",
            "Python/dynload_shlib.c",
            "Python/dynload_win.c",
            "Python/asm_trampoline.S",
            "Modules/main.c",
            "Modules/config.c.in",
            "Modules/getbuildinfo.c",
            "Modules/getpath.c",
            "Modules/atexitmodule.c",
            "Modules/_bz2module.c",
            "Modules/_ctypes/_ctypes.c",
            "Modules/_ctypes/malloc_closure.c",
            "Modules/_decimal/_decimal.c",
            "Modules/_decimal/libmpdec/mpdecimal.c",
            "Modules/expat/xmlparse.c",
            "Modules/sha2module.c",
            "Modules/_hacl/Hacl_Hash_SHA2.c",
            "Modules/_scproxy.c",
            "Programs/python.c",
            "PC/config.c",
            "PC/WinMain.c",
            "PC/python3dll.c",
            "PC/venvlauncher.c",
            "PC/python_nt.rc",
            "PC/python_exe.rc",
            "PC/pythonw_exe.rc",
            "PC/pylauncher.rc",
            "Lib/abc.py",
            "Lib/posixpath.py",
            "Lib/__phello__/__init__.py",
            "Lib/__phello__/spam.py",
            "Lib/__phello__/ham/__init__.py",
            "Lib/__phello__/ham/eggs.py",
            "Tools/freeze/flag.py",
        ]
        for rel in files:
            _write(c / rel, "/* stub */\n")

        # PCbuild/*.vcxproj for all built Windows targets + allowlisted excluded targets.
        _write(
            c / "PCbuild/pythoncore.vcxproj",
            _vcxproj(
                [
                    r"..\Parser\token.c",
                    r"..\Objects\object.c",
                    r"..\Python\ceval.c",
                    r"..\Python\frozen.c",
                    r"..\Python\getplatform.c",
                    r"..\Python\sysmodule.c",
                    r"..\Python\dynload_win.c",
                    r"..\Modules\main.c",
                    r"..\Modules\getbuildinfo.c",
                    r"..\Modules\getpath.c",
                    r"..\Modules\atexitmodule.c",
                    r"..\PC\config.c",
                    r"$(zlibDir)\adler32.c",
                ],
                [r"..\PC\python_nt.rc"],
            ),
        )
        _write(c / "PCbuild/python.vcxproj", _vcxproj([r"..\Programs\python.c"], [r"..\PC\python_exe.rc"]))
        _write(c / "PCbuild/pythonw.vcxproj", _vcxproj([r"..\PC\WinMain.c"], [r"..\PC\pythonw_exe.rc"]))
        _write(c / "PCbuild/python3dll.vcxproj", _vcxproj([r"..\PC\python3dll.c"], [r"..\PC\python_nt.rc"]))
        _write(c / "PCbuild/venvlauncher.vcxproj", _vcxproj([r"..\PC\venvlauncher.c"], [r"..\PC\pylauncher.rc"]))
        _write(c / "PCbuild/venvwlauncher.vcxproj", _vcxproj([r"..\PC\venvlauncher.c"], [r"..\PC\pylauncher.rc"]))
        _write(
            c / "PCbuild/_bz2.vcxproj",
            _vcxproj([r"..\Modules\_bz2module.c", r"$(bz2Dir)\bzlib.c"], [r"..\PC\python_nt.rc"]),
        )
        _write(
            c / "PCbuild/_decimal.vcxproj",
            _vcxproj(
                [r"..\Modules\_decimal\_decimal.c", r"$(mpdecimalDir)\libmpdec\mpdecimal.c"], [r"..\PC\python_nt.rc"]
            ),
        )
        for excluded in sorted(srcs_sync.WINDOWS_EXCLUDED_VCXPROJ):
            _write(c / f"PCbuild/{excluded}.vcxproj", _vcxproj([], []))

        _write(
            c / "Makefile.pre.in",
            "\n".join(
                [
                    "POBJS = Parser/token.o",
                    "PARSER_OBJS = $(POBJS)",
                    "OBJECT_OBJS = Objects/object.o @PERF_TRAMPOLINE_OBJ@",
                    "LIBOBJS = @LIBOBJS@",
                    "PYTHON_OBJS = Python/ceval.o \\",
                    "  Python/frozenmain.o Python/getplatform.o Python/sysmodule.o Python/$(DYNLOADFILE) $(LIBOBJS)",
                    "MODULE_OBJS = Modules/config.o Modules/main.o",
                    "LIBMPDEC_OBJS = Modules/_decimal/libmpdec/mpdecimal.o",
                    "LIBEXPAT_OBJS = Modules/expat/xmlparse.o",
                    "LIBHACL_SHA2_OBJS = Modules/_hacl/Hacl_Hash_SHA2.o",
                    "",
                ]
            ),
        )
        _write(c / "Modules/Setup.bootstrap.in", "*static*\natexit atexitmodule.c\n")

        stdlib_lines = [
            "*@MODULE_BUILDTYPE@*",
            "@MODULE__BZ2_TRUE@_bz2 _bz2module.c",
            "@MODULE__CTYPES_TRUE@_ctypes _ctypes/_ctypes.c @MODULE__CTYPES_MALLOC_CLOSURE@",
            "@MODULE__DECIMAL_TRUE@_decimal _decimal/_decimal.c",
            "@MODULE__SHA2_TRUE@_sha2 sha2module.c -I$(srcdir)/Modules/_hacl/include Modules/_hacl/libHacl_Hash_SHA2.a",
            "@MODULE__SCPROXY_TRUE@_scproxy _scproxy.c",
        ]
        for excluded in sorted(srcs_sync.UNIX_EXCLUDED_STDLIB_MODULES):
            stdlib_lines.append(f"@MODULE_{excluded.upper()}_TRUE@{excluded} {excluded}.c")
        _write(c / "Modules/Setup.stdlib.in", "\n".join(stdlib_lines) + "\n")

        _write(
            c / "Tools/build/freeze_modules.py",
            "\n".join(
                [
                    "import os",
                    "ROOT_DIR = '.'",
                    "FROZEN_ONLY = os.path.join(ROOT_DIR, 'Tools', 'freeze', 'flag.py')",
                    "OS_PATH = 'posixpath'",
                    "FROZEN = [",
                    "    ('stdlib', ['abc', 'posixpath', f'{OS_PATH} : os.path']),",
                    "    ('tests', ['<__phello__.**.*>', f'frozen_only : __hello_only__ = {FROZEN_ONLY}']),",
                    "]",
                    "",
                ]
            ),
        )

        _write(
            self.srcs_bzl,
            "\n".join(
                [
                    'PARSER_SRCS = ["Parser/token.c"]',
                    'OBJECT_SRCS = ["Objects/object.c"]',
                    'PYTHON_SRCS = ["Python/ceval.c", "Python/frozenmain.c"]',
                    'MODULE_SRCS = ["Modules/main.c"]',
                    'BUILTIN_MODULES = {"atexit": ["Modules/atexitmodule.c"]}',
                    "FROZEN_MODULES = [",
                    '    ("abc", "Lib/abc.py"),',
                    '    ("posixpath", "Lib/posixpath.py"),',
                    '    ("__phello__", "Lib/__phello__/__init__.py"),',
                    '    ("__phello__.ham", "Lib/__phello__/ham/__init__.py"),',
                    '    ("__phello__.ham.eggs", "Lib/__phello__/ham/eggs.py"),',
                    '    ("__phello__.spam", "Lib/__phello__/spam.py"),',
                    '    ("frozen_only", "Tools/freeze/flag.py"),',
                    "]",
                    'LIBMPDEC_SRCS = ["Modules/_decimal/libmpdec/mpdecimal.c"]',
                    'LIBEXPAT_SRCS = ["Modules/expat/xmlparse.c"]',
                    "SHARED_MODULES = {",
                    '    "_bz2": {"srcs": ["Modules/_bz2module.c"]},',
                    '    "_ctypes": {"srcs": ["Modules/_ctypes/_ctypes.c"] + select({"@platforms//os:macos": ["Modules/_ctypes/malloc_closure.c"], "//conditions:default": []})},',
                    '    "_decimal": {"srcs": ["Modules/_decimal/_decimal.c"]},',
                    '    "_sha2": {"srcs": ["Modules/sha2module.c"], "deps": [":hacl_sha2"]},',
                    "}",
                    'MACOS_SHARED_MODULES = {"_scproxy": {"srcs": ["Modules/_scproxy.c"]}}',
                    "",
                ]
            ),
        )

        _write(
            self.windows_bzl,
            "\n".join(
                [
                    'WINDOWS_CORE_SRCS = ["PC/config.c"]',
                    'WINDOWS_BUILTIN_MODULE_SRCS = ["Modules/atexitmodule.c"]',
                    "WINDOWS_SHARED_MODULES = {",
                    '    "_bz2": {"srcs": ["Modules/_bz2module.c"]},',
                    '    "_decimal": {"srcs": ["Modules/_decimal/_decimal.c"] + LIBMPDEC_SRCS},',
                    "}",
                    "",
                ]
            ),
        )

        _write(
            self.cpython_build,
            "\n".join(
                [
                    'expand_template(name = "config_c", out = "Modules/config.c", template = "Modules/config.c.in")',
                    'cc_library(name = "core", srcs = PARSER_SRCS + OBJECT_SRCS + PYTHON_SRCS + MODULE_SRCS + select({"@platforms//os:macos": [":config_c"], "//conditions:default": ["Python/asm_trampoline.S", ":config_c"]}))',
                    'cc_library(name = "core_with_defines", srcs = ["Modules/getbuildinfo.c", "Python/dynload_shlib.c", "Python/getplatform.c", "Python/sysmodule.c"])',
                    'cc_library(name = "hacl_sha2", srcs = ["Modules/_hacl/Hacl_Hash_SHA2.c"])',
                    'cc_library(name = "win_builtin_modules", srcs = WINDOWS_BUILTIN_MODULE_SRCS)',
                    'cc_library(name = "win_core_with_defines", srcs = ["Modules/getbuildinfo.c", "Python/dynload_win.c", "Python/getplatform.c", "Python/sysmodule.c"])',
                    'cc_library(name = "win_core", srcs = PARSER_SRCS + OBJECT_SRCS + MODULE_SRCS + [src for src in PYTHON_SRCS if src != "Python/frozenmain.c"] + WINDOWS_CORE_SRCS)',
                    'cc_library(name = "win_getpath", srcs = ["Modules/getpath.c"])',
                    'cc_library(name = "win_frozen", srcs = ["Python/frozen.c"])',
                    'windows_rc(name = "win_libpython_res", src = "PC/python_nt.rc")',
                    'windows_rc(name = "win_python_res", src = "PC/python_exe.rc")',
                    'cc_binary(name = "win_python", srcs = ["Programs/python.c"])',
                    'windows_rc(name = "win_pythonw_res", src = "PC/pythonw_exe.rc")',
                    'cc_binary(name = "win_pythonw", srcs = ["PC/WinMain.c"])',
                    'cc_library(name = "win_python3dll_lib", srcs = ["PC/python3dll.c"])',
                    'windows_rc(name = "win_python3dll_res", src = "PC/python_nt.rc")',
                    '[ (windows_rc(name = "win_" + name + "_res", src = "PC/pylauncher.rc"), cc_binary(name = "win_" + name + "_bin", srcs = ["PC/venvlauncher.c"])) for name in ["venvlauncher", "venvwlauncher"] ]',
                    '[ cc_library(name = "win_module_{}_lib".format(name), srcs = module["srcs"]) for name, module in WINDOWS_SHARED_MODULES.items() ]',
                    '[ (windows_rc(name = "win_module_" + name + "_res", src = "PC/python_nt.rc"),) for name, module in WINDOWS_SHARED_MODULES.items() ]',
                    "",
                ]
            ),
        )

    def run(self) -> tuple[int, str]:
        return _run_main(self.cpython, self.srcs_bzl, self.windows_bzl, self.cpython_build)


class LiveCpythonSyncTest(unittest.TestCase):
    """Verify the real pinned @cpython archive matches deps/cpython source lists."""

    def test_live_cpython_sources_in_sync(self) -> None:
        r = runfiles.Create()
        self.assertIsNotNone(r, "Bazel runfiles library unavailable")

        def _rloc(env_var: str) -> Path:
            resolved = r.Rlocation(os.environ[env_var])
            self.assertIsNotNone(resolved, f"failed to resolve runfile for {env_var}")
            return Path(resolved)

        makefile = _rloc("CPYTHON_MAKEFILE")
        srcs_bzl = _rloc("SRCS_BZL")
        windows_bzl = _rloc("WINDOWS_BZL")
        cpython_build = _rloc("CPYTHON_BUILD")

        rc, stderr = _run_main(makefile.parent, srcs_bzl, windows_bzl, cpython_build)
        self.assertEqual(rc, 0, stderr)


class SrcsSyncControlsTest(unittest.TestCase):
    """Positive and planted negative controls exercising srcs_sync.main()."""

    def _new_fixture(self) -> _SyntheticFixture:
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        return _SyntheticFixture(Path(tmp.name))

    def test_positive_fixture_passes(self) -> None:
        fx = self._new_fixture()
        rc, stderr = fx.run()
        self.assertEqual(rc, 0, stderr)
        self.assertEqual(stderr, "")

    def test_windows_missing_source_in_pythoncore_rejected(self) -> None:
        fx = self._new_fixture()
        _write(fx.cpython / "PC/new_core.c", "")
        text = (fx.cpython / "PCbuild/pythoncore.vcxproj").read_text(encoding="utf-8")
        text = text.replace(
            r'<ClCompile Include="..\PC\config.c" />',
            r'<ClCompile Include="..\PC\config.c" />' + "\n" + r'    <ClCompile Include="..\PC\new_core.c" />',
        )
        _write(fx.cpython / "PCbuild/pythoncore.vcxproj", text)
        rc, stderr = fx.run()
        self.assertEqual(rc, 1)
        self.assertIn("[windows: pythoncore (ClCompile)]", stderr)
        self.assertIn("PC/new_core.c", stderr)

    def test_windows_stale_source_in_shared_module_rejected(self) -> None:
        fx = self._new_fixture()
        _write(fx.cpython / "Modules/_bz2_stale.c", "")
        text = fx.windows_bzl.read_text(encoding="utf-8")
        text = text.replace(
            '"Modules/_bz2module.c"',
            '"Modules/_bz2module.c", "Modules/_bz2_stale.c"',
        )
        _write(fx.windows_bzl, text)
        rc, stderr = fx.run()
        self.assertEqual(rc, 1)
        self.assertIn("[windows: _bz2 (ClCompile)]", stderr)
        self.assertIn("Modules/_bz2_stale.c", stderr)

    def test_windows_resource_compile_mismatch_rejected(self) -> None:
        fx = self._new_fixture()
        _write(fx.cpython / "PC/new_exe.rc", "")
        _write(fx.cpython / "PCbuild/python.vcxproj", _vcxproj([r"..\Programs\python.c"], [r"..\PC\new_exe.rc"]))
        rc, stderr = fx.run()
        self.assertEqual(rc, 1)
        self.assertIn("[windows: python (ResourceCompile)]", stderr)
        self.assertIn("PC/new_exe.rc", stderr)
        self.assertIn("PC/python_exe.rc", stderr)

    def test_windows_unhandled_new_vcxproj_rejected(self) -> None:
        fx = self._new_fixture()
        _write(fx.cpython / "PCbuild/_newmod.vcxproj", _vcxproj([], []))
        rc, stderr = fx.run()
        self.assertEqual(rc, 1)
        self.assertIn("PCbuild/_newmod.vcxproj", stderr)

    def test_windows_stale_allowlist_entry_rejected(self) -> None:
        fx = self._new_fixture()
        (fx.cpython / "PCbuild/_tkinter.vcxproj").unlink()
        rc, stderr = fx.run()
        self.assertEqual(rc, 1)
        self.assertIn("stale allowlist entries", stderr)
        self.assertIn("_tkinter", stderr)

    def test_windows_unknown_msbuild_macro_rejected(self) -> None:
        fx = self._new_fixture()
        _write(
            fx.cpython / "PCbuild/_bz2.vcxproj",
            _vcxproj(
                [r"..\Modules\_bz2module.c", r"$(bz2Dir)\bzlib.c", r"$(mysteryDir)\foo.c"], [r"..\PC\python_nt.rc"]
            ),
        )
        rc, stderr = fx.run()
        self.assertEqual(rc, 1)
        self.assertIn("$(mysteryDir)/foo.c", stderr)

    def test_unix_missing_makefile_source_rejected(self) -> None:
        fx = self._new_fixture()
        _write(fx.cpython / "Python/new_runtime.c", "")
        text = (fx.cpython / "Makefile.pre.in").read_text(encoding="utf-8")
        text = text.replace("Python/ceval.o", "Python/ceval.o Python/new_runtime.o")
        _write(fx.cpython / "Makefile.pre.in", text)
        rc, stderr = fx.run()
        self.assertEqual(rc, 1)
        self.assertIn("PYTHON_OBJS", stderr)
        self.assertIn("Python/new_runtime.c", stderr)

    def test_unix_setup_bootstrap_mismatch_rejected(self) -> None:
        fx = self._new_fixture()
        _write(fx.cpython / "Modules/newboot.c", "")
        text = (fx.cpython / "Modules/Setup.bootstrap.in").read_text(encoding="utf-8")
        _write(fx.cpython / "Modules/Setup.bootstrap.in", text + "newboot newboot.c\n")
        rc, stderr = fx.run()
        self.assertEqual(rc, 1)
        self.assertIn("BUILTIN_MODULES", stderr)
        self.assertIn("newboot", stderr)

    def test_unix_setup_stdlib_source_mismatch_rejected(self) -> None:
        fx = self._new_fixture()
        _write(fx.cpython / "Modules/_bz2_extra.c", "")
        text = (fx.cpython / "Modules/Setup.stdlib.in").read_text(encoding="utf-8")
        text = text.replace("_bz2 _bz2module.c", "_bz2 _bz2module.c _bz2_extra.c")
        _write(fx.cpython / "Modules/Setup.stdlib.in", text)
        rc, stderr = fx.run()
        self.assertEqual(rc, 1)
        self.assertIn("[unix: _bz2]", stderr)
        self.assertIn("Modules/_bz2_extra.c", stderr)

    def test_unix_setup_stdlib_stale_allowlist_rejected(self) -> None:
        fx = self._new_fixture()
        lines = [
            line
            for line in (fx.cpython / "Modules/Setup.stdlib.in").read_text(encoding="utf-8").splitlines()
            if "_tkinter" not in line
        ]
        _write(fx.cpython / "Modules/Setup.stdlib.in", "\n".join(lines) + "\n")
        rc, stderr = fx.run()
        self.assertEqual(rc, 1)
        self.assertIn("stale allowlist entries", stderr)
        self.assertIn("_tkinter", stderr)

    def test_unix_freeze_modules_drift_rejected(self) -> None:
        fx = self._new_fixture()
        _write(fx.cpython / "Lib/new_frozen.py", "")
        text = (fx.cpython / "Tools/build/freeze_modules.py").read_text(encoding="utf-8")
        text = text.replace("'abc'", "'abc', 'new_frozen'")
        _write(fx.cpython / "Tools/build/freeze_modules.py", text)
        rc, stderr = fx.run()
        self.assertEqual(rc, 1)
        self.assertIn("FROZEN_MODULES", stderr)
        self.assertIn("new_frozen -> Lib/new_frozen.py", stderr)

    def test_missing_file_on_disk_rejected(self) -> None:
        fx = self._new_fixture()
        (fx.cpython / "Parser/token.c").unlink()
        rc, stderr = fx.run()
        self.assertEqual(rc, 1)
        self.assertIn("[missing files in @cpython]", stderr)
        self.assertIn("Parser/token.c", stderr)

    def test_fail_closed_on_missing_and_invalid_inputs(self) -> None:
        fx = self._new_fixture()

        # Missing cpython root directory.
        rc, stderr = _run_main(fx.cpython / "does_not_exist", fx.srcs_bzl, fx.windows_bzl, fx.cpython_build)
        self.assertEqual(rc, 2)
        self.assertIn("ERROR:", stderr)

        # Malformed XML in .vcxproj.
        _write(fx.cpython / "PCbuild/python.vcxproj", "<Project><broken")
        rc, stderr = fx.run()
        self.assertEqual(rc, 2)
        self.assertIn("invalid XML", stderr)

    def test_fail_closed_on_malformed_bzl_and_unreadable_file(self) -> None:
        fx = self._new_fixture()
        _write(fx.srcs_bzl, "PARSER_SRCS = [unclosed\n")
        rc, stderr = fx.run()
        self.assertEqual(rc, 2)
        self.assertIn("invalid Starlark syntax", stderr)

        fx2 = self._new_fixture()
        makefile = fx2.cpython / "Makefile.pre.in"
        if os.geteuid() != 0:
            makefile.chmod(0)
            self.addCleanup(lambda: makefile.chmod(stat.S_IRUSR | stat.S_IWUSR))
            rc, stderr = fx2.run()
            self.assertEqual(rc, 2)
            self.assertIn("cannot read", stderr)


if __name__ == "__main__":
    unittest.main()
