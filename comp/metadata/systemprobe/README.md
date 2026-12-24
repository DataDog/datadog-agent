# System-probe metadata Payload

This package populates some of the system-probe related fields in the `inventories` product in DataDog. More specifically the
`system-probe` table.

This is enabled by default but can be turned off using the `inventories_enabled` or `enable_metadata_collection`
config.

The payload is sent at least every 10min (see `inventories_max_interval` in the config).

## System-probe Configuration

The agent configurations are scrubbed from any sensitive information (same logic as for the flare). The `Format`
section goes into more detail about what configuration is sent.

Sending System-Probe configuration can be disabled using `inventories_configuration_enabled`. In that case, or if
the system-probe configuration isn't available or can't be fetched from the system-probe process (through
`system_probe_config.sysprobe_socket`), `system_probe_metadata` only contains `agent_version`.
`full_configuration` is also omitted if it alone can't be fetched.

The settings listed in `inventories_configuration_excluded_settings`, read from the core Agent configuration (`datadog.yaml`), are removed from every
`*_configuration` field.

# Format

The payload is a JSON dict with the following fields

- `hostname` - **string**: the hostname of the agent as shown on the status page.
- `timestamp` - **int**: the timestamp when the payload was created.
- `system_probe_metadata` - **dict of string to JSON type**:
  - `agent_version` - **string**: the version of the Agent sending this payload.
  - `full_configuration` - **string**: the current System-Probe configuration scrubbed, including all the defaults, as a YAML
    string.
  - `provided_configuration` - **string**: the current System-Probe configuration (scrubbed), without the defaults, as a YAML
    string. This includes the settings configured by the user (through the configuration file, the environment, CLI...).
  - `file_configuration` - **string**: the System-Probe configuration specified by the configuration file (scrubbed), as a YAML string.
    Only the settings written in the configuration file are included, and their value might not match what's applied by the agent since they can be overridden by other sources.
  - `environment_variable_configuration` - **string**: the System-Probe configuration specified by the environment variables (scrubbed), as a YAML string.
    Only the settings written in the environment variables are included, and their value might not match what's applied by the agent since they can be overridden by other sources.
  - `agent_runtime_configuration` - **string**: the System-Probe configuration set by the agent itself (scrubbed), as a YAML string.
    Only the settings set by the agent itself are included, and their value might not match what's applied by the agent since they can be overridden by other sources.
  - `remote_configuration` - **string**: the System-Probe configuration specified by the Remote Configuration (scrubbed), as a YAML string.
    Only the settings currently used by Remote Configuration are included, and their value might not match what's applied by the agent since they can be overridden by other sources.
  - `fleet_policies_configuration` - **string**: the System-Probe configuration specified by the Fleet Automation Policies (scrubbed), as a YAML string.
    Only the settings currently used by Fleet Automation Policies are included, and their value might not match what's applied by the agent since they can be overridden by other sources.
  - `cli_configuration` - **string**: the System-Probe configuration specified by the CLI (scrubbed), as a YAML string.
    Only the settings set in the CLI are included.
  - `source_local_configuration` - **string**: the System-Probe configuration synchronized from the local Agent process, as a YAML string.

("scrubbed" indicates that secrets are removed from the field value just as they are in logs)

## Example Payload

Here an example of an inventory payload:

```json
{
    "system_probe_metadata": {
        "agent_version": "7.75.0",
        "full_configuration": "log_level: info\nnetwork_config:\n  enabled: true\nservice_monitoring_config:\n  enabled: false\nsystem_probe_config:\n  enabled: true\n  sysprobe_socket: /opt/datadog-agent/run/sysprobe.sock\n",
        "provided_configuration": "network_config:\n  enabled: true\nsystem_probe_config:\n  enabled: true\n  sysprobe_socket: /opt/datadog-agent/run/sysprobe.sock\n",
        "file_configuration": "network_config:\n  enabled: true\nsystem_probe_config:\n  sysprobe_socket: /opt/datadog-agent/run/sysprobe.sock\n",
        "agent_runtime_configuration": "system_probe_config:\n  enabled: true\n",
        "environment_variable_configuration": "{}\n",
        "remote_configuration": "{}\n",
        "fleet_policies_configuration": "{}\n",
        "cli_configuration": "{}\n",
        "source_local_configuration": "{}\n"
    },
    "hostname": "my-host",
    "timestamp": 1631281754507358895
}
```
