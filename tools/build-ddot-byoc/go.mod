module github.com/DataDog/datadog-agent/tools/build-ddot-byoc

go 1.27.0

require (
	github.com/google/go-containerregistry v0.22.1
	github.com/klauspost/compress v1.21.0
)

require (
	cloud.google.com/go/compute/metadata v0.10.0 // indirect
	github.com/docker/cli v29.10.2+incompatible // indirect
	github.com/docker/docker-credential-helpers v0.9.9 // indirect
	github.com/opencontainers/go-digest v1.0.0 // indirect
	github.com/opencontainers/image-spec v1.1.1 // indirect
	github.com/sirupsen/logrus v1.10.2 // indirect
	go.yaml.in/yaml/v3 v3.0.6 // indirect
	golang.org/x/oauth2 v0.38.0 // indirect
	golang.org/x/sync v0.25.0 // indirect
	golang.org/x/sys v0.51.0 // indirect
	golang.org/x/tools v0.54.0 // indirect
	gotest.tools/v3 v3.5.2 // indirect
)

replace github.com/DataDog/datadog-agent/pkg/config/initialize => ../../pkg/config/initialize
