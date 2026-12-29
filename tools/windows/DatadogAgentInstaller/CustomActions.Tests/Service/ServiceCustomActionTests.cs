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
        [InlineData(1051, true)]  // ERROR_DEPENDENT_SERVICES_RUNNING
        [InlineData(1060, true)]  // ERROR_SERVICE_DOES_NOT_EXIST
        [InlineData(1061, true)]  // ERROR_SERVICE_CANNOT_ACCEPT_CTRL
        [InlineData(1062, true)]  // ERROR_SERVICE_NOT_ACTIVE
        [InlineData(109, false)]  // ERROR_BROKEN_PIPE
        [InlineData(5, false)]    // access denied
        public void OnlyRetryDependencyStateErrors(int errorCode, bool expected)
        {
            var error = new InvalidOperationException("Cannot stop a dependent service", new Win32Exception(errorCode));
            Assert.Equal(expected, Datadog.CustomActions.Native.ServiceController.IsRetryableServiceStopError(error));
        }

        [Fact]
        public void DoNotRetryAnExceptionBasedOnlyOnItsMessage()
        {
            Assert.False(Datadog.CustomActions.Native.ServiceController.IsRetryableServiceStopError(
                new InvalidOperationException("The service has not been started")));
        }

        [Theory]
        [InlineData(1051)]
        [InlineData(1060)]
        [InlineData(1061)]
        [InlineData(1062)]
        public void RetryStopAfterDependencyStateChanges(int errorCode)
        {
            var service = new Mock<IWindowsService>();
            service.SetupGet(s => s.ServiceName).Returns(Constants.AgentServiceName);
            service.SetupGet(s => s.Status).Returns(ServiceControllerStatus.Running);
            var attempts = 0;
            service.Setup(s => s.Stop()).Callback(() =>
            {
                if (++attempts == 1)
                {
                    throw new InvalidOperationException("Cannot stop a dependent service", new Win32Exception(errorCode));
                }
            });
            var messages = new List<string>();

            Datadog.CustomActions.Native.ServiceController.StopWithDependencyRaceRetry(
                service.Object, TimeSpan.FromMinutes(3), Stopwatch.StartNew(), messages.Add);

            Assert.Equal(2, attempts);
            service.Verify(s => s.Refresh(), Times.Once);
            Assert.Contains(messages, message => message.Contains("retrying"));
        }

        [Fact]
        public void RetryWhenSuccessiveDependenciesChangeState()
        {
            var service = new Mock<IWindowsService>();
            service.SetupGet(s => s.ServiceName).Returns(Constants.AgentServiceName);
            service.SetupGet(s => s.Status).Returns(ServiceControllerStatus.Running);
            var attempts = 0;
            var codes = new[] { 1062, 1051, 1060 };
            service.Setup(s => s.Stop()).Callback(() =>
            {
                if (attempts < codes.Length)
                {
                    throw new InvalidOperationException("Dependency changed", new Win32Exception(codes[attempts++]));
                }
                attempts++;
            });

            var messages = new List<string>();
            Datadog.CustomActions.Native.ServiceController.StopWithDependencyRaceRetry(
                service.Object, TimeSpan.FromMinutes(3), Stopwatch.StartNew(), messages.Add);

            Assert.Equal(4, attempts);
            service.Verify(s => s.Refresh(), Times.Exactly(3));
            Assert.Equal(3, messages.Count);
            Assert.Contains("Win32Exception", messages[0]);
            Assert.DoesNotContain("Win32Exception", messages[1]);
            Assert.Contains("Win32 error 1051", messages[1]);
            Assert.Contains("Win32 error 1060", messages[2]);
        }

        [Theory]
        [InlineData(ServiceControllerStatus.Stopped, 1060)]
        [InlineData(ServiceControllerStatus.StopPending, 1051)]
        [InlineData(ServiceControllerStatus.StopPending, 1061)]
        [InlineData(ServiceControllerStatus.Stopped, 1062)]
        public void DoNotRetryParentAlreadyStoppingAfterDependencyError(ServiceControllerStatus status, int code)
        {
            var service = new Mock<IWindowsService>();
            service.SetupGet(s => s.Status).Returns(status);
            service.Setup(s => s.Stop()).Throws(new InvalidOperationException("dependency changed", new Win32Exception(code)));

            Datadog.CustomActions.Native.ServiceController.StopWithDependencyRaceRetry(
                service.Object, TimeSpan.FromMinutes(3), Stopwatch.StartNew(), null);

            service.Verify(s => s.Stop(), Times.Once);
            service.Verify(s => s.Refresh(), Times.Once);
        }

        [Fact]
        public void MissingParentPropagates1060ToNotFoundHandler()
        {
            var service = new Mock<IWindowsService>();
            service.Setup(s => s.Stop()).Throws(new InvalidOperationException("dependent disappeared", new Win32Exception(1060)));
            service.SetupGet(s => s.Status).Throws(new InvalidOperationException("parent disappeared", new Win32Exception(1060)));

            var error = Assert.Throws<InvalidOperationException>(() => Datadog.CustomActions.Native.ServiceController.StopWithDependencyRaceRetry(
                service.Object, TimeSpan.FromMinutes(3), Stopwatch.StartNew(), null));
            Assert.True(ServiceCustomAction.IsServiceDoesNotExistError(error));
            service.Verify(s => s.Stop(), Times.Once);
            service.Verify(s => s.Refresh(), Times.Once);
        }

        [Theory]
        [InlineData(109)]
        [InlineData(5)]
        public void DoNotRetryOtherStopErrors(int code)
        {
            var service = new Mock<IWindowsService>();
            service.Setup(s => s.Stop()).Throws(new InvalidOperationException("cannot stop", new Win32Exception(code)));

            Assert.Throws<InvalidOperationException>(() => Datadog.CustomActions.Native.ServiceController.StopWithDependencyRaceRetry(
                service.Object, TimeSpan.FromMinutes(3), Stopwatch.StartNew(), null));
            service.Verify(s => s.Stop(), Times.Once);
            service.Verify(s => s.Refresh(), Times.Never);
        }

        [Fact]
        public void DoNotRetryDependencyErrorAfterTimeout()
        {
            var service = new Mock<IWindowsService>();
            service.SetupGet(s => s.Status).Returns(ServiceControllerStatus.Running);
            service.Setup(s => s.Stop()).Throws(new InvalidOperationException("dependent stopped", new Win32Exception(1062)));

            Assert.Throws<InvalidOperationException>(() => Datadog.CustomActions.Native.ServiceController.StopWithDependencyRaceRetry(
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

        private const uint WaitObject0 = 0;
        private const uint WaitTimeout = 258;
        private const uint WaitFailed = 0xFFFFFFFF;

        [Fact]
        public void TerminateAndWait_TreatsAlreadyExitedProcessAsTerminated()
        {
            var waits = new List<uint>();
            var messages = new List<string>();

            Datadog.CustomActions.Native.ServiceController.TerminateAndWait(
                () => false, () => 5, ms => { waits.Add(ms); return WaitObject0; }, "test process", messages.Add);

            Assert.Equal(new uint[] { 0 }, waits);
            Assert.Contains(messages, message => message.Contains("already exited"));
        }

        [Fact]
        public void TerminateAndWait_PropagatesTerminateErrorWhenProcessStillRuns()
        {
            var error = Assert.Throws<Win32Exception>(() => Datadog.CustomActions.Native.ServiceController.TerminateAndWait(
                () => false, () => 5, _ => WaitTimeout, "test process", null));

            Assert.Equal(5, error.NativeErrorCode);
        }

        [Fact]
        public void TerminateAndWait_WaitsForProcessExitAfterTerminate()
        {
            var waits = new List<uint>();

            Datadog.CustomActions.Native.ServiceController.TerminateAndWait(
                () => true, () => 0, ms => { waits.Add(ms); return WaitObject0; }, "test process", null);

            Assert.Equal(new[] { Datadog.CustomActions.Native.ServiceController.ProcessExitWaitMilliseconds }, waits);
        }

        [Fact]
        public void TerminateAndWait_TimesOutWhenProcessDoesNotExit()
        {
            Assert.Throws<System.ServiceProcess.TimeoutException>(() => Datadog.CustomActions.Native.ServiceController.TerminateAndWait(
                () => true, () => 0, _ => WaitTimeout, "test process", null));
        }

        [Fact]
        public void TerminateAndWait_PropagatesWaitFailure()
        {
            var error = Assert.Throws<Win32Exception>(() => Datadog.CustomActions.Native.ServiceController.TerminateAndWait(
                () => true, () => 6, _ => WaitFailed, "test process", null));

            Assert.Equal(6, error.NativeErrorCode);
        }

        [Fact]
        public void ServiceStatus_ReturnsNullForMissingService()
        {
            Assert.Null(new Datadog.CustomActions.Native.ServiceController().ServiceStatus("dd-test-service-that-does-not-exist"));
        }

        [Fact]
        public void ServiceStatus_ReturnsStatusForExistingService()
        {
            // RPC is always running on Windows, including containers.
            Assert.Equal(ServiceControllerStatus.Running, new Datadog.CustomActions.Native.ServiceController().ServiceStatus("RpcSs"));
        }

        [Fact]
        public void QueryServiceProcess_CanBeCalledRepeatedlyAfterDisposingServiceHandle()
        {
            using var svc = new System.ServiceProcess.ServiceController("RpcSs");
            var first = Datadog.CustomActions.Native.ServiceController.QueryServiceProcess(svc);
            var second = Datadog.CustomActions.Native.ServiceController.QueryServiceProcess(svc);
            Assert.NotEqual(0u, first.ProcessId);
            Assert.Equal(first.ProcessId, second.ProcessId);
        }

        [Fact]
        public void IsServiceDoesNotExistError_Finds1060InEitherAggregateBranch()
        {
            var timeout = new System.ServiceProcess.TimeoutException("timed out");
            var missing = new InvalidOperationException("missing", new Win32Exception(1060));
            Assert.True(ServiceCustomAction.IsServiceDoesNotExistError(new AggregateException("failed", timeout, missing)));
            Assert.True(ServiceCustomAction.IsServiceDoesNotExistError(new AggregateException("failed", missing, timeout)));
            Assert.False(ServiceCustomAction.IsServiceDoesNotExistError(new AggregateException("failed", timeout, new Win32Exception(5))));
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
        [Theory]
        [InlineData(null)]
        [InlineData(ServiceControllerStatus.Stopped)]
        public void StopDDServices_Treats1060AsSuccessWhenTargetMissingOrStopped(ServiceControllerStatus? targetStatus)
        {
            var serviceMock = new Mock<IWindowsService>();
            serviceMock.SetupGet(s => s.ServiceName).Returns(Constants.AgentServiceName);
            serviceMock.SetupGet(s => s.DisplayName).Returns("Datadog Agent");
            serviceMock.SetupGet(s => s.Status).Returns(ServiceControllerStatus.Running);
            serviceMock.Setup(s => s.Refresh());

            Test.ServiceController.SetupGet(c => c.Services).Returns(new[] { serviceMock.Object });
            Test.ServiceController.Setup(c => c.ServiceStatus(Constants.AgentServiceName))
                .Returns(targetStatus);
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
        public void StopDDServices_DoesNotIgnoreMissingDependentWhenParentStillRuns()
        {
            var serviceMock = new Mock<IWindowsService>();
            serviceMock.SetupGet(s => s.ServiceName).Returns(Constants.AgentServiceName);
            serviceMock.SetupGet(s => s.DisplayName).Returns("Datadog Agent");
            serviceMock.SetupGet(s => s.Status).Returns(ServiceControllerStatus.Running);

            Test.ServiceController.SetupGet(c => c.Services).Returns(new[] { serviceMock.Object });
            Test.ServiceController.Setup(c => c.ServiceStatus(Constants.AgentServiceName))
                .Returns(ServiceControllerStatus.Running);
            Test.ServiceController
                .Setup(c => c.StopService(Constants.AgentServiceName, It.IsAny<TimeSpan>(), It.IsAny<Action<string>>()))
                .Throws(new InvalidOperationException("Cannot stop missing dependent", new Win32Exception(1060)));

            Test.Create().StopDDServices(false).Should().Be(ActionResult.Failure);
            Test.ServiceController.Verify(c => c.ServiceStatus(Constants.AgentServiceName), Times.Once);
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


