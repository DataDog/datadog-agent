using System;
using System.Security.Principal;
using AutoFixture.Xunit2;
using Datadog.CustomActions.Native;
using FluentAssertions;
using WixToolset.Dtf.WindowsInstaller;
using Moq;
using Xunit;

namespace CustomActions.Tests.ProcessUserCustomActions
{
    public class UserCustomActionsTests
    {
        public ProcessUserCustomActionsTestSetup Test { get; } = new();

        /// <summary>
        /// Base case, installing with default credentials
        /// on a workstation (NOT domain controller).
        /// </summary>
        [Theory]
        [AutoData]
        public void ProcessDdAgentUserCredentials_With_Default_Credentials()
        {
            Test.Create()
                .ProcessDdAgentUserCredentials()
                .Should()
                .Be(ActionResult.Success);

            Test.Properties.Should()
                .Contain("DDAGENTUSER_FOUND", "false").And
                .Contain(kvp => kvp.Key == "DDAGENTUSER_SID" && string.IsNullOrEmpty(kvp.Value)).And
                .Contain("DDAGENTUSER_PROCESSED_NAME", "ddagentuser").And
                .Contain("DDAGENTUSER_PROCESSED_DOMAIN", Environment.MachineName).And
                .Contain("DDAGENTUSER_PROCESSED_FQ_NAME", $"{Environment.MachineName}\\ddagentuser").And
                .Contain("DDAGENTUSER_RESET_PASSWORD", "yes").And
                .Contain(kvp => kvp.Key == "DDAGENTUSER_PROCESSED_PASSWORD" && !string.IsNullOrEmpty(kvp.Value));
        }

        [Theory]
        [AutoData]
        public void ProcessDdAgentUserCredentials_With_Dot_Credentials()
        {
            Test.Session
                .Setup(session => session["DDAGENTUSER_NAME"]).Returns(".\\ddagentuser");

            Test.Create()
                .ProcessDdAgentUserCredentials()
                .Should()
                .Be(ActionResult.Success);

            Test.Properties.Should()
                .Contain("DDAGENTUSER_FOUND", "false").And
                .Contain(kvp => kvp.Key == "DDAGENTUSER_SID" && string.IsNullOrEmpty(kvp.Value)).And
                .Contain("DDAGENTUSER_PROCESSED_NAME", "ddagentuser").And
                .Contain("DDAGENTUSER_PROCESSED_DOMAIN", Environment.MachineName).And
                .Contain("DDAGENTUSER_PROCESSED_FQ_NAME", $"{Environment.MachineName}\\ddagentuser").And
                .Contain("DDAGENTUSER_RESET_PASSWORD", "yes").And
                .Contain(kvp => kvp.Key == "DDAGENTUSER_PROCESSED_PASSWORD" && !string.IsNullOrEmpty(kvp.Value));
        }

        [Theory]
        [AutoData]
        public void ProcessDdAgentUserCredentials_With_Non_User_Account(string userDomain, string userName)
        {
            Test.WithLocalUser(userDomain, userName, SID_NAME_USE.SidTypeDomain);

            Test.Session
                .Setup(session => session["DDAGENTUSER_NAME"]).Returns($"{userDomain}\\{userName}");

            Test.Create()
                .ProcessDdAgentUserCredentials()
                .Should()
                .Be(ActionResult.Failure);

            Test.Properties
                .Should()
                .BeEmpty();
        }

        /// <summary>
        /// Test when the user tries to use "LocalSystem"
        /// </summary>
        [Theory]
        [AutoData]
        public void ProcessDdAgentUserCredentials_With_Local_System()
        {
            Test.Session
                .Setup(session => session["DDAGENTUSER_NAME"]).Returns("LocalSystem");

            Test.Create()
                .ProcessDdAgentUserCredentials()
                .Should()
                .Be(ActionResult.Success);

            Test.Properties.Should()
                .Contain("DDAGENTUSER_FOUND", "true").And
                .Contain("DDAGENTUSER_IS_SERVICE_ACCOUNT", "true").And
                .Contain("DDAGENTUSER_SID", new SecurityIdentifier(WellKnownSidType.LocalSystemSid, null).Value).And
                .Contain("DDAGENTUSER_PROCESSED_NAME", "SYSTEM").And
                .Contain("DDAGENTUSER_PROCESSED_DOMAIN", "NT AUTHORITY").And
                .Contain("DDAGENTUSER_PROCESSED_FQ_NAME", "NT AUTHORITY\\SYSTEM").And
                .Contain(kvp => kvp.Key == "DDAGENTUSER_RESET_PASSWORD" && string.IsNullOrEmpty(kvp.Value)).And
                .Contain(kvp => kvp.Key == "DDAGENTUSER_PROCESSED_PASSWORD" && string.IsNullOrEmpty(kvp.Value));
        }

