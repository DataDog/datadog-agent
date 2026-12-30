using Datadog.AgentCustomActions;
using System.Diagnostics.CodeAnalysis;
using WixSharp;

namespace WixSetup.Datadog_Agent
{
    public class AgentCustomActions
    {
        [SuppressMessage("ReSharper", "InconsistentNaming")]
        private static readonly Condition Being_Reinstalled = Condition.Create("(REINSTALL<>\"\")");

        [SuppressMessage("ReSharper", "InconsistentNaming")]
        private static readonly Condition NOT_Being_Reinstalled = Condition.NOT(Being_Reinstalled);

        public ManagedAction RunAsAdmin { get; }

        public ManagedAction EnsureSecureConfigRoot { get; }

        public ManagedAction EnsureSecureConfigRootUI { get; }

        public ManagedAction ReadConfig { get; }

        public ManagedAction PatchInstaller { get; set; }

        public ManagedAction SetupInstaller { get; set; }

        public ManagedAction EnsureGeneratedFilesRemoved { get; }

        public ManagedAction WriteConfig { get; }

        public ManagedAction ReadInstallState { get; }

        public ManagedAction WriteInstallState { get; }

        public ManagedAction DeleteInstallState { get; }

        public ManagedAction ProcessDdAgentUserCredentials { get; }

        public ManagedAction ProcessDdAgentUserCredentialsUI { get; }

        public ManagedAction PrepareDecompressPythonDistributions { get; }

        public ManagedAction RunPostInstPythonScript { get; }

        public ManagedAction RunPreRemovePythonScriptRollback { get; }

        public ManagedAction RunPreRemovePythonScript { get; }

        public ManagedAction DecompressPythonDistributions { get; }

        public ManagedAction StageEmbeddedPython { get; }

        public ManagedAction StageEmbeddedPythonRollback { get; }

        public ManagedAction DeleteStagedEmbeddedPython { get; }

        public ManagedAction CleanupOnRollback { get; }

        public ManagedAction RemoveEmptyInstallDirOnRollback { get; }

        public ManagedAction CleanupOnUninstall { get; }

        public ManagedAction CleanupInstallDirAfterUninstall { get; }

        public ManagedAction ConfigureUser { get; }

        public ManagedAction ConfigureUserRollback { get; }

        public ManagedAction UninstallUser { get; }

        public ManagedAction UninstallUserRollback { get; }

        public ManagedAction OpenMsiLog { get; }

        public ManagedAction SendFlare { get; }

        public ManagedAction InstallOciPackages { get; }

        public ManagedAction RollbackOciPackages { get; }

        public ManagedAction PurgeOciPackages { get; }

        public ManagedAction WriteInstallInfo { get; }

        public ManagedAction EnsureNpmServiceDepdendency { get; }

        public ManagedAction ConfigureServices { get; }

        public ManagedAction ConfigureServicesRollback { get; }

        public ManagedAction StopDDServicesRollback { get; }

        public ManagedAction StopDDServices { get; }

        public ManagedAction StartDDServices { get; }

        public ManagedAction StartDDServicesRollback { get; }

        public ManagedAction RestoreDaclRollback { get; }

        public ManagedAction DDCreateFolders { get; }

        public ManagedAction RunPreRemoveHook { get; }

        public ManagedAction RunPostInstallHook { get; }

        public ManagedAction ConfigureAutoLogger { get; }

        public ManagedAction ConfigureAutoLoggerRollback { get; }

        public ManagedAction RemoveAutoLogger { get; }

