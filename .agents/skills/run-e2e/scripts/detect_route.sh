#!/usr/bin/env sh
# Print where an e2e run should happen, for step 2 of the run-e2e skill:
#   IN_WORKSPACE    a Datadog workspace whose environment is loaded
#   ENV_NOT_LOADED  a workspace shell that didn't come from an SSH login, so it lacks
#                   /etc/environment (REAL_USER, WORKSPACE_NAME, AWS_VAULT_BACKEND, ...)
#   IN_DEVENV       inside a dda dev env, whose entrypoint creates /.started
#   ON_HOST         anything else: a laptop or another Linux/macOS host
# The order matters: a workspace without its environment would otherwise look like a host.
if [ -n "${WORKSPACE_NAME:-}" ]; then
	echo IN_WORKSPACE
elif grep -q '^WORKSPACE_NAME=' /etc/environment 2>/dev/null; then
	echo ENV_NOT_LOADED
elif [ -f /.started ]; then
	echo IN_DEVENV
else
	echo ON_HOST
fi
