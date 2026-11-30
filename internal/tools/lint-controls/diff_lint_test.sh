#!/usr/bin/env bash
# Hermetic planted-violation controls for diff-scoped Go lint rules.
#
# Runs the pinned //internal/tools:golangci-lint binary against
# golangci-diff.yml in a scratch Go module with a local fake
# github.com/stretchr/testify module and a unified diff (--new-from-patch),
# requiring neither network access nor host git inside the Bazel sandbox.
set -euo pipefail
GOLANGCI_LINT="$(cd "$(dirname "$1")" && pwd -P)/$(basename "$1")"
DIFF_CONFIG="$(cd "$(dirname "$2")" && pwd -P)/$(basename "$2")"
RUNFILES_ROOT="$(pwd -P)"

TMP_ROOT="$(cd "$(mktemp -d "${TEST_TMPDIR:-/tmp}/diff-lint.XXXXXX")" && pwd -P)"
trap 'rm -rf "$TMP_ROOT"' EXIT
setup_module() {
    local mod="$1"
    local mode="$2"
    local patch_file="$3"

    mkdir -p "$mod/fake-testify/assert" "$mod/fake-testify/require"

    cat > "$mod/fake-testify/go.mod" <<'EOF'
module github.com/stretchr/testify

go 1.24
EOF

    cat > "$mod/fake-testify/assert/assert.go" <<'EOF'
package assert

type TestingT interface {
	Errorf(format string, args ...any)
}

func NoError(t TestingT, err error, msgAndArgs ...any) bool {
	return err == nil
}
EOF

    cat > "$mod/fake-testify/require/require.go" <<'EOF'
package require

type TestingT interface {
	Errorf(format string, args ...any)
	FailNow()
}

func NoError(t TestingT, err error, msgAndArgs ...any) {
	if err != nil {
		t.FailNow()
	}
}
EOF

    cat > "$mod/go.mod" <<'EOF'
module example.com/diffcontrol

go 1.24

require github.com/stretchr/testify v0.0.0

replace github.com/stretchr/testify => ./fake-testify
EOF

    cat > "$mod/sample_test.go" <<'EOF'
package diffcontrol

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLegacyBaseline(t *testing.T) {
	err := errors.New("boom")
	assert.NoError(t, err)
	t.Log("after baseline error check")
}

func TestCompliantExisting(t *testing.T) {
	var err error
	require.NoError(t, err)
	t.Log("after compliant error check")
}
EOF

    if [ "$mode" = "violation" ]; then
        cat >> "$mod/sample_test.go" <<'EOF'

func TestAddedViolation(t *testing.T) {
	var err error
	assert.NoError(t, err)
	t.Log("after added error check")
}
EOF
        cat > "$patch_file" <<'EOF'
diff --git a/sample_test.go b/sample_test.go
--- a/sample_test.go
+++ b/sample_test.go
@@ -21,0 +22,6 @@
+
+func TestAddedViolation(t *testing.T) {
+	var err error
+	assert.NoError(t, err)
+	t.Log("after added error check")
+}
EOF
    else
        cat >> "$mod/sample_test.go" <<'EOF'

func TestAddedCompliant(t *testing.T) {
	var err error
	require.NoError(t, err)
	t.Log("after added error check")
}
EOF
        cat > "$patch_file" <<'EOF'
diff --git a/sample_test.go b/sample_test.go
--- a/sample_test.go
+++ b/sample_test.go
@@ -21,0 +22,6 @@
+
+func TestAddedCompliant(t *testing.T) {
+	var err error
+	require.NoError(t, err)
+	t.Log("after added error check")
+}
EOF
    fi
}

run_golangci_cmd() {
    local workdir="$1"
    shift
    (
        cd "$RUNFILES_ROOT"
        BUILD_WORKING_DIRECTORY="$workdir" \
        CGO_ENABLED="0" \
        GOWORK="off" \
        GOCACHE="$TMP_ROOT/gocache" \
        GOLANGCI_LINT_CACHE="$TMP_ROOT/golangci-cache" \
        GOPATH="$TMP_ROOT/gopath" \
        HOME="$TMP_ROOT/home" \
        GOPROXY="off" \
        GOSUMDB="off" \
            "$GOLANGCI_LINT" "$@"
    )
}

run_golangci() {
    local mod="$1"
    local config="$2"
    local patch_file="$3"
    run_golangci_cmd "$mod" run -c "$config" --new-from-patch="$patch_file" ./...
}

