using Datadog.CustomActions.Extensions;
using Datadog.CustomActions.Interfaces;
using Datadog.CustomActions.Native;
using Datadog.CustomActions.Rollback;
using WixToolset.Dtf.WindowsInstaller;
using System;
using System.Diagnostics;
using System.IO;
using System.Runtime.InteropServices;
using System.Threading;

namespace Datadog.CustomActions
{

    public class PythonDistributionCustomAction
    {
        public const string StagingDirPrefix = ".dd-remove-";
        internal static readonly string[] EmbeddedDirNames = { "embedded3" };
        internal static readonly TimeSpan DefaultRenameRetryTimeout = TimeSpan.FromSeconds(60);

        private readonly ISession _session;
        private readonly IFileSystemServices _fileSystemServices;
        private readonly IServiceController _serviceController;
        private readonly RollbackDataStore _rollbackDataStore;
        public static class MessageRecordFields
        {
            /// <summary>
            /// Resets progress bar and sets the expected total number of ticks in the bar.
            /// </summary>
            public const int MasterReset = 0;

            /// <summary>
            /// Provides information related to progress messages to be sent by the current action.
            /// </summary>
            public const int ActionInfo = 1;

            /// <summary>
            /// Increments the progress bar.
            /// </summary>
            public const int ProgressReport = 1;

            /// <summary>
            /// Enables an action (such as CustomAction) to add ticks to the expected total number of progress of the progress bar.
            /// </summary>
            public const int ProgressAddition = 1;
        }

        public PythonDistributionCustomAction(
            ISession session,
            string rollbackDataName,
            IFileSystemServices fileSystemServices,
            IServiceController serviceController)
            : this(session, rollbackDataName, fileSystemServices, serviceController, null)
        {
        }

        internal PythonDistributionCustomAction(
            ISession session,
            string rollbackDataName,
            IFileSystemServices fileSystemServices,
            IServiceController serviceController,
            string customRollbackStorageRoot)
        {
            _session = session;
            _fileSystemServices = fileSystemServices;
            _serviceController = serviceController;

            _rollbackDataStore = new RollbackDataStore(session, rollbackDataName, _fileSystemServices, _serviceController, customRollbackStorageRoot);
        }

        public PythonDistributionCustomAction(ISession session, string rollbackDataName)
            : this(
                session,
                rollbackDataName,
                new FileSystemServices(),
                new ServiceController()
            )
        {
        }

        private static ActionResult DecompressPythonDistribution(
            ISession session,
            string outputDirectoryName,
            string compressedDistributionFile,
            int pythonDistributionSize)
        {
            var projectLocation = session.Property("PROJECTLOCATION");

            try
            {
                var embedded = Path.Combine(projectLocation, compressedDistributionFile);
                var outputPath = Path.Combine(projectLocation, outputDirectoryName);

                // ensure extract result directory is empty so that we don't merge the directories
                // for different installs. The uninstaller should have already removed/backed up its
                // embedded directories, so this is just in case the uninstaller failed to do so.
                if (Directory.Exists(outputPath))
                {
                    session.Log($"Deleting directory \"{outputPath}\"");
                    Directory.Delete(outputPath, true);
                }
                else
                {
                    session.Log($"{outputPath} not found, skip deletion.");
                }

                if (File.Exists(embedded))
                {
                    using var actionRecord = new Record(
                        "Decompress Python distribution",
                        "Decompressing Python distribution",
                        ""
                    );
                    session.Message(InstallMessage.ActionStart, actionRecord);

                    {
                        using var record = new Record(MessageRecordFields.ActionInfo,
                            0,  // Number of ticks the progress bar moves for each ActionData message. This field is ignored if Field 3 is 0.
                            0   // The current action will send explicit ProgressReport messages.
                            );
                        session.Message(InstallMessage.Progress, record);
                    }

                    Process proc = session.RunCommand(
                        Path.Combine(projectLocation, "bin", "7zr.exe"),
                        $"x \"{embedded}\" -o\"{projectLocation}\"");
                    if (proc.ExitCode != 0)
                    {
                        throw new Exception($"extracting embedded python exited with code: {proc.ExitCode}");
                    }
                    {
                        using var record = new Record(MessageRecordFields.ProgressReport, pythonDistributionSize);
                        session.Message(InstallMessage.Progress, record);
                    }
                }
                else
                {
                    if (embedded.Contains("embedded3"))
                    {
                        throw new InvalidOperationException($"The file {embedded} doesn't exist, but it should");
                    }
                    session.Log($"{embedded} not found, skipping decompression.");
                }

                // delete the files we don't need anymore
                var cleanupFiles = new[] {
                    Path.Combine(projectLocation, "bin", "7zr.exe"),
                    embedded
                };
                foreach (var file in cleanupFiles)
                {
                    try
                    {
                        File.Delete(file);
                    }
                    catch (Exception e)
                    {
                        session.Log($"Error while deleting {file}: {e}");
                        // don't fail if we can't delete the file, it's not critical
                        // and we've seen cases where antivirus may have been holding the file open
                    }
                }
            }
            catch (Exception e)
            {
                session.Log($"Error while decompressing {compressedDistributionFile}: {e}");
                return ActionResult.Failure;
            }

            return ActionResult.Success;
        }

