import os
import shutil
import struct
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from typing import ClassVar
from unittest.mock import patch

from invoke.exceptions import Exit

from tasks.libs.build.elf import (
    MBUCKETS_SECTION_NAME,
    MBUCKETS_SYMBOL_NAME,
    embed_mbuckets_section,
    find_symtab_symbol_vma,
    read_elf_header,
    resolve_objcopy,
)


def _make_elf_header(ei_data: int = 1, e_type: int = 2, e_machine: int = 62) -> bytes:
    buf = bytearray(20)
    buf[0:4] = b"\x7fELF"
    buf[4] = 2  # ELFCLASS64
    buf[5] = ei_data
    buf[6] = 1  # EV_CURRENT
    struct.pack_into("<HH", buf, 16, e_type, e_machine)
    return bytes(buf)


def _parse_elf64_sections_and_loads(
    data: bytes,
) -> tuple[int, dict[str, tuple[int, int, int, int, bytes]], list[tuple[int, int, int, int, int, int, int]]]:
    if data[:4] != b"\x7fELF" or data[4] != 2:
        raise AssertionError("expected ELF64 binary")
    e_type = struct.unpack_from("<H", data, 16)[0]
    e_phoff, e_shoff = struct.unpack_from("<QQ", data, 32)
    e_phentsize, e_phnum, e_shentsize, e_shnum, e_shstrndx = struct.unpack_from("<HHHHH", data, 54)

    loads = []
    for i in range(e_phnum):
        off = e_phoff + i * e_phentsize
        p_type, p_flags, p_offset, p_vaddr, p_paddr, p_filesz, p_memsz, p_align = struct.unpack_from(
            "<IIQQQQQQ", data, off
        )
        if p_type == 1:  # PT_LOAD
            loads.append((p_offset, p_vaddr, p_paddr, p_filesz, p_memsz, p_flags, p_align))

    shdrs = []
    for i in range(e_shnum):
        off = e_shoff + i * e_shentsize
        sh_name, sh_type, sh_flags, sh_addr, sh_offset, sh_size = struct.unpack_from("<IIQQQQ", data, off)
        shdrs.append((sh_name, sh_type, sh_flags, sh_addr, sh_offset, sh_size))

    _, _, _, _, shstr_off, shstr_size = shdrs[e_shstrndx]
    shstrtab = data[shstr_off : shstr_off + shstr_size]

    sections = {}
    for sh_name, sh_type, sh_flags, sh_addr, sh_offset, sh_size in shdrs:
        end = shstrtab.find(b"\x00", sh_name)
        name = shstrtab[sh_name:end].decode("utf-8", errors="replace")
        if name == MBUCKETS_SECTION_NAME and name in sections:
            raise AssertionError(f"duplicate {name} section")
        sec_data = b"" if sh_type == 8 else data[sh_offset : sh_offset + sh_size]
        sections[name] = (sh_type, sh_flags, sh_addr, sh_size, sec_data)

    return e_type, sections, loads


class TestReadElfHeader(unittest.TestCase):
    def test_missing_binary_propagates_file_not_found(self):
        with tempfile.TemporaryDirectory() as tmp, self.assertRaises(FileNotFoundError):
            embed_mbuckets_section(Path(tmp) / "missing")

    def test_non_elf(self):
        with tempfile.TemporaryDirectory() as tmp:
            short_file = Path(tmp) / "short"
            short_file.write_bytes(b"\x7fELF")
            self.assertIsNone(read_elf_header(short_file))

            text_file = Path(tmp) / "script.sh"
            text_file.write_bytes(b"#!/bin/sh\necho hello world\n")
            self.assertIsNone(read_elf_header(text_file))

    def test_big_endian_elf_raises(self):
        with tempfile.TemporaryDirectory() as tmp:
            p = Path(tmp) / "be.elf"
            p.write_bytes(_make_elf_header(ei_data=2, e_type=2, e_machine=62))
            with self.assertRaises(Exit):
                read_elf_header(p)

    def test_skips_relocatable_and_reads_exec_dyn(self):
        with tempfile.TemporaryDirectory() as tmp:
            rel = Path(tmp) / "obj.o"
            rel.write_bytes(_make_elf_header(ei_data=1, e_type=1, e_machine=62))
            self.assertIsNone(read_elf_header(rel))

            exe = Path(tmp) / "exe"
            exe.write_bytes(_make_elf_header(ei_data=1, e_type=2, e_machine=62))
            self.assertEqual(read_elf_header(exe), (2, 62))

            pie = Path(tmp) / "pie"
            pie.write_bytes(_make_elf_header(ei_data=1, e_type=3, e_machine=183))
            self.assertEqual(read_elf_header(pie), (3, 183))


