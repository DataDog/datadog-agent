using System;
using System.ComponentModel;
using System.Reflection;
using System.Security.Principal;
using CustomActions.Tests.Helpers;
using FluentAssertions;
using Moq;

namespace CustomActions.Tests.ConfigureUserCustomActions
{
    public class ConfigureUserGroupsTests
    {
        public ConfigureUserCustomActionsTestSetup Test { get; } = new();

        private void VerifyAllGroupWrites(Times times)
        {
            Test.NativeMethods.Verify(
                n => n.AddToGroup(
                    It.IsAny<SecurityIdentifier>(),
                    WellKnownSidType.BuiltinPerformanceMonitoringUsersSid),
                times);
            Test.NativeMethods.Verify(
                n => n.AddToGroup(
                    It.IsAny<SecurityIdentifier>(),
                    WellKnownSidType.BuiltinPerformanceLoggingUsersSid),
                times);
            Test.NativeMethods.Verify(
                n => n.AddToGroup(
                    It.IsAny<SecurityIdentifier>(),
                    It.Is<SecurityIdentifier>(sid => sid.Value == "S-1-5-32-573")),
                times);
        }

        [ElevatedFact]
        public void LocalSystemOnDomainControllerSkipsAllGroupWrites()
        {
            Test.NativeMethods.Setup(n => n.IsDomainController()).Returns(true);
            Test.NativeMethods.Setup(n => n.IsReadOnlyDomainController()).Returns(false);
            Test.NativeMethods
                .Setup(n => n.AddToGroup(It.IsAny<SecurityIdentifier>(), It.IsAny<WellKnownSidType>()))
                .Throws(new Win32Exception(8203));
            var customActions = Test.Create();
            typeof(Datadog.CustomActions.ConfigureUserCustomActions)
                .GetField("_ddAgentUserSID", BindingFlags.NonPublic | BindingFlags.Instance)
                .SetValue(customActions, new SecurityIdentifier(WellKnownSidType.LocalSystemSid, null));

            customActions.ConfigureUserGroups();

            VerifyAllGroupWrites(Times.Never());
        }

        [ElevatedFact]
        public void ReadOnlyDomainControllerSkipsAllGroupWrites()
        {
            Test.NativeMethods.Setup(n => n.IsDomainController()).Returns(true);
            Test.NativeMethods.Setup(n => n.IsReadOnlyDomainController()).Returns(true);

            Test.Create().ConfigureUserGroups();

            VerifyAllGroupWrites(Times.Never());
        }

        [ElevatedFact]
        public void WritableDomainControllerPerformsAllGroupWrites()
        {
            Test.NativeMethods.Setup(n => n.IsDomainController()).Returns(true);
            Test.NativeMethods.Setup(n => n.IsReadOnlyDomainController()).Returns(false);

            Test.Create().ConfigureUserGroups();

            VerifyAllGroupWrites(Times.Once());
        }

        [ElevatedFact]
        public void NonDomainControllerPerformsAllGroupWritesWithoutMetadataLookup()
        {
            Test.NativeMethods.Setup(n => n.IsDomainController()).Returns(false);

            Test.Create().ConfigureUserGroups();

            VerifyAllGroupWrites(Times.Once());
            Test.NativeMethods.Verify(n => n.IsReadOnlyDomainController(), Times.Never());
        }

        [ElevatedFact]
        public void MetadataFailureStillPerformsAllGroupWrites()
        {
            Test.NativeMethods.Setup(n => n.IsDomainController()).Returns(true);
            Test.NativeMethods.Setup(n => n.IsReadOnlyDomainController()).Throws(new InvalidOperationException("metadata unavailable"));

            Test.Create().ConfigureUserGroups();

            VerifyAllGroupWrites(Times.Once());
        }

