"""Smoke test for Bazel-built Python cryptography wheel."""

import os
import pathlib
import platform
import re
import shutil
import struct
import subprocess
import tempfile
import unittest
import zipfile

from python.runfiles import runfiles


def _pe_imported_dlls(path: pathlib.Path) -> set[str]:
    """Parse the PE import directory table to list imported DLL names."""
    data = path.read_bytes()
    if data[:2] != b"MZ":
        raise AssertionError(f"{path} is not a PE binary")
    pe_offset = struct.unpack_from("<I", data, 0x3C)[0]
    if data[pe_offset : pe_offset + 4] != b"PE\x00\x00":
        raise AssertionError(f"{path} missing PE signature")
    coff_offset = pe_offset + 4
    num_sections = struct.unpack_from("<H", data, coff_offset + 2)[0]
    opt_header_size = struct.unpack_from("<H", data, coff_offset + 16)[0]
    opt_offset = coff_offset + 20
    magic = struct.unpack_from("<H", data, opt_offset)[0]
    data_dir_offset = opt_offset + (112 if magic == 0x20B else 96)
    import_rva = struct.unpack_from("<I", data, data_dir_offset + 8)[0]
    if import_rva == 0:
        return set()

    sec_offset = opt_offset + opt_header_size
    sections = []
    for i in range(num_sections):
        off = sec_offset + i * 40
        vsize, vaddr, rsize, rptr = struct.unpack_from("<IIII", data, off + 8)
        sections.append((vaddr, max(vsize, rsize), rptr))

    def rva_to_off(rva: int) -> int:
        for vaddr, size, rptr in sections:
            if vaddr <= rva < vaddr + size:
                return rptr + (rva - vaddr)
        raise AssertionError(f"RVA {rva:#x} not in any section")

    dlls = set()
    desc_off = rva_to_off(import_rva)
    while True:
        orig_first, _, _, name_rva, first = struct.unpack_from("<IIIII", data, desc_off)
        if orig_first == 0 and name_rva == 0 and first == 0:
            break
        name_off = rva_to_off(name_rva)
        end = data.index(b"\x00", name_off)
        dlls.add(data[name_off:end].decode("ascii").lower())
        desc_off += 20
    return dlls


