using System;
using System.Linq;
using Datadog.AgentCustomActions;
using FluentAssertions;
using WixSharp;
using WixSetup;
using WixSetup.Datadog_Agent;
using Xunit;

namespace WixSetup.Tests
{
    public class MsiSecretPropertyTests
    {
        [Fact]
        public void CatalogPropertiesHideSecretsAndSecureHandoffsWithoutRows()
        {
            var project = new AgentInstaller().Configure();
            var properties = project.Properties.ToDictionary(property => property.Name);

            foreach (var name in MsiOptionCatalog.Names)
            {
                properties.Should().ContainKey(name);
                var property = properties[name];
                var isHidden = MsiOptionCatalog.Secrets.Contains(name);
                property.AttributesDefinition.Should().Be(isHidden ? "Hidden=yes;Secure=yes" : "Secure=yes");
                // No value means no Property-table row; a default would leak into
                // other deferred actions that reference the property.
                property.Value.Should().BeNullOrEmpty("catalogued options must not author Property-table rows");
            }

            foreach (var ignoredName in new[]
            {
                "DD_AGENT_FLAVOR",
                "DD_FIPS_MODE",
                "DD_AGENT_MAJOR_VERSION",
                "DD_AGENT_MINOR_VERSION",
                "DD_AGENT_DIST_CHANNEL",
                "DD_AGENT_PIPELINE_ID",
                "DD_INSTALLER_FROM_DAEMON",
                "DD_INSTALLER_DEFAULT_PKG_VERSION_DATADOG_AGENT",
                "DD_INSTALLER_DEFAULT_PKG_INSTALL_DATADOG_AGENT",
            })
            {
                MsiOptionCatalog.IgnoredNames.Should().Contain(ignoredName);
                properties[ignoredName].AttributesDefinition.Should().Be("Secure=yes");
            }

            properties.Should().ContainKey("SITE");
            properties["SITE"].AttributesDefinition.Should().Be("Secure=yes");

            properties.Should().ContainKey("dd_msi_options");
            properties["dd_msi_options"].AttributesDefinition.Should().Be("Hidden=yes");
            properties["dd_msi_options"].Value.Should().BeNullOrEmpty("the deferred payload must not have a default");
        }

        [Fact]
        public void EveryRegisteredActionReceivingMsiOptionsHidesItsTarget()
        {
            var customActions = new AgentCustomActions();
            var optionConsumers = typeof(AgentCustomActions).GetProperties()
                .Where(property => typeof(ManagedAction).IsAssignableFrom(property.PropertyType))
                .Select(property => property.GetValue(customActions, null))
                .OfType<ManagedAction>()
                .Where(action => action.UsesProperties != null &&
                    action.UsesProperties.IndexOf("dd_msi_options", StringComparison.OrdinalIgnoreCase) >= 0)
                .ToArray();

            optionConsumers.Should().NotBeEmpty();
            foreach (var action in optionConsumers)
            {
                action.Attributes.Should().ContainKey("HideTarget")
                    .WhoseValue.Should().Be("yes");
            }

            customActions.MarshalMsiOptions.Execute.Should().Be(Execute.immediate);
            customActions.InstallOciPackages.Execute.Should().Be(Execute.deferred);
            customActions.InstallOciPackages.UsesProperties.Should().Contain("MSI_OPTIONS=[dd_msi_options]");
            customActions.RunPreRemoveHook.Execute.Should().Be(Execute.deferred);
            customActions.RunPreRemoveHook.UsesProperties.Should().Contain("MSI_OPTIONS=[dd_msi_options]");
            customActions.RunPostInstallHook.Execute.Should().Be(Execute.deferred);
            customActions.RunPostInstallHook.UsesProperties.Should().Contain("MSI_OPTIONS=[dd_msi_options]");
        }

        [Fact]
        public void RegisteringAnUnhiddenMsiOptionsConsumerFails()
        {
            var customActions = new AgentCustomActions();
            // Plant a second CustomActionData handoff without HideTarget to exercise the guard.
            customActions.MarshalMsiOptions.UsesProperties = "MSI_OPTIONS=[dd_msi_options]";

            Assert.Throws<InvalidOperationException>(() =>
                new ManagedProject("test MSI options guard").SetCustomActions(customActions));
        }
    }
}
