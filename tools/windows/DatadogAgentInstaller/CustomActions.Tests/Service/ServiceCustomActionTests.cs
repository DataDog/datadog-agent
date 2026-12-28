using Datadog.CustomActions;
using Datadog.CustomActions.Interfaces;
using FluentAssertions;
using WixToolset.Dtf.WindowsInstaller;
using Moq;
using System;
using System.Collections.Generic;
using System.ComponentModel;
using System.Diagnostics;
using System.Linq;
using System.ServiceProcess;
using Xunit;

namespace CustomActions.Tests.Service
{
    public class ServiceCustomActionTests : ServiceCustomActionsTestSetup
    {
        public ServiceCustomActionsTestSetup Test { get; } = new();

        [Theory]
        [InlineData(1062, true)]  // ERROR_SERVICE_NOT_ACTIVE: stopped during .NET's dependent stop
        [InlineData(1051, false)] // ERROR_DEPENDENT_SERVICES_RUNNING: a different error
        [InlineData(1060, false)] // ERROR_SERVICE_DOES_NOT_EXIST
        [InlineData(5, false)]    // access denied must not be retried
        public void OnlyRetryAnInactiveServiceStop(int errorCode, bool expected)
        {
            var error = new InvalidOperationException("Cannot stop a dependent service", new Win32Exception(errorCode));
            Assert.Equal(expected, Datadog.CustomActions.Native.ServiceController.IsServiceNotActiveError(error));
        }

        [Fact]
        public void DoNotRetryAnExceptionBasedOnlyOnItsMessage()
        {
            Assert.False(Datadog.CustomActions.Native.ServiceController.IsServiceNotActiveError(
                new InvalidOperationException("The service has not been started")));
        }

        [Fact]
        public void RetryStopAfterDependentBecameInactive()
        {
            var service = new Mock<IWindowsService>();
            service.SetupGet(s => s.ServiceName).Returns(Constants.AgentServiceName);
            service.SetupGet(s => s.Status).Returns(ServiceControllerStatus.Running);
            var attempts = 0;
            service.Setup(s => s.Stop()).Callback(() =>
            {
                if (++attempts == 1)
                {
                    throw new InvalidOperationException("Cannot stop dd-procmgr-service", new Win32Exception(1062));
                }
            });
            var messages = new List<string>();

            Datadog.CustomActions.Native.ServiceController.StopWithInactiveDependentRetry(
                service.Object, TimeSpan.FromMinutes(3), Stopwatch.StartNew(), messages.Add);

            Assert.Equal(2, attempts);
            service.Verify(s => s.Refresh(), Times.Once);
            Assert.Contains(messages, message => message.Contains("retrying"));
        }

        [Fact]
        public void RetryAgainWhenMultipleDependentsBecomeInactive()
        {
            var service = new Mock<IWindowsService>();
            service.SetupGet(s => s.ServiceName).Returns(Constants.AgentServiceName);
            service.SetupGet(s => s.Status).Returns(ServiceControllerStatus.Running);
            var attempts = 0;
            service.Setup(s => s.Stop()).Callback(() =>
            {
                if (++attempts <= 2)
                {
                    throw new InvalidOperationException("Dependent stopped", new Win32Exception(1062));
                }
            });

            Datadog.CustomActions.Native.ServiceController.StopWithInactiveDependentRetry(
                service.Object, TimeSpan.FromMinutes(3), Stopwatch.StartNew(), null);

            Assert.Equal(3, attempts);
            service.Verify(s => s.Refresh(), Times.Exactly(2));
        }

        [Theory]
        [InlineData(ServiceControllerStatus.Stopped)]
        [InlineData(ServiceControllerStatus.StopPending)]
        public void DoNotRetryParentAlreadyStoppingAfterDependentError(ServiceControllerStatus status)
        {
            var service = new Mock<IWindowsService>();
            service.SetupGet(s => s.Status).Returns(status);
            service.Setup(s => s.Stop()).Throws(new InvalidOperationException("dependent stopped", new Win32Exception(1062)));

            Datadog.CustomActions.Native.ServiceController.StopWithInactiveDependentRetry(
                service.Object, TimeSpan.FromMinutes(3), Stopwatch.StartNew(), null);

            service.Verify(s => s.Stop(), Times.Once);
            service.Verify(s => s.Refresh(), Times.Once);
        }

        [Theory]
        [InlineData(1051)]
        [InlineData(5)]
        public void DoNotRetryOtherStopErrors(int code)
        {
            var service = new Mock<IWindowsService>();
            service.Setup(s => s.Stop()).Throws(new InvalidOperationException("cannot stop", new Win32Exception(code)));

            Assert.Throws<InvalidOperationException>(() => Datadog.CustomActions.Native.ServiceController.StopWithInactiveDependentRetry(
                service.Object, TimeSpan.FromMinutes(3), Stopwatch.StartNew(), null));
            service.Verify(s => s.Stop(), Times.Once);
            service.Verify(s => s.Refresh(), Times.Never);
        }