# 1. Negative control: newly added assert.NoError must fail with testifylint
# while the pre-existing baseline call on line 13 is ignored.
VIOLATION_MOD="$TMP_ROOT/violation"
VIOLATION_PATCH="$TMP_ROOT/violation.patch"
setup_module "$VIOLATION_MOD" violation "$VIOLATION_PATCH"
set +e
OUT="$(run_golangci "$VIOLATION_MOD" "$DIFF_CONFIG" "$VIOLATION_PATCH" 2>&1)"
STATUS=$?
set -e
if [ "$STATUS" -eq 0 ]; then
    echo "FAIL: expected planted assert.NoError to fail, got exit 0:" >&2
    echo "$OUT" >&2
    exit 1
fi
if ! grep -q "testifylint" <<< "$OUT"; then
    echo "FAIL: expected testifylint diagnostic, got:" >&2
    echo "$OUT" >&2
    exit 1
fi
if ! grep -q "require-error" <<< "$OUT"; then
    echo "FAIL: expected require-error diagnostic, got:" >&2
    echo "$OUT" >&2
    exit 1
fi
if grep -q "sample_test.go:13:" <<< "$OUT"; then
    echo "FAIL: legacy baseline line 13 should not be reported under --new-from-patch:" >&2
    echo "$OUT" >&2
    exit 1
fi
if ! grep -q "sample_test.go:25:" <<< "$OUT"; then
    echo "FAIL: expected newly added call on sample_test.go:25 to be reported, got:" >&2
    echo "$OUT" >&2
    exit 1
fi

# 2. Positive control: replacing the new call with require.NoError must pass.
COMPLIANT_MOD="$TMP_ROOT/compliant"
COMPLIANT_PATCH="$TMP_ROOT/compliant.patch"
setup_module "$COMPLIANT_MOD" compliant "$COMPLIANT_PATCH"
if ! OUT="$(run_golangci "$COMPLIANT_MOD" "$DIFF_CONFIG" "$COMPLIANT_PATCH" 2>&1)"; then
    echo "FAIL: expected compliant diff to pass, got:" >&2
    echo "$OUT" >&2
    exit 1
fi

# 3. Config-validation controls: valid config passes `config verify` + `linters`;
# missing, malformed YAML, unsupported setting, and unknown linter fail closed.
if ! OUT="$(run_golangci_cmd "$COMPLIANT_MOD" config verify -c "$DIFF_CONFIG" 2>&1)"; then
  echo "FAIL: valid golangci-diff.yml failed config verify:" >&2
  echo "$OUT" >&2
  exit 1
fi
if ! OUT="$(run_golangci_cmd "$COMPLIANT_MOD" linters -c "$DIFF_CONFIG" 2>&1)"; then
  echo "FAIL: valid golangci-diff.yml failed linters resolution:" >&2
  echo "$OUT" >&2
  exit 1
fi

set +e
run_golangci "$COMPLIANT_MOD" "$TMP_ROOT/nonexistent.yml" "$COMPLIANT_PATCH" >/dev/null 2>&1
MISSING_STATUS=$?
set -e
if [ "$MISSING_STATUS" -eq 0 ]; then
  echo "FAIL: expected missing config to fail closed, got exit 0" >&2
  exit 1
fi

BAD_YAML="$TMP_ROOT/bad_yaml.yml"
printf 'not: [valid: yaml\n' > "$BAD_YAML"
set +e
run_golangci_cmd "$COMPLIANT_MOD" config verify -c "$BAD_YAML" >/dev/null 2>&1
BAD_YAML_STATUS=$?
set -e
if [ "$BAD_YAML_STATUS" -eq 0 ]; then
  echo "FAIL: expected config verify to reject malformed YAML" >&2
  exit 1
fi

BAD_SCHEMA="$TMP_ROOT/bad_schema.yml"
printf 'version: "2"\nunsupported_setting: true\n' > "$BAD_SCHEMA"
set +e
run_golangci_cmd "$COMPLIANT_MOD" config verify -c "$BAD_SCHEMA" >/dev/null 2>&1
BAD_SCHEMA_STATUS=$?
set -e
if [ "$BAD_SCHEMA_STATUS" -eq 0 ]; then
  echo "FAIL: expected config verify to reject unsupported setting" >&2
  exit 1
fi

BAD_LINTER="$TMP_ROOT/bad_linter.yml"
printf 'version: "2"\nlinters:\n  enable:\n    - totally_nonexistent_linter_xyz\n' > "$BAD_LINTER"
set +e
run_golangci_cmd "$COMPLIANT_MOD" linters -c "$BAD_LINTER" >/dev/null 2>&1
BAD_LINTER_STATUS=$?
set -e
if [ "$BAD_LINTER_STATUS" -eq 0 ]; then
  echo "FAIL: expected linters resolution to reject unknown linter" >&2
  exit 1
fi

echo "PASS: diff_lint_test (negative, positive, and fail-closed config controls)"
