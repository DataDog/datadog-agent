using System;
using System.IO;
using CustomActions.Tests.Helpers;
using Datadog.CustomActions;
using FluentAssertions;
using WixToolset.Dtf.WindowsInstaller;
using Xunit;

namespace CustomActions.Tests
{
    public class ConfigTrustTests : SessionTestBaseSetup, IDisposable
    {
        private readonly string _configRoot = Path.Combine(Path.GetTempPath(), $"ConfigTrustTests-{Guid.NewGuid()}");

        public ConfigTrustTests()
        {
            Session.Object["APPLICATIONDATADIRECTORY"] = _configRoot;
        }

        public void Dispose()
        {
            if (Directory.Exists(_configRoot))
            {
                Directory.Delete(_configRoot, true);
            }
        }

        [ElevatedFact]
        public void Config_Detection_Does_Not_Import_Api_Key_Or_Site()
        {
            TestDirectory.CreateOwnedBy(_configRoot, TestDirectory.Administrators);
            File.WriteAllText(Path.Combine(_configRoot, "datadog.yaml"), "api_key: existing\nsite: custom.example\n");

            ConfigFilesCustomActions.DetectConfig(Session.Object).Should().Be(ActionResult.Success);

            Session.Object["DATADOGYAMLEXISTS"].Should().Be("yes");
            Session.Object["APIKEY"].Should().BeNullOrEmpty("existing values must not become install overrides");
            Session.Object["SITE"].Should().BeNullOrEmpty();
            Session.Object["DD_API_KEY"].Should().BeNullOrEmpty();
            Session.Object["DD_SITE"].Should().BeNullOrEmpty();
        }

        [Theory]
        [InlineData(null, null, null)]
        [InlineData("legacy", null, "legacy")]
        [InlineData(null, "direct", "direct")]
        [InlineData("legacy", "direct", "direct")]
        public void Config_Detection_Normalizes_Legacy_Aliases_Into_DD_Properties(string legacy, string direct, string expected)
        {
            Session.Object["APIKEY"] = legacy;
            Session.Object["DD_API_KEY"] = direct;
            Session.Object["SITE"] = legacy;
            Session.Object["DD_SITE"] = direct;

            ConfigFilesCustomActions.DetectConfig(Session.Object).Should().Be(ActionResult.Success);

            Session.Object["DD_API_KEY"].Should().Be(expected);
            Session.Object["DD_SITE"].Should().Be(expected);
            Session.Object["APIKEY"].Should().BeNullOrEmpty("cleared so a later GUI edit cannot revert to it");
            Session.Object["SITE"].Should().BeNullOrEmpty();
        }

        [Fact]
        public void Invalid_Root_Is_Untrusted()
        {
            Session.Object[PrerequisitesCustomActions.ConfigRootUntrustedProperty] = "False";
            Session.Object["APPLICATIONDATADIRECTORY"] = "";

            ConfigFilesCustomActions.DetectConfig(Session.Object).Should().Be(ActionResult.Success);

            Session.Object[PrerequisitesCustomActions.ConfigRootUntrustedProperty].Should().Be("True");
            Session.Object["DATADOGYAMLEXISTS"].Should().Be("no");
        }

        [Theory]
        [InlineData(false)]
        [InlineData(true)]
        public void UI_Check_Reports_Validation_Without_Exiting(bool invalid)
        {
            if (invalid)
            {
                Session.Object["APPLICATIONDATADIRECTORY"] = "";
            }

            PrerequisitesCustomActions.EnsureSecureConfigRoot(Session.Object,
                calledFromUIControl: true).Should().Be(ActionResult.Success);

            Session.Object[PrerequisitesCustomActions.ConfigRootUntrustedProperty].Should().Be(invalid ? "True" : "False");
            if (invalid)
            {
                Session.Object["ErrorModal_ErrorMessage"].Should().NotBeNullOrEmpty();
            }
        }

        [Fact]
        public void Execution_Check_Fails_When_Root_Is_Invalid()
        {
            Session.Object["APPLICATIONDATADIRECTORY"] = "";

            PrerequisitesCustomActions.EnsureSecureConfigRoot(Session.Object).Should().Be(ActionResult.Failure);

            Session.Object[PrerequisitesCustomActions.ConfigRootUntrustedProperty].Should().Be("True");
        }

        [ElevatedFact]
        public void Execution_Check_Rejects_Ownership_Changed_After_Config_Detection()
        {
            TestDirectory.CreateOwnedBy(_configRoot, TestDirectory.Administrators);
            File.WriteAllText(Path.Combine(_configRoot, "datadog.yaml"), "site: custom.example\n");
            ConfigFilesCustomActions.DetectConfig(Session.Object).Should().Be(ActionResult.Success);
            TestDirectory.SetOwner(_configRoot, TestDirectory.UntrustedOwner);

            PrerequisitesCustomActions.EnsureSecureConfigRoot(Session.Object).Should().Be(ActionResult.Failure);

            Session.Object[PrerequisitesCustomActions.ConfigRootUntrustedProperty].Should().Be("True");
        }

        [Fact]
        public void Missing_Root_Is_Not_Created()
        {
            ConfigFilesCustomActions.DetectConfig(Session.Object).Should().Be(ActionResult.Success);

            Directory.Exists(_configRoot).Should().BeFalse("the check must remain read-only");
            Session.Object[PrerequisitesCustomActions.ConfigRootUntrustedProperty].Should().Be("False");
            Session.Object["DATADOGYAMLEXISTS"].Should().Be("no");
        }

        [ElevatedTheory]
        [InlineData(false)]
        [InlineData(true)]
        public void Config_Detection_Rechecks_Ownership_Regardless_Of_Cached_Trust(bool trusted)
        {
            TestDirectory.CreateOwnedBy(_configRoot,
                trusted ? TestDirectory.Administrators : TestDirectory.UntrustedOwner);
            File.WriteAllText(Path.Combine(_configRoot, "datadog.yaml"), "site: custom.example\n");
            Session.Object[PrerequisitesCustomActions.ConfigRootUntrustedProperty] = trusted ? "True" : "False";

            ConfigFilesCustomActions.DetectConfig(Session.Object).Should().Be(ActionResult.Success);

            Session.Object["DATADOGYAMLEXISTS"].Should().Be(trusted ? "yes" : "no");
            Session.Object[PrerequisitesCustomActions.ConfigRootUntrustedProperty].Should().Be(trusted ? "False" : "True");
        }

        [ElevatedTheory]
        [InlineData(false)]
        [InlineData(true)]
        public void Flare_Read_Requires_A_Trusted_Root(bool trusted)
        {
            TestDirectory.CreateOwnedBy(_configRoot,
                trusted ? TestDirectory.Administrators : TestDirectory.UntrustedOwner);
            File.WriteAllText(Path.Combine(_configRoot, "datadog.yaml"), "api_key: existing\nsite: custom.example\n");

            var read = ConfigFilesCustomActions.TryReadApiKeyAndSite(Session.Object, out var apiKey, out var site);

            read.Should().Be(trusted);
            apiKey.Should().Be(trusted ? "existing" : null);
            site.Should().Be(trusted ? "custom.example" : null);
        }
    }
}