        [Theory]
        [AutoData]
        public void ProcessDdAgentUserCredentials_With_Failing_IsDomainAccount(string userDomain, string userName)
        {
            Test.WithLocalUser(userDomain, userName)
                .NativeMethods.Setup(n => n.IsDomainAccount(It.IsAny<SecurityIdentifier>())).Throws<Exception>();

            Test.Session
                .Setup(session => session["DDAGENTUSER_NAME"]).Returns($"{userDomain}\\{userName}");

            Test.Create()
                .ProcessDdAgentUserCredentials()
                .Should()
                .Be(ActionResult.Failure);

            Test.Properties.Should()
                .Contain("DDAGENTUSER_FOUND", "true");
        }

        [Theory]
        [AutoData]
        public void ProcessDdAgentUserCredentials_With_Agent_User_Equal_Current_User(string userDomain, string userName)
        {
            var userSID = new SecurityIdentifier("S-1-0-5");
            Test.WithLocalUser(userDomain, userName, SID_NAME_USE.SidTypeUser, userSID)
                .WithCurrentUser(userName, userSID);

            Test.Session
                .Setup(session => session["DDAGENTUSER_NAME"]).Returns($"{userDomain}\\{userName}");

            Test.Create()
                .ProcessDdAgentUserCredentials()
                .Should()
                .Be(ActionResult.Failure);

            Test.Properties.Should()
                .Contain("DDAGENTUSER_FOUND", "true").And
                .Contain("DDAGENTUSER_SID", userSID.ToString());
        }

        [Theory]
        [AutoData]
        public void ProcessDdAgentUserCredentials_With_Local_System_And_Current_User_Local_System()
        {
            Test.Session
                .Setup(session => session["DDAGENTUSER_NAME"]).Returns("LocalSystem");

            Test.WithCurrentUser("SYSTEM", new SecurityIdentifier(WellKnownSidType.LocalSystemSid, null));

            Test.Create()
                .ProcessDdAgentUserCredentials()
                .Should()
                .Be(ActionResult.Success);

            Test.Properties.Should()
                .Contain("DDAGENTUSER_FOUND", "true").And
                .Contain("DDAGENTUSER_SID", new SecurityIdentifier(WellKnownSidType.LocalSystemSid, null).Value).And
                .Contain("DDAGENTUSER_PROCESSED_NAME", "SYSTEM").And
                .Contain("DDAGENTUSER_PROCESSED_DOMAIN", "NT AUTHORITY").And
                .Contain("DDAGENTUSER_PROCESSED_FQ_NAME", "NT AUTHORITY\\SYSTEM").And
                .Contain(kvp => kvp.Key == "DDAGENTUSER_RESET_PASSWORD" && string.IsNullOrEmpty(kvp.Value)).And
                .Contain(kvp => kvp.Key == "DDAGENTUSER_PROCESSED_PASSWORD" && string.IsNullOrEmpty(kvp.Value));
        }

        [Fact]
        public void ProcessDdAgentUserCredentials_Catch_Semicolon_In_Password()
        {
            Test.Session
                .Setup(session => session["DDAGENTUSER_NAME"]).Returns("ddagentuser");
            Test.Session
                .Setup(session => session["DDAGENTUSER_PASSWORD"]).Returns("password;123");

            Test.Create()
                .ProcessDdAgentUserCredentials()
                .Should()
                .Be(ActionResult.Failure);
        }

