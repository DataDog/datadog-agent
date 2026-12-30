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
            var session = CreateSession("{\"DD_API_KEY\":\"api-key\",\"DD_SITE\":\"datadoghq.eu\",\"DD_PROJECTLOCATION\":\"C:\\\\other-agent\",\"DD_APPLICATIONDATADIRECTORY\":\"C:\\\\other-data\",\"DD_AGENT_USER_NAME\":\"command-line-user\",\"DD_AGENT_USER_PASSWORD\":\"command-line-password\"}");

            var environment = new InstallOciPackages(session).InstallerEnvironmentVariables();

            environment.Should().Contain("DD_API_KEY", "api-key");
            environment.Should().Contain("DD_SITE", "datadoghq.eu");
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
        public void Setup_Omits_Empty_DD_Options_And_Preserves_Semicolons()
        {
            var session = CreateSession("{\"DD_SITE\":\"\",\"DD_TAGS\":\"\",\"DD_HOSTNAME\":\"host;with;semicolons\"}");

            var environment = new InstallOciPackages(session).InstallerEnvironmentVariables();

            environment.Should().NotContainKey("DD_SITE");
            environment.Should().NotContainKey("DD_TAGS");
            environment.Should().Contain("DD_HOSTNAME", "host;with;semicolons");
        }

        [Fact]
        public void Setup_Clears_Inherited_Api_Key_Without_An_Explicit_Key()
        {
            var environment = new InstallOciPackages(CreateSession("{}")).InstallerEnvironmentVariables();

            // An empty value prevents inheriting DD_API_KEY from the MSI process; setup then keeps the
            // existing configuration value.
            environment.Should().Contain("DD_API_KEY", "");
        }

        [Theory]
        [InlineData(null, null, null)]
        [InlineData("legacy-key", null, "legacy-key")]
        [InlineData(null, "direct-key", "direct-key")]
        [InlineData("legacy-key", "direct-key", "direct-key")]
        public void Collect_Gives_DD_API_KEY_And_DD_SITE_Precedence(string legacyValue, string directValue, string expected)
        {
            var options = Collect(new Dictionary<string, string>
            {
                { "APIKEY", legacyValue }, { "DD_API_KEY", directValue },
                { "SITE", legacyValue }, { "DD_SITE", directValue },
            });

            options.TryGetValue("DD_API_KEY", out var apiKey);
            options.TryGetValue("DD_SITE", out var site);
            if (expected == null)
            {
                apiKey.Should().BeNullOrEmpty();
                site.Should().BeNullOrEmpty();
            }
            else
            {
                apiKey.Should().Be(expected);
                site.Should().Be(expected);
            }
        }

        [Fact]
        public void Collect_Maps_Legacy_Options_Unless_A_Direct_Option_Is_Set()
        {
            var options = Collect(new Dictionary<string, string>
            {
                { "HOSTNAME", "legacy-host" },
                { "DD_HOSTNAME", "direct-host" },
                { "TAGS", "legacy:tag" },
                { "DD_HOST_TAGS", "direct:tag" },
                { "APM_ENABLED", "false" },
                { "TRACE_DD_URL", "https://trace.example" },
                { "LOGS_DD_URL", "logs.example:10516" },
                { "PROCESS_DD_URL", "https://process.example" },
                { "CMD_PORT", "5002" },
                { "HOSTNAME_FQDN_ENABLED", "yes" },
                { "EC2_USE_WINDOWS_PREFIX_DETECTION", "true" },
                { "LOGS_ENABLED", "On" },
                { "PROCESS_ENABLED", "true" },
                { "PROCESS_DISCOVERY_ENABLED", "false" },
                { "PYVER", "2" },
            });

            options.Should().Contain("DD_HOSTNAME", "direct-host");
            options.TryGetValue("DD_TAGS", out var tags);
            tags.Should().BeNullOrEmpty("DD_HOST_TAGS is a direct alias of TAGS");
            options.Should().Contain("DD_APM_ENABLED", "false");
            options.Should().Contain("DD_APM_DD_URL", "https://trace.example");
            options.Should().Contain("DD_LOGS_CONFIG_LOGS_DD_URL", "logs.example:10516");
            options.Should().Contain("DD_PROCESS_CONFIG_PROCESS_DD_URL", "https://process.example");
            options.Should().Contain("DD_CMD_PORT", "5002");
            options.Should().Contain("DD_HOSTNAME_FQDN", "true", "YAML 1.1 booleans are normalized for setup");
            options.Should().Contain("DD_EC2_USE_WINDOWS_PREFIX_DETECTION", "true");
            options.Should().Contain("DD_LOGS_ENABLED", "true");
            options.Should().Contain("DD_PROCESS_CONFIG_PROCESS_COLLECTION_ENABLED", "true");
            options.Should().Contain("DD_PROCESS_CONFIG_PROCESS_DISCOVERY_ENABLED", "false");
            options.Values.Should().NotContain("2", "PYVER is obsolete");
        }

        [Theory]
        [InlineData(null, null, "http://legacy.example:3128/", "http://legacy.example:3128/")]
        [InlineData("http://direct-http.example", null, "http://direct-http.example", "http://legacy.example:3128/")]
        [InlineData(null, "http://direct-https.example", "http://legacy.example:3128/", "http://direct-https.example")]
        public void Collect_Legacy_Proxy_Fills_Only_The_Missing_Side(string http, string https, string expectedHttp, string expectedHttps)
        {
            var options = Collect(new Dictionary<string, string>
            {
                { "PROXY_HOST", "legacy.example" },
                { "PROXY_PORT", "3128" },
                { "DD_PROXY_HTTP", http },
                { "DD_PROXY_HTTPS", https },
            });

            options.Should().Contain("DD_PROXY_HTTP", expectedHttp);
            options.Should().Contain("DD_PROXY_HTTPS", expectedHttps);
        }

        [Fact]
        public void Collect_Rejects_An_Invalid_Proxy_Port()
        {
            Action collect = () => Collect(new Dictionary<string, string>
            {
                { "PROXY_HOST", "legacy.example" },
                { "PROXY_PORT", "not-a-port" },
            });

            collect.Should().Throw<ArgumentException>();
        }

        private static Dictionary<string, string> Collect(Dictionary<string, string> properties)
        {
            return InstallOciPackages.CollectMsiOptions(
                name => properties.TryGetValue(name, out var value) ? value : null,
                MsiOptionCatalog.Names, MsiOptionCatalog.IgnoredNames, _ => { });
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
