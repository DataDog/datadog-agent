using System;
using System.Linq;
using WixSetup.Datadog_Agent;
using WixSharp;

namespace WixSetup
{
    public static class AgentCustomActionsProjectExtensions
    {
        /// <summary>
        /// Helper method that will list all the properties deriving from <see cref="ManagedAction"/>
        /// in <see cref="AgentCustomActions"/> and add them to the <see cref="Project"/>.
        /// That way, no action is omitted by accident.
        /// </summary>
        /// <param name="project">The project to add the custom actions to.</param>
        /// <param name="agentCustomActions">The instance of the Agent custom action to inject.</param>
        /// <returns>The project, for chaining.</returns>
        public static Project SetCustomActions(this Project project, AgentCustomActions agentCustomActions)
        {
            var actions = agentCustomActions.GetType()
                .GetProperties()
                .Where(p => typeof(ManagedAction).IsAssignableFrom(p.PropertyType))
                .Select(p => p.GetValue(agentCustomActions, null))
                .OfType<ManagedAction>()
                .ToArray();

            foreach (var action in actions)
            {
                if (action.UsesProperties == null ||
                    action.UsesProperties.IndexOf("dd_msi_options", StringComparison.OrdinalIgnoreCase) < 0)
                {
                    continue;
                }

                if (action.Attributes == null ||
                    !action.Attributes.TryGetValue("HideTarget", out var hideTarget) ||
                    !string.Equals(hideTarget, "yes", StringComparison.OrdinalIgnoreCase))
                {
                    throw new InvalidOperationException(
                        "Any custom action whose CustomActionData references dd_msi_options must set HideTarget=yes.");
                }
            }

            project.Actions = project.Actions.Combine(actions.Cast<WixSharp.Action>().ToArray());
            return project;
        }
    }
}