        private void WithNameFromRegistry(string name)
        {
            Test.Session
                .Setup(session => session["DDAGENTUSER_NAME"]).Returns(name);
            Test.Session
                .Setup(session => session[Datadog.CustomActions.ProcessUserCustomActions.AgentUserNameFromRegistryProperty]).Returns(name);
        }

        /// <summary>
        /// Upgrade where the account name stored in the registry is not the account the service runs as.
        /// </summary>
        [Fact]
        public void ProcessDdAgentUserCredentials_Fails_When_Stored_User_Is_Not_Service_User()
        {
            Test.WithLocalUser(Environment.MachineName, "ddagentuser")
                .WithLocalUser(Environment.MachineName, "otheruser")
                .WithDatadogAgentService(".\\ddagentuser");
            WithNameFromRegistry($"{Environment.MachineName}\\otheruser");

            Test.Create()
                .ProcessDdAgentUserCredentials()
                .Should()
                .Be(ActionResult.Failure);

            Test.Properties.Should()
                .NotContainKey("DDAGENTUSER_RESET_PASSWORD").And
                .NotContainKey("DDAGENTUSER_PROCESSED_FQ_NAME").And
                .NotContainKey("DDAGENTUSER_PROCESSED_PASSWORD");
        }

        [Fact]
        public void ProcessDdAgentUserCredentials_Fails_When_Stored_User_Is_Not_LocalSystem_Service_User()
        {
            Test.WithLocalUser(Environment.MachineName, "otheruser")
                .WithDatadogAgentService("LocalSystem");
            WithNameFromRegistry($"{Environment.MachineName}\\otheruser");

            Test.Create()
                .ProcessDdAgentUserCredentials()
                .Should()
                .Be(ActionResult.Failure);

            Test.Properties.Should()
                .NotContainKey("DDAGENTUSER_RESET_PASSWORD").And
                .NotContainKey("DDAGENTUSER_PROCESSED_FQ_NAME");
        }

        [Fact]
        public void ProcessDdAgentUserCredentials_Fails_When_Stored_User_Does_Not_Exist_And_Service_User_Does()
        {
            Test.WithLocalUser(Environment.MachineName, "ddagentuser")
                .WithDatadogAgentService(".\\ddagentuser");
            WithNameFromRegistry($"{Environment.MachineName}\\otheruser");

            Test.Create()
                .ProcessDdAgentUserCredentials()
                .Should()
                .Be(ActionResult.Failure);

            Test.Properties.Should()
                .Contain("DDAGENTUSER_FOUND", "false").And
                .NotContainKey("DDAGENTUSER_RESET_PASSWORD").And
                .NotContainKey("DDAGENTUSER_PROCESSED_FQ_NAME");
        }

        [Fact]
        public void ProcessDdAgentUserCredentials_Fails_When_Stored_And_Service_Users_Do_Not_Exist_And_Differ()
        {
            Test.WithDatadogAgentService(".\\ddagentuser");
            WithNameFromRegistry($"{Environment.MachineName}\\otheruser");

            Test.Create()
                .ProcessDdAgentUserCredentials()
                .Should()
                .Be(ActionResult.Failure);

            Test.Properties.Should()
                .NotContainKey("DDAGENTUSER_PROCESSED_FQ_NAME");
        }

        [Fact]
        public void ProcessDdAgentUserCredentials_Upgrade_Recreates_Deleted_Service_User()
        {
            Test.WithDatadogAgentService(".\\ddagentuser");
            WithNameFromRegistry($"{Environment.MachineName}\\ddagentuser");

            Test.Create()
                .ProcessDdAgentUserCredentials()
                .Should()
                .Be(ActionResult.Success);

            Test.Properties.Should()
                .Contain("DDAGENTUSER_FOUND", "false").And
                .Contain("DDAGENTUSER_PROCESSED_FQ_NAME", $"{Environment.MachineName}\\ddagentuser").And
                .Contain("DDAGENTUSER_RESET_PASSWORD", "yes");
        }

