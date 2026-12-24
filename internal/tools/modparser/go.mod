module github.com/DataDog/datadog-agent/internal/tools/modparser

go 1.27.0

require (
	github.com/stretchr/testify v1.12.1
	golang.org/x/mod v0.44.0
)

require go.yaml.in/yaml/v3 v3.0.6 // indirect

replace github.com/DataDog/datadog-agent/pkg/config/initialize => ../../../pkg/config/initialize
