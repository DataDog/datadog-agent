using System;
using System.Collections.Generic;
using System.Linq;

namespace Datadog.CustomActions
{
    /// <summary>
    /// Maps the legacy MSI configuration properties to the DD_* options handed to
    /// datadog-installer setup and the installer hooks.
    /// </summary>
    /// <remarks>
    /// A legacy property only fills its DD_* option when every direct name for that option is empty,
    /// so an explicit DD_* property always takes precedence. APIKEY and SITE are also normalized early
    /// in ConfigFilesCustomActions.DetectConfig so the GUI dialogs can bind directly to DD_API_KEY
    /// and DD_SITE.
    /// </remarks>
    public static class LegacyMsiOptions
    {
        private class Mapping
        {
            public string Legacy { get; }
            public string Option { get; }
            // Other direct names setup reads for the same setting; any of them blocks the legacy value.
            public string[] Aliases { get; }

            // The old MSI copied the value verbatim into datadog.yaml, which the Agent reads as YAML 1.1,
            // so yes/no/on/off were valid booleans. Setup parses booleans strictly; normalize them.
            public bool IsBoolean { get; }

            public Mapping(string legacy, string option, bool isBoolean = false, params string[] aliases)
            {
                Legacy = legacy;
                Option = option;
                IsBoolean = isBoolean;
                Aliases = aliases;
            }
        }

        private static readonly Mapping[] Mappings =
        {
            new Mapping("APIKEY", "DD_API_KEY"),
            new Mapping("SITE", "DD_SITE"),
            new Mapping("HOSTNAME", "DD_HOSTNAME"),
            new Mapping("TAGS", "DD_TAGS", false, "DD_HOST_TAGS"),
            new Mapping("LOGS_ENABLED", "DD_LOGS_ENABLED", true),
            new Mapping("PROCESS_ENABLED", "DD_PROCESS_CONFIG_PROCESS_COLLECTION_ENABLED", true,
                "DD_PROCESS_AGENT_PROCESS_COLLECTION_ENABLED"),
            new Mapping("PROCESS_DISCOVERY_ENABLED", "DD_PROCESS_CONFIG_PROCESS_DISCOVERY_ENABLED", true,
                "DD_PROCESS_AGENT_PROCESS_DISCOVERY_ENABLED"),
            new Mapping("APM_ENABLED", "DD_APM_ENABLED", true),
            new Mapping("TRACE_DD_URL", "DD_APM_DD_URL"),
            new Mapping("LOGS_DD_URL", "DD_LOGS_CONFIG_LOGS_DD_URL"),
            new Mapping("PROCESS_DD_URL", "DD_PROCESS_CONFIG_PROCESS_DD_URL"),
            new Mapping("CMD_PORT", "DD_CMD_PORT"),
            new Mapping("HOSTNAME_FQDN_ENABLED", "DD_HOSTNAME_FQDN", true),
            new Mapping("EC2_USE_WINDOWS_PREFIX_DETECTION", "DD_EC2_USE_WINDOWS_PREFIX_DETECTION", true),
        };

        /// <summary>
        /// Names of the legacy properties read by <see cref="Apply"/>.
        /// </summary>
        public static readonly string[] PropertyNames = Mappings.Select(m => m.Legacy)
            .Concat(new[] { "PROXY_HOST", "PROXY_PORT", "PROXY_USER", "PROXY_PASSWORD" })
            .ToArray();

        /// <summary>
        /// Legacy properties that hold secrets and must be hidden in MSI logs.
        /// </summary>
        public static readonly ISet<string> SecretPropertyNames = new HashSet<string> { "APIKEY", "PROXY_PASSWORD" };

        /// <summary>
        /// Adds DD_* options derived from legacy properties to <paramref name="options"/>.
        /// </summary>
        /// <param name="property">Reads an MSI property; returns null or empty when unset.</param>
        /// <param name="options">Option values read so far, keyed by DD_* name.</param>
        /// <exception cref="ArgumentException">PROXY_PORT is not a valid port.</exception>
        public static void Apply(Func<string, string> property, IDictionary<string, string> options)
        {
            foreach (var mapping in Mappings)
            {
                var value = property(mapping.Legacy);
                if (string.IsNullOrEmpty(value))
                {
                    continue;
                }
                if (IsSet(options, mapping.Option) || mapping.Aliases.Any(a => IsSet(options, a)))
                {
                    continue;
                }
                options[mapping.Option] = mapping.IsBoolean ? NormalizeBoolean(value) : value;
            }

            var proxyUrl = BuildProxyUrl(
                property("PROXY_HOST"), property("PROXY_PORT"), property("PROXY_USER"), property("PROXY_PASSWORD"));
            if (proxyUrl == null)
            {
                return;
            }
            // The legacy proxy applies to both protocols; a direct value replaces only its own side.
            foreach (var option in new[] { "DD_PROXY_HTTP", "DD_PROXY_HTTPS" })
            {
                if (!IsSet(options, option))
                {
                    options[option] = proxyUrl;
                }
            }
        }

        /// <summary>
        /// Builds the proxy URL from the legacy proxy properties, matching the MSI's historical behavior:
        /// no host means no proxy; a bare host defaults to http and port 80; the password is only used
        /// with a user.
        /// </summary>
        /// <returns>The proxy URL, or null if <paramref name="host"/> is empty.</returns>
        /// <exception cref="ArgumentException"><paramref name="host"/> or <paramref name="port"/> is invalid.</exception>
        public static string BuildProxyUrl(string host, string port, string user, string password)
        {
            if (string.IsNullOrEmpty(host))
            {
                return null;
            }

            UriBuilder uri;
            try
            {
                uri = new UriBuilder(host);
            }
            catch (UriFormatException)
            {
                // The value is not included: a malformed host may contain credentials.
                throw new ArgumentException("Invalid PROXY_HOST");
            }
            if (!string.IsNullOrEmpty(user))
            {
                uri.UserName = user;
                if (!string.IsNullOrEmpty(password))
                {
                    uri.Password = password;
                }
            }
            if (!string.IsNullOrEmpty(port))
            {
                if (!int.TryParse(port, out var portNumber))
                {
                    throw new ArgumentException("Invalid PROXY_PORT");
                }
                uri.Port = portNumber;
            }
            return uri.ToString();
        }

        /// <summary>
        /// Maps the YAML 1.1 boolean spellings the old MSI accepted to true/false.
        /// Other values are passed through for setup to validate.
        /// </summary>
        public static string NormalizeBoolean(string value)
        {
            switch (value.Trim().ToLowerInvariant())
            {
                case "yes":
                case "y":
                case "on":
                    return "true";
                case "no":
                case "n":
                case "off":
                    return "false";
                default:
                    return value;
            }
        }

        private static bool IsSet(IDictionary<string, string> options, string name)
        {
            return options.TryGetValue(name, out var value) && !string.IsNullOrEmpty(value);
        }
    }
}
