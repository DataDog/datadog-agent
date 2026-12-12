"""Keep Health Platform reporting imports separate from implementation wiring."""

from __future__ import annotations

import json
import os
import re
import subprocess
from collections.abc import Iterable
from pathlib import Path
from tempfile import TemporaryDirectory

REPO_ROOT = Path(__file__).resolve().parents[3]
SCANNED_DIRS = (Path("cmd"), Path("comp"), Path("pkg"))
POLICY_DOC = "doc/how-to/healthplatform/reporting-without-dependency-bloat.md"
HEALTHPLATFORM = "github.com/DataDog/datadog-agent/comp/healthplatform"
HEALTHPLATFORM_DIR = Path("comp/healthplatform")
REPORTING_INTERFACES = {f"{HEALTHPLATFORM}/{component}/def" for component in ("store", "runner")}
INTERFACE_DIRS = {HEALTHPLATFORM_DIR / component / "def" for component in ("store", "runner")}
WIRING_PARTS = {"fx", "fx-noop", "impl", "noop-impl"}

GO_PARSER = r'''
package main

import (
	"encoding/json"
	"fmt"
	"go/build/constraint"
	"go/parser"
	"go/token"
	"io"
	"os"
	"strconv"
	"strings"
)

type input struct {
	Path   string
	Source string
}

type imported struct {
	Path string
	Line int
}

type output struct {
	Imports  []imported
	Comments []string
}

func run() error {
	decoder := json.NewDecoder(os.Stdin)
	encoder := json.NewEncoder(os.Stdout)
	for {
		var in input
		if err := decoder.Decode(&in); err == io.EOF {
			return nil
		} else if err != nil {
			return err
		}
		positions := token.NewFileSet()
		file, err := parser.ParseFile(positions, in.Path, in.Source, parser.ParseComments|parser.AllErrors|parser.SkipObjectResolution)
		if err != nil {
			return fmt.Errorf("%s: cannot parse Go input: %w", in.Path, err)
		}
		out := output{Imports: []imported{}, Comments: []string{}}
		for _, spec := range file.Imports {
			path, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				return fmt.Errorf("%s: cannot parse Go input: %w", in.Path, err)
			}
			out.Imports = append(out.Imports, imported{Path: path, Line: positions.PositionFor(spec.Pos(), false).Line})
		}
		seenBuildConstraint := false
		for _, group := range file.Comments {
			for _, comment := range group.List {
				if comment.Pos() >= file.Package {
					continue
				}
				position := positions.PositionFor(comment.Pos(), false)
				lineStart := strings.LastIndex(in.Source[:position.Offset], "\n") + 1
				if strings.TrimSpace(in.Source[lineStart:position.Offset]) != "" {
					continue
				}
				commentText, _, _ := strings.Cut(in.Source[position.Offset:], "\n")
				commentText = strings.TrimSpace(commentText)
				if constraint.IsGoBuild(commentText) {
					if seenBuildConstraint {
						return fmt.Errorf("%s:%d: multiple //go:build constraints", in.Path, position.Line)
					}
					seenBuildConstraint = true
					if _, err := constraint.Parse(commentText); err != nil {
						return fmt.Errorf("%s:%d: cannot parse build constraint: %w", in.Path, position.Line, err)
					}
				}
				out.Comments = append(out.Comments, commentText)
			}
		}
		if err := encoder.Encode(out); err != nil {
			return err
		}
	}
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
'''


def _parse_go_files(root: Path, files: list[Path]) -> list[dict]:
    with TemporaryDirectory(prefix="healthplatform-imports-") as directory:
        helper = Path(directory) / "parser.go"
        helper.write_text(GO_PARSER, encoding="utf-8")
        with (Path(directory) / "inputs.json").open("w+", encoding="utf-8") as inputs:
            for path in files:
                source = path.read_bytes().decode("utf-8")
                json.dump({"Path": path.relative_to(root).as_posix(), "Source": source}, inputs)
                inputs.write("\n")
            inputs.seek(0)
            result = subprocess.run(
                ["go", "run", str(helper)],
                stdin=inputs,
                capture_output=True,
                text=True,
                encoding="utf-8",
                cwd=REPO_ROOT,
                env=os.environ | {"GOOS": "", "GOARCH": "", "GOFLAGS": "", "GOWORK": "off"},
                check=False,
            )
        if result.returncode:
            raise ValueError(f"Go parser failed: {result.stderr.strip()}")
        parsed = [json.loads(line) for line in result.stdout.splitlines()]
        if len(parsed) != len(files):
            raise ValueError("Go parser did not return a result for every input")
        return parsed


