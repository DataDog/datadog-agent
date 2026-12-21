using Datadog.CustomActions;
using System.Collections.Generic;
using WixToolset.Dtf.WindowsInstaller;

namespace Datadog.AgentCustomActions
{
    /// <summary>
    /// Defines the custom action entry points for the Datadog Agent MSI.
    /// </summary>
    /// <remarks>
    /// See AgentCustomActions.cs in the WixSetup project for the WiX/MSI table configuration for these custom actions.
    /// </remarks>
    public class CustomActions
    {
        [CustomAction]
        public static ActionResult EnsureAdminCaller(Session session)
        {
            return Datadog.CustomActions.PrerequisitesCustomActions.EnsureAdminCaller(session);
        }

        [CustomAction]
        public static ActionResult OpenMsiLog(Session session)
        {
            return Datadog.CustomActions.MsiLogCustomActions.OpenMsiLog(session);
        }

        [CustomAction]
        public static ActionResult ReadConfig(Session session)
        {
            return Datadog.CustomActions.ConfigCustomActions.ReadConfig(session);
        }

        [CustomAction]
        public static ActionResult WriteConfig(Session session)
        {
            return Datadog.CustomActions.ConfigCustomActions.WriteConfig(session);
        }

        [CustomAction]
        public static ActionResult ReadInstallState(Session session)
        {
            return new ReadInstallStateCA(new SessionWrapper(session)).ReadInstallState();
        }

        [CustomAction]
        public static ActionResult WriteInstallState(Session session)
        {
            return new WriteInstallStateCA(new SessionWrapper(session)).WriteInstallState();
        }

        [CustomAction]
        public static ActionResult Patch(Session session)
        {
            return Datadog.CustomActions.PatchInstallerCustomAction.Patch(session);
        }

        [CustomAction]
        public static ActionResult SetupInstaller(Session session)
        {
            return Datadog.CustomActions.SetupInstallerCustomAction.SetupInstaller(session);
        }

        [CustomAction]
        public static ActionResult EnsureNpmServiceDependency(Session session)
        {
            return Datadog.CustomActions.ServiceCustomAction.EnsureNpmServiceDependency(session);
        }

        [CustomAction]
        public static ActionResult CleanupFiles(Session session)
        {
            return Datadog.CustomActions.CleanUpFilesCustomAction.CleanupFiles(session);
        }

        [CustomAction]
        public static ActionResult RemoveEmptyInstallDirOnRollback(Session session)
        {
            return Datadog.CustomActions.CleanUpFilesCustomAction.RemoveEmptyInstallDirOnRollback(session);
        }

        [CustomAction]
        public static ActionResult RemoveEmptyInstallDirAfterUninstall(Session session)
        {
            return Datadog.CustomActions.CleanUpFilesCustomAction.RemoveEmptyInstallDirAfterUninstall(session);
        }

        [CustomAction]
        public static ActionResult DecompressPythonDistributions(Session session)
        {
            return Datadog.CustomActions.PythonDistributionCustomAction.DecompressPythonDistributions(session);
        }

        [CustomAction]
        public static ActionResult PrepareDecompressPythonDistributions(Session session)
        {
            return Datadog.CustomActions.PythonDistributionCustomAction.PrepareDecompressPythonDistributions(session);
        }

        [CustomAction]
        public static ActionResult RunPostInstPythonScript(Session session)
        {
            return Datadog.CustomActions.PythonDistributionCustomAction.RunPostInstPythonScript(session);
        }

        [CustomAction]
        public static ActionResult RunPreRemovePythonScriptRollback(Session session)
        {
            return Datadog.CustomActions.PythonDistributionCustomAction.RunPreRemovePythonScriptRollback(session);
        }

        [CustomAction]
        public static ActionResult RunPreRemovePythonScript(Session session)
        {
            return Datadog.CustomActions.PythonDistributionCustomAction.RunPreRemovePythonScript(session);
        }

        [CustomAction]
        public static ActionResult ConfigureUser(Session session)
        {
            return Datadog.CustomActions.ConfigureUserCustomActions.ConfigureUser(session);
        }

        [CustomAction]
        public static ActionResult ConfigureUserRollback(Session session)
        {
            return Datadog.CustomActions.ConfigureUserCustomActions.ConfigureUserRollback(session);
        }

        [CustomAction]
        public static ActionResult UninstallUser(Session session)
        {
            return Datadog.CustomActions.ConfigureUserCustomActions.UninstallUser(session);
        }

        [CustomAction]
        public static ActionResult UninstallUserRollback(Session session)
        {
            return Datadog.CustomActions.ConfigureUserCustomActions.UninstallUserRollback(session);
        }

        [CustomAction]
        public static ActionResult ProcessDdAgentUserCredentials(Session session)
        {
            return Datadog.CustomActions.ProcessUserCustomActions.ProcessDdAgentUserCredentials(session);
        }

        [CustomAction]
        public static ActionResult ProcessDdAgentUserCredentialsUI(Session session)
        {
            return Datadog.CustomActions.ProcessUserCustomActions.ProcessDdAgentUserCredentialsUI(session);
        }

        [CustomAction]
        public static ActionResult SendFlare(Session session)
        {
            return Datadog.CustomActions.Flare.SendFlare(session);
        }

