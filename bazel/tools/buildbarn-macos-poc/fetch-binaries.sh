#!/usr/bin/env bash
set -euo pipefail

# Build pinned classic-CAS darwin_arm64 Buildbarn binaries into WORK_DIR.noindex/bin/.
# Revisions match dd-source's classic REv2 schema (contentAddressableStorage / actionCache /
# initialSizeClassCache) while including macOS NFSv4.0 & NFSv4.1 support, hiddenFilesPattern,
# readFallback (with disableFindMissingReplication), existenceCaching, completenessChecking,
# and dataIntegrityValidationCache.

BB_STORAGE_REPO_URL="https://github.com/buildbarn/bb-storage.git"
BB_STORAGE_COMMIT="025ab8081c7f70bc1ca6d2d6ba746ce6c7246b5c"

BB_RE_REPO_URL="https://github.com/buildbarn/bb-remote-execution.git"
BB_RE_COMMIT="1fbffdc417797f6afdb7f67b1f0d5cc27352db43"

WORK_DIR="${WORK_DIR:-$HOME/.cache/buildbarn-macos-poc.noindex}"
FORCE=0

usage() {
  cat <<'EOF'
Usage: fetch-binaries.sh [--work-dir <path.noindex>] [--force]

Builds pinned darwin/arm64 Buildbarn binaries (bb_storage, bb_scheduler,
bb_worker, bb_runner) into <WORK_DIR>/bin and writes manifest.json.

Environment overrides:
  WORK_DIR                   State root (must end in .noindex; default: ~/.cache/buildbarn-macos-poc.noindex)
  BB_STORAGE_LOCAL_REPO      Optional local git clone of bb-storage to export from
  BB_RE_LOCAL_REPO           Optional local git clone of bb-remote-execution to export from
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --work-dir)
      WORK_DIR="$2"
      shift 2
      ;;
    --force)
      FORCE=1
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      >&2 echo "Unknown argument: $1"
      usage >&2
      exit 2
      ;;
  esac
done

if [[ "$(uname -s)" != "Darwin" || "$(uname -m)" != "arm64" ]]; then
  >&2 echo "Error: this PoC requires macOS arm64 (found $(uname -s)/$(uname -m))."
  exit 1
fi

if [[ "$WORK_DIR" != *.noindex ]]; then
  >&2 echo "Error: WORK_DIR must end with .noindex to exclude Spotlight indexing (got: $WORK_DIR)."
  exit 1
fi

BIN_DIR="$WORK_DIR/bin"
SRC_DIR="$WORK_DIR/src"
MANIFEST="$BIN_DIR/manifest.json"
mkdir -p "$BIN_DIR" "$SRC_DIR"
touch "$WORK_DIR/.metadata_never_index"

check_manifest() {
  [[ -f "$MANIFEST" ]] || return 1
  local bin
  for bin in bb_storage bb_scheduler bb_worker bb_runner; do
    [[ -x "$BIN_DIR/$bin" ]] || return 1
  done
  python3 - "$MANIFEST" "$BIN_DIR" "$BB_STORAGE_COMMIT" "$BB_RE_COMMIT" <<'PY'
import hashlib, json, os, sys
manifest_path, bin_dir, exp_storage, exp_re = sys.argv[1:5]
with open(manifest_path, encoding="utf-8") as fh:
    data = json.load(fh)
if data.get("bb_storage_commit") != exp_storage or data.get("bb_remote_execution_commit") != exp_re:
    sys.exit(1)
binaries = data.get("binaries", {})
for name in ("bb_storage", "bb_scheduler", "bb_worker", "bb_runner"):
    path = os.path.join(bin_dir, name)
    if not os.path.isfile(path):
        sys.exit(1)
    h = hashlib.sha256(open(path, "rb").read()).hexdigest()
    if binaries.get(name) != h:
        sys.exit(1)
PY
}

if [[ "$FORCE" -eq 0 ]] && check_manifest; then
  echo "Pinned Buildbarn binaries already up to date in $BIN_DIR"
  exit 0
fi