class TestFindSymtabSymbolVma(unittest.TestCase):
    ALLOC_SECTION = "  [13] .bss NOBITS 0000000000100000 020000 400000 00 WA 0 0 8\n"

    @patch("tasks.libs.build.elf.subprocess.run")
    def test_ignores_dynsym_and_undef_and_parses_symtab(self, mock_run):
        mock_run.return_value = subprocess.CompletedProcess(
            ["readelf", "-SWs", "bin"],
            0,
            stdout=(
                f"{self.ALLOC_SECTION}"
                "Symbol table '.dynsym' contains 2 entries:\n"
                "   Num:    Value          Size Type    Bind   Vis      Ndx Name\n"
                "     1: 0000000000001234     8 OBJECT  GLOBAL DEFAULT   10 runtime.mbuckets\n"
                "\n"
                "Symbol table '.symtab' contains 3 entries:\n"
                "   Num:    Value          Size Type    Bind   Vis      Ndx Name\n"
                "     1: 0000000000000000     0 NOTYPE  GLOBAL DEFAULT  UND runtime.mbuckets\n"
                "     2: 0000000000405678     8 OBJECT  GLOBAL DEFAULT   13 runtime.mbuckets\n"
                "\n"
                "Symbol table '.other' contains 1 entries:\n"
                "     1: 0000000000999999     8 OBJECT  GLOBAL DEFAULT   13 runtime.mbuckets\n"
            ),
            stderr="",
        )
        has_symtab, vma = find_symtab_symbol_vma("bin")
        self.assertTrue(has_symtab)
        self.assertEqual(vma, 0x405678)

    @patch("tasks.libs.build.elf.subprocess.run")
    def test_no_symtab(self, mock_run):
        mock_run.return_value = subprocess.CompletedProcess(
            ["readelf", "-SWs", "bin"],
            0,
            stdout="Dynamic symbol information is not available for displaying symbols.\n",
            stderr="",
        )
        self.assertEqual(find_symtab_symbol_vma("bin"), (False, None))

    @patch("tasks.libs.build.elf.subprocess.run")
    def test_zero_vma_raises(self, mock_run):
        mock_run.return_value = subprocess.CompletedProcess(
            ["readelf", "-SWs", "bin"],
            0,
            stdout=(
                "Symbol table '.symtab' contains 1 entries:\n"
                "     1: 0000000000000000     8 OBJECT  GLOBAL DEFAULT   13 runtime.mbuckets\n"
            ),
            stderr="",
        )
        with self.assertRaises(Exit):
            find_symtab_symbol_vma("bin")

    @patch("tasks.libs.build.elf.subprocess.run")
    def test_duplicate_identical_vma_succeeds(self, mock_run):
        mock_run.return_value = subprocess.CompletedProcess(
            ["readelf", "-SWs", "bin"],
            0,
            stdout=(
                f"{self.ALLOC_SECTION}"
                "Symbol table '.symtab' contains 2 entries:\n"
                "     1: 0000000000405678     8 OBJECT  LOCAL  DEFAULT   13 runtime.mbuckets\n"
                "     2: 0000000000405678     8 OBJECT  GLOBAL DEFAULT   13 runtime.mbuckets\n"
            ),
            stderr="",
        )
        self.assertEqual(find_symtab_symbol_vma("bin"), (True, 0x405678))

    @patch("tasks.libs.build.elf.subprocess.run")
    def test_readelf_failure_raises(self, mock_run):
        mock_run.return_value = subprocess.CompletedProcess(["readelf", "-SWs", "bin"], 1, stdout="", stderr="bad elf")
        with self.assertRaises(Exit):
            find_symtab_symbol_vma("bin")

    @patch("tasks.libs.build.elf.subprocess.run")
    def test_invalid_hex_vma_raises(self, mock_run):
        mock_run.return_value = subprocess.CompletedProcess(
            ["readelf", "-SWs", "bin"],
            0,
            stdout=(
                "Symbol table '.symtab' contains 1 entries:\n"
                "     1: not_hex     8 OBJECT  GLOBAL DEFAULT   13 runtime.mbuckets\n"
            ),
            stderr="",
        )
        with self.assertRaises(Exit):
            find_symtab_symbol_vma("bin")

    @patch("tasks.libs.build.elf.subprocess.run")
    def test_ambiguous_vma_raises(self, mock_run):
        mock_run.return_value = subprocess.CompletedProcess(
            ["readelf", "-SWs", "bin"],
            0,
            stdout=(
                f"{self.ALLOC_SECTION}"
                "Symbol table '.symtab' contains 2 entries:\n"
                "     1: 0000000000100000     8 OBJECT  GLOBAL DEFAULT   13 runtime.mbuckets\n"
                "     2: 0000000000200000     8 OBJECT  GLOBAL DEFAULT   13 runtime.mbuckets\n"
            ),
            stderr="",
        )
        with self.assertRaisesRegex(Exit, "Ambiguous VMAs"):
            find_symtab_symbol_vma("bin")

    @patch("tasks.libs.build.elf.subprocess.run")
    def test_symbol_must_point_into_allocated_section(self, mock_run):
        for index, address, message in (
            ("ABS", 0x100000, "has no allocated section"),
            ("14", 0x100000, "has no allocated section"),
            ("13", 0x0FFFFF, "outside section"),
            ("13", 0x500000, "outside section"),
        ):
            with self.subTest(index=index, address=address):
                mock_run.return_value = subprocess.CompletedProcess(
                    ["readelf", "-SWs", "bin"],
                    0,
                    stdout=(
                        f"{self.ALLOC_SECTION}"
                        "  [14] .debug_info PROGBITS 0000000000000000 030000 000100 00 0 0 1\n"
                        "Symbol table '.symtab' contains 1 entry:\n"
                        f"     1: {address:016x}     8 OBJECT  GLOBAL DEFAULT   {index} runtime.mbuckets\n"
                    ),
                    stderr="",
                )
                with self.assertRaisesRegex(Exit, message):
                    find_symtab_symbol_vma("bin")


