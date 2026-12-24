using Datadog.CustomActions.Extensions;
using Datadog.CustomActions.Interfaces;
using WixToolset.Dtf.WindowsInstaller;
using System;
using System.Collections.Generic;
using System.IO;

namespace Datadog.CustomActions
{
    public class InstallerHooksCustomAction
    {
        private readonly ISession _session;
        private readonly string _installerExecutable;
        private readonly string[] _ignoredOptionNames;

        public InstallerHooksCustomAction(ISession session, string[] ignoredOptionNames = null)
        {
            _session = session;
            _ignoredOptionNames = ignoredOptionNames ?? Array.Empty<string>();
            var installDir = session.Property("PROJECTLOCATION");
            _installerExecutable = Path.Combine(installDir, "bin", "datadog-installer.exe");
        }

        private bool ShouldSkip()
        {
            var fleetInstall = _session.Property("FLEET_INSTALL");
            return !string.IsNullOrEmpty(fleetInstall) && fleetInstall == "1";
        }

        private bool IsUpgrade()
        {
            var upgradingProductCode = _session.Property("UPGRADINGPRODUCTCODE");
            return !string.IsNullOrEmpty(upgradingProductCode);
        }

        internal Dictionary<string, string> InstallerEnvironmentVariables()
        {
            // Reuse setup's catalog handling and ignore policy so new installer options
            // automatically reach both extension hooks without another hand-maintained list.
            var env = new InstallOciPackages(_session, _ignoredOptionNames).InstallerEnvironmentVariables();
            env.Remove("DD_NO_AGENT_INSTALL");

            AddPropertyIfNotEmpty(env, "DD_PROJECTLOCATION", _session.Property("PROJECTLOCATION"));
            AddPropertyIfNotEmpty(env, "DD_APPLICATIONDATADIRECTORY", _session.Property("APPLICATIONDATADIRECTORY"));
            return env;
        }

        private static void AddPropertyIfNotEmpty(Dictionary<string, string> env, string name, string value)
        {
            if (!string.IsNullOrEmpty(value))
            {
                env[name] = value;
            }
        }

        private ActionResult RunHook(string hookArgs)
        {
            if (!File.Exists(_installerExecutable))
            {
                _session.Log($"Installer executable not found at {_installerExecutable}");
                return ActionResult.Failure;
            }

            try
            {
                _session.Log($"Running installer hook: {hookArgs}");
                using (var proc = _session.RunCommand(_installerExecutable, hookArgs, InstallerEnvironmentVariables()))
                {
                    if (proc.ExitCode != 0)
                    {
                        _session.Log($"Installer hook '{hookArgs}' failed with exit code: {proc.ExitCode}");
                        return ActionResult.Failure;
                    }
                }
                return ActionResult.Success;
            }
            catch (Exception ex)
            {
                _session.Log($"Error running installer hook '{hookArgs}': {ex.Message}");
                return ActionResult.Failure;
            }
        }

        private ActionResult RunPreRemoveHookImpl()
        {
            if (ShouldSkip())
            {
                _session.Log("Skipping pre-remove hook as FLEET_INSTALL is set to 1");
                return ActionResult.Success;
            }
            if (IsUpgrade())
            {
                return RunHook("prerm --upgrade datadog-agent msi");
            }
            // full uninstall
            return RunHook("prerm datadog-agent msi");
        }

        // Deferred: called after MSI install/upgrade completes
        private ActionResult RunPostInstallHookImpl()
        {
            return RunHook("postinst datadog-agent msi");
        }

        // Static entry points for WiX custom actions

        [CustomAction]
        public static ActionResult RunPreRemoveHook(Session session, string[] ignoredOptionNames)
        {
            return new InstallerHooksCustomAction(new SessionWrapper(session), ignoredOptionNames).RunPreRemoveHookImpl();
        }

        [CustomAction]
        public static ActionResult RunPostInstallHook(Session session, string[] ignoredOptionNames)
        {
            return new InstallerHooksCustomAction(new SessionWrapper(session), ignoredOptionNames).RunPostInstallHookImpl();
        }
    }
}
