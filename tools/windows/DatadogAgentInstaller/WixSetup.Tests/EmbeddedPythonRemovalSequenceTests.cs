using Datadog.AgentCustomActions;
using FluentAssertions;
using WixSetup;
using WixSetup.Datadog_Agent;
using WixSharp;
using Xunit;

namespace WixSetup.Tests
{
    public class EmbeddedPythonRemovalSequenceTests
    {
        [Fact]
        public void RemoveFolderExDoesNotTrackEmbeddedPythonDirectories()
        {
            var paths = ReadInstallStateCA.PathsToRemoveOnUninstall().Values;
            paths.Should().NotContain("embedded3");
            paths.Should().Contain("bin\\agent");
            paths.Should().Contain("processes.d");
        }

        [Fact]
        public void StageEmbeddedPythonActionsAreSequencedForRemovalAndMaintenance()
        {
            var actions = new AgentCustomActions();
            var expectedCondition = (Conditions.Uninstalling | Conditions.RemovingForUpgrade | Conditions.Maintenance).ToString();

            actions.StageEmbeddedPython.Execute.Should().Be(Execute.deferred);
            actions.StageEmbeddedPython.When.Should().Be(When.Before);
            actions.StageEmbeddedPython.Step.Should().Be(Step.RemoveFiles);
            actions.StageEmbeddedPython.Return.Should().Be(Return.check);
            actions.StageEmbeddedPython.Condition.ToString().Should().Be(expectedCondition);

            actions.StageEmbeddedPythonRollback.Execute.Should().Be(Execute.rollback);
            actions.StageEmbeddedPythonRollback.When.Should().Be(When.Before);
            actions.StageEmbeddedPythonRollback.Step.ToString().Should().Be(actions.StageEmbeddedPython.Id.ToString());
            actions.StageEmbeddedPythonRollback.Condition.ToString().Should().Be(expectedCondition);

            // Staging delete + stale sweep is commit-only and runs for every operation, so an in-flight
            // major upgrade never deletes the old product's staged embedded3 before the outer commit.
            actions.DeleteStagedEmbeddedPython.Execute.Should().Be(Execute.commit);
            actions.DeleteStagedEmbeddedPython.Return.Should().Be(Return.ignore);
            actions.DeleteStagedEmbeddedPython.Condition.ToString().Should().Be(Condition.Always.ToString());

            // CleanupOnUninstall must run after staging so it never deletes embedded3 in place
            actions.CleanupOnUninstall.When.Should().Be(When.After);
            actions.CleanupOnUninstall.Step.ToString().Should().Be(actions.StageEmbeddedPython.Id.ToString());

            // pre.py must run before embedded3 is staged away
            actions.RunPreRemovePythonScript.When.Should().Be(When.Before);
            actions.RunPreRemovePythonScript.Step.ToString().Should().Be(actions.StageEmbeddedPythonRollback.Id.ToString());
        }
    }
}
