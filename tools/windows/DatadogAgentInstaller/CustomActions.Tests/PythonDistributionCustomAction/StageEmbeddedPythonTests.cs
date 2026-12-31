using System;
using System.Collections.Generic;
using System.IO;
using System.Linq;
using System.Threading.Tasks;
using Datadog.CustomActions;
using Datadog.CustomActions.Interfaces;
using FluentAssertions;
using Moq;
using WixToolset.Dtf.WindowsInstaller;
using Xunit;

namespace CustomActions.Tests.PythonDistributionCustomAction
{
    public class StageEmbeddedPythonTests : IDisposable
    {
        private readonly string _rootDir;
        private readonly string _projectLocation;
        private readonly string _rollbackRoot;
        private readonly Mock<ISession> _session;
        private readonly Mock<IFileSystemServices> _fs;
        private readonly Mock<IServiceController> _svc;
        private readonly List<string> _logs = new();

        public StageEmbeddedPythonTests()
        {
            _rootDir = Path.Combine(Path.GetTempPath(), $"dd-wina140-test-{Guid.NewGuid():N}");
            _projectLocation = Path.Combine(_rootDir, "Datadog Agent");
            _rollbackRoot = Path.Combine(_rootDir, "rollback");
            Directory.CreateDirectory(_projectLocation);
            Directory.CreateDirectory(_rollbackRoot);

            _session = new Mock<ISession>();
            _session.Setup(s => s.Log(It.IsAny<string>(), It.IsAny<string>(), It.IsAny<string>(), It.IsAny<int>())).Callback<string, string, string, int>((m, _, __, ___) => _logs.Add(m));
            _session.Setup(s => s.Message(It.IsAny<InstallMessage>(), It.IsAny<WixToolset.Dtf.WindowsInstaller.Record>())).Returns(MessageResult.OK);
            _session.Setup(s => s["PROJECTLOCATION"]).Returns(_projectLocation);
            _session.Setup(s => s["APPLICATIONDATADIRECTORY"]).Returns(Path.Combine(_rootDir, "ProgramData"));
            _session.Setup(s => s["REMOVE"]).Returns("ALL");
            _session.Setup(s => s["UPGRADINGPRODUCTCODE"]).Returns(string.Empty);

            _fs = new Mock<IFileSystemServices>();
            _svc = new Mock<IServiceController>();
        }

        public void Dispose()
        {
            try
            {
                if (Directory.Exists(_rootDir))
                {
                    Directory.Delete(_rootDir, true);
                }
            }
            catch
            {
                // best-effort cleanup
            }
        }

        private Datadog.CustomActions.PythonDistributionCustomAction CreateSut()
        {
            return new Datadog.CustomActions.PythonDistributionCustomAction(
                _session.Object,
                "stageEmbeddedPython",
                _fs.Object,
                _svc.Object,
                _rollbackRoot);
        }

        private string CreateEmbeddedDir(string name, string fileName = "python.exe", string content = "stub")
        {
            var dir = Path.Combine(_projectLocation, name);
            Directory.CreateDirectory(dir);
            File.WriteAllText(Path.Combine(dir, fileName), content);
            return dir;
        }

        [Fact]
        public void StageAndCommit_MovesEmbedded3InsideProjectLocationAndDeletesOnCommit()
        {
            var embedded3 = CreateEmbeddedDir("embedded3");

            var sut = CreateSut();
            sut.StageEmbeddedPython(TimeSpan.FromSeconds(2)).Should().Be(ActionResult.Success);

            Directory.Exists(embedded3).Should().BeFalse();
            var stagingDirs = Directory.GetDirectories(_projectLocation, $"{Datadog.CustomActions.PythonDistributionCustomAction.StagingDirPrefix}*");
            stagingDirs.Should().HaveCount(1);
            File.Exists(Path.Combine(stagingDirs[0], "embedded3", "python.exe")).Should().BeTrue();

            // Commit removes staging dir and, since nothing else remains, the empty PROJECTLOCATION
            Datadog.CustomActions.PythonDistributionCustomAction.DeleteStagedEmbeddedPython(_session.Object).Should().Be(ActionResult.Success);
            Directory.Exists(stagingDirs[0]).Should().BeFalse();
            Directory.Exists(_projectLocation).Should().BeFalse();
        }

