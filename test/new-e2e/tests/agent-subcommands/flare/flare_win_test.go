// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package flare

import (
	"strings"
	"testing"

	"github.com/DataDog/datadog-agent/test/e2e-framework/components/os"
	"github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/ec2"

	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	awshost "github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/aws/host"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/utils/e2e/client/agentclient"
	windowsCommon "github.com/DataDog/datadog-agent/test/new-e2e/tests/windows/common"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type windowsFlareSuite struct {
	baseFlareSuite
}

func TestWindowsFlareSuite(t *testing.T) {
	t.Parallel()
	e2e.Run(t, &windowsFlareSuite{}, e2e.WithProvisioner(awshost.Provisioner(awshost.WithRunOptions(ec2.WithEC2InstanceOptions(ec2.WithOS(os.WindowsServerDefault), ec2.WithInternetAccess())))))
}

func (v *windowsFlareSuite) TestFlareDatadogAPMRegistry() {
	t := v.T()
	host := v.Env().RemoteHost
	flareArgs := agentclient.WithArgs([]string{"--email", "e2e@test.com", "--send"})
	// Matches the "failed" and "timedout" lines of the provider, not the "Running" one.
	providerError := "getDatadogAPMRegistry'"

	// The VM has no APM injection, so the key does not exist.
	flare, _ := requestAgentFlareAndFetchFromFakeIntake(&v.baseFlareSuite, flareArgs)
	_, err := flare.GetFile("datadog-apm.reg")
	assert.Error(t, err, "File 'datadog-apm.reg' was found in flare, but the Datadog-APM key does not exist")
	AssertFileNotContains(t, flare, "flare_creation.log", providerError)

	t.Cleanup(func() {
		assert.NoError(t, windowsCommon.DeleteRegistryKey(host, `HKLM:\SOFTWARE\Datadog-APM`))
	})
	require.NoError(t, windowsCommon.SetRegistryDWORDValue(host, `HKLM:\SOFTWARE\Datadog-APM\Config\SkipList\CrashRecovery`, "e2e-test.exe", 1))

	require.NoError(t, v.Env().FakeIntake.Client().FlushServerAndResetAggregators())
	flare, _ = requestAgentFlareAndFetchFromFakeIntake(&v.baseFlareSuite, flareArgs)
	AssertFileNotContains(t, flare, "flare_creation.log", providerError)

	// The file must be the reg export output as is: UTF-16LE with a BOM and CRLF line endings.
	raw, err := flare.GetFileContent("datadog-apm.reg")
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(raw, "\xff\xfe"), "datadog-apm.reg does not start with a UTF-16LE BOM")
	decoded, err := windowsCommon.ConvertUTF16ToUTF8([]byte(raw))
	require.NoError(t, err)
	content := strings.TrimPrefix(string(decoded), "\ufeff")
	assert.True(t, strings.HasPrefix(content, "Windows Registry Editor Version 5.00\r\n"), "unexpected datadog-apm.reg header: %q", content)
	assert.Contains(t, content, "[HKEY_LOCAL_MACHINE\\Software\\Datadog-APM\\Config\\SkipList\\CrashRecovery]\r\n\"e2e-test.exe\"=dword:00000001\r\n")
}

// Add zz to name to run this test last in order to don't break other tests
// Will need to rename it to TestFlareWithAllConfiguration after the fix of Paola's PR
// To keep in mind that we will need to create the directory then create file in it and specify to delete file as the same time as the directory
func (v *windowsFlareSuite) TestzzzFlareWindows() {
	flare, _ := requestAgentFlareAndFetchFromFakeIntake(&v.baseFlareSuite, agentclient.WithArgs([]string{"--email", "e2e@test.com", "--send"}))

	AssertFilesExist(v.T(), flare, WindowsFiles)
	AssertEventlogFolderOnlyContainsWindowsEventLog(v.T(), flare)

	expectedCounterStrings := []string{"Write Packets/sec", "Events Logged per sec"}
	AssertFileContains(v.T(), flare, "counter_strings.txt", expectedCounterStrings...)

	// dd-procmgr-service supervises agent processes that used to be SCM services of their own,
	// so their legacy services show up Stopped. Without the supervisor in the dump there is
	// nothing in the flare explaining who runs them. Its name does not start with "datadog",
	// which is why the service filter needs more than a prefix match.
	AssertFileContains(v.T(), flare, "servicestatus.json", "dd-procmgr-service")

	_, err := flare.GetFile("datadog-raw.reg")
	assert.Error(v.T(), err, "File 'datadog-raw.reg' was found in flare, but was expected not to be part of the archive")
}
