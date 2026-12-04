// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package host

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestPackageVersions(t *testing.T) {
	state := State{FS: map[string]FileInfo{
		"/opt/datadog-packages":                                                   {Name: "datadog-packages", IsDir: true},
		"/opt/datadog-packages/datadog-apm-library-python":                        {Name: "datadog-apm-library-python", IsDir: true},
		"/opt/datadog-packages/datadog-apm-library-python/4.17.2":                 {Name: "4.17.2", IsDir: true},
		"/opt/datadog-packages/datadog-apm-library-python/4.17.2/3rdparty":        {Name: "3rdparty", IsDir: true},
		"/opt/datadog-packages/datadog-apm-library-python/4.17.2/3rdparty/lib.py": {Name: "lib.py"},
		"/opt/datadog-packages/datadog-apm-library-python/stable":                 {Name: "stable", IsSymlink: true, Link: "/opt/datadog-packages/datadog-apm-library-python/4.17.2"},
		"/opt/datadog-packages/datadog-apm-library-python/README":                 {Name: "README"},
		"/opt/datadog-packages/datadog-apm-library-java/1.2.3":                    {Name: "1.2.3", IsDir: true},
	}}

	assert.Equal(t, []string{"4.17.2"}, state.packageVersions("datadog-apm-library-python"))
	assert.Empty(t, state.packageVersions("datadog-apm-library-ruby"))
}