        [Fact]
        public void StageAndCommit_KeepsNonEmptyProjectLocation()
        {
            CreateEmbeddedDir("embedded3");
            CreateEmbeddedDir("bin", "agent.exe");

            CreateSut().StageEmbeddedPython(TimeSpan.FromSeconds(2)).Should().Be(ActionResult.Success);
            Datadog.CustomActions.PythonDistributionCustomAction.DeleteStagedEmbeddedPython(_session.Object).Should().Be(ActionResult.Success);

            Directory.GetDirectories(_projectLocation, $"{Datadog.CustomActions.PythonDistributionCustomAction.StagingDirPrefix}*").Should().BeEmpty();
            Directory.Exists(_projectLocation).Should().BeTrue();
        }

        [Fact]
        public void StageAndRollback_RestoresEmbedded3AndRemovesEmptyStagingWrapper()
        {
            var embedded3 = CreateEmbeddedDir("embedded3", "marker.txt", "original");

            CreateSut().StageEmbeddedPython(TimeSpan.FromSeconds(2)).Should().Be(ActionResult.Success);
            Directory.Exists(embedded3).Should().BeFalse();

            CreateSut().StageEmbeddedPythonRollback().Should().Be(ActionResult.Success);

            Directory.Exists(embedded3).Should().BeTrue();
            File.ReadAllText(Path.Combine(embedded3, "marker.txt")).Should().Be("original");
            Directory.GetDirectories(_projectLocation, $"{Datadog.CustomActions.PythonDistributionCustomAction.StagingDirPrefix}*").Should().BeEmpty();
        }

        [Fact]
        public void Stage_WhenFileIsLockedBeyondTimeout_FailsCleanlyLeavingEmbedded3Intact()
        {
            var embedded3 = CreateEmbeddedDir("embedded3", "locked.txt", "keep");
            var lockedFile = Path.Combine(embedded3, "locked.txt");

            // Open exclusively (FileShare.None) so Directory.Move fails on Windows
            using (new FileStream(lockedFile, FileMode.Open, FileAccess.ReadWrite, FileShare.None))
            {
                var result = CreateSut().StageEmbeddedPython(TimeSpan.FromMilliseconds(350));
                result.Should().Be(ActionResult.Failure);
            }

            Directory.Exists(embedded3).Should().BeTrue();
            File.ReadAllText(lockedFile).Should().Be("keep");
            Directory.GetDirectories(_projectLocation, $"{Datadog.CustomActions.PythonDistributionCustomAction.StagingDirPrefix}*").Should().BeEmpty();

            // The rollback record was persisted before the failed move; rolling back is a harmless no-op.
            CreateSut().StageEmbeddedPythonRollback().Should().Be(ActionResult.Success);
            Directory.Exists(embedded3).Should().BeTrue();
            File.ReadAllText(lockedFile).Should().Be("keep");
            _logs.Should().Contain(l => l.Contains("Failed to move") && l.Contains("Win32Error="));
        }

        [Fact]
        public void Stage_WhenLockClearsBeforeTimeout_RetriesAndSucceeds()
        {
            var embedded3 = CreateEmbeddedDir("embedded3", "transient.txt", "ok");
            var lockedFile = Path.Combine(embedded3, "transient.txt");

            var handle = new FileStream(lockedFile, FileMode.Open, FileAccess.ReadWrite, FileShare.None);
            _ = Task.Run(async () =>
            {
                await Task.Delay(250);
                handle.Dispose();
            });

            var result = CreateSut().StageEmbeddedPython(TimeSpan.FromSeconds(5));
            result.Should().Be(ActionResult.Success);
            Directory.Exists(embedded3).Should().BeFalse();
            _logs.Should().Contain(l => l.Contains("Moved") && l.Contains("attempts"));
        }

        [Fact]
        public void Stage_WhenEmbedded3Missing_OverwritesStaleRollbackRecord()
        {
            // Transaction A stages embedded3 and commits, but its staged folder is left behind.
            var embedded3 = CreateEmbeddedDir("embedded3", "marker.txt", "old");
            CreateSut().StageEmbeddedPython(TimeSpan.FromSeconds(2)).Should().Be(ActionResult.Success);
            Directory.Exists(embedded3).Should().BeFalse();

            // Transaction B finds no embedded3 to stage, then rolls back.
            CreateSut().StageEmbeddedPython(TimeSpan.FromSeconds(2)).Should().Be(ActionResult.Success);
            File.ReadAllText(Path.Combine(_rollbackRoot, "stageEmbeddedPython.json")).Should().NotContain("DirectoryMoveRollbackData");
            CreateSut().StageEmbeddedPythonRollback().Should().Be(ActionResult.Success);

            // B's rollback must not resurrect A's staged copy.
            Directory.Exists(embedded3).Should().BeFalse();
        }