        /// <summary>
        /// Configure Python's OpenSSL FIPS module
        /// </summary>
        /// <remarks>
        /// The OpenSSL security policy states:
        /// "The Module shall have the self-tests run, and the Module config file output generated on each
        ///  platform where it is intended to be used. The Module config file output data shall not be copied from
        ///  one machine to another."
        /// https://github.com/openssl/openssl/blob/master/README-FIPS.md
        /// </remarks>
        private static ActionResult FinalizeOpenSSLFIPSInstall(ISession session)
        {
            try
            {
                // Installing FIPS flavor, we must run fipsinstall to prepare Python's OpenSSL FIPS module
                using var actionRecord = new Record(
                    "OpenSSL FIPS module installation",
                    "Installing OpenSSL FIPS module",
                    ""
                );
                session.Message(InstallMessage.ActionStart, actionRecord);

                var projectLocation = session.Property("PROJECTLOCATION");
                if (string.IsNullOrEmpty(projectLocation))
                {
                    throw new Exception("PROJECTLOCATION property is not set");
                }
                var embeddedPath = Path.Combine(projectLocation, "embedded3");
                var opensslPath = Path.Combine(embeddedPath, "bin", "openssl.exe");
                var fipsConfPath = Path.Combine(embeddedPath, "ssl", "fipsmodule.cnf");
                var fipsProviderPath = Path.Combine(embeddedPath, "lib", "ossl-modules", "fips.dll");
                var opensslConfPath = Path.Combine(embeddedPath, "ssl", "openssl.cnf");
                var opensslConfTemplate = opensslConfPath + ".tmp";

                // Run fipsinstall command to generate fipsmodule.cnf
                // We provide the -self_test_onload option to ensure that the install-status and install-mac options
                // are NOT written to fipsmodule.cnf, this means the self tests will be run on every Agent start.
                // Being a host install this is not strictly necessary but it is our preference because
                // - it ensures compliance by always running the self tests (consider a golden image deployment scenario)
                // - our container images are built with the same configuration
                // https://docs.openssl.org/master/man5/fips_config
                // -pedantic enables every run-time check the security policy requires for the Approved mode of
                // operation (e.g. tls1-prf-ems-check, drbg-no-trunc-md).
                session.Log("Running openssl fipsinstall");
                using (Process proc = session.RunCommand(
                           opensslPath,
                           $"fipsinstall -pedantic -module \"{fipsProviderPath}\" -out \"{fipsConfPath}\" -self_test_onload"))
                {
                    if (proc.ExitCode != 0)
                    {
                        throw new Exception($"openssl fipsinstall exited with code: {proc.ExitCode}");
                    }
                }


                // Run again with -verify option
                session.Log("Running openssl fipsinstall -verify");
                using (Process proc = session.RunCommand(
                           opensslPath,
                           $"fipsinstall -module \"{fipsProviderPath}\" -in \"{fipsConfPath}\" -verify"))
                {
                    if (proc.ExitCode != 0)
                    {
                        throw new Exception($"openssl fipsinstall verification of FIPS compliance failed, exited with code: {proc.ExitCode}");
                    }
                }

                // Now we need to update the openssl.cnf file to include the fipsmodule.cnf
                var lines = File.ReadAllLines(opensslConfTemplate);
                using var writer = new StreamWriter(opensslConfPath);
                foreach (var line in lines)
                {
                    if (line.Contains(".include") && line.Contains("fipsmodule.cnf"))
                    {
                        // The template generated at build time includes the default installation path
                        // but the Windows Agent can be installed in custom locations, so we need to replace it.
                        // We must use an absolute path for the .include directive.
                        // https://docs.openssl.org/master/man5/config/#directives
                        // "As a general rule, the pathname should be an absolute path; ... If the pathname is
                        //  still relative, it is interpreted based on the current working directory."
                        // config needs forward slashes for the path
                        var pathForConfig = fipsConfPath.Replace("\\", "/");
                        writer.WriteLine($".include {pathForConfig}");
                    }
                    else
                    {
                        // write line as is
                        writer.WriteLine(line);
                    }
                }
            }
            catch (Exception e)
            {
                session.Log($"Error while finalizing OpenSSL FIPS install: {e}");
                return ActionResult.Failure;
            }

            return ActionResult.Success;
        }

