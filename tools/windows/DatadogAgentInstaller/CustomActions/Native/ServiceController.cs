using System;
using System.Collections.Generic;
using System.ComponentModel;
using System.Diagnostics;
using System.Linq;
using System.Security.AccessControl;
using System.ServiceProcess;
using System.Threading;
using System.Threading.Tasks;
using Datadog.CustomActions.Interfaces;

namespace Datadog.CustomActions.Native
{
    class ServiceController : IServiceController
    {
        public IReadOnlyList<IWindowsService> Services
        {
            get
            {
                var services = System.ServiceProcess
                    .ServiceController
                    .GetServices();
                // .NET hides device driver services behind a separate API, we combine them here
                services = services.Concat(System.ServiceProcess
                    .ServiceController
                    .GetDevices()).ToArray();
                return services
                    .Select(svc => new WindowsService(svc))
                    .ToList();
            }
        }

        public Tuple<string, string>[] GetServiceNames()
        {
            return Services
                .Select(svc => Tuple.Create(svc.ServiceName, svc.DisplayName))
                .ToArray();
        }

        public bool ServiceExists(string serviceName)
        {
            return Services
                .Any(svc => svc.ServiceName.Equals(serviceName, StringComparison.InvariantCultureIgnoreCase));
        }

        public ServiceControllerStatus? ServiceStatus(string serviceName)
        {
            return Services
                .FirstOrDefault(svc => svc.ServiceName.Equals(serviceName, StringComparison.InvariantCultureIgnoreCase))
                ?.Status;
        }

        public void SetCredentials(string serviceName, string username, string password)
        {
            var svc = new System.ServiceProcess.ServiceController(serviceName);
            if (!Win32NativeMethods.ChangeServiceConfig(svc.ServiceHandle,
                (uint)Win32NativeMethods.SERVICE_NO_CHANGE,
                Win32NativeMethods.SERVICE_NO_CHANGE,
                Win32NativeMethods.SERVICE_NO_CHANGE,
                null,
                null,
                null,
                null,
                username,
                password,
                null))
            {
                throw new Win32Exception($"ChangeServiceConfig({serviceName}) failed");
            }
        }

        /// <summary>
        /// Sets the start type of a service, leaving its credentials and other configuration unchanged.
        /// </summary>
        public void SetStartType(string serviceName, ServiceStartMode startType)
        {
            int dwStartType;
            switch (startType)
            {
                case ServiceStartMode.Disabled:
                    dwStartType = Win32NativeMethods.SERVICE_DISABLED;
                    break;
                case ServiceStartMode.Manual:
                    dwStartType = Win32NativeMethods.SERVICE_DEMAND_START;
                    break;
                case ServiceStartMode.Automatic:
                    dwStartType = Win32NativeMethods.SERVICE_AUTO_START;
                    break;
                default:
                    throw new ArgumentOutOfRangeException(nameof(startType),
                        $"unsupported start type {startType} for service {serviceName}");
            }

            using var svc = new System.ServiceProcess.ServiceController(serviceName);
            if (!Win32NativeMethods.ChangeServiceConfig(svc.ServiceHandle,
                (uint)Win32NativeMethods.SERVICE_NO_CHANGE,
                dwStartType,
                Win32NativeMethods.SERVICE_NO_CHANGE,
                null,
                null,
                null,
                null,
                // null leaves the account and password unchanged
                null,
                null,
                null))
            {
                throw new Win32Exception($"ChangeServiceConfig({serviceName}, startType={startType}) failed");
            }
        }

        [System.Runtime.InteropServices.DllImport("advapi32.dll", EntryPoint = "ChangeServiceConfig2W", SetLastError = true)]
        [return: System.Runtime.InteropServices.MarshalAs(System.Runtime.InteropServices.UnmanagedType.Bool)]
        private static extern bool ChangeServiceConfig2W(System.Runtime.InteropServices.SafeHandle service,
            uint level, ref int delayed);

        public void SetDelayedAutoStart(string serviceName, bool delayed)
        {
            using var service = new System.ServiceProcess.ServiceController(serviceName);
            var value = delayed ? 1 : 0;
            const uint delayedAutoStartInfo = 3;
            if (!ChangeServiceConfig2W(service.ServiceHandle, delayedAutoStartInfo, ref value))
            {
                throw new Win32Exception(System.Runtime.InteropServices.Marshal.GetLastWin32Error(),
                    $"ChangeServiceConfig2({serviceName}) failed");
            }
        }

        public CommonSecurityDescriptor GetAccessSecurity(string serviceName)
        {
            var svc = new System.ServiceProcess.ServiceController(serviceName);
            return Win32NativeMethods.QueryServiceObjectSecurity(svc.ServiceHandle, SecurityInfos.DiscretionaryAcl);
        }

