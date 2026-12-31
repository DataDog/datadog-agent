using System;
using System.Collections.Generic;
using System.Text;
using Datadog.AgentCustomActions;
using Datadog.CustomActions;
using Datadog.CustomActions.Interfaces;
using FluentAssertions;
using Moq;
using WixToolset.Dtf.WindowsInstaller;
using Xunit;

namespace CustomActions.Tests
{
    public class InstallerHooksCustomActionTests
    {
        [Fact]
        public void HooksUseCataloguedOptionsAndTheSharedIgnorePolicy()
        {
            var options = new Dictionary<string, string>
            {
                { "APIKEY", "ui-api-key" },
                { "SITE", "ui.site" },
                { "DD_API_KEY", "direct-api-key" },
                { "DD_SITE", "direct.site" },
                { "DD_PROXY_HTTP", "http://proxy.example" },
                { "DD_OTELCOLLECTOR_ENABLED", "true" },
                { "DD_INFRASTRUCTURE_MODE", "end_user_device" },
                { "DD_INSTALLER_REGISTRY_URL_AGENT_PACKAGE", "registry.example" },
                { "DD_FIPS_MODE", "true" },
                { "DD_AGENT_FLAVOR", "datadog-fips-agent" },
                { "DD_AGENT_MAJOR_VERSION", "8" },
                { "DD_AGENT_MINOR_VERSION", "1" },
                { "DD_AGENT_DIST_CHANNEL", "nightly" },
                { "DD_AGENT_PIPELINE_ID", "12345" },
                { "DD_INSTALLER_DEFAULT_PKG_VERSION_DATADOG_AGENT", "8.1.0-1" },
                { "DD_INSTALLER_DEFAULT_PKG_INSTALL_DATADOG_AGENT", "true" },
                { "DD_PROJECTLOCATION", "C:\\other-agent" },
                { "DD_APPLICATIONDATADIRECTORY", "C:\\other-data" },
            };
            var session = CreateSession(
                "MSI_OPTIONS=" + InstallOciPackages.EncodeMsiOptions(options) +
                ";PROJECTLOCATION=C:\\Program Files\\Datadog\\Agent" +
                ";APPLICATIONDATADIRECTORY=C:\\ProgramData\\Datadog" +
                ";APIKEY=ui-api-key;SITE=ui.site");

            var environment = new InstallerHooksCustomAction(session, MsiOptionCatalog.IgnoredNames).InstallerEnvironmentVariables();

            environment.Should().Contain("DD_API_KEY", "ui-api-key");
            environment.Should().Contain("DD_SITE", "ui.site");
            environment.Should().Contain("DD_PROXY_HTTP", "http://proxy.example");
            environment.Should().Contain("DD_OTELCOLLECTOR_ENABLED", "true");
            environment.Should().Contain("DD_INFRASTRUCTURE_MODE", "end_user_device");
            environment.Should().Contain("DD_INSTALLER_REGISTRY_URL_AGENT_PACKAGE", "registry.example");
            environment.Should().Contain("DD_PROJECTLOCATION", "C:\\Program Files\\Datadog\\Agent");
            environment.Should().Contain("DD_APPLICATIONDATADIRECTORY", "C:\\ProgramData\\Datadog");
            environment.Should().NotContainValue("direct-api-key");
            environment.Should().NotContainValue("direct.site");
            environment.Should().NotContainKey("DD_NO_AGENT_INSTALL");
            environment.Should().NotContainKey("DD_FIPS_MODE");
            environment.Should().NotContainKey("DD_AGENT_FLAVOR");
            environment.Should().NotContainKey("DD_AGENT_MAJOR_VERSION");
            environment.Should().NotContainKey("DD_AGENT_MINOR_VERSION");
            environment.Should().NotContainKey("DD_AGENT_DIST_CHANNEL");
            environment.Should().NotContainKey("DD_AGENT_PIPELINE_ID");
            environment.Should().NotContainKey("DD_INSTALLER_DEFAULT_PKG_VERSION_DATADOG_AGENT");
            environment.Should().NotContainKey("DD_INSTALLER_DEFAULT_PKG_INSTALL_DATADOG_AGENT");
        }

        private static ISession CreateSession(string customActionData)
        {
            var session = new Mock<ISession>();
            session.Setup(s => s.Components).Throws<InvalidOperationException>();
            session.Setup(s => s.CustomActionData).Returns(new CustomActionData(customActionData));
            return session.Object;
        }
    }
}