        private static ActionResult DecompressPythonDistributions(ISession session)
        {
            var size = 0;
            var embedded3Size = session.Property("embedded3_SIZE");
            if (!string.IsNullOrEmpty(embedded3Size))
            {
                size = int.Parse(embedded3Size);
            }
            ActionResult res = DecompressPythonDistribution(session, "embedded3", "embedded3.COMPRESSED", size);
            if (res != ActionResult.Success)
            {
                return res;
            }

            if (session.Property("AgentFlavor") == Constants.FipsFlavor)
            {
                res = FinalizeOpenSSLFIPSInstall(session);
                if (res != ActionResult.Success)
                {
                    return res;
                }
            }

            return ActionResult.Success;
        }

        public static ActionResult DecompressPythonDistributions(Session session)
        {
            return DecompressPythonDistributions(new SessionWrapper(session));
        }

        private static ActionResult PrepareDecompressPythonDistributions(ISession session)
        {
            try
            {
                var total = 0;
                var embedded3Size = session.Property("embedded3_SIZE");
                if (!string.IsNullOrEmpty(embedded3Size))
                {
                    total += int.Parse(embedded3Size);
                }
                // Add embedded Python size to the progress bar size
                // Even though we can't record accurate progress, it will look like it's
                // moving every time we decompress a Python distribution.
                using var record = new Record(MessageRecordFields.ProgressAddition, total);
                if (session.Message(InstallMessage.Progress, record) != MessageResult.OK)
                {
                    session.Log("Could not set the progress bar size");
                    return ActionResult.Failure;
                }
            }
            catch (Exception e)
            {
                session.Log($"Error settings the progress bar size: {e}");
                return ActionResult.Failure;
            }

            return ActionResult.Success;
        }

        public static ActionResult PrepareDecompressPythonDistributions(Session session)
        {
            return PrepareDecompressPythonDistributions(new SessionWrapper(session));
        }

        private static ActionResult RunPythonScript(ISession session, string script)
        {
            var projectLocation = session.Property("PROJECTLOCATION");
            var dataDirectory = session.Property("APPLICATIONDATADIRECTORY");
            // get protected directory path
            dataDirectory = Path.Combine(dataDirectory, "protected");

            var pythonPath = Path.Combine(projectLocation, "embedded3", "python.exe");
            var postInstScript = Path.Combine(projectLocation, "python-scripts", script);
            if (!File.Exists(pythonPath))
            {
                session.Log($"Python executable not found at {pythonPath}");
                return ActionResult.Failure;
            }
            if (!File.Exists(postInstScript))
            {
                session.Log($"install script not found at {postInstScript}");
                return ActionResult.Failure;
            }
            // remove trailing backslash, a backslash followed by a double quote causes the command line to be spit incorrectly 
            projectLocation = projectLocation.TrimEnd('\\');
            dataDirectory = dataDirectory.TrimEnd('\\');

            var psi = new ProcessStartInfo
            {
                CreateNoWindow = true,
                UseShellExecute = false,
                RedirectStandardOutput = true,
                RedirectStandardError = true,
                FileName = pythonPath,
                Arguments = $"\"{postInstScript}\" \"{projectLocation}\" \"{dataDirectory}\""
            };
            var proc = new Process();
            proc.StartInfo = psi;
            proc.OutputDataReceived += (_, args) => session.Log(args.Data);
            proc.ErrorDataReceived += (_, args) => session.Log(args.Data);
            proc.Start();
            proc.BeginOutputReadLine();
            proc.BeginErrorReadLine();
            proc.WaitForExit();
            if (proc.ExitCode != 0)
            {
                session.Log($"install script exited with code: {proc.ExitCode}");
                proc.Close();
                return ActionResult.Failure;
            }
            proc.Close();
            return ActionResult.Success;
        }

