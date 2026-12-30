using System;
using System.IO;
using System.Security.AccessControl;
using Datadog.CustomActions;
using Moq;
using Xunit;
using ActionResult = WixToolset.Dtf.WindowsInstaller.ActionResult;
using ISession = Datadog.CustomActions.Interfaces.ISession;

namespace CustomActions.Tests
{
    public class CopyExampleConfigsTests
    {
        [Theory]
        [InlineData(null, false)]
        [InlineData(null, true)]
        [InlineData("", true)]
        [InlineData("customer scripts and credentials\n", true)]
        public void ParConfig_Should_Be_Initialized_Only_When_Absent(string existingContent, bool exampleExists)
        {
            var root = Path.Combine(Path.GetTempPath(), $"ParConfigTests-{Guid.NewGuid()}");
            var live = Path.Combine(root, "private-action-runner", "powershell-script-config.yaml");
            Directory.CreateDirectory(Path.GetDirectoryName(live));
            try
            {
                const string defaults = "packaged sample scripts\n";
                if (exampleExists)
                {
                    File.WriteAllText(live + ".example", defaults);
                }
                string originalDacl = null;
                if (existingContent != null)
                {
                    File.WriteAllText(live, existingContent);
                    var security = File.GetAccessControl(live, AccessControlSections.Access);
                    security.SetAccessRuleProtection(true, true);
                    File.SetAccessControl(live, security);
                    originalDacl = File.GetAccessControl(live, AccessControlSections.Access)
                        .GetSecurityDescriptorSddlForm(AccessControlSections.Access);
                    File.SetAttributes(live, FileAttributes.ReadOnly);
                }

                Assert.Equal(ActionResult.Success, ConfigFilesCustomActions.CopyExampleConfigs(CreateSession(root)));
                if (existingContent != null)
                {
                    Assert.Equal(existingContent, File.ReadAllText(live));
                    Assert.Equal(originalDacl, File.GetAccessControl(live, AccessControlSections.Access)
                        .GetSecurityDescriptorSddlForm(AccessControlSections.Access));
                    Assert.True((File.GetAttributes(live) & FileAttributes.ReadOnly) != 0);
                }
                else if (exampleExists)
                {
                    Assert.Equal(defaults, File.ReadAllText(live));
                }
                else
                {
                    Assert.False(File.Exists(live));
                }
            }
            finally
            {
                if (File.Exists(live))
                {
                    File.SetAttributes(live, FileAttributes.Normal);
                }
                Directory.Delete(root, true);
            }
        }

        [Fact]
        public void Examples_Are_Copied_Verbatim_But_Datadog_Yaml_Is_Left_To_Setup()
        {
            var root = Path.Combine(Path.GetTempPath(), $"CopyExampleConfigsTests-{Guid.NewGuid()}");
            Directory.CreateDirectory(root);
            try
            {
                const string example = "# comment\nkey: <PLACEHOLDER>\r\n";
                File.WriteAllText(Path.Combine(root, "system-probe.yaml.example"), example);
                File.WriteAllText(Path.Combine(root, "datadog.yaml.example"), example);

                Assert.Equal(ActionResult.Success, ConfigFilesCustomActions.CopyExampleConfigs(CreateSession(root)));

                Assert.Equal(example, File.ReadAllText(Path.Combine(root, "system-probe.yaml")));
                Assert.False(File.Exists(Path.Combine(root, "datadog.yaml")), "setup creates datadog.yaml");
            }
            finally
            {
                Directory.Delete(root, true);
            }
        }

        private static ISession CreateSession(string root)
        {
            var session = new Mock<ISession>();
            session.Setup(s => s["APPLICATIONDATADIRECTORY"]).Returns(root);
            return session.Object;
        }
    }
}