class TestResolveObjcopy(unittest.TestCase):
    @patch.dict(os.environ, {"OBJCOPY": "/custom/objcopy"}, clear=False)
    @patch("tasks.libs.build.elf.shutil.which", return_value="/custom/objcopy")
    def test_env_override(self, mock_which):
        self.assertEqual(resolve_objcopy(62), "/custom/objcopy")
        mock_which.assert_called_once_with("/custom/objcopy")

    @patch.dict(os.environ, {"OBJCOPY": ""}, clear=False)
    @patch("tasks.libs.build.elf.platform.machine", return_value="x86_64")
    @patch("tasks.libs.build.elf.shutil.which")
    def test_native_prefers_objcopy_cross_prefers_triplet(self, mock_which, _mock_machine):
        mock_which.side_effect = lambda cmd: f"/usr/bin/{cmd}" if cmd == "objcopy" else None
        self.assertEqual(resolve_objcopy(62), "/usr/bin/objcopy")
        mock_which.assert_called_once_with("objcopy")

        mock_which.reset_mock()
        mock_which.side_effect = lambda cmd: f"/usr/bin/{cmd}" if cmd == "aarch64-linux-gnu-objcopy" else None
        self.assertEqual(resolve_objcopy(183), "/usr/bin/aarch64-linux-gnu-objcopy")
        mock_which.assert_called_once_with("aarch64-linux-gnu-objcopy")

    @patch.dict(os.environ, {"OBJCOPY": "/missing/objcopy"}, clear=False)
    @patch("tasks.libs.build.elf.shutil.which", return_value=None)
    def test_invalid_env_override_raises(self, _mock_which):
        with self.assertRaises(Exit):
            resolve_objcopy(62)

    @patch.dict(os.environ, {"OBJCOPY": ""}, clear=False)
    @patch("tasks.libs.build.elf.platform.machine", return_value="x86_64")
    @patch("tasks.libs.build.elf.shutil.which", return_value=None)
    def test_not_found_raises(self, _mock_which, _mock_machine):
        with self.assertRaises(Exit):
            resolve_objcopy(183)


