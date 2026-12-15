#!/usr/bin/env bash

set -eo pipefail

# Ensure the build keychain is destroyed on exit (normal, signal, or timeout).
# This makes cleanup self-contained so it works from both CI and Bazel.
trap 'security delete-keychain "$KEYCHAIN_NAME" 2>/dev/null || true' EXIT

if [ "${SIGN:-false}" = true ]; then
    echo "Signing enabled"
else
    echo "Signing disabled"
fi

# --- Setup environment ---
unset OMNIBUS_BASE_DIR
export INSTALL_DIR="$TMPDIR/datadog-agent-build/bin"
export CONFIG_DIR="$TMPDIR/datadog-agent-build/config"
export OMNIBUS_DIR="$TMPDIR/omnibus_build"
export OMNIBUS_PACKAGE_DIR="$PWD"/omnibus/pkg

rm -rf "$INSTALL_DIR" "$CONFIG_DIR" "$OMNIBUS_DIR"
mkdir -p "$INSTALL_DIR" "$CONFIG_DIR" "$OMNIBUS_DIR"

# Update the INTEGRATION_CORE_VERSION if requested
if [ -n "$INTEGRATIONS_CORE_REF" ]; then
    export INTEGRATIONS_CORE_VERSION="$INTEGRATIONS_CORE_REF"
fi

# --- Setup signing ---
if [ "${SIGN:-false}" = true ]; then
    # Add certificates to temporary keychain
    echo "Setting up signing secrets"

    KEYCHAIN_PWD=$("$CI_PROJECT_DIR/tools/ci/fetch_secret.sh" "$MACOS_KEYCHAIN_PWD" password) || exit $?; export KEYCHAIN_PWD
    CODESIGNING_CERT_BASE64=$("$CI_PROJECT_DIR/tools/ci/fetch_secret.sh" "$MACOS_APPLE_APPLICATION_SIGNING" certificate) || exit $?; export CODESIGNING_CERT_BASE64
    CODESIGNING_CERT_PASSPHRASE=$("$CI_PROJECT_DIR/tools/ci/fetch_secret.sh" "$MACOS_APPLE_APPLICATION_SIGNING" passphrase) || exit $?; export CODESIGNING_CERT_PASSPHRASE
    INSTALLER_CERT_BASE64=$("$CI_PROJECT_DIR/tools/ci/fetch_secret.sh" "$MACOS_APPLE_INSTALLER_SIGNING" certificate) || exit $?; export INSTALLER_CERT_BASE64
    INSTALLER_CERT_PASSPHRASE=$("$CI_PROJECT_DIR/tools/ci/fetch_secret.sh" "$MACOS_APPLE_INSTALLER_SIGNING" passphrase) || exit $?; export INSTALLER_CERT_PASSPHRASE

    NOTARIZATION_PWD=$("$CI_PROJECT_DIR/tools/ci/fetch_secret.sh" "$MACOS_APPLE_DEVELOPER_ACCOUNT" notarization-password) || exit $?; export NOTARIZATION_PWD
    TEAM_ID=$("$CI_PROJECT_DIR/tools/ci/fetch_secret.sh" "$MACOS_APPLE_DEVELOPER_ACCOUNT" team-id) || exit $?; export TEAM_ID
    APPLE_ACCOUNT=$("$CI_PROJECT_DIR/tools/ci/fetch_secret.sh" "$MACOS_APPLE_DEVELOPER_ACCOUNT" user) || exit $?; export APPLE_ACCOUNT

    # Remove any stale keychain left over from a previous failed/timed-out job.
    security delete-keychain "$KEYCHAIN_NAME" 2>/dev/null || true

    # Create temporary build keychain
    security create-keychain -p "$KEYCHAIN_PWD" "$KEYCHAIN_NAME"

    # Disable auto-lock entirely: the keychain is ephemeral and destroyed in
    # after_script, so there is no security benefit to auto-locking.  The
    # previous 1-hour timeout could cause errSecInternalComponent if the
    # omnibus build took longer than expected before reaching the signing step.
    security set-keychain-settings "$KEYCHAIN_NAME"

    # Add the build keychain to the list of active keychains
    security list-keychains -d user -s "$KEYCHAIN_NAME" "login.keychain"

    security unlock-keychain -p "$KEYCHAIN_PWD" "$KEYCHAIN_NAME"

    # Apple has two different kinds of certificates:
    # - code signing certificates, to sign binaries.
    # - installer certificates, to sign the .pkg archive.
    # We use both, because having signed binaries & a signed installer is a prerequisite to
    # have an app notarized by Apple.
    echo "$CODESIGNING_CERT_BASE64" | base64 -d > codesigning_cert.p12
    echo "$INSTALLER_CERT_BASE64" | base64 -d > installer_cert.p12

    # Import codesigning cert, only allow codesign to use it without confirmation
    echo Importing codesigning cert
    security import codesigning_cert.p12 -f pkcs12 -P "$CODESIGNING_CERT_PASSPHRASE" -k "build.keychain" -T "/usr/bin/codesign"
    rm -f codesigning_cert.p12

    # Import installer cert, only allow productbuild to use it without confirmation
    echo Importing installer cert
    security import installer_cert.p12 -f pkcs12 -P "$INSTALLER_CERT_PASSPHRASE" -k "build.keychain" -T "/usr/bin/productbuild"
    rm -f installer_cert.p12

    # Update the key partition list
    # Since MacOS Sierra, this line is needed to "apply" the security import changes above
    # (namely the changes that allow using codesign and productbuild without user prompts)
    # See: https://stackoverflow.com/questions/39868578/security-codesign-in-sierra-keychain-ignores-access-control-settings-and-ui-p
    #      https://stackoverflow.com/questions/43002579/after-set-key-partition-list-codesign-still-prompts-for-key-access/43002580
    # for reference.
    # Note: this feature is badly documented (and doesn't even appear in the command list if you run security --help...).
    # Note: we silence the output of this command because it contains metadata about the certificates.
    security set-key-partition-list -S apple-tool:,apple: -s -k "$KEYCHAIN_PWD" "$KEYCHAIN_NAME" &>/dev/null
