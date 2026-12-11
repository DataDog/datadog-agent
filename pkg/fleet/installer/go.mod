module github.com/DataDog/datadog-agent/pkg/fleet/installer

go 1.26.0

require (
	cloud.google.com/go/compute/metadata v0.10.0
	github.com/DataDog/datadog-agent/pkg/fips v0.84.0-devel.0.20261028224924-1c255663adbd
	github.com/DataDog/datadog-agent/pkg/template v0.84.0-devel.0.20261028224924-1c255663adbd
	github.com/DataDog/datadog-agent/pkg/util/log v0.84.0-devel.0.20261028224924-1c255663adbd
	github.com/DataDog/datadog-agent/pkg/util/winutil v0.84.0-devel.0.20261028224924-1c255663adbd
	github.com/DataDog/datadog-agent/pkg/version v0.84.0-devel.0.20261028224924-1c255663adbd
	github.com/Microsoft/go-winio v0.6.4
	github.com/cenkalti/backoff/v7 v7.0.3
	github.com/evanphx/json-patch/v5 v5.9.11
	github.com/fatih/color v1.19.0
	github.com/google/go-containerregistry v0.22.1
	github.com/google/uuid v1.6.0
	github.com/itchyny/gojq v0.12.20
	github.com/shirou/gopsutil/v4 v4.26.11
	github.com/spf13/cobra v1.10.2
	github.com/stretchr/testify v1.12.1
	go.etcd.io/bbolt v1.5.0
	go.uber.org/atomic v1.12.0
	go.uber.org/multierr v1.11.0
	go.yaml.in/yaml/v2 v2.4.5
	go.yaml.in/yaml/v3 v3.0.6
	golang.org/x/net v0.65.0
	golang.org/x/sys v0.51.0
	golang.org/x/text v0.45.0
)

require (
	github.com/DataDog/datadog-agent/pkg/util/scrubber v0.84.0-devel.0.20261028224924-1c255663adbd // indirect
	github.com/DataDog/datadog-agent/pkg/util/secret v0.0.0-00010101000000-000000000000 // indirect
	github.com/docker/cli v29.10.1+incompatible // indirect
	github.com/docker/docker-credential-helpers v0.9.9 // indirect
	github.com/ebitengine/purego v0.11.3 // indirect
	github.com/go-ole/go-ole v1.3.0 // indirect
	github.com/inconshreveable/mousetrap v1.1.0 // indirect
	github.com/itchyny/timefmt-go v0.1.9 // indirect
	github.com/klauspost/compress v1.20.5 // indirect
	github.com/lufia/plan9stats v0.0.0-20260802145828-341c2f0c90b5 // indirect
	github.com/mattn/go-colorable v0.1.16 // indirect
	github.com/mattn/go-isatty v0.0.24 // indirect
	github.com/opencontainers/go-digest v1.0.0 // indirect
	github.com/opencontainers/image-spec v1.1.1 // indirect
	github.com/power-devops/perfstat v0.0.0-20260916203055-22a1a467d9f0 // indirect
	github.com/sirupsen/logrus v1.10.2 // indirect
	github.com/spf13/pflag v1.1.0 // indirect
	github.com/stretchr/objx v0.5.3 // indirect
	github.com/tklauser/go-sysconf v0.4.0 // indirect
	github.com/tklauser/numcpus v0.12.0 // indirect
	github.com/yusufpapurcu/wmi v1.2.4 // indirect
	golang.org/x/oauth2 v0.38.0 // indirect
	golang.org/x/sync v0.25.0 // indirect
	golang.org/x/time v0.16.0 // indirect
	golang.org/x/tools v0.54.0 // indirect
	gotest.tools/v3 v3.5.2 // indirect
)

replace (
	github.com/DataDog/datadog-agent/pkg/template => ../../../pkg/template
	github.com/DataDog/datadog-agent/pkg/util/log => ../../../pkg/util/log
	github.com/DataDog/datadog-agent/pkg/util/scrubber => ../../../pkg/util/scrubber
	github.com/DataDog/datadog-agent/pkg/version => ../../../pkg/version
)

replace github.com/DataDog/datadog-agent/pkg/util/winutil => ../../util/winutil

replace github.com/DataDog/datadog-agent/comp/api/api/def => ../../../comp/api/api/def

replace github.com/DataDog/datadog-agent/comp/core/flare/builder => ../../../comp/core/flare/builder

replace github.com/DataDog/datadog-agent/comp/core/flare/types => ../../../comp/core/flare/types

replace github.com/DataDog/datadog-agent/comp/core/status => ../../../comp/core/status

replace github.com/DataDog/datadog-agent/comp/core/telemetry => ../../../comp/core/telemetry

replace github.com/DataDog/datadog-agent/comp/def => ../../../comp/def

replace github.com/DataDog/datadog-agent/pkg/collector/check/defaults => ../../collector/check/defaults

replace github.com/DataDog/datadog-agent/pkg/config/create => ../../config/create

replace github.com/DataDog/datadog-agent/pkg/config/env => ../../config/env

replace github.com/DataDog/datadog-agent/pkg/config/model => ../../config/model

replace github.com/DataDog/datadog-agent/pkg/config/nodetreemodel => ../../config/nodetreemodel

replace github.com/DataDog/datadog-agent/pkg/config/schema => ../../config/schema

replace github.com/DataDog/datadog-agent/pkg/config/setup => ../../config/setup

replace github.com/DataDog/datadog-agent/pkg/config/structure => ../../config/structure

replace github.com/DataDog/datadog-agent/pkg/fips => ../../fips

replace github.com/DataDog/datadog-agent/pkg/util/executable => ../../util/executable

replace github.com/DataDog/datadog-agent/pkg/util/filesystem => ../../util/filesystem

replace github.com/DataDog/datadog-agent/pkg/util/fxutil => ../../util/fxutil

replace github.com/DataDog/datadog-agent/pkg/util/hostname/validate => ../../util/hostname/validate

replace github.com/DataDog/datadog-agent/pkg/util/option => ../../util/option

replace github.com/DataDog/datadog-agent/pkg/util/pointer => ../../util/pointer

replace github.com/DataDog/datadog-agent/pkg/util/system => ../../util/system

replace github.com/DataDog/datadog-agent/pkg/util/testutil => ../../util/testutil

replace github.com/DataDog/datadog-agent/pkg/trace => ../../trace

replace github.com/DataDog/datadog-agent/pkg/zstd => ../../zstd

replace github.com/DataDog/datadog-agent/pkg/util/secret => ../../../pkg/util/secret