class TestEmbedMbucketsSectionMocked(unittest.TestCase):
    def test_rejects_non_elf(self):
        with tempfile.TemporaryDirectory() as tmp:
            p = Path(tmp) / "not_elf"
            p.write_text("hello")
            with self.assertRaisesRegex(Exit, "expected an ELF executable"):
                embed_mbuckets_section(p)

    @patch("tasks.libs.build.elf.shutil.which", return_value=None)
    @patch("tasks.libs.build.elf.read_elf_header", return_value=(2, 62))
    def test_missing_readelf_raises(self, _hdr, _which):
        with self.assertRaises(Exit):
            embed_mbuckets_section("bin")

    @patch("tasks.libs.build.elf.find_symtab_symbol_vma", return_value=(True, None))
    @patch("tasks.libs.build.elf.resolve_objcopy", return_value="/usr/bin/objcopy")
    @patch("tasks.libs.build.elf.shutil.which", return_value="/usr/bin/readelf")
    @patch("tasks.libs.build.elf.read_elf_header", return_value=(2, 62))
    def test_symtab_present_missing_symbol_raises(self, _hdr, _which, _oc, _sym):
        with self.assertRaises(Exit):
            embed_mbuckets_section("bin")

    @patch("tasks.libs.build.elf.subprocess.run")
    @patch("tasks.libs.build.elf.find_symtab_symbol_vma", return_value=(True, 0x12345678))
    @patch("tasks.libs.build.elf.resolve_objcopy", return_value="/usr/bin/objcopy")
    @patch("tasks.libs.build.elf.shutil.which", return_value="/usr/bin/readelf")
    @patch("tasks.libs.build.elf.read_elf_header", return_value=(2, 62))
    def test_cleans_up_temp_dir_on_objcopy_failure(self, _hdr, _which, _oc, _sym, mock_run):
        with tempfile.TemporaryDirectory() as tmp:
            bin_path = Path(tmp) / "bin"
            bin_path.write_bytes(b"orig")

            def fake_run(cmd, **_kwargs):
                Path(cmd[-1]).write_bytes(b"partial")
                return subprocess.CompletedProcess(cmd, 1, "", "boom")

            mock_run.side_effect = fake_run
            with self.assertRaises(Exit):
                embed_mbuckets_section(bin_path)
            mock_run.assert_called_once()
            out_path = Path(mock_run.call_args.args[0][-1])
            self.assertFalse(out_path.parent.exists())
            self.assertEqual(bin_path.read_bytes(), b"orig")


