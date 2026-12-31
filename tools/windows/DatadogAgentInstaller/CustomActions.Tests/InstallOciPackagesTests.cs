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
    public class InstallOciPackagesTests
    {
        [Fact]
        public void Setup_Ignores_ExeOnly_Options_When_Invoked_By_Msi()
        {
            var session = CreateSession("{\"APIKEY\":\"gui-api-key\",\"SITE\":\"gui.site\",\"DD_API_KEY\":\"command-line-api-key\",\"DD_SITE\":\"command-line.site\",\"DD_PROJECTLOCATION\":\"C:\\\\other-agent\",\"DD_APPLICATIONDATADIRECTORY\":\"C:\\\\other-data\",\"DD_AGENT_USER_NAME\":\"command-line-user\",\"DD_AGENT_USER_PASSWORD\":\"command-line-password\"}");

            var environment = new InstallOciPackages(session).InstallerEnvironmentVariables();

            environment.Should().Contain("DD_API_KEY", "gui-api-key");
            environment.Should().Contain("DD_SITE", "gui.site");
            environment.Should().NotContainKey("DD_PROJECTLOCATION");
            environment.Should().NotContainKey("DD_APPLICATIONDATADIRECTORY");
            environment.Should().NotContainKey("DD_AGENT_USER_NAME");
            environment.Should().NotContainKey("DD_AGENT_USER_PASSWORD");
        }

        [Fact]
        public void ImmediateHandoffOmitsEmptyValuesAndPreservesSemicolons()
        {
            var encoded = InstallOciPackages.EncodeMsiOptions(new Dictionary<string, string>
            {
                { "DD_SITE", "" },
                { "DD_HOSTNAME", "host;with;semicolons" },
                { "DD_API_KEY", null },
            });
            var json = Encoding.UTF8.GetString(Convert.FromBase64String(encoded));

            json.Should().Contain("\"DD_HOSTNAME\":\"host;with;semicolons\"");
            json.Should().NotContain("DD_SITE");
            json.Should().NotContain("DD_API_KEY");
        }

        [Fact]
        public void Setup_Uses_Msi_ApiKey_And_Site_Over_ExeOnly_Options()
        {
            var session = CreateSession("{\"APIKEY\":\"gui-api-key\",\"DD_API_KEY\":\"command-line-api-key\",\"SITE\":\"gui.site\",\"DD_SITE\":\"command-line.site\"}");

            var environment = new InstallOciPackages(session).InstallerEnvironmentVariables();

            environment.Should().Contain("DD_API_KEY", "gui-api-key");
            environment.Should().Contain("DD_SITE", "gui.site");
            environment.Should().NotContainValue("command-line-api-key");
            environment.Should().NotContainValue("command-line.site");
        }

        [Fact]
        public void Setup_Omits_Empty_DD_Options_And_Preserves_Semicolons()
        {
            var session = CreateSession("{\"SITE\":\"datadoghq.eu\",\"DD_SITE\":\"\",\"DD_TAGS\":\"\",\"DD_HOSTNAME\":\"host;with;semicolons\"}");

            var environment = new InstallOciPackages(session).InstallerEnvironmentVariables();

            environment.Should().Contain("DD_SITE", "datadoghq.eu");
            environment.Should().NotContainKey("DD_TAGS");
            environment.Should().Contain("DD_HOSTNAME", "host;with;semicolons");
        }

        [Theory]
        [InlineData("{\"APIKEY_FROM_CONFIG\":\"1\",\"APIKEY\":\"ENC[upgrade;secret]\"}", "")]
        [InlineData("{\"APIKEY_FROM_CONFIG\":\"1\",\"APIKEY\":\"existing-plain-key\"}", "")]
        [InlineData("{\"APIKEY\":\"explicit-key\"}", "explicit-key")]
        [InlineData("{\"APIKEY\":\"legacy-key\",\"DD_API_KEY\":\"\"}", "legacy-key")]
        public void Setup_Preserves_Legacy_APIKEY_Fallback(string json, string expected)
        {
            var session = CreateSession(json);

            var environment = new InstallOciPackages(session).InstallerEnvironmentVariables();

            // An empty value also prevents inheriting DD_API_KEY from the MSI process.
            environment.Should().Contain("DD_API_KEY", expected);
        }

        private static ISession CreateSession(string json)
        {
            var session = new Mock<ISession>();
            session.Setup(s => s.Components).Throws<InvalidOperationException>();
            session.Setup(s => s.CustomActionData).Returns(new CustomActionData("MSI_OPTIONS=" + Encode(json)));
            return session.Object;
        }

        private static string Encode(string json)
        {
            return Convert.ToBase64String(Encoding.UTF8.GetBytes(json));
        }
    }
}
