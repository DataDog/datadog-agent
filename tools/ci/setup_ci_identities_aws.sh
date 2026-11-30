#!/bin/bash
# Configures AWS credentials for the job via CI Identities.
#
# The 6.53.x Linux build images authenticated to AWS through the runner's instance
# profile, which no longer grants access to dd-ci-artefacts-build-stable (S3 403).
# Follow what main does: assume a per-job role with ci-identities-gitlab-job-client
# and have the AWS CLI read those credentials from AWS_SHARED_CREDENTIALS_FILE.
#
# ci-identities-gitlab-job-client is not baked into the 6.53.x deb_x64 image, so it
# is runtime-installed here (accepted agent6 workaround). The client binary is
# fetched from binaries-ddbuild-io-prod, a bucket the instance profile can still
# read (only the artefacts bucket lost access), so there is no bootstrap problem.
# The client was renamed ci-identities-ci-job-client after v0.6.7; it is still
# installed under its old name, which the other CI scripts call. It is always
# installed, overwriting any older ci-identities-gitlab-job-client already on
# the image, so every job using that name gets this version.
#
# Pinned to v0.9.2, the newest client whose assume-role still goes through Vault
# in Kubernetes. From v0.10.0 it calls the Cloud IAM gRPC service at its Fabric
# address, which needs Datadog's internal CA. deb_x64 is not a GBI image and lacks
# it (x509: certificate signed by unknown authority); unlike the signer call,
# there is no developer gateway fallback. Move past v0.9.x only once the image
# trusts the internal CA.
#
# Requires the CI_IDENTITIES_GITLAB_ID_TOKEN id_token and AWS_SHARED_CREDENTIALS_FILE
# to be set on the job.
set -euo pipefail

: "${AWS_SHARED_CREDENTIALS_FILE:?AWS_SHARED_CREDENTIALS_FILE must be set in the job variables}"

CI_IDENTITIES_VERSION="${CI_IDENTITIES_VERSION:-v0.9.2}"

script_dir="$(dirname "$0")"

# Overwrite the binary the jobs resolve on PATH, if any.
dest="$(command -v ci-identities-gitlab-job-client || echo /usr/local/bin/ci-identities-gitlab-job-client)"

case "$(uname -m)" in
    x86_64) arch="amd64" ;;
    aarch64) arch="arm64" ;;
    *) echo "Unsupported architecture: $(uname -m)" >&2; exit 1 ;;
esac
bin="ci-identities-ci-job-client-linux-${arch}"
src="s3://binaries-ddbuild-io-prod/ci-identities/ci-identities-ci-job-client/versions/${CI_IDENTITIES_VERSION}/${bin}"
# No checksum pin: the binary is served from the trusted internal
# binaries-ddbuild-io-prod bucket over authenticated access, and no linux
# sha256 is published for this version (the one in windows/versions.ps1 is
# for the Windows .exe).
"${script_dir}/retry.sh" aws s3 cp --only-show-errors "$src" "$dest"
chmod +x "$dest"

mkdir -p "$(dirname "$AWS_SHARED_CREDENTIALS_FILE")"
ci-identities-gitlab-job-client assume-role