@unittest.skipUnless(
    sys.platform == "linux"
    and shutil.which("go") is not None
    and shutil.which("readelf") is not None
    and shutil.which("objcopy") is not None
    and shutil.which("strip") is not None,
    "Linux Go/binutils toolchain required",
)
@patch.dict(os.environ, {"OBJCOPY": "objcopy"})
class TestEmbedMbucketsSectionIntegration(unittest.TestCase):
    go_env: ClassVar[dict[str, str]]

    @classmethod
    def setUpClass(cls) -> None:
        super().setUpClass()
        env = {**os.environ, "GOENV": "off", "GOFLAGS": "", "GO111MODULE": "off", "GOOS": "linux", "GOARCH": ""}
        host_arch = subprocess.check_output(["go", "env", "GOHOSTARCH"], text=True, env=env).strip()
        if host_arch not in {"amd64", "arm64"}:
            raise unittest.SkipTest(f"ELF64 fixtures are supported on amd64 and arm64, not {host_arch}")
        cls.go_env = {**env, "GOARCH": host_arch}

    def _build_go_binary(
        self, tmp: Path, name: str, buildmode: str, ldflags: str = "", *, env: dict[str, str] | None = None
    ) -> Path:
        src = tmp / "main.go"
        src.write_text('package main\nimport "fmt"\nfunc main() { fmt.Println("ok") }\n')
        out = tmp / name
        cmd = ["go", "build", f"-buildmode={buildmode}"]
        if ldflags:
            cmd.append(f"-ldflags={ldflags}")
        cmd += ["-o", str(out), str(src)]
        subprocess.run(cmd, check=True, env=self.go_env | (env or {}))
        return out

    def _nm_mbuckets_vma(self, bin_path: Path) -> int:
        output = subprocess.check_output(["go", "tool", "nm", str(bin_path)], text=True, env=self.go_env)
        addresses = [
            int(line.split()[0], 16) for line in output.splitlines() if line.endswith(f" {MBUCKETS_SYMBOL_NAME}")
        ]
        self.assertEqual(len(addresses), 1, f"{bin_path}: expected a single {MBUCKETS_SYMBOL_NAME} symbol")
        self.assertNotEqual(addresses[0], 0)
        return addresses[0]

    def _assert_mbuckets_section(self, sections: dict[str, tuple[int, int, int, int, bytes]], expected_vma: int):
        self.assertIn(MBUCKETS_SECTION_NAME, sections)
        sh_type, sh_flags, _sh_addr, sh_size, sec_data = sections[MBUCKETS_SECTION_NAME]
        self.assertEqual(sh_type, 1)  # SHT_PROGBITS
        self.assertEqual(sh_flags & 0x2, 0)  # No SHF_ALLOC
        self.assertEqual(sh_size, 8)
        self.assertEqual(sec_data, struct.pack("<Q", expected_vma))

    def _assert_alloc_sections_preserved(self, raw_sections, got_sections):
        for name, (sh_type, sh_flags, sh_addr, sh_size, _) in raw_sections.items():
            if sh_flags & 0x2:
                self.assertIn(name, got_sections)
                g_type, g_flags, g_addr, g_size, _ = got_sections[name]
                self.assertEqual((g_addr, g_size), (sh_addr, sh_size), name)
                if name in (".text", ".rodata", ".gopclntab", ".data", ".bss", ".noptrdata", ".noptrbss"):
                    self.assertEqual((g_type, g_flags), (sh_type, sh_flags), name)

    def _assert_loads_match(self, raw_loads, got_loads):
        self.assertEqual(len(raw_loads), len(got_loads))
        for (ro, rv, rp, rf, rm, rfl, ra), (go, gv, gp, gf, gm, gfl, ga) in zip(raw_loads, got_loads, strict=True):
            self.assertEqual((ro, rv, rp, rm, rfl, ra), (go, gv, gp, gm, gfl, ga))
            # Go's internal linker pads PT_LOAD[RW].Filesz to .bss alignment; GNU objcopy trims that trailing NOBITS padding.
            self.assertLessEqual(gf, rf)
            self.assertLess(rf - gf, 32)

    def _verify_mode(self, buildmode: str, want_etype: int):
        with tempfile.TemporaryDirectory() as tmp_str:
            tmp = Path(tmp_str)
            bin_path = self._build_go_binary(tmp, f"app_{buildmode}", buildmode)

            expected_vma = self._nm_mbuckets_vma(bin_path)

            raw_etype, raw_sections, raw_loads = _parse_elf64_sections_and_loads(bin_path.read_bytes())
            self.assertEqual(raw_etype, want_etype)
            build_id_names = [n for n in (".note.gnu.build-id", ".note.go.buildid") if n in raw_sections]
            self.assertTrue(build_id_names, "expected at least one build-id note section")

            def assert_preserved(baseline_loads):
                etype, sections, loads = _parse_elf64_sections_and_loads(bin_path.read_bytes())
                self.assertEqual(etype, want_etype)
                self._assert_mbuckets_section(sections, expected_vma)
                if baseline_loads is None:
                    self._assert_loads_match(raw_loads, loads)
                else:
                    self.assertEqual(baseline_loads, loads)
                self._assert_alloc_sections_preserved(raw_sections, sections)
                self.assertEqual(raw_sections[".text"], sections[".text"])
                for note in build_id_names:
                    self.assertEqual(raw_sections[note], sections[note])
                return loads

            # Make binary read-only to confirm atomic temp-output objcopy succeeds
            os.chmod(bin_path, 0o555)
            embed_mbuckets_section(bin_path)
            self.assertEqual(bin_path.stat().st_mode & 0o777, 0o555)
            emb_loads = assert_preserved(None)

            # Re-embedding must replace a stale payload, not skip an existing section.
            os.chmod(bin_path, 0o755)
            stale_path = tmp / "stale.bin"
            stale_path.write_bytes(b"\0" * 8)  # Zero cannot be the expected VMA.
            subprocess.run(
                ["objcopy", "--update-section", f"{MBUCKETS_SECTION_NAME}={stale_path}", str(bin_path)], check=True
            )
            embed_mbuckets_section(bin_path)
            assert_preserved(emb_loads)

            # Simulated Omnibus strip sequence
            dbg_path = tmp / f"app_{buildmode}.dbg"
            subprocess.run(["objcopy", "--only-keep-debug", str(bin_path), str(dbg_path)], check=True)
            subprocess.run(["strip", "--strip-debug", "--strip-unneeded", str(bin_path)], check=True)
            subprocess.run(["objcopy", f"--add-gnu-debuglink={dbg_path}", str(bin_path)], check=True)

            self.assertEqual(find_symtab_symbol_vma(bin_path, MBUCKETS_SYMBOL_NAME), (False, None))
            assert_preserved(emb_loads)

            proc = subprocess.run([str(bin_path)], capture_output=True, text=True, check=True)
            self.assertEqual(proc.stdout.strip(), "ok")

    def test_buildmode_exe_and_pie(self):
        self._verify_mode("exe", 2)  # ET_EXEC
        self._verify_mode("pie", 3)  # ET_DYN

    def _verify_embed_then_strip(self, bin_path: Path):
        expected_vma = self._nm_mbuckets_vma(bin_path)
        embed_mbuckets_section(bin_path, strip=True)

        _, sections, _ = _parse_elf64_sections_and_loads(bin_path.read_bytes())
        self.assertNotIn(".symtab", sections)
        self._assert_mbuckets_section(sections, expected_vma)
        proc = subprocess.run([str(bin_path)], capture_output=True, text=True, check=True)
        self.assertEqual(proc.stdout.strip(), "ok")

    def test_embed_then_strip(self):
        with tempfile.TemporaryDirectory() as tmp:
            self._verify_embed_then_strip(self._build_go_binary(Path(tmp), "app", "exe"))

    def test_embed_then_strip_externally_linked_static_binary(self):
        cc = shutil.which("cc")
        if cc is None:
            self.skipTest("a native C compiler is required for external static linking")
        with tempfile.TemporaryDirectory() as tmp:
            probe = subprocess.run(
                [cc, "-static", "-x", "c", "-", "-o", str(Path(tmp) / "static-toolchain-check")],
                input="int main(void) { return 0; }\n",
                capture_output=True,
                text=True,
            )
            if probe.returncode != 0:
                self.skipTest(f"native C compiler cannot link statically: {probe.stderr.strip()}")
            bin_path = self._build_go_binary(
                Path(tmp),
                "app_static",
                "exe",
                "-linkmode=external -extldflags=-static",
                env={"CGO_ENABLED": "1", "CC": cc},
            )
            _, sections, _ = _parse_elf64_sections_and_loads(bin_path.read_bytes())
            self.assertNotIn(".interp", sections)
            self._verify_embed_then_strip(bin_path)

    def test_rejects_linker_stripped_input(self):
        with tempfile.TemporaryDirectory() as tmp:
            bin_path = self._build_go_binary(Path(tmp), "app_stripped", "exe", ldflags="-s -w")
            with self.assertRaisesRegex(Exit, "has no .symtab"):
                embed_mbuckets_section(bin_path, strip=True)