        /// <summary>
        /// Registers and sequences our custom actions
        /// </summary>
        /// <remarks>
        /// Please refer to https://learn.microsoft.com/en-us/windows/win32/msi/sequencing-custom-actions
        /// </remarks>
        public AgentCustomActions()
        {
            RunAsAdmin = new CustomAction<CustomActions>(
                new Id(nameof(RunAsAdmin)),
                CustomActions.EnsureAdminCaller,
                Return.check,
                When.After,
                Step.AppSearch,
                Condition.Always,
                Sequence.InstallExecuteSequence | Sequence.InstallUISequence);

            // See PrerequisitesCustomActions.EnsureSecureConfigRoot.
            //
            // After InstallValidate and before InstallInitialize, so rejection happens before the
            // transaction starts. ReadConfig independently validates ownership before importing settings.
            //
            // Runs unconditionally, including on uninstall and on removal for an upgrade: this only
            // asserts (never creates or modifies) the directory, so it cannot leave a partial
            // installation behind either way. See DDCreateFolders for the part of the check that
            // creates the directory when missing.
            EnsureSecureConfigRoot = new CustomAction<CustomActions>(
                new Id(nameof(EnsureSecureConfigRoot)),
                CustomActions.EnsureSecureConfigRoot,
                Return.check,
                When.After,
                Step.InstallValidate,
                Condition.Always,
                Sequence.InstallExecuteSequence);

            // Same check, run from the Welcome dialog so an interactive install reports the problem
            // early. It reports the outcome in properties instead of failing, see
            // PrerequisitesCustomActions.EnsureSecureConfigRoot.
            EnsureSecureConfigRootUI = new CustomAction<CustomActions>(
                new Id(nameof(EnsureSecureConfigRootUI)),
                CustomActions.EnsureSecureConfigRootUI
            )
            {
                // Not run in a sequence, run when Next is clicked on the Welcome dialog
                Sequence = Sequence.NotInSequence
            };

            ReadInstallState = new CustomAction<CustomActions>(
                new Id(nameof(ReadInstallState)),
                CustomActions.ReadInstallState,
                Return.check,
                // AppSearch is when ReadInstallState is run, so that will overwrite
                // any command line values.
                // Prefer using our CA over RegistrySearch.
                // It is executed on the Welcome screen of the installer.
                // Must run before CostInitialize and WixRemoveFoldersEx since it creates properties used by util:RemoveFolderEx
                When.After,
                new Step(RunAsAdmin.Id),
                // Creates properties used by both install+uninstall
                Condition.Always,
                // Run in either sequence so our CA is also run in non-UI installs
                Sequence.InstallExecuteSequence | Sequence.InstallUISequence
            )
            {
                // Ensure we only run in one sequence
                Execute = Execute.firstSequence
            };

            // We need to explicitly set the ID since that we are going to reference before the Build* call.
            // See <see cref="WixSharp.WixEntity.Id" /> for more information.
            ReadConfig = new CustomAction<CustomActions>(
                    new Id(nameof(ReadConfig)),
                    CustomActions.ReadConfig,
                    Return.ignore,
                    When.After,
                    // The directory is resolved here; ReadConfig validates its owner before reading.
                    Step.CostFinalize,
                    // Not needed during uninstall, but since it runs before InstallValidate the recommended
                    // REMOVE=ALL condition does not work, so always run it.
                    Condition.Always,
                    // Run in either sequence so our CA is also run in non-UI installs
                    Sequence.InstallExecuteSequence | Sequence.InstallUISequence
                )
            {
                // Ensure we only run in one sequence
                Execute = Execute.firstSequence
            }
                .SetProperties("APPLICATIONDATADIRECTORY=[APPLICATIONDATADIRECTORY]");

            PatchInstaller = new CustomAction<CustomActions>(
                new Id(nameof(PatchInstaller)),
                CustomActions.Patch,
                Return.ignore,
                When.After,
                Step.InstallFiles,
                Conditions.Upgrading
            )
            {
                Execute = Execute.deferred,
                Impersonate = false
            };

            EnsureNpmServiceDepdendency = new CustomAction<CustomActions>(
                new Id(nameof(EnsureNpmServiceDepdendency)),
                CustomActions.EnsureNpmServiceDependency,
                Return.check,
                When.After,
                Step.InstallServices,
                Conditions.FirstInstall | Conditions.Upgrading | Conditions.Maintenance
            )
            {
                Execute = Execute.deferred,
                Impersonate = false
            };

            EnsureGeneratedFilesRemoved = new CustomAction<CustomActions>(
                new Id(nameof(EnsureGeneratedFilesRemoved)),
                CustomActions.CleanupFiles,
                Return.check,
                When.Before,
                Step.InstallFiles,
                // On Maintenance, StageEmbeddedPython (before RemoveFiles) has already moved embedded3 aside,
                // so this only deletes a stray embedded3 on first install / upgrade.
                Conditions.FirstInstall | Conditions.Upgrading | Conditions.Maintenance
            )
            {
                Execute = Execute.deferred,
                Impersonate = false
            }
                .SetProperties(
                    "PROJECTLOCATION=[PROJECTLOCATION], APPLICATIONDATADIRECTORY=[APPLICATIONDATADIRECTORY]");

            WriteConfig = new CustomAction<CustomActions>(
                    new Id(nameof(WriteConfig)),
                    CustomActions.WriteConfig,
                    Return.check,
                    When.Before,
                    Step.InstallServices,
                    Conditions.FirstInstall | Conditions.Upgrading | Conditions.Maintenance
                )
            {
                Execute = Execute.deferred,
                Impersonate = false
            }
                .SetProperties(
                    "APPLICATIONDATADIRECTORY=[APPLICATIONDATADIRECTORY], " +
                    "PROJECTLOCATION=[PROJECTLOCATION], " +
                    "SYSPROBE_PRESENT=[SYSPROBE_PRESENT], " +
                    "APIKEY=[APIKEY], " +
                    "TAGS=[TAGS], " +
                    "HOSTNAME=[HOSTNAME], " +
                    "PROXY_HOST=[PROXY_HOST], " +
                    "PROXY_PORT=[PROXY_PORT], " +
                    "PROXY_USER=[PROXY_USER], " +
                    "PROXY_PASSWORD=[PROXY_PASSWORD], " +
                    "LOGS_ENABLED=[LOGS_ENABLED], " +
                    "APM_ENABLED=[APM_ENABLED], " +
                    "PROCESS_ENABLED=[PROCESS_ENABLED], " +
                    "PROCESS_DISCOVERY_ENABLED=[PROCESS_DISCOVERY_ENABLED], " +
                    "CMD_PORT=[CMD_PORT], " +
                    "SITE=[SITE], " +
                    "DD_URL=[DD_URL], " +
                    "LOGS_DD_URL=[LOGS_DD_URL], " +
                    "PROCESS_DD_URL=[PROCESS_DD_URL], " +
                    "TRACE_DD_URL=[TRACE_DD_URL], " +
                    "PYVER=[PYVER], " +
                    "HOSTNAME_FQDN_ENABLED=[HOSTNAME_FQDN_ENABLED], " +
                    "NPM=[NPM], " +
                    "EC2_USE_WINDOWS_PREFIX_DETECTION=[EC2_USE_WINDOWS_PREFIX_DETECTION]")
                .HideTarget(true);

            // Cleanup leftover files on rollback. DecompressPythonDistributions must be sequenced
            // after every rollback cleanup action so a decompression failure still runs them all.
            // Rollback CAs run in reverse install-sequence order, so schedule RemoveEmptyInstallDirOnRollback
            // before CleanupOnRollback if it should run after fleet/config cleanup on rollback.
            CleanupOnRollback = new CustomAction<CustomActions>(
                    new Id(nameof(CleanupOnRollback)),
                    CustomActions.CleanupFiles,
                    Return.check,
                    When.After,
                    new Step(WriteConfig.Id),
                    Conditions.FirstInstall | Conditions.Upgrading | Conditions.Maintenance
                )
            {
                Execute = Execute.rollback,
                Impersonate = false
            }
                .SetProperties(
                    "PROJECTLOCATION=[PROJECTLOCATION], APPLICATIONDATADIRECTORY=[APPLICATIONDATADIRECTORY]");

            RemoveEmptyInstallDirOnRollback = new CustomAction<CustomActions>(
                    new Id(nameof(RemoveEmptyInstallDirOnRollback)),
                    CustomActions.RemoveEmptyInstallDirOnRollback,
                    Return.check,
                    When.Before,
                    new Step(CleanupOnRollback.Id),
                    Conditions.FirstInstall
                )
            {
                Execute = Execute.rollback,
                Impersonate = false
            }
                .SetProperties("PROJECTLOCATION=[PROJECTLOCATION]");

            DecompressPythonDistributions = new CustomAction<CustomActions>(
                    new Id(nameof(DecompressPythonDistributions)),
                    CustomActions.DecompressPythonDistributions,
                    Return.check,
                    When.After,
                    new Step(CleanupOnRollback.Id),
                    Conditions.FirstInstall | Conditions.Upgrading | Conditions.Maintenance
                )
            {
                Execute = Execute.deferred,
                Impersonate = false
            }
                .SetProperties(
                    "PROJECTLOCATION=[PROJECTLOCATION], " +
                    "embedded3_SIZE=[embedded3_SIZE], " +
                    "AgentFlavor=[AgentFlavor]");

            PrepareDecompressPythonDistributions = new CustomAction<CustomActions>(
                new Id(nameof(PrepareDecompressPythonDistributions)),
                CustomActions.PrepareDecompressPythonDistributions,
                Return.ignore,
                When.Before,
                new Step(DecompressPythonDistributions.Id),
                Conditions.FirstInstall | Conditions.Upgrading | Conditions.Maintenance,
                Sequence.InstallExecuteSequence
            )
            {
                Execute = Execute.immediate
            };

            RunPostInstPythonScript = new CustomAction<CustomActions>(
                    new Id(nameof(RunPostInstPythonScript)),
                    CustomActions.RunPostInstPythonScript,
                    // we now ignore this custom action result to assure there are no failures resulting from
                    // issues installing third party integrations
                    Return.ignore,
                    When.After,
                    Step.InstallServices,
                    Conditions.FirstInstall | Conditions.Upgrading | Conditions.Maintenance
                )
            {
                Execute = Execute.deferred,
                Impersonate = false
            }
                .SetProperties(
                    "PROJECTLOCATION=[PROJECTLOCATION], APPLICATIONDATADIRECTORY=[APPLICATIONDATADIRECTORY], INSTALL_PYTHON_THIRD_PARTY_DEPS=[INSTALL_PYTHON_THIRD_PARTY_DEPS]");

            SetupInstaller = new CustomAction<CustomActions>(
                    new Id(nameof(SetupInstaller)),
                    CustomActions.SetupInstaller,
                    Return.check,
                    When.After,
                    Step.InstallServices,
                    Conditions.FirstInstall | Conditions.Upgrading
                )
            {
                Execute = Execute.deferred,
                Impersonate = false
            }
                .SetProperties(
                    "PROJECTLOCATION=[PROJECTLOCATION], FLEET_INSTALL=[FLEET_INSTALL], DATABASE=[DATABASE]");

            // Stage embedded3 via atomic rename inside PROJECTLOCATION for uninstall, upgrade removal, and maintenance.
            StageEmbeddedPython = new CustomAction<CustomActions>(
                    new Id(nameof(StageEmbeddedPython)),
                    CustomActions.StageEmbeddedPython,
                    Return.check,
                    When.Before,
                    Step.RemoveFiles,
                    Conditions.Uninstalling | Conditions.RemovingForUpgrade | Conditions.Maintenance
                )
            {
                Execute = Execute.deferred,
                Impersonate = false
            }
                .SetProperties("PROJECTLOCATION=[PROJECTLOCATION]");

            StageEmbeddedPythonRollback = new CustomAction<CustomActions>(
                    new Id(nameof(StageEmbeddedPythonRollback)),
                    CustomActions.StageEmbeddedPythonRollback,
                    Return.check,
                    When.Before,
                    new Step(StageEmbeddedPython.Id),
                    Conditions.Uninstalling | Conditions.RemovingForUpgrade | Conditions.Maintenance
                )
            {
                Execute = Execute.rollback,
                Impersonate = false
            };

            // Commit-only: delete every <PROJECTLOCATION>\.dd-remove-* (this transaction's staging folder and any
            // leftovers), then remove PROJECTLOCATION if empty. Commit-only so an in-flight major upgrade never
            // deletes the old product's staged embedded3 before the outer transaction commits.
            DeleteStagedEmbeddedPython = new CustomAction<CustomActions>(
                    new Id(nameof(DeleteStagedEmbeddedPython)),
                    CustomActions.DeleteStagedEmbeddedPython,
                    Return.ignore,
                    When.After,
                    Step.InstallFiles,
                    Condition.Always
                )
            {
                Execute = Execute.commit,
                Impersonate = false
            }
                .SetProperties("PROJECTLOCATION=[PROJECTLOCATION]");

            // Cleanup leftover files on uninstall. Must run after StageEmbeddedPython so embedded3 has already
            // been moved aside (restorable on rollback) instead of deleted in place.
            CleanupOnUninstall = new CustomAction<CustomActions>(
                    new Id(nameof(CleanupOnUninstall)),
                    CustomActions.CleanupFiles,
                    Return.check,
                    When.After,
                    new Step(StageEmbeddedPython.Id),
                    Conditions.Uninstalling
                )
            {
                Execute = Execute.deferred,
                Impersonate = false
            }
                .SetProperties(
                    "PROJECTLOCATION=[PROJECTLOCATION], APPLICATIONDATADIRECTORY=[APPLICATIONDATADIRECTORY]");

            CleanupInstallDirAfterUninstall = new CustomAction<CustomActions>(
                    new Id(nameof(CleanupInstallDirAfterUninstall)),
                    CustomActions.RemoveEmptyInstallDirAfterUninstall,
                    Return.check,
                    When.After,
                    Step.RemoveFiles,
                    Conditions.Uninstalling
                )
            {
                Execute = Execute.deferred,
                Impersonate = false
            }
                .SetProperties("PROJECTLOCATION=[PROJECTLOCATION]");

            RunPreRemovePythonScript = new CustomAction<CustomActions>(
                    new Id(nameof(RunPreRemovePythonScript)),
                    CustomActions.RunPreRemovePythonScript,
                    Return.ignore,
                    When.Before,
                    new Step(StageEmbeddedPythonRollback.Id),
                    Conditions.RemovingForUpgrade | Conditions.Maintenance | Conditions.Uninstalling
                )
            {
                Execute = Execute.deferred,
                Impersonate = false
            }
                .SetProperties(
                    "PROJECTLOCATION=[PROJECTLOCATION], APPLICATIONDATADIRECTORY=[APPLICATIONDATADIRECTORY]");

            RunPreRemovePythonScriptRollback = new CustomAction<CustomActions>(
                    new Id(nameof(RunPreRemovePythonScriptRollback)),
                    CustomActions.RunPreRemovePythonScriptRollback,
                    Return.check,
                    When.Before,
                    new Step(RunPreRemovePythonScript.Id),
                    Conditions.FirstInstall | Conditions.Upgrading | Conditions.Maintenance
                )
            {
                Execute = Execute.rollback,
                Impersonate = false
            };

            ConfigureUser = new CustomAction<CustomActions>(
                    new Id(nameof(ConfigureUser)),
                    CustomActions.ConfigureUser,
                    Return.check,
                    When.After,
                    new Step(DecompressPythonDistributions.Id),
                    Condition.NOT(Conditions.Uninstalling | Conditions.RemovingForUpgrade)
                )
            {
                Execute = Execute.deferred,
                Impersonate = false
            }
                .SetProperties("APPLICATIONDATADIRECTORY=[APPLICATIONDATADIRECTORY], " +
                               "PROJECTLOCATION=[PROJECTLOCATION], " +
                               "DDAGENTUSER_PROCESSED_NAME=[DDAGENTUSER_PROCESSED_NAME], " +
                               "DDAGENTUSER_PROCESSED_FQ_NAME=[DDAGENTUSER_PROCESSED_FQ_NAME], " +
                               "DDAGENTUSER_PROCESSED_PASSWORD=[DDAGENTUSER_PROCESSED_PASSWORD], " +
                               "DDAGENTUSER_FOUND=[DDAGENTUSER_FOUND], " +
                               "DDAGENTUSER_SID=[DDAGENTUSER_SID], " +
                               "DDAGENTUSER_RESET_PASSWORD=[DDAGENTUSER_RESET_PASSWORD], " +
                               "DDAGENTUSER_KEEP_RIGHTS=[DDAGENTUSER_KEEP_RIGHTS], " +
                               "WIX_UPGRADE_DETECTED=[WIX_UPGRADE_DETECTED], " +
                               "DDAGENTUSER_IS_SERVICE_ACCOUNT=[DDAGENTUSER_IS_SERVICE_ACCOUNT]")
                .HideTarget(true);

            ConfigureUserRollback = new CustomAction<CustomActions>(
                    new Id(nameof(ConfigureUserRollback)),
                    CustomActions.ConfigureUserRollback,
                    Return.check,
                    When.Before,
                    new Step(ConfigureUser.Id),
                    Condition.NOT(Conditions.Uninstalling | Conditions.RemovingForUpgrade)
                )
            {
                Execute = Execute.rollback,
                Impersonate = false,
            };

            UninstallUser = new CustomAction<CustomActions>(
                    new Id(nameof(UninstallUser)),
                    CustomActions.UninstallUser,
                    Return.check,
                    When.After,
                    Step.StopServices,
                    Conditions.Uninstalling | Conditions.RemovingForUpgrade
                )
            {
                Execute = Execute.deferred,
                Impersonate = false
            }
                .SetProperties("APPLICATIONDATADIRECTORY=[APPLICATIONDATADIRECTORY], " +
                               "PROJECTLOCATION=[PROJECTLOCATION], " +
                               "DDAGENTUSER_NAME=[DDAGENTUSER_NAME], " +
                               "UPGRADINGPRODUCTCODE=[UPGRADINGPRODUCTCODE], " +
                               "FLEET_INSTALL=[FLEET_INSTALL]");

            UninstallUserRollback = new CustomAction<CustomActions>(
                    new Id(nameof(UninstallUserRollback)),
                    CustomActions.UninstallUserRollback,
                    Return.check,
                    When.Before,
                    new Step(UninstallUser.Id),
                    Conditions.Uninstalling | Conditions.RemovingForUpgrade
                )
            {
                Execute = Execute.rollback,
                Impersonate = false,
            };

            ProcessDdAgentUserCredentials = new CustomAction<CustomActions>(
                    new Id(nameof(ProcessDdAgentUserCredentials)),
                    CustomActions.ProcessDdAgentUserCredentials,
                    Return.check,
                    // Run at end of "config phase", right before the "make changes" phase.
                    // Ensure no actions that modify the input properties are run after this action.
                    When.Before,
                    Step.InstallInitialize,
                    // Run unless we are being uninstalled.
                    // This CA produces properties used for services, accounts, and permissions.
                    Condition.NOT(Conditions.Uninstalling | Conditions.RemovingForUpgrade)
                )
                .SetProperties("DDAGENTUSER_NAME=[DDAGENTUSER_NAME], " +
                               "DDAGENTUSER_PASSWORD=[DDAGENTUSER_PASSWORD], " +
                               "DDAGENTUSER_PROCESSED_FQ_NAME=[DDAGENTUSER_PROCESSED_FQ_NAME]")
                .HideTarget(true);

            ProcessDdAgentUserCredentialsUI = new CustomAction<CustomActions>(
                new Id(nameof(ProcessDdAgentUserCredentialsUI)),
                CustomActions.ProcessDdAgentUserCredentialsUI
            )
            {
                // Not run in a sequence, run when Next is clicked on ddagentuserdlg
                Sequence = Sequence.NotInSequence
            };

            OpenMsiLog = new CustomAction<CustomActions>(
                new Id(nameof(OpenMsiLog)),
                CustomActions.OpenMsiLog
            )
            {
                // Not run in a sequence, run from button on fatalError dialog
                Sequence = Sequence.NotInSequence
            };

            SendFlare = new CustomAction<CustomActions>(
                new Id(nameof(SendFlare)),
                CustomActions.SendFlare
            )
            {
                // Not run in a sequence, run from button on fatalError dialog
                Sequence = Sequence.NotInSequence
            };

            // Custom-action data carrying secrets must use HideTarget or the values are written to the MSI log.
            InstallOciPackages = new CustomAction<CustomActions>(
                    new Id(nameof(InstallOciPackages)),
                    CustomActions.InstallOciPackages,
                    Return.check,
                    When.Before,
                    Step.StartServices,
                    Condition.NOT(Conditions.Uninstalling | Conditions.RemovingForUpgrade)
            )
            {
                Execute = Execute.deferred,
                Impersonate = false
            }
            .SetProperties("PROJECTLOCATION=[PROJECTLOCATION]," +
                           "APIKEY_FROM_CONFIG=[APIKEY_FROM_CONFIG]," +
                           "APIKEY=[APIKEY]," +
                           "SITE=[SITE]," +
                           "DD_LOG_LEVEL=[DD_LOG_LEVEL]," +
                           "DD_ENV=[DD_ENV]," +
                           "DD_SYSTEM_PROBE_NETWORK_ENABLED=[DD_SYSTEM_PROBE_NETWORK_ENABLED]," +
                           "DD_INSTALLER_REGISTRY_URL=[DD_INSTALLER_REGISTRY_URL]," +
                           "DD_APM_INSTRUMENTATION_ENABLED=[DD_APM_INSTRUMENTATION_ENABLED]," +
                           "DD_APM_INSTRUMENTATION_LIBRARIES=[DD_APM_INSTRUMENTATION_LIBRARIES]," +
                           "DD_INSTALLER_DEFAULT_PKG_VERSION_DATADOG_APM_INJECT=[DD_INSTALLER_DEFAULT_PKG_VERSION_DATADOG_APM_INJECT]," +
                           "DD_REMOTE_UPDATES=[DD_REMOTE_UPDATES]," +
                           "DD_INFRASTRUCTURE_MODE=[DD_INFRASTRUCTURE_MODE]," +
                           "DD_APP_KEY=[DD_APP_KEY]," +
                           "DD_PRIVATE_ACTION_RUNNER_ENABLED=[DD_PRIVATE_ACTION_RUNNER_ENABLED]," +
                           "DD_PRIVATE_ACTION_RUNNER_ACTIONS_ALLOWLIST=[DD_PRIVATE_ACTION_RUNNER_ACTIONS_ALLOWLIST]," +
                           "DD_PRIVATE_ACTION_RUNNER_SPLIT_ENABLED=[DD_PRIVATE_ACTION_RUNNER_SPLIT_ENABLED]," +
                           "FLEET_INSTALL=[FLEET_INSTALL]," +
                           "DD_OTELCOLLECTOR_ENABLED=[DD_OTELCOLLECTOR_ENABLED]")
                .HideTarget(true);

            RollbackOciPackages = new CustomAction<CustomActions>(
                    new Id(nameof(RollbackOciPackages)),
                    CustomActions.RollbackOciPackages,
                    Return.ignore,
                    When.Before,
                    new Step(InstallOciPackages.Id),
                    // Only rollback on first install.
                    // On rollback we run `purge` to cleanup the OCI packages, this is
                    // not suitable for upgrade rollback. Upgrade rollback will require
                    // tracking which version of each package to rollback to. As well as
                    // their registry url/auth/etc., which is currently not available.
                    Conditions.FirstInstall
                )
            {
                Execute = Execute.rollback,
                Impersonate = false
            }
                .SetProperties("PROJECTLOCATION=[PROJECTLOCATION],SITE=[SITE],APIKEY=[APIKEY]")
                .HideTarget(true);

            PurgeOciPackages = new CustomAction<CustomActions>(
                    new Id(nameof(PurgeOciPackages)),
                    CustomActions.PurgeOciPackages,
                    // Check the return value to prevent removing datadog-installer.exe if purge fails.
                    // We will need to use the datadog-installer.exe to cleanup packages if purge fails.
                    // To skip purging entirely, set the KEEP_INSTALLED_PACKAGES property to 1.
                    Return.check,
                    When.Before,
                    new Step(CleanupOnUninstall.Id),
                    Conditions.Uninstalling
                )
            {
                Execute = Execute.deferred,
                Impersonate = false
            }
                .SetProperties("PROJECTLOCATION=[PROJECTLOCATION],SITE=[SITE],APIKEY=[APIKEY],KEEP_INSTALLED_PACKAGES=[KEEP_INSTALLED_PACKAGES],FLEET_INSTALL=[FLEET_INSTALL]")
                .HideTarget(true);

            WriteInstallInfo = new CustomAction<CustomActions>(
                    new Id(nameof(WriteInstallInfo)),
                    CustomActions.WriteInstallInfo,
                    Return.ignore,
                    When.Before,
                    Step.StartServices,
                    // Include "Being_Reinstalled" so that if customer changes install method
                    // the install_info reflects that.
                    Conditions.FirstInstall | Conditions.Upgrading
                )
            {
                Execute = Execute.deferred,
                Impersonate = false
            }
                .SetProperties("APPLICATIONDATADIRECTORY=[APPLICATIONDATADIRECTORY]," +
                               "OVERRIDE_INSTALLATION_METHOD=[OVERRIDE_INSTALLATION_METHOD]," +
                               "SKIP_INSTALL_INFO=[SKIP_INSTALL_INFO]");

            // Enables the user to change the service accounts during upgrade/change
            // Relies on StopDDServices/StartDDServices to ensure the services are restarted
            // so that the new configuration is used.
            ConfigureServices = new CustomAction<CustomActions>(
                    new Id(nameof(ConfigureServices)),
                    CustomActions.ConfigureServices,
                    Return.check,
                    When.After,
                    Step.InstallServices,
                    Condition.NOT(Conditions.Uninstalling | Conditions.RemovingForUpgrade)
                )
            {
                Execute = Execute.deferred,
                Impersonate = false
            }
                .SetProperties("DDAGENTUSER_PROCESSED_PASSWORD=[DDAGENTUSER_PROCESSED_PASSWORD], " +
                               "DDAGENTUSER_PROCESSED_FQ_NAME=[DDAGENTUSER_PROCESSED_FQ_NAME]")
                .HideTarget(true);

            ConfigureServicesRollback = new CustomAction<CustomActions>(
                    new Id(nameof(ConfigureServicesRollback)),
                    CustomActions.ConfigureServicesRollback,
                    Return.check,
                    When.Before,
                    new Step(ConfigureServices.Id),
                    Condition.NOT(Conditions.Uninstalling | Conditions.RemovingForUpgrade)
                )
            {
                Execute = Execute.rollback,
                Impersonate = false
            }
                .SetProperties("DDAGENTUSER_PROCESSED_FQ_NAME=[DDAGENTUSER_PROCESSED_FQ_NAME]")
                .HideTarget(true);

            // WiX built-in StopServices only stops services if the component is changing.
            // This means that the services associated with MainApplication won't be restarted
            // during change operations.
            // Only removal disables services; incoming installs/repairs still stop them.
            StopDDServices = new CustomAction<CustomActions>(
                new Id(nameof(StopDDServices)),
                CustomActions.StopDDServices,
                Return.check,
                When.Before,
                Step.StopServices,
                Condition.Always
            )
            {
                Execute = Execute.deferred,
                Impersonate = false
            }
                .SetProperties("REMOVE=[REMOVE], RollbackDisabled=[RollbackDisabled]");

            // Removal rollback re-enables this package's active services after
            // its service, file and user rollback actions have completed.
            StopDDServicesRollback = new CustomAction<CustomActions>(
                new Id(nameof(StopDDServicesRollback)),
                CustomActions.StopDDServicesRollback,
                Return.ignore,
                When.Before,
                new Step(StopDDServices.Id),
                Conditions.Uninstalling | Conditions.RemovingForUpgrade
            )
            {
                Execute = Execute.rollback,
                Impersonate = false
            };

            // WiX built-in StartServices only starts services if the component is changing.
            // This means that the services associated with MainApplication won't be restarted
            // during change operations.
            StartDDServices = new CustomAction<CustomActions>(
                new Id(nameof(StartDDServices)),
                CustomActions.StartDDServices,
                Return.check,
                When.After,
                Step.StartServices,
                Condition.NOT(Conditions.Uninstalling | Conditions.RemovingForUpgrade)
            )
            {
                Execute = Execute.deferred,
                Impersonate = false
            }
                .SetProperties("DD_INSTALL_ONLY=[DD_INSTALL_ONLY]");

            // Rollback StartDDServices stops services so that any file locks are released.
            StartDDServicesRollback = new CustomAction<CustomActions>(
                new Id(nameof(StartDDServicesRollback)),
                CustomActions.StartDDServicesRollback,
                Return.ignore,
                // Must be sequenced before the action it will rollback for
                When.Before,
                new Step(StartDDServices.Id),
                // Must have same condition as the action it will rollback for
                Condition.NOT(Conditions.Uninstalling | Conditions.RemovingForUpgrade)
            )
            {
                Execute = Execute.rollback,
                Impersonate = false
            };

            WriteInstallState = new CustomAction<CustomActions>(
                    new Id(nameof(WriteInstallState)),
                    CustomActions.WriteInstallState,
                    Return.check,
                    When.Before,
                    Step.StartServices,
                    // Run unless we are being uninstalled.
                    Condition.NOT(Conditions.Uninstalling | Conditions.RemovingForUpgrade)
                )
            {
                Execute = Execute.deferred,
                Impersonate = false
            }
                .SetProperties("DDAGENTUSER_PROCESSED_DOMAIN=[DDAGENTUSER_PROCESSED_DOMAIN], " +
                               "DDAGENTUSER_PROCESSED_NAME=[DDAGENTUSER_PROCESSED_NAME], " +
                               "DDAGENTUSER_KEEP_RIGHTS=[DDAGENTUSER_KEEP_RIGHTS]");

            DeleteInstallState = new CustomAction<CustomActions>(
                    new Id(nameof(DeleteInstallState)),
                    CustomActions.DeleteInstallState,
                    Return.check,
                    // Since this CA removes registry values it must run before the built-in RemoveRegistryValues
                    // so that the built-in registry keys can be removed if they are empty.
                    When.Before,
                    Step.RemoveRegistryValues,
                    // Run only on full uninstall
                    Conditions.Uninstalling
                )
            {
                Execute = Execute.deferred,
                Impersonate = false
            };

            // This custom action resets the SE_DACL_AUTOINHERITED flag on %PROJECTLOCATION% on uninstall
            // to make sure the uninstall doesn't fail due to the non-canonical permission issue.
            RestoreDaclRollback = new CustomAction<CustomActions>(
                    new Id(nameof(RestoreDaclRollback)),
                    CustomActions.DoRollback,
                    Return.ignore,
                    When.After,
                    // This is the earliest we can schedule this action
                    // during an uninstall
                    Step.InstallInitialize,
                    // Run when REMOVE="ALL" which runs also on upgrade
                    // This ensures this product can be removed before
                    // the new one is installed.
                    Condition.BeingUninstalled)
            {
                Execute = Execute.deferred,
                Impersonate = false
            }.SetProperties("PROJECTLOCATION=[PROJECTLOCATION]");

            // Scheduled right after InstallInitialize, the earliest a deferred action can run:
            // the config root must already be secure before any other install/uninstall action
            // that may rely on its contents.
            DDCreateFolders = new CustomAction<CustomActions>(
                    new Id(nameof(DDCreateFolders)),
                    CustomActions.DDCreateFolders,
                    Return.check,
                    When.After,
                    Step.InstallInitialize,
                    Condition.Always
                    )
            {
                Execute = Execute.deferred,
                Impersonate = false
            }.SetProperties(
                "APPLICATIONDATADIRECTORY=[APPLICATIONDATADIRECTORY], " +
                "INSTALLED=[Installed], " +
                "WIX_UPGRADE_DETECTED=[WIX_UPGRADE_DETECTED]");

            // Installer package hooks (prerm / postinst)
            // These call datadog-installer.exe prerm/postinst, mirroring the deb/rpm maintainer
            // scripts so that the installer can perform install/uninstall work in Go.
            // Currently used for agent extension save/restore; will be extended for other
            // installer-managed tasks in the future.
            // Skipped when FLEET_INSTALL=1 (fleet automation runs its own hooks).

            // Pre-remove hook: runs before the agent is uninstalled or upgraded.
            // Uses UPGRADINGPRODUCTCODE to determine if this is an upgrade or a full uninstall.
            RunPreRemoveHook = new CustomAction<CustomActions>(
                    new Id(nameof(RunPreRemoveHook)),
                    CustomActions.RunPreRemoveHook,
                    Return.ignore,
                    When.Before,
                    new Step(PurgeOciPackages.Id),
                    Conditions.RemovingForUpgrade | Conditions.Uninstalling
                )
            {
                Execute = Execute.deferred,
                Impersonate = false
            }
                .SetProperties("PROJECTLOCATION=[PROJECTLOCATION], " +
                               "FLEET_INSTALL=[FLEET_INSTALL], " +
                               "UPGRADINGPRODUCTCODE=[UPGRADINGPRODUCTCODE], " +
                               "APPLICATIONDATADIRECTORY=[APPLICATIONDATADIRECTORY], " +
                               "DD_INSTALLER_REGISTRY_URL=[DD_INSTALLER_REGISTRY_URL], " +
                               "DD_INSTALLER_REGISTRY_AUTH=[DD_INSTALLER_REGISTRY_AUTH], " +
                               "DD_INSTALLER_REGISTRY_USERNAME=[DD_INSTALLER_REGISTRY_USERNAME], " +
                               "DD_INSTALLER_REGISTRY_PASSWORD=[DD_INSTALLER_REGISTRY_PASSWORD]")
                .HideTarget(true);

            // Post-install hook: runs after the new agent is installed or upgraded
            RunPostInstallHook = new CustomAction<CustomActions>(
                    new Id(nameof(RunPostInstallHook)),
                    CustomActions.RunPostInstallHook,
                    Return.ignore,
                    When.After,
                    new Step(InstallOciPackages.Id),
                    Condition.NOT(Conditions.Uninstalling | Conditions.RemovingForUpgrade)
                )
            {
                Execute = Execute.deferred,
                Impersonate = false
            }
                .SetProperties("PROJECTLOCATION=[PROJECTLOCATION], " +
                               "FLEET_INSTALL=[FLEET_INSTALL], " +
                               "APPLICATIONDATADIRECTORY=[APPLICATIONDATADIRECTORY], " +
                               "DD_INSTALLER_REGISTRY_URL=[DD_INSTALLER_REGISTRY_URL], " +
                               "DD_INSTALLER_REGISTRY_AUTH=[DD_INSTALLER_REGISTRY_AUTH], " +
                               "DD_INSTALLER_REGISTRY_USERNAME=[DD_INSTALLER_REGISTRY_USERNAME], " +
                               "DD_INSTALLER_REGISTRY_PASSWORD=[DD_INSTALLER_REGISTRY_PASSWORD], " +
                               "DD_OTELCOLLECTOR_ENABLED=[DD_OTELCOLLECTOR_ENABLED], " +
                               "DD_INFRASTRUCTURE_MODE=[DD_INFRASTRUCTURE_MODE]")
                .HideTarget(true);

            ConfigureAutoLogger = new CustomAction<CustomActions>(
                    new Id(nameof(ConfigureAutoLogger)),
                    CustomActions.ConfigureAutoLogger,
                    Return.check,
                    When.After,
                    new Step(ConfigureUser.Id),
                    Condition.NOT(Conditions.Uninstalling | Conditions.RemovingForUpgrade)
                )
            {
                Execute = Execute.deferred,
                Impersonate = false
            }
                .SetProperties("APPLICATIONDATADIRECTORY=[APPLICATIONDATADIRECTORY], " +
                               "DDAGENTUSER_SID=[DDAGENTUSER_SID], " +
                               "DDAGENTUSER_PROCESSED_FQ_NAME=[DDAGENTUSER_PROCESSED_FQ_NAME], " +
                               "DD_LOGON_DURATION_AUTOLOGGER=[DD_LOGON_DURATION_AUTOLOGGER]");

            ConfigureAutoLoggerRollback = new CustomAction<CustomActions>(
                    new Id(nameof(ConfigureAutoLoggerRollback)),
                    CustomActions.ConfigureAutoLoggerRollback,
                    Return.ignore,
                    When.Before,
                    new Step(ConfigureAutoLogger.Id),
                    Condition.NOT(Conditions.Uninstalling | Conditions.RemovingForUpgrade)
                )
            {
                Execute = Execute.rollback,
                Impersonate = false
            }
                .SetProperties("APPLICATIONDATADIRECTORY=[APPLICATIONDATADIRECTORY], " +
                               "DD_LOGON_DURATION_AUTOLOGGER=[DD_LOGON_DURATION_AUTOLOGGER]");

            RemoveAutoLogger = new CustomAction<CustomActions>(
                    new Id(nameof(RemoveAutoLogger)),
                    CustomActions.RemoveAutoLogger,
                    Return.ignore,
                    When.Before,
                    Step.RemoveFiles,
                    Conditions.Uninstalling
                )
            {
                Execute = Execute.deferred,
                Impersonate = false
            }
                .SetProperties("APPLICATIONDATADIRECTORY=[APPLICATIONDATADIRECTORY]");
        }
    }
}
