using System;
using System.IO;
using Datadog.CustomActions.Interfaces;
using Datadog.CustomActions.Native;

namespace Datadog.CustomActions.Rollback
{
    /// <summary>
    /// Rollback action that restores a directory previously staged via atomic rename.
    /// </summary>
    public class DirectoryMoveRollbackData : IRollbackAction
    {
        /// <summary>
        /// How long to retry the restore while files are in use. Same window as staging.
        /// Overridable for tests.
        /// </summary>
        internal static TimeSpan RestoreRetryTimeout { get; set; } = PythonDistributionCustomAction.DefaultRenameRetryTimeout;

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
            var stagingWrapper = Path.GetDirectoryName(StagingPath);
            string aside = null;
            if (Directory.Exists(OriginalPath))
            {
                // A partial replacement (e.g. from a failed repair) occupies the name. Rename it into the
                // staging wrapper rather than deleting it in place: a rename is all-or-nothing and can be
                // retried like the restore itself, whereas a recursive delete can stop midway on a locked
                // file. It is deleted best-effort after the restore below; if that fails, the commit sweep
                // of a later transaction deletes it.
                aside = Path.Combine(stagingWrapper ?? Path.GetDirectoryName(OriginalPath),
                    $"{Path.GetFileName(OriginalPath)}.partial-{Guid.NewGuid():N}");
                session.Log($"Target directory \"{OriginalPath}\" already exists, moving it to \"{aside}\" before restore.");
                if (!PythonDistributionCustomAction.MoveDirectoryWithRetry(
                        session, OriginalPath, aside, Path.GetFileName(OriginalPath), RestoreRetryTimeout))
                {
                    throw new IOException($"Could not move \"{OriginalPath}\" out of the way to restore \"{StagingPath}\": directory still in use after {RestoreRetryTimeout.TotalSeconds:F0}s");
                }
            }

            var parent = Path.GetDirectoryName(OriginalPath);
            if (!string.IsNullOrEmpty(parent) && !Directory.Exists(parent))
            {
                Directory.CreateDirectory(parent);
            }

            session.Log($"Restoring \"{StagingPath}\" -> \"{OriginalPath}\"");
            if (!PythonDistributionCustomAction.MoveDirectoryWithRetry(
                    session, StagingPath, OriginalPath, Path.GetFileName(OriginalPath), RestoreRetryTimeout))
            {
                throw new IOException($"Could not restore \"{StagingPath}\" to \"{OriginalPath}\": directory still in use after {RestoreRetryTimeout.TotalSeconds:F0}s");
            }

            if (aside != null)
            {
                try
                {
                    session.Log($"Deleting partial directory \"{aside}\"");
                    LongPathDirectory.DeleteRecursive(aside);
                }
                catch (Exception e)
                {
                    session.Log($"Could not delete partial directory \"{aside}\", leaving it for a later commit sweep: {e.Message}");
                }
            }

            // Clean up the staging wrapper folder (e.g. .dd-remove-<guid>) if it is now empty.
            if (!string.IsNullOrEmpty(stagingWrapper) &&
                Directory.Exists(stagingWrapper) &&
                PythonDistributionCustomAction.IsStagingDirectoryName(Path.GetFileName(stagingWrapper)))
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
    }
}