        [CustomAction]
        public static ActionResult ConfigureServices(Session session)
        {
            return Datadog.CustomActions.ServiceCustomAction.ConfigureServices(session);
        }

        [CustomAction]
        public static ActionResult ConfigureServicesRollback(Session session)
        {
            return Datadog.CustomActions.ServiceCustomAction.ConfigureServicesRollback(session);
        }

        [CustomAction]
        public static ActionResult StopDDServicesRollback(Session session)
        {
            return Datadog.CustomActions.ServiceCustomAction.StopDDServicesRollback(session);
        }

        [CustomAction]
        public static ActionResult StopDDServices(Session session)
        {
            return Datadog.CustomActions.ServiceCustomAction.StopDDServices(session);
        }

        [CustomAction]
        public static ActionResult StartDDServices(Session session)
        {
            return Datadog.CustomActions.ServiceCustomAction.StartDDServices(session);
        }

        [CustomAction]
        public static ActionResult StartDDServicesRollback(Session session)
        {
            return Datadog.CustomActions.ServiceCustomAction.StartDDServicesRollback(session);
        }

        [CustomAction]
        public static ActionResult DeleteInstallState(Session session)
        {
            return new WriteInstallStateCA(new SessionWrapper(session)).DeleteInstallState();
        }

        [CustomAction]
        public static ActionResult DDCreateFolders(Session session)
        {
            return Datadog.CustomActions.ConfigCustomActions.DDCreateFolders(session);
        }

        [CustomAction]
        public static ActionResult EnsureSecureConfigRoot(Session session)
        {
            return Datadog.CustomActions.PrerequisitesCustomActions.EnsureSecureConfigRoot(session);
        }

        [CustomAction]
        public static ActionResult EnsureSecureConfigRootUI(Session session)
        {
            return Datadog.CustomActions.PrerequisitesCustomActions.EnsureSecureConfigRootUI(session);
        }

        [CustomAction]
        public static ActionResult DoRollback(Session session)
        {
            return Datadog.CustomActions.Rollback.RestoreDaclRollbackCustomAction.DoRollback(session);
        }

        [CustomAction]
        public static ActionResult WriteInstallInfo(Session session)
        {
            return Datadog.CustomActions.InstallInfoCustomActions.WriteInstallInfo(session);
        }

        [CustomAction]
        public static ActionResult MarshalMsiOptions(Session session)
        {
            var values = new Dictionary<string, string>();
            foreach (var name in MsiOptionCatalog.Names)
            {
                values[name] = session[name];
            }

            // Preserve the legacy MSI properties that are not part of the DD_ catalog.
            foreach (var name in new[] { "APIKEY", "APIKEY_FROM_CONFIG", "SITE", "PROJECTLOCATION", "FLEET_INSTALL" })
            {
                values[name] = session[name];
            }

            foreach (var name in MsiOptionCatalog.Names)
            {
                if (!Datadog.CustomActions.InstallOciPackages.IsIgnoredMsiEnvironmentOption(name, MsiOptionCatalog.IgnoredNames) ||
                    !values.TryGetValue(name, out var value))
                {
                    continue;
                }

                if (!string.IsNullOrEmpty(value))
                {
                    var reason = Datadog.CustomActions.InstallOciPackages.IsMsiUiOption(name)
                        ? "use the MSI UI option instead"
                        : "the MSI owns this Agent setting";
                    session.Log($"Ignoring {name} in the MSI-to-installer handoff; {reason}.");
                }
                values.Remove(name);
            }

            session["dd_msi_options"] = Datadog.CustomActions.InstallOciPackages.EncodeMsiOptions(values);
            return ActionResult.Success;
        }

        [CustomAction]
        public static ActionResult InstallOciPackages(Session session)
        {
            return Datadog.CustomActions.InstallOciPackages.InstallPackages(session, MsiOptionCatalog.IgnoredNames);
        }

        [CustomAction]
        public static ActionResult RollbackOciPackages(Session session)
        {
            return Datadog.CustomActions.InstallOciPackages.RollbackActions(session);
        }

        [CustomAction]
        public static ActionResult PurgeOciPackages(Session session)
        {
            return Datadog.CustomActions.InstallOciPackages.PurgePackages(session);
        }

        [CustomAction]
        public static ActionResult RunPreRemoveHook(Session session)
        {
            return Datadog.CustomActions.InstallerHooksCustomAction.RunPreRemoveHook(session, MsiOptionCatalog.IgnoredNames);
        }

        [CustomAction]
        public static ActionResult RunPostInstallHook(Session session)
        {
            return Datadog.CustomActions.InstallerHooksCustomAction.RunPostInstallHook(session, MsiOptionCatalog.IgnoredNames);
        }

        [CustomAction]
        public static ActionResult ConfigureAutoLogger(Session session)
        {
            return Datadog.CustomActions.AutoLoggerCustomAction.ConfigureAutoLogger(session);
        }

        [CustomAction]
        public static ActionResult ConfigureAutoLoggerRollback(Session session)
        {
            return Datadog.CustomActions.AutoLoggerCustomAction.ConfigureAutoLoggerRollback(session);
        }

        [CustomAction]
        public static ActionResult RemoveAutoLogger(Session session)
        {
            return Datadog.CustomActions.AutoLoggerCustomAction.RemoveAutoLogger(session);
        }
    }
}