        private ActionResult RunPostInstPythonScript()
        {
            // check if INSTALL_PYTHON_THIRD_PARTY_DEPS property is set
            var installPythonThirdPartyDeps = _session.Property("INSTALL_PYTHON_THIRD_PARTY_DEPS");
            if (string.IsNullOrEmpty(installPythonThirdPartyDeps) || installPythonThirdPartyDeps != "1")
            {
                _session.Log("Skipping installation of third-party Python deps. Set INSTALL_PYTHON_THIRD_PARTY_DEPS=1 to enable this feature.");
                return ActionResult.Success;
            }
            return RunPythonScript(_session, "post.py");

        }

        private ActionResult RunPreRemovePythonScript()
        {
            // add the .post_python_installed_packages.txt to the rollback data store
            // This means the file can be restored on failure and still used to create a diff file for next retry
            // Helps prevents silent failure of third party integration feature. Where there is no post file so it silenly continues.
            var pythonPackagesFile = Path.Combine(_session.Property("APPLICATIONDATADIRECTORY"), "protected", ".post_python_installed_packages.txt");
            // check that file path exists
            if (!System.IO.File.Exists(pythonPackagesFile))
            {
                _session.Log($"File {pythonPackagesFile} does not exist, skipping rollback data store addition.");
            }
            else
            {
                _rollbackDataStore.Add(new FileStorageRollbackData(pythonPackagesFile));
            }

            try
            {
                return RunPythonScript(_session, "pre.py");
            }
            finally
            {
                _rollbackDataStore.Store();
            }
        }
        private void RunRollbackDataRestore()
        {
            try
            {
                _rollbackDataStore.Restore();
            }
            catch (Exception e)
            {
                _session.Log($"Error while restoring rollback post install file: {e}");
            }
        }

        private ActionResult RunPreRemovePythonScriptRollback()
        {
            RunRollbackDataRestore();
            return ActionResult.Success;
        }

        public static ActionResult RunPostInstPythonScript(Session session)
        {
            return new PythonDistributionCustomAction(new SessionWrapper(session), "pythonPostDistribution").RunPostInstPythonScript();
        }

        public static ActionResult RunPreRemovePythonScript(Session session)
        {
            return new PythonDistributionCustomAction(new SessionWrapper(session), "pythonDistribution").RunPreRemovePythonScript();
        }

        public static ActionResult RunPreRemovePythonScriptRollback(Session session)
        {
            return new PythonDistributionCustomAction(new SessionWrapper(session), "pythonDistribution").RunPreRemovePythonScriptRollback();
        }