        [Fact]
        public void Stage_PersistsRollbackRecordBeforeMoving()
        {
            CreateEmbeddedDir("embedded3");

            CreateSut().StageEmbeddedPython(TimeSpan.FromSeconds(2)).Should().Be(ActionResult.Success);

            var record = Path.Combine(_rollbackRoot, "stageEmbeddedPython.json");
            File.Exists(record).Should().BeTrue();
            File.ReadAllText(record).Should().Contain("DirectoryMoveRollbackData");
        }

        [Fact]
        public void Rollback_WhenStagedFileIsLockedBriefly_RetriesAndRestores()
        {
            var embedded3 = CreateEmbeddedDir("embedded3", "marker.txt", "original");
            CreateSut().StageEmbeddedPython(TimeSpan.FromSeconds(2)).Should().Be(ActionResult.Success);
            var staged = Directory.GetFiles(_projectLocation, "marker.txt", SearchOption.AllDirectories).Single();

            var previous = Datadog.CustomActions.Rollback.DirectoryMoveRollbackData.RestoreRetryTimeout;
            Datadog.CustomActions.Rollback.DirectoryMoveRollbackData.RestoreRetryTimeout = TimeSpan.FromSeconds(10);
            try
            {
                var handle = new FileStream(staged, FileMode.Open, FileAccess.ReadWrite, FileShare.None);
                _ = Task.Run(async () =>
                {
                    await Task.Delay(2500);
                    handle.Dispose();
                });

                CreateSut().StageEmbeddedPythonRollback().Should().Be(ActionResult.Success);
            }
            finally
            {
                Datadog.CustomActions.Rollback.DirectoryMoveRollbackData.RestoreRetryTimeout = previous;
            }

            File.ReadAllText(Path.Combine(embedded3, "marker.txt")).Should().Be("original");
            Directory.GetDirectories(_projectLocation, $"{Datadog.CustomActions.PythonDistributionCustomAction.StagingDirPrefix}*").Should().BeEmpty();
        }

        [Fact]
        public void Rollback_WhenLockedPartialReplacementExists_MovesItAsideAndRestores()
        {
            var embedded3 = CreateEmbeddedDir("embedded3", "marker.txt", "original");
            CreateSut().StageEmbeddedPython(TimeSpan.FromSeconds(2)).Should().Be(ActionResult.Success);

            // Simulate a partial embedded3 left by a failed repair, with a briefly locked file.
            var partial = CreateEmbeddedDir("embedded3", "partial.txt", "partial");
            var partialFile = Path.Combine(partial, "partial.txt");

            var previous = Datadog.CustomActions.Rollback.DirectoryMoveRollbackData.RestoreRetryTimeout;
            Datadog.CustomActions.Rollback.DirectoryMoveRollbackData.RestoreRetryTimeout = TimeSpan.FromSeconds(10);
            try
            {
                var handle = new FileStream(partialFile, FileMode.Open, FileAccess.ReadWrite, FileShare.None);
                _ = Task.Run(async () =>
                {
                    await Task.Delay(2500);
                    handle.Dispose();
                });

                CreateSut().StageEmbeddedPythonRollback().Should().Be(ActionResult.Success);
            }
            finally
            {
                Datadog.CustomActions.Rollback.DirectoryMoveRollbackData.RestoreRetryTimeout = previous;
            }

            File.ReadAllText(Path.Combine(embedded3, "marker.txt")).Should().Be("original");
            File.Exists(Path.Combine(embedded3, "partial.txt")).Should().BeFalse();

            // Once the lock is released, the partial copy is moved aside and deleted during rollback,
            // and the now-empty staging folder is removed.
            Directory.GetDirectories(_projectLocation, $"{Datadog.CustomActions.PythonDistributionCustomAction.StagingDirPrefix}*").Should().BeEmpty();
            _logs.Should().Contain(l => l.Contains("Deleting partial directory"));
        }