        [ElevatedFact]
        public void UnsupportedWriteAfterMetadataFailureSkipsRemainingGroups()
        {
            Test.NativeMethods.Setup(n => n.IsDomainController()).Returns(true);
            Test.NativeMethods.Setup(n => n.IsReadOnlyDomainController()).Throws(new InvalidOperationException("metadata unavailable"));
            Test.NativeMethods
                .Setup(n => n.AddToGroup(
                    It.IsAny<SecurityIdentifier>(),
                    WellKnownSidType.BuiltinPerformanceLoggingUsersSid))
                .Throws(new Win32Exception(50));

            Test.Create().ConfigureUserGroups();

            Test.NativeMethods.Verify(
                n => n.AddToGroup(
                    It.IsAny<SecurityIdentifier>(),
                    WellKnownSidType.BuiltinPerformanceMonitoringUsersSid),
                Times.Once());
            Test.NativeMethods.Verify(
                n => n.AddToGroup(
                    It.IsAny<SecurityIdentifier>(),
                    WellKnownSidType.BuiltinPerformanceLoggingUsersSid),
                Times.Once());
            Test.NativeMethods.Verify(
                n => n.AddToGroup(
                    It.IsAny<SecurityIdentifier>(),
                    It.Is<SecurityIdentifier>(sid => sid.Value == "S-1-5-32-573")),
                Times.Never());
        }

        [ElevatedFact]
        public void NonUnsupportedWriteAfterMetadataFailurePropagates()
        {
            Test.NativeMethods.Setup(n => n.IsDomainController()).Returns(true);
            Test.NativeMethods.Setup(n => n.IsReadOnlyDomainController()).Throws(new InvalidOperationException("metadata unavailable"));
            Test.NativeMethods
                .Setup(n => n.AddToGroup(
                    It.IsAny<SecurityIdentifier>(),
                    WellKnownSidType.BuiltinPerformanceMonitoringUsersSid))
                .Throws(new Win32Exception(5));

            Action act = () => Test.Create().ConfigureUserGroups();

            act.Should().Throw<Win32Exception>().Which.NativeErrorCode.Should().Be(5);
        }

        [ElevatedFact]
        public void UnsupportedWriteFromKnownWritableControllerPropagates()
        {
            Test.NativeMethods.Setup(n => n.IsDomainController()).Returns(true);
            Test.NativeMethods.Setup(n => n.IsReadOnlyDomainController()).Returns(false);
            Test.NativeMethods
                .Setup(n => n.AddToGroup(
                    It.IsAny<SecurityIdentifier>(),
                    WellKnownSidType.BuiltinPerformanceMonitoringUsersSid))
                .Throws(new Win32Exception(50));

            Action act = () => Test.Create().ConfigureUserGroups();

            act.Should().Throw<Win32Exception>().Which.NativeErrorCode.Should().Be(50);
        }

        [ElevatedFact]
        public void DomainControllerCheckFailureRetainsNonDomainControllerBehavior()
        {
            Test.NativeMethods.Setup(n => n.IsDomainController()).Throws(new InvalidOperationException("role unavailable"));

            Test.Create().ConfigureUserGroups();

            Test.NativeMethods.Verify(n => n.IsReadOnlyDomainController(), Times.Never());
            VerifyAllGroupWrites(Times.Once());
        }

        [ElevatedFact]
        public void UnsupportedWriteAfterDomainControllerCheckFailurePropagates()
        {
            Test.NativeMethods.Setup(n => n.IsDomainController()).Throws(new InvalidOperationException("role unavailable"));
            Test.NativeMethods
                .Setup(n => n.AddToGroup(
                    It.IsAny<SecurityIdentifier>(),
                    WellKnownSidType.BuiltinPerformanceMonitoringUsersSid))
                .Throws(new Win32Exception(50));

            Action act = () => Test.Create().ConfigureUserGroups();

            act.Should().Throw<Win32Exception>().Which.NativeErrorCode.Should().Be(50);
            Test.NativeMethods.Verify(n => n.IsReadOnlyDomainController(), Times.Never());
        }
    }
}