        [Fact]
        public void ProcessDdAgentUserCredentials_Upgrade_With_Stored_LocalService_Matching_Service_User()
        {
            var localServiceSid = new SecurityIdentifier(WellKnownSidType.LocalServiceSid, null);
            Test.WithLocalUser("NT AUTHORITY", "LOCAL SERVICE", SID_NAME_USE.SidTypeWellKnownGroup, localServiceSid)
                .WithDatadogAgentService("NT AUTHORITY\\LocalService")
                .NativeMethods.Setup(n => n.IsServiceAccount(localServiceSid)).Returns(true);
            WithNameFromRegistry("NT AUTHORITY\\LOCAL SERVICE");

            Test.Create()
                .ProcessDdAgentUserCredentials()
                .Should()
                .Be(ActionResult.Success);

            Test.Properties.Should()
                .Contain("DDAGENTUSER_PROCESSED_FQ_NAME", "NT AUTHORITY\\LOCAL SERVICE").And
                .Contain(kvp => kvp.Key == "DDAGENTUSER_RESET_PASSWORD" && string.IsNullOrEmpty(kvp.Value));
        }

        [Fact]
        public void ProcessDdAgentUserCredentials_Upgrade_With_Stored_User_Matching_Service_User()
        {
            Test.WithLocalUser(Environment.MachineName, "ddagentuser")
                .WithDatadogAgentService(".\\ddagentuser");
            WithNameFromRegistry($"{Environment.MachineName}\\ddagentuser");

            Test.Create()
                .ProcessDdAgentUserCredentials()
                .Should()
                .Be(ActionResult.Success);

            Test.Properties.Should()
                .Contain("DDAGENTUSER_FOUND", "true").And
                .Contain("DDAGENTUSER_PROCESSED_FQ_NAME", $"{Environment.MachineName}\\ddagentuser").And
                .Contain("DDAGENTUSER_RESET_PASSWORD", "yes");
        }

        [Fact]
        public void ProcessDdAgentUserCredentials_Upgrade_With_Stored_LocalSystem_Matching_Service_User()
        {
            Test.WithDatadogAgentService("LocalSystem");
            WithNameFromRegistry("NT AUTHORITY\\SYSTEM");

            Test.Create()
                .ProcessDdAgentUserCredentials()
                .Should()
                .Be(ActionResult.Success);

            Test.Properties.Should()
                .Contain("DDAGENTUSER_PROCESSED_FQ_NAME", "NT AUTHORITY\\SYSTEM").And
                .Contain(kvp => kvp.Key == "DDAGENTUSER_RESET_PASSWORD" && string.IsNullOrEmpty(kvp.Value));
        }

        /// <summary>
        /// An account provided on the command line or in the dialog may differ from the service account.
        /// </summary>
        [Fact]
        public void ProcessDdAgentUserCredentials_Upgrade_With_Provided_User_Different_From_Service_User()
        {
            Test.WithLocalUser(Environment.MachineName, "ddagentuser")
                .WithLocalUser(Environment.MachineName, "otheruser")
                .WithDatadogAgentService(".\\ddagentuser");
            Test.Session
                .Setup(session => session["DDAGENTUSER_NAME"]).Returns($"{Environment.MachineName}\\otheruser");
            Test.Session
                .Setup(session => session[Datadog.CustomActions.ProcessUserCustomActions.AgentUserNameFromRegistryProperty]).Returns($"{Environment.MachineName}\\ddagentuser");

            Test.Create()
                .ProcessDdAgentUserCredentials()
                .Should()
                .Be(ActionResult.Success);

            Test.Properties.Should()
                .Contain("DDAGENTUSER_PROCESSED_FQ_NAME", $"{Environment.MachineName}\\otheruser").And
                .Contain("DDAGENTUSER_RESET_PASSWORD", "yes");
        }

        [Fact]
        public void ProcessDdAgentUserCredentials_Handles_Lanmanserver_Not_Availabile()
        {
            // IsDomainController throws an exception if the Lanmanserver service is not available
            Test.NativeMethods
                .Setup(n => n.IsDomainController()).Throws<Exception>();

            Test.Create()
                .ProcessDdAgentUserCredentials()
                .Should()
                .Be(ActionResult.Success);
        }
    }
}
