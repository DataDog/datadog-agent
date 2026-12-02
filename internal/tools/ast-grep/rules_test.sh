#!/usr/bin/env bash
# Runs the native ast-grep YAML rule test suite against the hermetic Bazel binary.
set -euo pipefail

AST_GREP="$(cd "$(dirname "$1")" && pwd -P)/$(basename "$1")"
SGCONFIG_DIR="$(cd "$(dirname "$2")" && pwd -P)"

TMP_ROOT="$(cd "$(mktemp -d "${TEST_TMPDIR:-/tmp}/ast-grep-rules.XXXXXX")" && pwd -P)"
trap 'rm -rf "$TMP_ROOT"' EXIT

# Dereference Bazel runfile symlinks (-L) into a real directory mirroring the
# production layout: ast-grep skips symlinked rule/test files by default.
mkdir -p "$TMP_ROOT/internal/tools/ast-grep"
cp -RL "$SGCONFIG_DIR/rules" "$TMP_ROOT/internal/tools/ast-grep/rules"
cp -RL "$SGCONFIG_DIR/tests" "$TMP_ROOT/internal/tools/ast-grep/tests"
cp -L "$SGCONFIG_DIR/$(basename "$2")" "$TMP_ROOT/internal/tools/ast-grep/sgconfig.yml"

"$AST_GREP" test --skip-snapshot-tests -c "$TMP_ROOT/internal/tools/ast-grep/sgconfig.yml"
echo "PASS: ast-grep rules_test (native YAML fixtures)"