        /// <summary>
        /// Atomically renames embedded3 into a sibling staging folder
        /// inside PROJECTLOCATION so MSI does not enumerate, back up, or delete ~14,500 files individually.
        /// Retries up to <paramref name="retryTimeout"/> on locked files; fails cleanly if still locked.
        /// </summary>
        internal ActionResult StageEmbeddedPython(TimeSpan retryTimeout)
        {
            var projectLocation = _session.Property("PROJECTLOCATION");
            if (string.IsNullOrEmpty(projectLocation) || !Directory.Exists(projectLocation))
            {
                _session.Log($"PROJECTLOCATION \"{projectLocation}\" not found, skipping embedded Python staging.");
                return ActionResult.Success;
            }

            var stagingWrapper = Path.Combine(projectLocation, $"{StagingDirPrefix}{Guid.NewGuid():N}");
            var wrapperCreated = false;

            try
            {
                foreach (var dirName in EmbeddedDirNames)
                {
                    var srcPath = Path.Combine(projectLocation, dirName);
                    if (!Directory.Exists(srcPath))
                    {
                        _session.Log($"{srcPath} not found, skipping staging.");
                        continue;
                    }

                    if (!wrapperCreated)
                    {
                        Directory.CreateDirectory(stagingWrapper);
                        wrapperCreated = true;
                    }

                    var dstPath = Path.Combine(stagingWrapper, dirName);

                    // Persist the rollback record before making the change, so a rollback can always
                    // restore the directory. If the move then fails, the rollback finds no staged
                    // directory and does nothing.
                    _rollbackDataStore.Add(new DirectoryMoveRollbackData(srcPath, dstPath));
                    _rollbackDataStore.Store();

                    _session.Log($"Staging \"{srcPath}\" -> \"{dstPath}\"");
                    if (!MoveDirectoryWithRetry(_session, srcPath, dstPath, dirName, retryTimeout))
                    {
                        // Clean up wrapper if nothing was staged into it yet
                        if (wrapperCreated && Directory.Exists(stagingWrapper) && Directory.GetFileSystemEntries(stagingWrapper).Length == 0)
                        {
                            try { Directory.Delete(stagingWrapper, false); } catch { }
                        }
                        return ActionResult.Failure;
                    }
                }

                return ActionResult.Success;
            }
            catch (Exception e)
            {
                _session.Log($"Error staging embedded Python: {e}");
                return ActionResult.Failure;
            }
        }

        /// <summary>
        /// Renames a directory, retrying with backoff for up to <paramref name="retryTimeout"/> while
        /// files in it are in use. Used both to stage embedded3 and to restore it on rollback.
        /// </summary>
        /// <returns>true if the directory was moved, false if it was still in use after the timeout.</returns>
        internal static bool MoveDirectoryWithRetry(ISession session, string srcPath, string dstPath, string dirName, TimeSpan retryTimeout)
        {
            var sw = Stopwatch.StartNew();
            var attempts = 0;
            var sentProgressMessage = false;
            var delayMs = 100;

            while (true)
            {
                attempts++;
                try
                {
                    Directory.Move(srcPath, dstPath);
                    if (attempts > 1)
                    {
                        session.Log($"Moved \"{srcPath}\" after {attempts} attempts ({sw.Elapsed.TotalSeconds:F2}s).");
                    }
                    return true;
                }
                catch (Exception e) when (e is IOException || e is UnauthorizedAccessException)
                {
                    var win32Error = Marshal.GetLastWin32Error();
                    var hr = Marshal.GetHRForException(e);
                    if (sw.Elapsed >= retryTimeout)
                    {
                        session.Log($"Failed to move \"{srcPath}\" after {attempts} attempts ({sw.Elapsed.TotalSeconds:F2}s). Win32Error={win32Error}, HResult=0x{hr:X8}: {e.Message}");
                        return false;
                    }

                    if (!sentProgressMessage)
                    {
                        sentProgressMessage = true;
                        session.Log($"Directory \"{srcPath}\" is in use (Win32Error={win32Error}, HResult=0x{hr:X8}: {e.Message}); retrying for up to {retryTimeout.TotalSeconds:F0}s...");
                        try
                        {
                            using var actionRecord = new Record(
                                "StageEmbeddedPython",
                                $"Waiting for files in use in {dirName}...",
                                ""
                            );
                            session.Message(InstallMessage.ActionStart, actionRecord);
                        }
                        catch
                        {
                            // Progress message is best-effort
                        }
                    }

                    var remainingMs = (int)Math.Max(1, (retryTimeout - sw.Elapsed).TotalMilliseconds);
                    Thread.Sleep(Math.Min(delayMs, remainingMs));
                    delayMs = Math.Min(delayMs * 2, 1000);
                }
            }
        }

