using Datadog.CustomActions.Extensions;
using Datadog.CustomActions.Interfaces;
using Datadog.CustomActions.Native;
using Datadog.CustomActions.Rollback;
using WixToolset.Dtf.WindowsInstaller;
using System;
using System.Collections.Generic;
using System.IO;
using System.Text;
using Newtonsoft.Json;

namespace Datadog.CustomActions
{

    public class InstallOciPackages
    {
        private readonly ISession _session;
        private readonly string _installerExecutable;
        private readonly string _site;
        private readonly string _apiKey;
        private readonly Dictionary<string, string> _msiOptions;
        private readonly string[] _ignoredOptionNames;
        private RollbackDataStore _rollbackDataStore;

        public InstallOciPackages(ISession session, string[] ignoredOptionNames = null)
        {
            _session = session;
            _ignoredOptionNames = ignoredOptionNames ?? Array.Empty<string>();
            _msiOptions = DecodeMsiOptions(session.Property("MSI_OPTIONS"));
            var installDir = Option("PROJECTLOCATION");
            _site = Option("DD_SITE");
            _apiKey = Option("DD_API_KEY");
            _installerExecutable = System.IO.Path.Combine(installDir, "bin", "datadog-installer.exe");
        }

        private string Option(string name)
        {
            return _msiOptions.TryGetValue(name, out var value) ? value : _session.Property(name);
        }

        public static string EncodeMsiOptions(IDictionary<string, string> values)
        {
            var nonEmptyValues = new Dictionary<string, string>();
            foreach (var pair in values)
            {
                if (!string.IsNullOrEmpty(pair.Value))
                {
                    nonEmptyValues[pair.Key] = pair.Value;
                }
            }

            var json = JsonConvert.SerializeObject(nonEmptyValues);
            return Convert.ToBase64String(Encoding.UTF8.GetBytes(json));
        }

        /// <summary>
        /// Collects the options handed to setup and the installer hooks: the catalogued DD_* properties,
        /// the DD_* equivalents of the legacy MSI configuration properties, and the MSI lifecycle values.
        /// </summary>
        /// <exception cref="ArgumentException">A legacy property has an invalid value.</exception>
        public static Dictionary<string, string> CollectMsiOptions(
            Func<string, string> property,
            IEnumerable<string> catalogNames,
            string[] ignoredOptionNames,
            Action<string> log)
        {
            var values = new Dictionary<string, string>();
            foreach (var name in catalogNames)
            {
                var value = property(name);
                if (IsIgnoredMsiEnvironmentOption(name, ignoredOptionNames))
                {
                    if (!string.IsNullOrEmpty(value))
                    {
                        var reason = IsMsiUiOption(name)
                            ? "use the MSI UI option instead"
                            : "the MSI owns this Agent setting";
                        log($"Ignoring {name} in the MSI-to-installer handoff; {reason}.");
                    }
                    continue;
                }
                values[name] = value;
            }

            LegacyMsiOptions.Apply(property, values);

            // MSI lifecycle values read by the deferred actions, not forwarded to setup.
            foreach (var name in new[] { "PROJECTLOCATION", "FLEET_INSTALL" })
            {
                values[name] = property(name);
            }

            return values;
        }

        private static Dictionary<string, string> DecodeMsiOptions(string encoded)
        {
            if (string.IsNullOrEmpty(encoded))
            {
                return new Dictionary<string, string>();
            }

            var json = Encoding.UTF8.GetString(Convert.FromBase64String(encoded));
            return JsonConvert.DeserializeObject<Dictionary<string, string>>(json)
                ?? new Dictionary<string, string>();
        }

        public static bool IsMsiUiOption(string name)
        {
            switch (name)
            {
                case "DD_PROJECTLOCATION":
                case "DD_APPLICATIONDATADIRECTORY":
                case "DD_AGENT_USER_NAME":
                case "DD_AGENT_USER_PASSWORD":
                    return true;
                default:
                    return false;
            }
        }

        public static bool IsIgnoredMsiEnvironmentOption(string name, string[] ignoredOptionNames = null)
        {
            return IsMsiUiOption(name) || Array.IndexOf(ignoredOptionNames ?? Array.Empty<string>(), name) >= 0;
        }

        private RollbackDataStore RollbackStore => _rollbackDataStore ??
            (_rollbackDataStore = new RollbackDataStore(_session, "InstallOciPackages", new FileSystemServices(), new ServiceController()));

        private bool ShouldPurge()
        {
            var keepInstalledPackages = _session.Property("KEEP_INSTALLED_PACKAGES");
            // KEEP_INSTALLED_PACKAGES=1 means don't purge (keep packages)
            // Default behavior (when not set or set to 0) is to purge
            return string.IsNullOrEmpty(keepInstalledPackages) || keepInstalledPackages != "1";
        }