def _raise_walk_error(error: OSError) -> None:
    raise error


def _go_files(root: Path, paths: Iterable[Path] | None) -> list[Path]:
    files = set()
    for selected in SCANNED_DIRS if paths is None else paths:
        path = root / selected
        if not path.resolve().is_relative_to(root):
            raise ValueError(f"{path}: input must be inside {root}")
        if not path.exists():
            raise ValueError(f"{path}: input does not exist")
        if path.is_dir():
            found = []
            for directory, _, names in os.walk(path, onerror=_raise_walk_error):
                found.extend(Path(directory) / name for name in names if name.endswith(".go"))
            if not found:
                raise ValueError(f"{path}: input contains no Go files")
            files.update(found)
        elif path.is_file() and path.suffix == ".go":
            files.add(path)
        else:
            raise ValueError(f"{path}: expected a Go file or directory")
    if not files:
        raise ValueError("no Go inputs selected")
    return sorted(files)


def _test_only(file: Path, comments: list[str]) -> bool:
    if file.name.endswith("_test.go"):
        return True
    for comment in comments:
        directive = re.fullmatch(r"//go:build[ \t]+([^\r\n]+)", comment)
        if directive is None:
            continue
        expression = directive.group(1)
        # Only exempt conjunctions that require test; test || linux must still be checked.
        if re.fullmatch(r"!?[\w.]+(?:\s*&&\s*!?[\w.]+)*", expression.strip()):
            if "test" in (tag.strip() for tag in expression.split("&&")):
                return True
    return False


def _is_wiring_import(import_path: str) -> bool:
    return any(part in WIRING_PARTS or part.startswith("impl-") for part in import_path.split("/"))


def _is_composition(file: Path) -> bool:
    if file.is_relative_to("cmd") or file.is_relative_to("pkg/cli/subcommands/check"):
        return True
    return file.is_relative_to(HEALTHPLATFORM_DIR) and not file.is_relative_to(HEALTHPLATFORM_DIR / "issues")


def _violation(file: Path, import_path: str) -> str | None:
    healthplatform_import = import_path == HEALTHPLATFORM or import_path.startswith(HEALTHPLATFORM + "/")
    if any(file.is_relative_to(directory) for directory in INTERFACE_DIRS):
        if (
            _is_wiring_import(import_path)
            or import_path in {"go.uber.org/fx", "github.com/DataDog/datadog-agent/pkg/util/fxutil"}
            or (healthplatform_import and import_path not in REPORTING_INTERFACES)
        ):
            return "reporting interfaces must not depend on implementation, Fx wiring, or issue modules"
    if (
        healthplatform_import
        and (import_path == HEALTHPLATFORM or _is_wiring_import(import_path))
        and not _is_composition(file)
    ):
        return "receive store/def or runner/def through injection; construct Health Platform only in composition roots"
    return None


def lint(root: Path = REPO_ROOT, paths: Iterable[Path] | None = None) -> list[str]:
    """Parse every selected Go file regardless of build tags; return import violations or raise on invalid inputs."""
    root = root.resolve()
    errors = []
    files = _go_files(root, paths)
    for path, parsed in zip(files, _parse_go_files(root, files), strict=True):
        file = path.relative_to(root)
        if _test_only(file, parsed["Comments"]) and not any(
            file.is_relative_to(directory) for directory in INTERFACE_DIRS
        ):
            continue
        for spec in parsed["Imports"]:
            import_path = spec["Path"]
            reason = _violation(file, import_path)
            if reason:
                errors.append(f"{file.as_posix()}:{spec['Line']}: {import_path}: {reason}")
    return errors
