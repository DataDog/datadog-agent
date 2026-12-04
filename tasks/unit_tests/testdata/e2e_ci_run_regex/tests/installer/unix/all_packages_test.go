// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package installer

import "testing"

func TestPackages(t *testing.T) {
	for _, test := range packagesTests {
		suite := test.t(flavor, flavor.Architecture, method)
		t.Run(suite.Name(), func(t *testing.T) {
			e2e.Run(t, suite, e2e.WithProvisioner(awshost.Provisioner()))
		})
	}
}

func testAgent(os e2eos.Descriptor, arch e2eos.Architecture, method InstallMethodOption) packageSuite {
	return &packageAgentSuite{packageBaseSuite: newPackageSuite("agent", os, arch, method)}
}

func testApmInject(os e2eos.Descriptor, arch e2eos.Architecture, method InstallMethodOption) packageSuite {
	return &packageApmInjectSuite{packageBaseSuite: newPackageSuite("apm-inject", os, arch, method)}
}
