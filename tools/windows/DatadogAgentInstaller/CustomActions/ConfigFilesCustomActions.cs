using Datadog.CustomActions.Extensions;
using Datadog.CustomActions.Interfaces;
using Datadog.CustomActions.Native;
using WixToolset.Dtf.WindowsInstaller;
using System;
using System.IO;
using YamlDotNet.Serialization;
using YamlDotNet.Serialization.NamingConventions;

namespace Datadog.CustomActions
{
    /// <summary>
    /// MSI actions on the Agent configuration directory that do not format or merge YAML.
    /// datadog-installer setup is the only code that writes Agent YAML; see InstallOciPackages.
    /// </summary>
    public class ConfigFilesCustomActions
    {
        /// <summary>
        /// Files the MSI copies from their packaged .example file when the active file is missing.
        /// The copy is byte-for-byte: these files are never parsed or modified here.
        /// </summary>
        internal static readonly string[] ExampleCopies =
        {
            "system-probe.yaml",
            "security-agent.yaml",
            "apm-inject.yaml",
            Path.Combine("private-action-runner", "powershell-script-config.yaml"),
            Path.Combine("conf.d", "win32_event_log.d", "profiles", "dd_security_events_high.yaml"),
            Path.Combine("conf.d", "win32_event_log.d", "profiles", "dd_security_events_low.yaml"),
            Path.Combine("conf.d", "win32_event_log.d", "profiles", "dd_security_events_ueba.yaml"),
        };

        /// <summary>
        /// Checks whether datadog.yaml exists so the UI can skip the API key and site dialogs,
        /// and normalizes the legacy APIKEY/SITE properties into DD_API_KEY/DD_SITE.
        /// </summary>
        /// <remarks>
        /// Does not read the configuration: setup keeps existing values when none are supplied,
        /// so values found on disk must not be handed back to setup as overrides.
        /// A non-empty DD_API_KEY/DD_SITE takes precedence over APIKEY/SITE from the command line.
        /// Because this runs before the UI dialogs (which bind to DD_API_KEY and DD_SITE), a value
        /// entered in the GUI takes precedence over both.
        /// </remarks>
        internal static ActionResult DetectConfig(ISession session)
        {
            NormalizeLegacyAlias(session, "APIKEY", "DD_API_KEY");
            NormalizeLegacyAlias(session, "SITE", "DD_SITE");

            session[PrerequisitesCustomActions.ConfigRootUntrustedProperty] = "True";
            session["DATADOGYAMLEXISTS"] = "no";
            try
            {
                var configFolder = session.Property("APPLICATIONDATADIRECTORY");
                if (string.IsNullOrEmpty(configFolder))
                {
                    throw new InvalidOperationException("APPLICATIONDATADIRECTORY is not set");
                }
                SecureDirectory.AssertSecureOwner(session, configFolder, out var exists);
                session[PrerequisitesCustomActions.ConfigRootUntrustedProperty] = "False";
                if (exists && File.Exists(Path.Combine(configFolder, "datadog.yaml")))
                {
                    session["DATADOGYAMLEXISTS"] = "yes";
                }
            }
            catch (Exception e)
            {
                session.Log($"Configuration directory could not be checked: {e}");
            }

            return ActionResult.Success;
        }

        private static void NormalizeLegacyAlias(ISession session, string legacyName, string ddName)
        {
            var legacyValue = session.Property(legacyName);
            if (string.IsNullOrEmpty(legacyValue))
            {
                return;
            }
            if (!string.IsNullOrEmpty(session.Property(ddName)))
            {
                session.Log($"Both {ddName} and {legacyName} are set; using {ddName}.");
            }
            else
            {
                session[ddName] = legacyValue;
            }
            // Clear the legacy property so clearing the field in the GUI cannot revert to it later.
            session[legacyName] = "";
        }

        public static ActionResult DetectConfig(Session session)
        {
            return DetectConfig(new SessionWrapper(session));
        }

        /// <summary>
        /// Subset of datadog.yaml read by <see cref="TryReadApiKeyAndSite"/>.
        /// </summary>
        // ReSharper disable once ClassNeverInstantiated.Local
        private class DatadogConfig
        {
            // ReSharper disable once UnusedAutoPropertyAccessor.Local
            public string ApiKey { get; set; }
            // ReSharper disable once UnusedAutoPropertyAccessor.Local
            public string Site { get; set; }
        }

