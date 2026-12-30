using System;
using System.IO;
using System.Threading;
using Datadog.CustomActions.Interfaces;

namespace Datadog.CustomActions.Rollback
{
    /// <summary>
    /// Rollback action that restores a directory previously staged via atomic rename.
    /// </summary>
    public class DirectoryMoveRollbackData : IRollbackAction
    {
        public string OriginalPath { get; set; }
        public string StagingPath { get; set; }

        public DirectoryMoveRollbackData()
        {
        }

        public DirectoryMoveRollbackData(string originalPath, string stagingPath)
        {
            OriginalPath = originalPath;
            StagingPath = stagingPath;
        }

        public void Restore(ISession session, IFileSystemServices fileSystemServices, IServiceController serviceController)
        {
            if (string.IsNullOrEmpty(StagingPath) || string.IsNullOrEmpty(OriginalPath))
            {
                return;
            }
            if (!Directory.Exists(StagingPath))
            {
                session.Log($"Staging directory \"{StagingPath}\" not found, skipping restore.");
                return;
            }
            if (Directory.Exists(OriginalPath))
            {
                session.Log($"Target directory \"{OriginalPath}\" already exists, deleting before restore.");
                Directory.Delete(OriginalPath, true);
            }

            var parent = Path.GetDirectoryName(OriginalPath);
            if (!string.IsNullOrEmpty(parent) && !Directory.Exists(parent))
            {
                Directory.CreateDirectory(parent);
            }

            session.Log($"Restoring \"{StagingPath}\" -> \"{OriginalPath}\"");
            MoveWithBriefRetry(session, StagingPath, OriginalPath);

            // Clean up the now-empty staging wrapper folder (e.g. .dd-remove-<guid>).
            var stagingWrapper = Path.GetDirectoryName(StagingPath);
            if (!string.IsNullOrEmpty(stagingWrapper) &&
                Directory.Exists(stagingWrapper) &&
                Path.GetFileName(stagingWrapper).StartsWith(PythonDistributionCustomAction.StagingDirPrefix, StringComparison.OrdinalIgnoreCase))
            {
                try
                {
                    if (Directory.GetFileSystemEntries(stagingWrapper).Length == 0)
                    {
                        Directory.Delete(stagingWrapper, false);
                    }
                }
                catch (Exception e)
                {
                    session.Log($"Could not remove empty staging wrapper \"{stagingWrapper}\": {e.Message}");
                }
            }
        }

        private static void MoveWithBriefRetry(ISession session, string src, string dst)
        {
            const int maxAttempts = 5;
            for (int attempt = 1; attempt <= maxAttempts; attempt++)
            {
                try
                {
                    Directory.Move(src, dst);
                    return;
                }
                catch (Exception e) when (attempt < maxAttempts && (e is IOException || e is UnauthorizedAccessException))
                {
                    session.Log($"Restore move attempt {attempt}/{maxAttempts} failed ({e.Message}); retrying...");
                    Thread.Sleep(200 * attempt);
                }
            }
        }
    }
}
