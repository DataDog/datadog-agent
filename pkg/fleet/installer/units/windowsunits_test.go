// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package units_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/fleet/installer/units"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/units/windowsunits"
)

func TestWindowsProcmgrEntriesResolveEveryPlaceholder(t *testing.T) {
	for _, u := range units.Fields(windowsunits.Procmgr) {
		for _, exp := range []bool{false, true} {
			content, err := u.Content(units.PackageTypeMSI, exp)
			require.NoError(t, err)
			assert.NotContains(t, string(content), "__", "%s keeps a placeholder", u.ServiceName(false))
			assert.NotContains(t, string(content), "{{", "%s keeps a template action", u.ServiceName(false))
		}
	}
}