class CryptographySmokeTest(unittest.TestCase):
    def setUp(self) -> None:
        self.r = runfiles.Create()
        self.wheel = pathlib.Path(self.r.Rlocation(os.environ["WHEEL"]))
        self.cffi_wheel = pathlib.Path(self.r.Rlocation(os.environ["CFFI_WHEEL"]))
        self.check_script = pathlib.Path(self.r.Rlocation(os.environ["CHECK_SCRIPT"]))
        self.libssl = pathlib.Path(self.r.Rlocation(os.environ["LIBSSL"]))
        self.libcrypto = pathlib.Path(self.r.Rlocation(os.environ["LIBCRYPTO"]))
        self.expect_fips = os.environ["EXPECT_FIPS"] == "1"
        self.py_major_minor = os.environ["PYTHON_MAJOR_MINOR"]
        self.system = platform.system()

    def _unpack_wheel(self, wheel_path: pathlib.Path, dest: pathlib.Path) -> None:
        with zipfile.ZipFile(wheel_path) as zf:
            zf.extractall(dest)

    def _assert_no_sandbox_paths(self, binary: pathlib.Path) -> None:
        # Scan loadable sections only (skipping non-ALLOC DWARF .debug_str and
        # Mach-O N_OSO debug stabs, which dd_strip_symbols separates at packaging time).
        cmd = ["strings", "-d", str(binary)] if self.system == "Linux" else ["strings", str(binary)]
        out = subprocess.check_output(cmd, text=True, errors="replace")
        bad = [
            line for line in out.splitlines() if any(tok in line for tok in ("bazel-out/", "execroot/", "build_tmpdir"))
        ]
        self.assertEqual(bad, [], f"sandbox path strings found in {binary.name}: {bad[:10]}")

    def _check_linux_binary(self, ext_path: pathlib.Path) -> None:
        out = subprocess.check_output(["readelf", "-d", str(ext_path)], text=True)
        needed = set(re.findall(r"\(NEEDED\)\s+Shared library: \[([^\]]+)\]", out))
        self.assertIn("libssl.so.3", needed, f"missing libssl.so.3 in NEEDED: {needed}")
        self.assertIn("libcrypto.so.3", needed, f"missing libcrypto.so.3 in NEEDED: {needed}")
        self.assertFalse(
            any("libpython" in lib for lib in needed),
            f"unexpected libpython in NEEDED: {needed}",
        )
        rpaths = re.findall(r"\((?:RPATH|RUNPATH)\)\s+Library (?:rpath|runpath): \[([^\]]+)\]", out)
        self.assertEqual(
            rpaths,
            ["$ORIGIN/../../../../.."],
            f"expected sole RPATH/RUNPATH '$ORIGIN/../../../../..', got: {rpaths}\n{out}",
        )
        self._assert_no_sandbox_paths(ext_path)

    def _check_macos_binary(self, ext_path: pathlib.Path) -> None:
        otool_libs = subprocess.check_output(["otool", "-L", str(ext_path)], text=True)
        self.assertIn("@rpath/libssl.3.dylib", otool_libs)
        self.assertIn("@rpath/libcrypto.3.dylib", otool_libs)
        self.assertIn("@rpath/_rust.abi3.so", otool_libs)
        for forbidden in ("/opt/homebrew", "/usr/local", "libpython", "bazel-out/", "execroot/"):
            self.assertNotIn(forbidden, otool_libs)

        otool_load = subprocess.check_output(["otool", "-l", str(ext_path)], text=True)
        lc_rpaths = re.findall(r"cmd LC_RPATH\s+cmdsize \d+\s+path (\S+)", otool_load)
        self.assertEqual(
            lc_rpaths,
            ["@loader_path/../../../../.."],
            f"expected sole LC_RPATH '@loader_path/../../../../..', got: {lc_rpaths}",
        )

        sign_res = subprocess.run(
            ["codesign", "-v", "--strict", str(ext_path)],
            capture_output=True,
            text=True,
        )
        self.assertEqual(
            sign_res.returncode,
            0,
            f"codesign verification failed: {sign_res.stdout}{sign_res.stderr}",
        )
        self._assert_no_sandbox_paths(ext_path)

    def _check_windows_binary(self, ext_path: pathlib.Path) -> None:
        dlls = _pe_imported_dlls(ext_path)
        self.assertIn("libssl-3-x64.dll", dlls, f"PE imports: {dlls}")
        self.assertIn("libcrypto-3-x64.dll", dlls, f"PE imports: {dlls}")
        self.assertIn("python3.dll", dlls, f"PE imports: {dlls}")

    def test_wheel_and_runtime(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            env = dict(os.environ)
            env["EXPECTED_CRYPTOGRAPHY_VERSION"] = os.environ["EXPECTED_CRYPTOGRAPHY_VERSION"]
            env["EXPECTED_OPENSSL_VERSION"] = os.environ["EXPECTED_OPENSSL_VERSION"]
            env["EXPECT_FIPS"] = "1" if self.expect_fips else "0"

            if self.system == "Windows":
                # Stage the real embedded3 tree (python.exe + DLLs/libssl-3-x64.dll + DLLs/libcrypto-3-x64.dll)
                # so importing _rust.pyd exercises the wheel's own DLL lookup without test hooks or PATH.
                python_home = pathlib.Path(self.r.Rlocation(os.environ["PYTHON_HOME_WIN"]))
                embedded = root / "embedded3"
                shutil.copytree(python_home, embedded)
                site_packages = embedded / "Lib" / "site-packages"
                site_packages.mkdir(parents=True, exist_ok=True)
                ext_name = "_rust.pyd"
                python_bin = embedded / "python.exe"
                self.assertTrue((embedded / "DLLs" / self.libssl.name).is_file())
                self.assertTrue((embedded / "DLLs" / self.libcrypto.name).is_file())
                env.pop("PYTHONPATH", None)
                env.pop("PYTHONHOME", None)
            else:
                embedded = root / "embedded"
                site_packages = embedded / "lib" / f"python{self.py_major_minor}" / "site-packages"
                openssl_dir = embedded / "lib"
                ext_name = "_rust.abi3.so"
                site_packages.mkdir(parents=True)
                openssl_dir.mkdir(parents=True, exist_ok=True)
                # Stage Agent's OpenSSL shared libraries ONLY in embedded/lib so dynamic loading
                # exercises the extension's own relative RPATH.
                shutil.copy2(self.libssl, openssl_dir / self.libssl.name)
                shutil.copy2(self.libcrypto, openssl_dir / self.libcrypto.name)
                env["PYTHONPATH"] = str(site_packages)
                python_bin = pathlib.Path(self.r.Rlocation(os.environ["PYTHON"]))
                # Copy only non-OpenSSL CPython runtime shared libs (e.g. libpython) into a
                # separate directory so LD_LIBRARY_PATH / DYLD_LIBRARY_PATH cannot mask a broken RPATH.
                py_lib_dir = root / "py_libs"
                py_lib_dir.mkdir()
                for lib_rloc in os.environ.get("SHARED_LIBS", "").split():
                    lib_path = pathlib.Path(self.r.Rlocation(lib_rloc))
                    name = lib_path.name
                    if not (name.endswith((".so", ".dylib")) or ".so." in name):
                        continue
                    if name.startswith(("libssl", "libcrypto")):
                        continue
                    dst = py_lib_dir / name
                    if not dst.exists():
                        shutil.copy2(lib_path, dst)
                env["LD_LIBRARY_PATH"] = str(py_lib_dir)
                env["DYLD_LIBRARY_PATH"] = str(py_lib_dir)

            self._unpack_wheel(self.wheel, site_packages)
            self._unpack_wheel(self.cffi_wheel, site_packages)

            ext_path = site_packages / "cryptography" / "hazmat" / "bindings" / ext_name
            self.assertTrue(ext_path.is_file(), f"extension missing from wheel: {ext_path}")

            if self.system == "Linux":
                self._check_linux_binary(ext_path)
            elif self.system == "Darwin":
                self._check_macos_binary(ext_path)
            elif self.system == "Windows":
                self._check_windows_binary(ext_path)

            if self.expect_fips:
                ssl_dir = embedded / "ssl"
                ossl_modules = embedded / "lib" / "ossl-modules"
                ssl_dir.mkdir(parents=True, exist_ok=True)
                ossl_modules.mkdir(parents=True, exist_ok=True)

                openssl_bin = pathlib.Path(self.r.Rlocation(os.environ["OPENSSL_BIN"]))
                if self.system == "Windows":
                    # Mirror @openssl//:windows_pkg (_openssl_bin_win): openssl.exe and its DLLs in embedded3/bin.
                    bin_dir = embedded / "bin"
                    bin_dir.mkdir(parents=True, exist_ok=True)
                    shutil.copy2(self.libssl, bin_dir / self.libssl.name)
                    shutil.copy2(self.libcrypto, bin_dir / self.libcrypto.name)
                    staged_openssl = bin_dir / openssl_bin.name
                    shutil.copy2(openssl_bin, staged_openssl)
                    openssl_bin = staged_openssl
                fips_src = pathlib.Path(self.r.Rlocation(os.environ["FIPS_PROVIDER"]))
                cnf_tmpl = pathlib.Path(self.r.Rlocation(os.environ["OPENSSL_CNF_TMP"]))

                fips_mod_name = "fips.dll" if self.system == "Windows" else "fips.so"
                fips_mod = ossl_modules / fips_mod_name
                shutil.copy2(fips_src, fips_mod)

                fipsmodule_cnf = ssl_dir / "fipsmodule.cnf"
                fips_cmd = [
                    str(openssl_bin),
                    "fipsinstall",
                    "-module",
                    str(fips_mod),
                    "-out",
                    str(fipsmodule_cnf),
                ]
                if self.system == "Windows":
                    fips_cmd.append("-self_test_onload")

                fips_env = dict(env)
                if self.system != "Windows":
                    fips_env["LD_LIBRARY_PATH"] = str(openssl_dir)
                    fips_env["DYLD_LIBRARY_PATH"] = str(openssl_dir)
                res = subprocess.run(fips_cmd, capture_output=True, text=True, env=fips_env)
                self.assertEqual(res.returncode, 0, f"fipsinstall failed: {res.stdout}{res.stderr}")

                openssl_cnf = ssl_dir / "openssl.cnf"
                cnf_text = cnf_tmpl.read_text(encoding="utf-8")
                cnf_text = re.sub(
                    r"^\.include\s+.*/fipsmodule\.cnf$",
                    f".include {fipsmodule_cnf.as_posix()}",
                    cnf_text,
                    flags=re.MULTILINE,
                )
                openssl_cnf.write_text(cnf_text, encoding="utf-8")

                env["OPENSSL_CONF"] = str(openssl_cnf)
                env["OPENSSL_MODULES"] = str(ossl_modules)

            # Note: do NOT pass -I so PYTHONPATH (our unpacked wheel) is honored; pass -S? No, stdlib needed.
            # Pass -s -E? No, -E ignores PYTHONPATH/OPENSSL_CONF; run isolated via explicit PYTHONPATH.
            cmd = [str(python_bin), "-s", str(self.check_script)]
            result = subprocess.run(cmd, capture_output=True, text=True, env=env)
            self.assertEqual(
                result.returncode,
                0,
                f"smoke_check failed (rc={result.returncode}):\nSTDOUT:\n{result.stdout}\nSTDERR:\n{result.stderr}",
            )


if __name__ == "__main__":
    unittest.main()
