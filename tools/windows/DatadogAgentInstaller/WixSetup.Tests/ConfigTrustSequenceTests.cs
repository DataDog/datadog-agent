using FluentAssertions;
using WixSharp;
using WixSetup.Datadog_Agent;
using Xunit;

namespace WixSetup.Tests
{
    public class ConfigTrustSequenceTests
    {
        [Fact]
        public void Execution_Trust_Check_Is_Unconditional_And_Precedes_The_Transaction()
        {
            var actions = new AgentCustomActions();

            actions.EnsureSecureConfigRoot.Sequence.Should().Be(Sequence.InstallExecuteSequence);
            actions.EnsureSecureConfigRoot.Return.Should().Be(Return.check);
            actions.EnsureSecureConfigRoot.Execute.Should().Be(Execute.immediate);
            actions.EnsureSecureConfigRoot.Condition.ToString().Should().Be(Condition.Always.ToString());
            actions.EnsureSecureConfigRoot.When.Should().Be(When.After);
            actions.EnsureSecureConfigRoot.Step.Should().Be(Step.InstallValidate);
            actions.DetectConfig.Sequence.ToString().Should().Be(
                (Sequence.InstallExecuteSequence | Sequence.InstallUISequence).ToString());
            actions.DetectConfig.Execute.Should().Be(Execute.firstSequence);
            actions.DetectConfig.When.Should().Be(When.After);
            actions.DetectConfig.Step.Should().Be(Step.CostFinalize);
        }

        [Fact]
        public void Config_File_Permissions_Run_After_Setup_Writes_The_Configuration()
        {
            var actions = new AgentCustomActions();

            // ConfigureUser creates the account and must stay before InstallServices.
            actions.ConfigureUser.Step.ToString().Should().Be(actions.DecompressPythonDistributions.Id.ToString());
            // Setup creates datadog.yaml and the post-install hook may modify it; the Agent user's file
            // permissions are applied after both.
            actions.RunPostInstallHook.Step.ToString().Should().Be(actions.InstallOciPackages.Id.ToString());
            actions.ConfigureFilePermissions.When.Should().Be(When.After);
            actions.ConfigureFilePermissions.Step.ToString().Should().Be(actions.RunPostInstallHook.Id.ToString());
            actions.ConfigureFilePermissions.Execute.Should().Be(Execute.deferred);
            actions.ConfigureFilePermissionsRollback.Step.ToString().Should().Be(actions.ConfigureFilePermissions.Id.ToString());
            actions.ConfigureFilePermissionsRollback.Execute.Should().Be(Execute.rollback);
            // ConfigureFilePermissions reads the previous Agent user that WriteInstallState replaces.
            actions.WriteInstallState.When.Should().Be(When.After);
            actions.WriteInstallState.Step.ToString().Should().Be(actions.ConfigureFilePermissions.Id.ToString());
            actions.CleanupOnRollback.Step.ToString().Should().Be(actions.CopyExampleConfigs.Id.ToString());
        }
    }
}