export_commit() {
  local name="$1" url="$2" commit="$3" local_repo="$4" dest="$5"
  if [[ -f "$dest/.pinned_commit" && "$(cat "$dest/.pinned_commit")" == "$commit" ]]; then
    return 0
  fi
  rm -rf "$dest"
  mkdir -p "$dest"

  if [[ -n "$local_repo" && -d "$local_repo/.git" ]] && git -C "$local_repo" cat-file -e "$commit^{commit}" 2>/dev/null; then
    echo "Exporting $name@$commit from local repo $local_repo ..."
    git -C "$local_repo" archive "$commit" | tar -x -C "$dest"
    printf '%s' "$commit" >"$dest/.pinned_commit"
    return 0
  fi

  local mirror="$SRC_DIR/$name.git"
  if [[ ! -d "$mirror" ]]; then
    echo "Cloning $name from $url ..."
    git clone --bare --filter=blob:none "$url" "$mirror"
  fi
  if ! git -C "$mirror" cat-file -e "$commit^{commit}" 2>/dev/null; then
    echo "Fetching $name@$commit ..."
    git -C "$mirror" fetch --depth=1 origin "$commit"
  fi
  git -C "$mirror" archive "$commit" | tar -x -C "$dest"
  printf '%s' "$commit" >"$dest/.pinned_commit"
}

LOCAL_BB_STORAGE="${BB_STORAGE_LOCAL_REPO:-$HOME/REPOS/bb-storage}"
LOCAL_BB_RE="${BB_RE_LOCAL_REPO:-$HOME/REPOS/bb-remote-execution}"

export_commit "bb-storage" "$BB_STORAGE_REPO_URL" "$BB_STORAGE_COMMIT" "$LOCAL_BB_STORAGE" "$SRC_DIR/bb-storage"
export_commit "bb-remote-execution" "$BB_RE_REPO_URL" "$BB_RE_COMMIT" "$LOCAL_BB_RE" "$SRC_DIR/bb-remote-execution"

# Buildbarn patches golang.org/x/sys (O_SEARCH on darwin) via its Bazel module overrides,
# so build with Bazel using isolated output bases inside WORK_DIR.noindex.
build_with_bazel() {
  local repo_dir="$1" out_base="$2"
  shift 2
  (
    cd "$repo_dir"
    bazel --output_base="$out_base" --max_idle_secs=5 build "$@"
    bazel --output_base="$out_base" shutdown >/dev/null 2>&1 || true
  )
}

echo "Building bb_storage (darwin/arm64 via Bazel) ..."
build_with_bazel "$SRC_DIR/bb-storage" "$WORK_DIR/src-outbase-storage" //cmd/bb_storage:bb_storage
cp -f "$SRC_DIR/bb-storage/bazel-bin/cmd/bb_storage/bb_storage_/bb_storage" "$BIN_DIR/bb_storage"
chmod 755 "$BIN_DIR/bb_storage"

echo "Building bb_scheduler, bb_worker, bb_runner (darwin/arm64 via Bazel) ..."
build_with_bazel "$SRC_DIR/bb-remote-execution" "$WORK_DIR/src-outbase-re" \
  //cmd/bb_scheduler:bb_scheduler \
  //cmd/bb_worker:bb_worker \
  //cmd/bb_runner:bb_runner
for bin in bb_scheduler bb_worker bb_runner; do
  cp -f "$SRC_DIR/bb-remote-execution/bazel-bin/cmd/$bin/${bin}_/$bin" "$BIN_DIR/$bin"
  chmod 755 "$BIN_DIR/$bin"
done

python3 - "$MANIFEST" "$BIN_DIR" "$BB_STORAGE_COMMIT" "$BB_RE_COMMIT" <<'PY'
import hashlib, json, os, sys
manifest_path, bin_dir, storage_commit, re_commit = sys.argv[1:5]
binaries = {}
for name in ("bb_storage", "bb_scheduler", "bb_worker", "bb_runner"):
    path = os.path.join(bin_dir, name)
    binaries[name] = hashlib.sha256(open(path, "rb").read()).hexdigest()
payload = {
    "arch": "darwin/arm64",
    "bb_storage_commit": storage_commit,
    "bb_remote_execution_commit": re_commit,
    "binaries": binaries,
}
with open(manifest_path, "w", encoding="utf-8") as fh:
    json.dump(payload, fh, indent=2, sort_keys=True)
    fh.write("\n")
PY

echo "Built pinned Buildbarn binaries in $BIN_DIR (manifest: $MANIFEST)"