        internal ActionResult StageEmbeddedPythonRollback()
        {
            if (_rollbackDataStore.Exists())
            {
                RunRollbackDataRestore();
            }
            return ActionResult.Success;
        }

        /// <summary>
        /// Commit action: deletes every <PROJECTLOCATION>\.dd-remove-* directory (the one staged by this
        /// transaction and any left behind by an interrupted prior run), then removes PROJECTLOCATION if
        /// it is now empty (only true after a full uninstall).
        /// </summary>
        internal static ActionResult DeleteStagedEmbeddedPython(ISession session)
        {
            var projectLocation = session.Property("PROJECTLOCATION");
            SweepStagedDirectories(session, projectLocation);
            CleanUpFilesCustomAction.TryRemoveEmptyInstallDir(session, projectLocation);
            return ActionResult.Success;
        }

        /// <summary>
        /// Returns true only for installer-generated staging directory names (<c>.dd-remove-&lt;32-hex-guid&gt;</c>).
        /// </summary>
        internal static bool IsStagingDirectoryName(string dirName)
        {
            if (string.IsNullOrEmpty(dirName) || !dirName.StartsWith(StagingDirPrefix, StringComparison.OrdinalIgnoreCase))
            {
                return false;
            }
            var suffix = dirName.Substring(StagingDirPrefix.Length);
            return suffix.Length == 32 && Guid.TryParseExact(suffix, "N", out _);
        }

        internal static void SweepStagedDirectories(ISession session, string projectLocation)
        {
            if (string.IsNullOrEmpty(projectLocation) || !Directory.Exists(projectLocation))
            {
                return;
            }
            try
            {
                foreach (var dir in Directory.EnumerateDirectories(projectLocation, $"{StagingDirPrefix}*"))
                {
                    if (!IsStagingDirectoryName(Path.GetFileName(dir)))
                    {
                        session.Log($"Skipping non-staging directory \"{dir}\".");
                        continue;
                    }
                    TryDeleteDirectory(session, dir);
                }
            }
            catch (Exception e)
            {
                session.Log($"Error enumerating staged directories under \"{projectLocation}\": {e}");
            }
        }

        /// <summary>
        /// Converts a local or UNC path to a Win32 extended-length path (<c>\\?\</c>) so recursive
        /// deletion on .NET Framework 4.7.2 does not fail when deeply nested files (e.g. pip/wheel
        /// artifacts inside <c>.dd-remove-&lt;guid&gt;\embedded3</c>) exceed MAX_PATH (260 chars).
        /// </summary>
        private static string ToExtendedLengthPath(string path)
        {
            if (string.IsNullOrEmpty(path) || path.StartsWith(@"\\?\", StringComparison.Ordinal))
            {
                return path;
            }
            var fullPath = Path.GetFullPath(path);
            if (fullPath.StartsWith(@"\\", StringComparison.Ordinal))
            {
                return @"\\?\UNC\" + fullPath.Substring(2);
            }
            return @"\\?\" + fullPath;
        }

        private static void TryDeleteDirectory(ISession session, string path)
        {
            if (string.IsNullOrEmpty(path) || !Directory.Exists(path))
            {
                return;
            }
            try
            {
                session.Log($"Deleting staged directory \"{path}\"");
                Directory.Delete(ToExtendedLengthPath(path), true);
            }
            catch (Exception e)
            {
                // Commit actions cannot fail the transaction; log and leave for the next committed install sweep.
                session.Log($"Error deleting staged directory \"{path}\": {e}");
            }
        }

        public static ActionResult StageEmbeddedPython(Session session)
        {
            return new PythonDistributionCustomAction(new SessionWrapper(session), "stageEmbeddedPython").StageEmbeddedPython(DefaultRenameRetryTimeout);
        }

        public static ActionResult StageEmbeddedPythonRollback(Session session)
        {
            return new PythonDistributionCustomAction(new SessionWrapper(session), "stageEmbeddedPython").StageEmbeddedPythonRollback();
        }

        public static ActionResult DeleteStagedEmbeddedPython(Session session)
        {
            return DeleteStagedEmbeddedPython(new SessionWrapper(session));
        }
    }
}
