# Log source configuration

`LogsConfig` is copied when Docker and Kubernetes container sources become file
sources. When adding a source option, update both conversions in
`pkg/logs/launchers/container/tailerfactory/file.go` so explicit overrides survive.
Run that package's `TestLogsConfigFieldCoverage`, which checks both conversions,
as well as this package's decoding tests.