fi

# --- Throwaway experiment: versioned layout (V2 rebuild 2) ---
# The build bakes /opt/datadog-packages/datadog-agent/<version> and the pkg stages its payload in
# /opt/datadog-packages/tmp/datadog-agent-<version>; the pkg postinstall registers it.
OCI_PACKAGE_VERSION="$(dda inv agent.version --url-safe)-1" || exit 1
export MACOS_BAKED_INSTALL_DIR="/opt/datadog-packages/datadog-agent/$OCI_PACKAGE_VERSION"
export MACOS_PKG_INSTALL_LOCATION="/opt/datadog-packages/tmp/datadog-agent-$OCI_PACKAGE_VERSION"
echo "Versioned layout: baked $MACOS_BAKED_INSTALL_DIR, staged in $MACOS_PKG_INSTALL_LOCATION"

# --- Build ---
echo Launching omnibus build
rm -rf "$INSTALL_DIR" "$CONFIG_DIR"
mkdir -p "$INSTALL_DIR" "$CONFIG_DIR"
rm -rf "$OMNIBUS_DIR" && mkdir -p "$OMNIBUS_DIR"
OMNIBUS_BUILD_ARGS=(
    --skip-deps
    --go-mod-cache="$GOMODCACHE"
    --config-directory "$CONFIG_DIR"
    --install-directory "$INSTALL_DIR"
    --base-dir "$OMNIBUS_DIR"
)
if [ "${SIGN:-false}" = true ]; then
    # Unlock the keychain to get access to the signing certificates
    security unlock-keychain -p "$KEYCHAIN_PWD" "$KEYCHAIN_NAME"
    dda inv -- -e omnibus.build --hardened-runtime "${OMNIBUS_BUILD_ARGS[@]}" || exit 1
    # Lock the keychain once we're done
    security lock-keychain "$KEYCHAIN_NAME"
else
    dda inv -- -e omnibus.build --skip-sign "${OMNIBUS_BUILD_ARGS[@]}" || exit 1
fi

