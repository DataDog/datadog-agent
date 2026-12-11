using System;
using CustomActions.Tests.Helpers;
using Datadog.CustomActions;
using Datadog.CustomActions.Interfaces;
using FluentAssertions;
using Moq;
using WixToolset.Dtf.WindowsInstaller;
using Xunit;

namespace CustomActions.Tests
{
    public class InstallOciPackagesTests
    {
        [ElevatedTheory]
        // Reproduce the actual deferred handoff, including truncation at the secret selector.
        [InlineData("APIKEY_FROM_CONFIG=1;APIKEY=ENC[agent-upgrade-test;ddApiKey]", "")]
        [InlineData("APIKEY_FROM_CONFIG=1;APIKEY=existing-plain-key", "")]
        [InlineData("APIKEY=explicit-key", "explicit-key")]
        public void Setup_Only_Receives_Explicit_Api_Key_Overrides(string customActionData, string expected)
        {
            TestDirectory.PrepareRollbackStore();
            var session = new Mock<ISession>();
            session.Setup(s => s.Components).Throws<InvalidOperationException>();
            // Keep these properties after APIKEY to verify its semicolon does not corrupt them.
            session.Setup(s => s.CustomActionData).Returns(new CustomActionData(
                customActionData + ";SITE=datadoghq.eu;DD_ENV=msi-upgrade-test"));

            var environment = new InstallOciPackages(session.Object).InstallerEnvironmentVariables();

            // An empty value also prevents inheriting DD_API_KEY from the MSI process.
            environment.Should().Contain("DD_API_KEY", expected);
            environment.Should().Contain("DD_SITE", "datadoghq.eu");
            environment.Should().Contain("DD_ENV", "msi-upgrade-test");
        }
    }
}
