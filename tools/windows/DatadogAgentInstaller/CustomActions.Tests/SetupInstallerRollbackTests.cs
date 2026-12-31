using System;
using System.IO;
using Datadog.CustomActions;
using Datadog.CustomActions.Interfaces;
using FluentAssertions;
using Moq;
using WixToolset.Dtf.WindowsInstaller;
using Xunit;

namespace CustomActions.Tests
{
    public sealed class SetupInstallerRollbackTests : IDisposable
    {
        private readonly string _installDir = Path.Combine(Path.GetTempPath(), Guid.NewGuid().ToString("N"));
        private readonly string _msiPath;

        public SetupInstallerRollbackTests()
        {
            Directory.CreateDirectory(_installDir);
            _msiPath = Path.Combine(_installDir, "agent.msi");
            File.WriteAllText(_msiPath, "MSI payload");
        }

        public void Dispose()
        {
            Directory.Delete(_installDir, true);
        }

        private static System.Diagnostics.Process CompletedProcess(int exitCode)
        {
            var process = System.Diagnostics.Process.Start(new System.Diagnostics.ProcessStartInfo("cmd.exe", $"/c exit {exitCode}")
            {
                UseShellExecute = false,
                CreateNoWindow = true
            });
            process.WaitForExit();
            return process;
        }

        private Mock<ISession> CreateSession(string msiPath, string fleetInstall = "")
        {
            var session = new Mock<ISession>();
            session.Setup(s => s.Components).Throws<InvalidOperationException>();
            session.Setup(s => s.CustomActionData).Returns(new CustomActionData(
                $"PROJECTLOCATION={_installDir};DATABASE={msiPath};FLEET_INSTALL={fleetInstall}"));
            return session;
        }

        [Fact]
        public void RollbackRunsSetupInstallerForTheRestoredMsi()
        {
            var session = CreateSession(_msiPath);
            string executable = null;
            string command = null;
            session.Setup(s => s.RunCommand(It.IsAny<string>(), It.IsAny<string>()))
                .Callback<string, string>((path, cmd) =>
                {
                    executable = path;
                    command = cmd;
                })
                .Returns(() => CompletedProcess(0));

            SetupInstallerCustomAction.SetupInstallerRollback(session.Object).Should().Be(ActionResult.Success);

            executable.Should().Be(Path.Combine(_installDir, "bin", "datadog-installer.exe"));
            command.Should().Be($"setup-installer --rollback \"{_msiPath}\"");
        }

        [Fact]
        public void RollbackFailsWhenSetupInstallerFails()
        {
            var session = CreateSession(_msiPath);
            session.Setup(s => s.RunCommand(It.IsAny<string>(), It.IsAny<string>()))
                .Returns(() => CompletedProcess(1));

            SetupInstallerCustomAction.SetupInstallerRollback(session.Object).Should().Be(ActionResult.Failure);
        }

        [Fact]
        public void RollbackFailsWhenTheRestoredMsiIsMissing()
        {
            var session = CreateSession(Path.Combine(_installDir, "missing.msi"));

            SetupInstallerCustomAction.SetupInstallerRollback(session.Object).Should().Be(ActionResult.Failure);
            session.Verify(s => s.RunCommand(It.IsAny<string>(), It.IsAny<string>()), Times.Never);
        }

        [Fact]
        public void RollbackIsSkippedForFleetInstalls()
        {
            var session = CreateSession(_msiPath, fleetInstall: "1");

            SetupInstallerCustomAction.SetupInstallerRollback(session.Object).Should().Be(ActionResult.Success);
            session.Verify(s => s.RunCommand(It.IsAny<string>(), It.IsAny<string>()), Times.Never);
        }
    }
}
