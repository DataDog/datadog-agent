using System.Collections.Generic;
using System.Reflection;
using System.Text.RegularExpressions;
using FluentAssertions;
using WixSharp;
using WixSetup.Datadog_Agent;
using Xunit;

namespace WixSetup.Tests
{
    public class SensitiveCustomActionDataTests
    {
        [Fact]
        public void ActionsPassingSecretsHideTheirCustomActionData()
        {
            var actions = new AgentCustomActions();
            var secretReference = new Regex(@"\[(APIKEY|DD_APP_KEY|[A-Z_]*PASSWORD[A-Z_]*|DD_INSTALLER_REGISTRY_AUTH|dd_msi_options)\]");
            var checkedActions = new List<string>();

            foreach (var property in typeof(AgentCustomActions).GetProperties(BindingFlags.Public | BindingFlags.Instance))
            {
                if (!typeof(ManagedAction).IsAssignableFrom(property.PropertyType))
                {
                    continue;
                }

                var action = (ManagedAction)property.GetValue(actions);
                if (!secretReference.IsMatch(action.UsesProperties ?? string.Empty))
                {
                    continue;
                }

                checkedActions.Add(property.Name);
                action.Attributes.Should().Contain("HideTarget", "yes",
                    "{0} passes secrets in CustomActionData", property.Name);
            }

            checkedActions.Should().Contain(new[]
            {
                nameof(AgentCustomActions.InstallOciPackages),
                nameof(AgentCustomActions.RollbackOciPackages),
                nameof(AgentCustomActions.PurgeOciPackages),
                nameof(AgentCustomActions.WriteConfig),
                nameof(AgentCustomActions.ConfigureServices)
            });
        }
    }
}
