using Datadog.CustomActions.Extensions;
using Datadog.CustomActions.Interfaces;
using Datadog.CustomActions.Native;
using Datadog.CustomActions.Rollback;
using WixToolset.Dtf.WindowsInstaller;
using System;
using System.Diagnostics;
using System.IO;

namespace Datadog.CustomActions
{
    public class SetupInstallerCustomAction
    {
        /// <summary>
        /// Setup the Installer on non fleet deployments of MSI.
        /// </summary>
        /// <remarks>
        /// This function will call the setup-installer function of the
        // installer.
        /// </remarks>
        /// <param name="s">The session object.</param>
        /// <returns><see cref="ActionResult.Success"/></returns>
        public static ActionResult SetupInstaller(Session s)
        {
            ISession session = new SessionWrapper(s);
            var msiPath = session.Property("DATABASE");
            // get installer path
            var installerPath = session.Property("PROJECTLOCATION");
            installerPath = Path.Combine(installerPath, "bin", "datadog-installer.exe");

            // check if this is a fleet install
            var fleetInstall = session.Property("FLEET_INSTALL");
            if (!string.IsNullOrEmpty(fleetInstall) && fleetInstall == "1")
            {
                session.Log("Skipping installer setup as this is a FLEET install.");
                return ActionResult.Success;
            }
            // verify that msiPath is a valid path
            if (!File.Exists(msiPath))
            {
                session.Log($"msiPath does not exist: {msiPath}");
                return ActionResult.Failure;
            }

            // run the setup on the installer
            var proc = session.RunCommand(installerPath, $"setup-installer \"{msiPath}\"");

            if (proc.ExitCode != 0)
            {
                session.Log($"install script exited with code: {proc.ExitCode}");
                proc.Close();
                return ActionResult.Failure;
            }
            proc.Close();
            return ActionResult.Success;
        }

        /// <summary>
        /// Rollback action of the MSI being removed, during an upgrade or a full uninstall.
        /// </summary>
        /// <remarks>
        /// Runs after Windows restores this MSI's files, and reruns setup-installer --rollback with
        /// this MSI's cached database. That recreates the Agent package directory, package record,
        /// and links that the newer MSI's setup-installer or purge replaced or removed.
        /// setup-installer decides when not to restore, for example during a Fleet experiment.
        /// </remarks>
        public static ActionResult SetupInstallerRollback(Session s)
        {
            return SetupInstallerRollback(new SessionWrapper(s));
        }

        internal static ActionResult SetupInstallerRollback(ISession session)
        {
            if (session.Property("FLEET_INSTALL") == "1")
            {
                return ActionResult.Success;
            }

            var msiPath = session.Property("DATABASE");
            if (string.IsNullOrEmpty(msiPath) || !File.Exists(msiPath))
            {
                session.Log($"The restored MSI is unavailable for installer setup: {msiPath}");
                return ActionResult.Failure;
            }

            var installerPath = Path.Combine(session.Property("PROJECTLOCATION"), "bin", "datadog-installer.exe");
            try
            {
                using (var proc = session.RunCommand(installerPath, $"setup-installer --rollback \"{msiPath}\""))
                {
                    if (proc.ExitCode != 0)
                    {
                        session.Log($"setup-installer for the restored MSI exited with code: {proc.ExitCode}");
                        return ActionResult.Failure;
                    }
                }
                return ActionResult.Success;
            }
            catch (Exception ex)
            {
                session.Log($"Failed to set up the restored MSI: {ex}");
                return ActionResult.Failure;
            }
        }
    }
}
