"""
CNM agent perf lab, run from CI through the load-test platform's submitter (ddoghq/system-probe-test-environments,
`inv cnm-perf` in loadtest/linux). This side picks and pins the agent images, runs the submitter, and sends the
aggregated results to Datadog.
"""