        private bool ShouldInstall()
        {
            var fleetInstall = Option("FLEET_INSTALL");
            return string.IsNullOrEmpty(fleetInstall) || fleetInstall != "1";
        }

        internal Dictionary<string, string> InstallerEnvironmentVariables()
        {
            var env = new Dictionary<string, string>();

            // Skip agent installation - we only want the OCI packages
            env["DD_NO_AGENT_INSTALL"] = "true";
            // Without an explicit key, setup keeps the existing configuration value. Clear any
            // DD_API_KEY inherited from the MSI process so it cannot replace that value.
            env["DD_API_KEY"] = "";

            // Forward the DD_* options collected by CollectMsiOptions, except MSI UI properties and
            // selectors supplied by the generated ignore list. Empty values are omitted; non-empty
            // values are applied verbatim, including semicolons.
            foreach (var option in _msiOptions)
            {
                if (!IsIgnoredMsiEnvironmentOption(option.Key, _ignoredOptionNames) &&
                    (option.Key.StartsWith("DD_", StringComparison.Ordinal) || option.Key.StartsWith("DDAGENTUSER_", StringComparison.Ordinal)) &&
                    !string.IsNullOrEmpty(option.Value))
                {
                    env[option.Key] = option.Value;
                }
            }

            return env;
        }
        private Dictionary<string, string> PurgeEnvironmentVariables()
        {
            var env = new Dictionary<string, string> { { "DD_NO_AGENT_UNINSTALL", "true" } };
            if (!string.IsNullOrEmpty(_apiKey))
            {
                env["DD_API_KEY"] = _apiKey;
            }
            if (!string.IsNullOrEmpty(_site))
            {
                env["DD_SITE"] = _site;
            }
            return env;
        }

        private ActionResult InstallPackages()
        {
            try
            {
                if (!ShouldInstall())
                {
                    _session.Log("Skipping install as FLEET_INSTALL is set to 1");
                    return ActionResult.Success;
                }

                _session.Log("Running datadog-installer setup");

                // add purge command to the rollback data store
                // this will only be run on first install, not on upgrade
                // if install command fails we still wanna purge our packages
                RollbackStore.Add(new InstallerPackageRollback("purge"));

                // Run the installer setup command with the flavor
                using (var proc = _session.RunCommand(_installerExecutable, "setup --flavor=default", InstallerEnvironmentVariables()))
                {
                    if (proc.ExitCode != 0)
                    {
                        throw new Exception($"'datadog-installer setup --flavor=default' failed with exit code: {proc.ExitCode}");
                    }
                }

                return ActionResult.Success;
            }
            catch (Exception ex)
            {
                _session.Log("Error while running installer setup: " + ex.Message);
                return ActionResult.Failure;
            }
            finally
            {
                RollbackStore.Store();
            }
        }

        private ActionResult PurgePackages()
        {
            if (!ShouldPurge())
            {
                _session.Log("Skipping purge as KEEP_INSTALLED_PACKAGES is set to 1");
                return ActionResult.Success;
            }
            var fleetInstall = _session.Property("FLEET_INSTALL");
            if (!string.IsNullOrEmpty(fleetInstall) && fleetInstall == "1")
            {
                _session.Log("Skipping purge as FLEET_INSTALL is set to 1");
                return ActionResult.Success;
            }
            try
            {
                _session.Log("Running datadog-installer purge");
                var env = PurgeEnvironmentVariables();
                using (var proc = _session.RunCommand(_installerExecutable, "purge", env))
                {
                    if (proc.ExitCode != 0)
                    {
                        _session.Log($"'datadog-installer purge' failed with exit code: {proc.ExitCode}");
                        return ActionResult.Failure;
                    }
                }
                return ActionResult.Success;
            }
            catch (Exception ex)
            {
                _session.Log("Error while running installer purge: " + ex.Message);
                return ActionResult.Failure;
            }
        }

        private ActionResult RollbackState()
        {
            RollbackStore.Load();
            RollbackStore.Restore();
            return ActionResult.Success;
        }

        public static ActionResult InstallPackages(Session session, string[] ignoredOptionNames)
        {
            return new InstallOciPackages(new SessionWrapper(session), ignoredOptionNames).InstallPackages();
        }

        public static ActionResult RollbackActions(Session session)
        {
            return new InstallOciPackages(new SessionWrapper(session)).RollbackState();
        }

        public static ActionResult PurgePackages(Session session)
        {
            return new InstallOciPackages(new SessionWrapper(session)).PurgePackages();
        }
    }
}