#TODO(regis): consider moving the following check to `DataDog/omnibus-ruby` to benefit other OSes
declare -i dangling=0
real_install=$(readlink -f "$INSTALL_DIR")
while read -r link; do
    target=$(readlink "$link")
    if [ ! -e "$link" ]; then
        dangling+=1
        echo >&2 "Dangling symlink: $link -❌> $target (must resolve to an existing target)"
        continue
    fi
    real_target=$(readlink -f "$link")
    if [[ ! $real_target = $real_install/* ]]; then
        dangling+=1
        echo >&2 "Outbound symlink: $link -❌> $target (must resolve inside install prefix)"
        continue
    fi
    if [[ $target = /* ]]; then
        dangling+=1
        echo >&2 "Absolute symlink: $link -❌> $target (must be relative to symlink's directory)"
        continue
    fi
done < <(find "$INSTALL_DIR" -type l)
if [ $dangling -gt 0 ]; then
    exit $dangling
fi

echo Built packages using omnibus

# --- Notarization ---
if [ "${SIGN:-false}" = true ]; then
    printf "\033[0Ksection_start:%s:notarization\r\033[0KDoing notarization\n" "$(date +%s)"
    unset LATEST_DMG

    # Find latest .dmg file in $GOPATH/src/github.com/Datadog/datadog-agent/omnibus/pkg
    for file in "$PWD/omnibus/pkg"/*.dmg; do
    if [[ -z "$LATEST_DMG" || "$file" -nt "$LATEST_DMG" ]]; then LATEST_DMG="$file"; fi
    done

    echo "File to upload: $LATEST_DMG"

    # Send package for notarization; retrieve REQUEST_UUID
    echo "Sending notarization request."
    submit_for_notarization() {
        set -euo pipefail
        local dmg_file="$1"
        xcrun notarytool submit \
            --apple-id "$APPLE_ACCOUNT" \
            --password "$NOTARIZATION_PWD" \
            --team-id "$TEAM_ID" \
            "$dmg_file" | tee /dev/stderr | awk '$1 == "id:" {id=$2} END{if (id) print id; else exit 2}'
    }
    export -f submit_for_notarization
    SUBMISSION_ID=$(tools/ci/retry.sh -n "$NOTARIZATION_ATTEMPTS" submit_for_notarization "$LATEST_DMG" | tail -n1)
    echo "Submission ID: $SUBMISSION_ID"

    wait_for_notarization() {
        set -euo pipefail
        local submission_id="$1"
        xcrun notarytool wait \
            --apple-id "$APPLE_ACCOUNT" \
            --password "$NOTARIZATION_PWD" \
            --team-id "$TEAM_ID" \
            --timeout "$NOTARIZATION_TIMEOUT" \
            "$submission_id"
    }
    export -f wait_for_notarization
    tools/ci/retry.sh -n "$NOTARIZATION_ATTEMPTS" wait_for_notarization "$SUBMISSION_ID"

    check_notarization_status() {
        set -euo pipefail
        local submission_id="$1"
        xcrun notarytool log \
            --apple-id "$APPLE_ACCOUNT" \
            --password "$NOTARIZATION_PWD" \
            --team-id "$TEAM_ID" \
            "$submission_id" | tee /dev/stderr | jq --exit-status '.status == "Accepted"'
    }
    export -f check_notarization_status
    tools/ci/retry.sh -n "$NOTARIZATION_ATTEMPTS" check_notarization_status "$SUBMISSION_ID"

    echo "Stapling notarization ticket to DMG"
    xcrun stapler staple "$LATEST_DMG"
    printf "\033[0Ksection_end:%s:notarization\r\033[0K\n" "$(date +%s)"

    # --- Throwaway experiment: test artifacts ---
    # Keep the notary result, a signed receipt pkg and an OCI package that wraps the notarized pkg.
    EXP_DIR="$OMNIBUS_PACKAGE_DIR/experiment"
    rm -rf "$EXP_DIR" && mkdir -p "$EXP_DIR"
    echo "$SUBMISSION_ID" > "$EXP_DIR/notary-submission-id.txt"
    xcrun notarytool log --apple-id "$APPLE_ACCOUNT" --password "$NOTARIZATION_PWD" --team-id "$TEAM_ID" \
        "$SUBMISSION_ID" "$EXP_DIR/notary-log.json" || echo "WARNING: could not save the notary log"

    EXP_WORK="$(mktemp -d)"
    trap 'hdiutil detach "$EXP_WORK/mnt" >/dev/null 2>&1 || true; rm -rf "$EXP_WORK"; security delete-keychain "$KEYCHAIN_NAME" 2>/dev/null || true' EXIT
    mkdir -p "$EXP_WORK/mnt" "$EXP_WORK/pkg-only" "$EXP_WORK/receipt-root/marker"
    hdiutil attach -readonly -nobrowse -noautoopen -mountpoint "$EXP_WORK/mnt" "$LATEST_DMG"
    PKGS=("$EXP_WORK"/mnt/*.pkg)
    if [ "${#PKGS[@]}" -ne 1 ] || [ ! -f "${PKGS[0]}" ]; then
        echo "ERROR: expected exactly one pkg in $LATEST_DMG"; exit 1
    fi
    PKG_NAME="$(basename "${PKGS[0]}")"
    cp "${PKGS[0]}" "$EXP_WORK/pkg-only/$PKG_NAME"
    cp "${PKGS[0]}" "$EXP_DIR/$PKG_NAME"
    hdiutil detach "$EXP_WORK/mnt"

    # Receipt pkg: identifier com.datadoghq.agent, this version, a one-file payload, no scripts.
    echo "$OCI_PACKAGE_VERSION" > "$EXP_WORK/receipt-root/marker/version"
    RECEIPT_VERSION="$(dda inv agent.version --url-safe)"
    pkgbuild --identifier com.datadoghq.agent --version "$RECEIPT_VERSION" \
        --root "$EXP_WORK/receipt-root/marker" \
        --install-location /opt/datadog-packages/run/datadog-agent/receipt \
        "$EXP_WORK/receipt-unsigned.pkg"
    security unlock-keychain -p "$KEYCHAIN_PWD" "$KEYCHAIN_NAME"
    INSTALLER_IDENTITY='Developer ID Installer: Datadog, Inc. (JKFCB4CN7C)'
    productbuild --sign "$INSTALLER_IDENTITY" --package "$EXP_WORK/receipt-unsigned.pkg" \
        "$EXP_DIR/datadog-agent-receipt-$OCI_PACKAGE_VERSION.pkg"
    # Same identifier without a payload, to see whether it leaves a receipt.
    pkgbuild --identifier com.datadoghq.agent --version "$RECEIPT_VERSION" --nopayload \
        "$EXP_WORK/receipt-nopayload-unsigned.pkg"
    productbuild --sign "$INSTALLER_IDENTITY" --package "$EXP_WORK/receipt-nopayload-unsigned.pkg" \
        "$EXP_DIR/datadog-agent-receipt-nopayload-$OCI_PACKAGE_VERSION.pkg"
    security lock-keychain "$KEYCHAIN_NAME"
    pkgutil --check-signature "$EXP_DIR/datadog-agent-receipt-$OCI_PACKAGE_VERSION.pkg" || true

    # Option 2 archive: the OCI layer carries only the notarized pkg.
    if ! command -v datadog-package >/dev/null 2>&1; then
        GOBIN="$EXP_WORK/bin" GOPRIVATE=github.com/DataDog/datadog-packages GOFLAGS=-mod=mod \
            GIT_CONFIG_COUNT=1 \
            GIT_CONFIG_KEY_0="url.https://gitlab-ci-token:${CI_JOB_TOKEN}@gitlab.ddbuild.io/DataDog/.insteadOf" \
            GIT_CONFIG_VALUE_0="https://github.com/DataDog/" \
            go install github.com/DataDog/datadog-packages/cmd/datadog-package@v0.0.0-20261211112718-792b5ce40af3
        export PATH="$EXP_WORK/bin:$PATH"
    fi
    case "$(uname -m)" in arm64) OCI_ARCH=arm64 ;; *) OCI_ARCH=amd64 ;; esac
    datadog-package create --package datadog-agent --version "$OCI_PACKAGE_VERSION" --os darwin --arch "$OCI_ARCH" \
        --archive --archive-path "$EXP_DIR/datadog-agent-$OCI_PACKAGE_VERSION-darwin-$OCI_ARCH-pkg.oci.tar" \
        "$EXP_WORK/pkg-only/"
    # Parity: the pkg inside the archive is the notarized pkg.
    mkdir -p "$EXP_WORK/oci" && tar -xf "$EXP_DIR/datadog-agent-$OCI_PACKAGE_VERSION-darwin-$OCI_ARCH-pkg.oci.tar" -C "$EXP_WORK/oci"
    for BLOB in "$EXP_WORK"/oci/blobs/sha256/*; do
        if /usr/bin/tar -tf "$BLOB" 2>/dev/null | grep -qx "$PKG_NAME"; then
            mkdir -p "$EXP_WORK/layer" && /usr/bin/tar -xf "$BLOB" -C "$EXP_WORK/layer"
        fi
    done
    WANT="$(shasum -a 256 "$EXP_DIR/$PKG_NAME" | awk '{print $1}')"
    GOT="$(shasum -a 256 "$EXP_WORK/layer/$PKG_NAME" | awk '{print $1}')"
    echo "pkg sha256: dmg $WANT, OCI layer $GOT"
    [ "$WANT" = "$GOT" ] || { echo "ERROR: the OCI layer pkg differs from the notarized pkg"; exit 1; }
    (cd "$EXP_DIR" && shasum -a 256 ./* > SHA256SUMS)
fi

if [ "${SIGN:-false}" = true ]; then
    echo Built signed package
else
    echo Built unsigned package
fi
