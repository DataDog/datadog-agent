#!/bin/bash
# credential_process for the job's cnm-perf-lab AWS profile. boto3 and the AWS CLI run it again before the session
# expires, so a run longer than one session (chained sessions last at most 1 h) keeps valid credentials.
set -euo pipefail

# shellcheck disable=SC2016 # the backticks are a JMESPath literal
# Without the profile, the inner call uses the runner's own credentials, as `aws sts assume-role` does in e2e jobs
env -u AWS_PROFILE aws sts assume-role \
  --role-arn "$CNM_PERF_LAB_AWS_ROLE" \
  --external-id "$CNM_PERF_LAB_AWS_EXTERNAL_ID" \
  --role-session-name "cnm-perf-lab-${CI_JOB_ID:-local}" \
  --duration-seconds 3600 \
  --query '{Version: `1`, AccessKeyId: Credentials.AccessKeyId, SecretAccessKey: Credentials.SecretAccessKey, SessionToken: Credentials.SessionToken, Expiration: Credentials.Expiration}' \
  --output json