        [Fact]
        public void DoNotRetryInactiveDependentAfterTimeout()
        {
            var service = new Mock<IWindowsService>();
            service.SetupGet(s => s.Status).Returns(ServiceControllerStatus.Running);
            service.Setup(s => s.Stop()).Throws(new InvalidOperationException("dependent stopped", new Win32Exception(1062)));

            Assert.Throws<InvalidOperationException>(() => Datadog.CustomActions.Native.ServiceController.StopWithInactiveDependentRetry(
                service.Object, TimeSpan.Zero, Stopwatch.StartNew(), null));
            service.Verify(s => s.Stop(), Times.Once);
        }

        [Theory]
        [InlineData(null, true)]
        [InlineData(0, false)]
        [InlineData(1, true)]
        [InlineData(2, false)]
        [InlineData(0L, false)]
        [InlineData(1L, true)]
        [InlineData("invalid", true)]
        public void TerminatePolicyMatchesFleetDefaults(object value, bool enabled)
        {
            Assert.Equal(enabled, Datadog.CustomActions.Native.ServiceController.TerminatePolicyEnabled(value));
        }

        [Theory]
        [InlineData(0x10u, 123u, 321u, true)] // dedicated process, including pending states
        [InlineData(0x20u, 123u, 321u, false)] // shared process
        [InlineData(0x01u, 123u, 321u, false)] // kernel driver
        [InlineData(0x10u, 0u, 321u, false)] // no PID to verify
        [InlineData(0x10u, 321u, 321u, false)] // current MSI process
        public void OnlyCaptureDedicatedServiceProcessWithNonzeroPid(uint type, uint pid, uint ownPid, bool expected)
        {
            Assert.Equal(expected, Datadog.CustomActions.Native.ServiceController.CanTerminate(type, pid, ownPid));
        }

        [Fact]
        public void ReturnsTrue_ForWin32Exception1060()
        {
            var ex = new Win32Exception(1060); // ERROR_SERVICE_DOES_NOT_EXIST
            Assert.True(ServiceCustomAction.IsServiceDoesNotExistError(ex));
        }

        [Fact]
        public void ReturnsTrue_ForWrappedWin32Exception1060()
        {
            var inner = new Win32Exception(1060);
            var ex = new Exception("wrapper", inner);
            Assert.True(ServiceCustomAction.IsServiceDoesNotExistError(ex));
        }

        [Fact]
        public void ReturnsTrue_ForInvalidOperationMessage()
        {
            var ex = new InvalidOperationException("The specified service does not exist as an installed service");
            Assert.True(ServiceCustomAction.IsServiceDoesNotExistError(ex));
        }

        [Fact]
        public void ReturnsFalse_ForOtherWin32Exception()
        {
            var ex = new Win32Exception(5); // Access denied
            Assert.False(ServiceCustomAction.IsServiceDoesNotExistError(ex));
        }

        [Fact]
        public void ReturnsFalse_ForUnrelatedException()
        {
            var ex = new InvalidOperationException("Some other message");
            Assert.False(ServiceCustomAction.IsServiceDoesNotExistError(ex));
        }

        [Fact]
        public void ExceptionFilter_Catches1060AndSkipsFallback()
        {
            var handledByFilter = false;
            var handledByFallback = false;

            try
            {
                throw new InvalidOperationException("error message", new Win32Exception(1060));
            }
            catch (Exception ex) when (ServiceCustomAction.IsServiceDoesNotExistError(ex))
            {
                handledByFilter = true;
            }
            catch (Exception)
            {
                handledByFallback = true;
            }

            Assert.True(handledByFilter);
            Assert.False(handledByFallback);
        }

        [Fact]
        public void ExceptionFilter_SkipsForOtherExceptions()
        {
            var handledByFilter = false;
            var handledByFallback = false;

            try
            {
                throw new Win32Exception(5);
            }
            catch (Exception ex) when (ServiceCustomAction.IsServiceDoesNotExistError(ex))
            {
                handledByFilter = true;
            }
            catch (Exception)
            {
                handledByFallback = true;
            }

            Assert.False(handledByFilter);
            Assert.True(handledByFallback);
        }

        /// <summary>
        /// Tests that a late "service does not exist" error is ignored 
        /// </summary>
        /// <remarks>
        /// We had an instance where the Agent service somehow got returned from Enum but then raised a "not found" error
        /// when trying to send the stop signal, see https://datadoghq.atlassian.net/browse/WINA-1776
        /// </remarks>
        [Fact]
        public void StopDDServices_Treats1060AsSuccess()
        {
            var serviceMock = new Mock<IWindowsService>();
            serviceMock.SetupGet(s => s.ServiceName).Returns(Constants.AgentServiceName);
            serviceMock.SetupGet(s => s.DisplayName).Returns("Datadog Agent");
            serviceMock.SetupGet(s => s.Status).Returns(ServiceControllerStatus.Running);
            serviceMock.Setup(s => s.Refresh());

            Test.ServiceController.SetupGet(c => c.Services).Returns(new[] { serviceMock.Object });
            Test.ServiceController
                .Setup(c => c.StopService(Constants.AgentServiceName, It.IsAny<TimeSpan>(), It.IsAny<Action<string>>()))
                .Throws(new InvalidOperationException("error", new Win32Exception(1060)));

            Test.Create()
                .StopDDServices(false)
                .Should()
                .Be(ActionResult.Success);

            Test.ServiceController.Verify(c => c.StopService(Constants.AgentServiceName, It.IsAny<TimeSpan>(), It.IsAny<Action<string>>()), Times.Once);
        }

