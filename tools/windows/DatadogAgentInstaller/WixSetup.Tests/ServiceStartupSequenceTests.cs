using FluentAssertions;
using WixSharp;
using WixSetup;
using WixSetup.Datadog_Agent;
using Xunit;

namespace WixSetup.Tests
{
    public class ServiceStartupSequenceTests
    {
        [Fact]
        public void RemovedMsiOwnsInstallerRollbackDuringUninstallAndUpgradeRemoval()
        {
            var actions = new AgentCustomActions();
            var removalCondition = (Conditions.Uninstalling | Conditions.RemovingForUpgrade) & Conditions.NOT_FleetManagedInstall;

            actions.SetupInstallerRemovalRollback.Execute.Should().Be(Execute.rollback);
            actions.SetupInstallerRemovalRollback.Return.Should().Be(Return.check);
            // Scheduled between the pre-remove hook and purge so a failure in purge or any
            // later removal step rolls back through this action.
            actions.SetupInstallerRemovalRollback.When.Should().Be(When.After);
            actions.SetupInstallerRemovalRollback.Step.ToString().Should().Be(actions.RunPreRemoveHook.Id.ToString());
            actions.RunPreRemoveHook.When.Should().Be(When.Before);
            actions.RunPreRemoveHook.Step.ToString().Should().Be(actions.PurgeOciPackages.Id.ToString());
            actions.SetupInstallerRemovalRollback.Condition.ToString().Should().Be(removalCondition.ToString());
        }

        [Fact]
        public void ServiceProtectionUsesTheExistingStopAndStartPositions()
        {
            var actions = new AgentCustomActions();
            actions.StopDDServices.When.Should().Be(When.Before);
            actions.StopDDServices.Step.Should().Be(Step.StopServices);
            actions.StopDDServices.Execute.Should().Be(Execute.deferred);
            actions.StopDDServicesRollback.Step.ToString().Should().Be(actions.StopDDServices.Id.ToString());
            actions.StopDDServicesRollback.Execute.Should().Be(Execute.rollback);
            // Stop remains unconditional, but only removal needs the enable rollback.
            actions.StopDDServices.Condition.ToString().Should().Be(Condition.Always.ToString());
            actions.StopDDServicesRollback.Condition.ToString().Should().Be(
                (Conditions.Uninstalling | Conditions.RemovingForUpgrade).ToString());
            actions.StartDDServices.When.Should().Be(When.After);
            actions.StartDDServices.Step.Should().Be(Step.StartServices);
            actions.DDCreateFolders.Step.Should().Be(Step.InstallInitialize);
            actions.RestoreDaclRollback.Step.Should().Be(Step.InstallInitialize);
        }
    }
}