        [Fact]
        public void DeleteStagedEmbeddedPython_RemovesStaleStagingDirsOnly()
        {
            var stale = Path.Combine(_projectLocation, $"{Datadog.CustomActions.PythonDistributionCustomAction.StagingDirPrefix}{Guid.NewGuid():N}");
            Directory.CreateDirectory(stale);
            File.WriteAllText(Path.Combine(stale, "old.txt"), "x");
            var unrelated = Path.Combine(_projectLocation, $"{Datadog.CustomActions.PythonDistributionCustomAction.StagingDirPrefix}backup");
            Directory.CreateDirectory(unrelated);
            File.WriteAllText(Path.Combine(unrelated, "keep.txt"), "y");
            var keep = CreateEmbeddedDir("embedded3");

            Datadog.CustomActions.PythonDistributionCustomAction.DeleteStagedEmbeddedPython(_session.Object)
                .Should().Be(ActionResult.Success);

            Directory.Exists(stale).Should().BeFalse();
            Directory.Exists(unrelated).Should().BeTrue();
            Directory.Exists(keep).Should().BeTrue();
        }

        [Fact]
        public void DeleteStagedEmbeddedPython_DeletesPathsExceedingMaxPath()
        {
            var embedded3 = CreateEmbeddedDir("embedded3");
            var deepDir = Path.Combine(
                embedded3,
                "Lib", "site-packages",
                new string('a', 60),
                new string('b', 60),
                new string('c', 60));
            var extendedDeepDir = @"\\?\" + Path.GetFullPath(deepDir);
            Directory.CreateDirectory(extendedDeepDir);
            var deepFile = Path.Combine(extendedDeepDir, "wheels-builder.6b1e80c4.link");
            File.WriteAllText(deepFile, "deep");
            deepFile.Length.Should().BeGreaterThan(260);

            CreateSut().StageEmbeddedPython(TimeSpan.FromSeconds(2)).Should().Be(ActionResult.Success);
            Datadog.CustomActions.PythonDistributionCustomAction.DeleteStagedEmbeddedPython(_session.Object)
                .Should().Be(ActionResult.Success);

            Directory.Exists(_projectLocation).Should().BeFalse();
        }

        [Fact]
        public void LongPathDirectory_DoesNotRecurseIntoJunction()
        {
            var externalTarget = Path.Combine(_rootDir, "external-target");
            Directory.CreateDirectory(externalTarget);
            var externalFile = Path.Combine(externalTarget, "keep.txt");
            File.WriteAllText(externalFile, "untouched");

            var dirWithJunction = Path.Combine(_projectLocation, $"{Datadog.CustomActions.PythonDistributionCustomAction.StagingDirPrefix}{Guid.NewGuid():N}");
            Directory.CreateDirectory(dirWithJunction);
            var junction = Path.Combine(dirWithJunction, "link");
            var proc = System.Diagnostics.Process.Start(new System.Diagnostics.ProcessStartInfo
            {
                FileName = "cmd.exe",
                Arguments = $"/c mklink /J \"{junction}\" \"{externalTarget}\"",
                UseShellExecute = false,
                CreateNoWindow = true,
            });
            proc.WaitForExit();
            proc.ExitCode.Should().Be(0);

            Datadog.CustomActions.Native.LongPathDirectory.DeleteRecursive(dirWithJunction);

            Directory.Exists(dirWithJunction).Should().BeFalse();
            Directory.Exists(externalTarget).Should().BeTrue();
            File.ReadAllText(externalFile).Should().Be("untouched");
        }

        [Fact]
        public void LongPathDirectory_DeletesReadOnlyFile()
        {
            var dir = Path.Combine(_projectLocation, $"{Datadog.CustomActions.PythonDistributionCustomAction.StagingDirPrefix}{Guid.NewGuid():N}");
            Directory.CreateDirectory(dir);
            var roFile = Path.Combine(dir, "readonly.txt");
            File.WriteAllText(roFile, "ro");
            File.SetAttributes(roFile, System.IO.FileAttributes.ReadOnly);

            Datadog.CustomActions.Native.LongPathDirectory.DeleteRecursive(dir);

            Directory.Exists(dir).Should().BeFalse();
        }

        [Fact]
        public void CleanupFiles_DeletesEmbedded3()
        {
            var embedded3 = CreateEmbeddedDir("embedded3");

            CleanUpFilesCustomAction.CleanupFiles(_session.Object).Should().Be(ActionResult.Success);

            Directory.Exists(embedded3).Should().BeFalse();
        }
    }
}