        [Fact]
        public void StopDDServices_ContinuesOnNon1060WhenContinueOnErrorTrue()
        {
            var serviceMock = new Mock<IWindowsService>();
            serviceMock.SetupGet(s => s.ServiceName).Returns(Constants.AgentServiceName);
            serviceMock.SetupGet(s => s.DisplayName).Returns("Datadog Agent");
            serviceMock.SetupGet(s => s.Status).Returns(ServiceControllerStatus.Running);
            serviceMock.Setup(s => s.Refresh());

            Test.ServiceController.SetupGet(c => c.Services).Returns(new[] { serviceMock.Object });
            Test.ServiceController
                .Setup(c => c.StopService(Constants.AgentServiceName, It.IsAny<TimeSpan>(), It.IsAny<Action<string>>()))
                .Throws(new Exception("boom"));

            Test.Create()
                .StopDDServices(true)
                .Should()
                .Be(ActionResult.Success);

            Test.ServiceController.Verify(c => c.StopService(Constants.AgentServiceName, It.IsAny<TimeSpan>(), It.IsAny<Action<string>>()), Times.Once);
        }

        [Fact]
        public void StopDDServices_FailsOnNon1060WhenContinueOnErrorFalse()
        {
            var serviceMock = new Mock<IWindowsService>();
            serviceMock.SetupGet(s => s.ServiceName).Returns(Constants.AgentServiceName);
            serviceMock.SetupGet(s => s.DisplayName).Returns("Datadog Agent");
            serviceMock.SetupGet(s => s.Status).Returns(ServiceControllerStatus.Running);
            serviceMock.Setup(s => s.Refresh());

            Test.ServiceController.SetupGet(c => c.Services).Returns(new[] { serviceMock.Object });
            Test.ServiceController
                .Setup(c => c.StopService(Constants.AgentServiceName, It.IsAny<TimeSpan>(), It.IsAny<Action<string>>()))
                .Throws(new Exception("boom"));

            Test.Create()
                .StopDDServices(false)
                .Should()
                .Be(ActionResult.Failure);

            Test.ServiceController.Verify(c => c.StopService(Constants.AgentServiceName, It.IsAny<TimeSpan>(), It.IsAny<Action<string>>()), Times.Once);
        }

        /// <summary>
        /// The network and process monitor drivers cannot unload while system-probe holds their
        /// devices open, and system-probe runs as a dd-procmgr-service child, so stopping a driver
        /// before the supervisor waits out the whole stop timeout and fails the uninstall.
        /// </summary>
        [Fact]
        public void StopDDServices_StopsProcmgrBeforeTheDrivers()
        {
            var stopped = new List<string>();
            var services = new[]
            {
                Constants.NpmServiceName,
                Constants.ProcmonServiceName,
                Constants.ProcmgrServiceName,
            };

            Test.ServiceController
                .SetupGet(c => c.Services)
                .Returns(services.Select(name =>
                {
                    var serviceMock = new Mock<IWindowsService>();
                    serviceMock.SetupGet(s => s.ServiceName).Returns(name);
                    serviceMock.SetupGet(s => s.DisplayName).Returns(name);
                    serviceMock.SetupGet(s => s.Status).Returns(ServiceControllerStatus.Running);
                    serviceMock.Setup(s => s.Refresh());
                    return serviceMock.Object;
                }).ToArray());
            Test.ServiceController
                .Setup(c => c.StopService(It.IsAny<string>(), It.IsAny<TimeSpan>(), It.IsAny<Action<string>>()))
                .Callback<string, TimeSpan, Action<string>>((name, _, _) => stopped.Add(name));

            Test.Create()
                .StopDDServices(false)
                .Should()
                .Be(ActionResult.Success);

            stopped.Should().ContainInOrder(
                Constants.ProcmgrServiceName,
                Constants.NpmServiceName,
                Constants.ProcmonServiceName);
        }

        [Fact]
        public void StopDDServices_DoesNotCallStopWhenServiceNotFound()
        {
            Test.ServiceController.SetupGet(c => c.Services).Returns(Array.Empty<IWindowsService>());

            Test.Create()
                .StopDDServices(false)
                .Should()
                .Be(ActionResult.Success);

            Test.ServiceController.Verify(c => c.StopService(It.IsAny<string>(), It.IsAny<TimeSpan>(), It.IsAny<Action<string>>()), Times.Never);
        }
    }
}