        /// <summary>
        /// Reads the API key and site from an existing, trusted datadog.yaml.
        /// Only for local use (the failure report); never set these as install properties.
        /// </summary>
        internal static bool TryReadApiKeyAndSite(ISession session, out string apiKey, out string site)
        {
            apiKey = null;
            site = null;
            try
            {
                var configFolder = session.Property("APPLICATIONDATADIRECTORY");
                if (string.IsNullOrEmpty(configFolder))
                {
                    return false;
                }
                SecureDirectory.AssertSecureOwner(session, configFolder, out var exists);
                var configFilePath = Path.Combine(configFolder, "datadog.yaml");
                if (!exists || !File.Exists(configFilePath))
                {
                    return false;
                }

                using var input = new StreamReader(configFilePath);
                var config = new DeserializerBuilder()
                    .IgnoreUnmatchedProperties()
                    .WithNamingConvention(UnderscoredNamingConvention.Instance)
                    .Build()
                    .Deserialize<DatadogConfig>(input);
                apiKey = config?.ApiKey;
                site = config?.Site;
                return true;
            }
            catch (Exception e)
            {
                session.Log($"User config could not be read: {e}");
                return false;
            }
        }

        /// <summary>
        /// Copies each packaged .example file in <see cref="ExampleCopies"/> to its active name when
        /// the active file does not exist. datadog.yaml is created by setup instead.
        /// </summary>
        internal static ActionResult CopyExampleConfigs(ISession session)
        {
            var configFolder = session.Property("APPLICATIONDATADIRECTORY");
            try
            {
                foreach (var file in ExampleCopies)
                {
                    var configPath = Path.Combine(configFolder, file);
                    if (!File.Exists(configPath + ".example"))
                    {
                        session.Log($"{configPath}.example doesn't exist.");
                    }
                    else if (File.Exists(configPath))
                    {
                        session.Log($"{configPath} exists, not modifying it.");
                    }
                    else
                    {
                        File.Copy(configPath + ".example", configPath);
                    }
                }
            }
            catch (Exception e)
            {
                session.Log($"Example config files could not be copied: {e}");
                return ActionResult.Failure;
            }

            return ActionResult.Success;
        }

        public static ActionResult CopyExampleConfigs(Session session)
        {
            return CopyExampleConfigs(new SessionWrapper(session));
        }

        /// <summary>
        /// Creates the config root, run on every install/upgrade/repair/uninstall pass. Only resets
        /// an existing directory's permissions on a true first install; otherwise it only creates the
        /// directory if missing.
        /// </summary>
        private static ActionResult DDCreateFolders(ISession session)
        {
            try
            {
                var path = session.Property("APPLICATIONDATADIRECTORY");
                var firstInstall = string.IsNullOrEmpty(session.Property("INSTALLED")) &&
                                    string.IsNullOrEmpty(session.Property("WIX_UPGRADE_DETECTED"));

                if (firstInstall)
                {
                    // Create/update the directory so only SYSTEM and Administrators have access
                    SecureDirectory.CreateAndSecure(session, path);
                }
                else
                {
                    // Upgrade/repair/uninstall/removal-for-upgrade: the directory has already been
                    // created and configured, so only create it if missing. Resetting an existing
                    // directory's permissions here could strip access (e.g. ddagentuser's) granted
                    // after it was first created, with no rollback action to restore it if the
                    // transaction later fails.
                    SecureDirectory.CreateIfMissing(session, path);
                }

                // Create the logonduration subdirectory; it inherits the DACL above.
                var logonDurationDir = Path.Combine(path, "logonduration");
                if (!Directory.Exists(logonDurationDir))
                {
                    session.Log($"Creating {logonDurationDir}");
                    Directory.CreateDirectory(logonDurationDir);
                }
            }
            catch (SecureDirectoryException e)
            {
                session.LogAndDisplayError(e.Message);
                return ActionResult.Failure;
            }
            catch (Exception e)
            {
                session.Log($"Application directory could not be created/configured: {e}");
                return ActionResult.Failure;
            }
            return ActionResult.Success;
        }

        public static ActionResult DDCreateFolders(Session session)
        {
            return DDCreateFolders(new SessionWrapper(session));
        }
    }
}