        public void SetAccessSecurity(string serviceName, CommonSecurityDescriptor securityDescriptor)
        {
            var svc = new System.ServiceProcess.ServiceController(serviceName);
            Win32NativeMethods.SetServiceObjectSecurity(svc.ServiceHandle, SecurityInfos.DiscretionaryAcl, securityDescriptor);
        }

        private async Task<ServiceControllerStatus> WaitForStatusChange(System.ServiceProcess.ServiceController svc, ServiceControllerStatus state, TimeSpan timeout)
        {
            using var cts = new CancellationTokenSource(timeout);
            var delay = TimeSpan.FromMilliseconds(250);
            try
            {
                while (!cts.IsCancellationRequested)
                {
                    svc.Refresh();
                    if (svc.Status != state)
                    {
                        return svc.Status;
                    }

                    // Use the same interval as ServiceController.WaitForStatus
                    await Task.Delay(delay, cts.Token);
                }
            }
            catch (OperationCanceledException) when (cts.IsCancellationRequested)
            {
                throw new System.ServiceProcess.TimeoutException();
            }
            throw new System.ServiceProcess.TimeoutException();
        }

        /// <summary>
        /// Waits at most timeout for serviceName to enter the Stopped state
        /// </summary>
        /// <param name="serviceName"></param>
        /// <param name="timeout"></param>
        public void StopService(string serviceName, TimeSpan timeout)
        {
            StopService(serviceName, timeout, null);
        }

        public void StopService(string serviceName, TimeSpan timeout, Action<string> log)
        {
            using var svc = new System.ServiceProcess.ServiceController(serviceName);
            var stopwatch = Stopwatch.StartNew();
            Exception lastError = null;
            var loggedStopError = false;

            while (true)
            {
                svc.Refresh();
                var status = svc.Status;
                if (status == ServiceControllerStatus.Stopped)
                {
                    return;
                }

                var remaining = timeout - stopwatch.Elapsed;
                if (remaining <= TimeSpan.Zero)
                {
                    throw CreateStopTimeoutException(serviceName, lastError);
                }
                if (status == ServiceControllerStatus.StartPending)
                {
                    _ = WaitForStatusChange(svc, status, remaining).GetAwaiter().GetResult();
                    continue;
                }
                if (status == ServiceControllerStatus.StopPending)
                {
                    svc.WaitForStatus(ServiceControllerStatus.Stopped, remaining);
                    return;
                }

                try
                {
                    // Stop() also stops dependents; one may have stopped in the meantime.
                    svc.Stop();
                    lastError = null;
                }
                catch (Exception error)
                {
                    lastError = error;
                    if (!loggedStopError)
                    {
                        log?.Invoke($"Stop of service {serviceName} failed: {error}; checking state and retrying if needed");
                        loggedStopError = true;
                    }
                }

                remaining = timeout - stopwatch.Elapsed;
                if (remaining > TimeSpan.Zero && lastError == null)
                {
                    svc.WaitForStatus(ServiceControllerStatus.Stopped, remaining);
                    return;
                }
                if (remaining > TimeSpan.Zero)
                {
                    Thread.Sleep((int)Math.Min(250, remaining.TotalMilliseconds));
                }
                // Check status again before declaring failure, even at the deadline.
            }
        }

        private static System.ServiceProcess.TimeoutException CreateStopTimeoutException(string serviceName, Exception innerException)
        {
            var message = $"Timed out waiting for service {serviceName} to stop";
            return innerException == null
                ? new System.ServiceProcess.TimeoutException(message)
                : new System.ServiceProcess.TimeoutException(message, innerException);
        }

        /// <summary>
        /// Waits at most timeout for serviceName to be running or to fail to start
        /// </summary>
        /// <param name="serviceName"></param>
        /// <param name="timeout"></param>
        /// <exception cref="Exception"></exception>
        public void StartService(string serviceName, TimeSpan timeout)
        {
            var svc = new System.ServiceProcess.ServiceController(serviceName);
            if (!(svc.Status == ServiceControllerStatus.Running || svc.Status == ServiceControllerStatus.StartPending))
            {
                svc.Start();
            }
            // svc.Start() puts the service into the StartPending state before returning.
            // The service will either succeed to start, or fail to start, so if we use
            // WaitForStatus to wait for a single state then we'll block for timeout
            // in the other case. So instead we wait for the service status to change.
            // https://learn.microsoft.com/en-us/windows/win32/services/starting-a-service
            var newState = WaitForStatusChange(svc, ServiceControllerStatus.StartPending, timeout).Result;
            if (newState != ServiceControllerStatus.Running)
            {
                throw new Exception($"Failed to start {serviceName} service");
            }
        }
    }
}
