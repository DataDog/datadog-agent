using System;
using System.Collections.Generic;
using System.ComponentModel;
using System.Diagnostics;
using System.Linq;
using System.Runtime.InteropServices;
using System.Security.AccessControl;
using System.ServiceProcess;
using System.Threading;
using System.Threading.Tasks;
using Microsoft.Win32;
using Microsoft.Win32.SafeHandles;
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
            SafeWaitHandle originalProcess = null;
            uint originalPid = 0;
            try
            {
                try
                {
                    svc.Refresh();
                    if (svc.Status == ServiceControllerStatus.Stopped)
                    {
                        return;
                    }
                    // Like Fleet, accept a nonzero SCM PID in a pending state, but
                    // retain a handle and verify the service still reports that PID.
                    // The PID may become zero after a stop is requested.
                    if (IsTerminationAllowed())
                    {
                        try
                        {
                            var initial = QueryServiceProcess(svc);
                            if (CanTerminate(initial))
                            {
                                originalProcess = OpenProcess(ProcessTerminate | Synchronize | ProcessQueryLimitedInformation,
                                    false, initial.ProcessId);
                                if (originalProcess == null || originalProcess.IsInvalid)
                                {
                                    throw new Win32Exception(Marshal.GetLastWin32Error());
                                }
                                var confirmed = QueryServiceProcess(svc);
                                if (confirmed.ServiceType != Win32OwnProcess || confirmed.ProcessId != initial.ProcessId)
                                {
                                    originalProcess.Dispose();
                                    originalProcess = null;
                                }
                                else
                                {
                                    originalPid = initial.ProcessId;
                                }
                            }
                        }
                        catch (Exception e)
                        {
                            originalProcess?.Dispose();
                            originalProcess = null;
                            log?.Invoke($"Could not capture process for service {serviceName} before stopping: {e}");
                        }
                    }
                    svc.Refresh();
                    if (svc.Status == ServiceControllerStatus.Stopped)
                    {
                        return;
                    }
                    if (svc.Status == ServiceControllerStatus.StartPending)
                    {
                        _ = WaitForStatusChange(svc, ServiceControllerStatus.StartPending, timeout).GetAwaiter().GetResult();
                    }
                    svc.Refresh();
                    if (svc.Status != ServiceControllerStatus.Stopped && svc.Status != ServiceControllerStatus.StopPending)
                    {
                        StopWithDependencyRaceRetry(new WindowsService(svc), timeout, stopwatch, log);
                    }
                    var remaining = timeout - stopwatch.Elapsed;
                    if (remaining <= TimeSpan.Zero)
                    {
                        throw new System.ServiceProcess.TimeoutException();
                    }
                    svc.WaitForStatus(ServiceControllerStatus.Stopped, remaining);
                }
                catch (Exception stopError)
                {
                    log?.Invoke($"Stop of service {serviceName} failed: {stopError}");
                    try
                    {
                        svc.Refresh();
                        if (svc.Status == ServiceControllerStatus.Stopped)
                        {
                            return;
                        }
                        if (!IsTerminationAllowed())
                        {
                            throw new InvalidOperationException("TerminatePolicy disables service process termination");
                        }
                        TerminateServiceProcess(svc, originalProcess, originalPid, log);
                        svc.WaitForStatus(ServiceControllerStatus.Stopped, TimeSpan.FromSeconds(30));
                    }
                    catch (Exception terminationError)
                    {
                        // Termination may race with a service exiting on its own.
                        try
                        {
                            svc.Refresh();
                            if (svc.Status == ServiceControllerStatus.Stopped)
                            {
                                return;
                            }
                        }
                        catch (Exception)
                        {
                            // Preserve the error from termination if status cannot be read.
                        }
                        throw new InvalidOperationException($"Failed to stop service {serviceName}: {stopError}", terminationError);
                    }
                }
            }
            finally
            {
                originalProcess?.Dispose();
            }
        }

        // Keep .NET's dependent-service handling. Re-enumerate if a dependent
        // starts, stops, or disappears while .NET is stopping the service.
        internal static void StopWithDependencyRaceRetry(IWindowsService service, TimeSpan timeout, Stopwatch stopwatch, Action<string> log)
        {
            var dependencyErrors = 0;
            while (true)
            {
                try
                {
                    service.Stop();
                    return;
                }
                catch (Exception stopError) when (IsRetryableServiceStopError(stopError))
                {
                    dependencyErrors++;
                    var remaining = timeout - stopwatch.Elapsed;
                    // The first retry can be immediate. Pace repeated errors to avoid
                    // spinning if the dependent keeps changing state.
                    if (dependencyErrors > 1 && remaining > TimeSpan.Zero)
                    {
                        Thread.Sleep(TimeSpan.FromMilliseconds(Math.Min(250, remaining.TotalMilliseconds)));
                    }
                    service.Refresh(); // Discard .NET's cached dependent-service list.
                    if (service.Status == ServiceControllerStatus.Stopped || service.Status == ServiceControllerStatus.StopPending)
                    {
                        return;
                    }
                    if (stopwatch.Elapsed >= timeout)
                    {
                        throw;
                    }
                    log?.Invoke($"Stop of service {service.ServiceName} failed after a dependency changed: {stopError}; refreshing and retrying");
                }
            }
        }

        internal static bool IsRetryableServiceStopError(Exception error)
        {
            for (var current = error; current != null; current = current.InnerException)
            {
                if (current is Win32Exception win32 &&
                    (win32.NativeErrorCode == 1051 || // ERROR_DEPENDENT_SERVICES_RUNNING
                     win32.NativeErrorCode == 1060 || // ERROR_SERVICE_DOES_NOT_EXIST
                     win32.NativeErrorCode == 1062))  // ERROR_SERVICE_NOT_ACTIVE
                {
                    return true;
                }
            }
            return false;
        }

        private static bool IsTerminationAllowed()
        {
            // Match Fleet: missing/unreadable values default to enabled; only 1 enables it explicitly.
            try
            {
                using var baseKey = Microsoft.Win32.RegistryKey.OpenBaseKey(RegistryHive.LocalMachine, RegistryView.Registry64);
                using var key = baseKey.OpenSubKey(@"SOFTWARE\Datadog\Datadog Agent");
                return TerminatePolicyEnabled(key?.GetValue("TerminatePolicy"));
            }
            catch (Exception)
            {
                // Same default as Fleet when the key cannot be read.
            }
            return true;
        }

        internal static bool TerminatePolicyEnabled(object value)
        {
            if (value is int dword)
            {
                return dword == 1;
            }
            if (value is long qword)
            {
                return qword == 1;
            }
            return true;
        }

        private const uint ScStatusProcessInfo = 0;
        private const uint Win32OwnProcess = 0x10;
        private const uint ProcessTerminate = 0x0001;
        private const uint ProcessQueryLimitedInformation = 0x1000;
        private const uint Synchronize = 0x00100000;
        private const uint WaitObject0 = 0;
        private const uint WaitTimeout = 258;

        [StructLayout(LayoutKind.Sequential)]
        private struct ServiceStatusProcess
        {
            public uint ServiceType;
            public uint CurrentState;
            public uint ControlsAccepted;
            public uint Win32ExitCode;
            public uint ServiceSpecificExitCode;
            public uint CheckPoint;
            public uint WaitHint;
            public uint ProcessId;
            public uint ServiceFlags;
        }

        [DllImport("advapi32.dll", SetLastError = true)]
        [return: MarshalAs(UnmanagedType.Bool)]
        private static extern bool QueryServiceStatusEx(SafeHandle serviceHandle, uint infoLevel,
            out ServiceStatusProcess status, uint bufferSize, out uint bytesNeeded);

        [DllImport("kernel32.dll", SetLastError = true)]
        private static extern SafeWaitHandle OpenProcess(uint desiredAccess,
            [MarshalAs(UnmanagedType.Bool)] bool inheritHandle, uint processId);

        [DllImport("kernel32.dll", SetLastError = true)]
        [return: MarshalAs(UnmanagedType.Bool)]
        private static extern bool TerminateProcess(SafeWaitHandle processHandle, uint exitCode);

        [DllImport("kernel32.dll", SetLastError = true)]
        private static extern uint WaitForSingleObject(SafeWaitHandle handle, uint milliseconds);

        private static ServiceStatusProcess QueryServiceProcess(System.ServiceProcess.ServiceController svc)
        {
            if (!QueryServiceStatusEx(svc.ServiceHandle, ScStatusProcessInfo, out var status,
                (uint)Marshal.SizeOf(typeof(ServiceStatusProcess)), out _))
            {
                throw new Win32Exception(Marshal.GetLastWin32Error());
            }
            return status;
        }

        internal static bool CanTerminate(uint serviceType, uint processId, uint ownProcessId) =>
            serviceType == Win32OwnProcess && processId != 0 && processId <= int.MaxValue &&
            processId != ownProcessId;

        private static bool CanTerminate(ServiceStatusProcess status) =>
            CanTerminate(status.ServiceType, status.ProcessId, (uint)Process.GetCurrentProcess().Id);

        private static void TerminateServiceProcess(System.ServiceProcess.ServiceController svc, SafeWaitHandle originalProcess, uint pid, Action<string> log)
        {
            var status = QueryServiceProcess(svc);
            if (status.CurrentState == (uint)ServiceControllerStatus.Stopped)
            {
                return;
            }
            if (status.ServiceType != Win32OwnProcess)
            {
                throw new InvalidOperationException($"Service {svc.ServiceName} is not a dedicated user-mode process");
            }

            // Only terminate a process whose handle was captured and verified before
            // stopping. SCM may no longer publish a PID in StopPending.
            if (originalProcess == null || originalProcess.IsInvalid || pid == 0 || pid == (uint)Process.GetCurrentProcess().Id ||
                (status.ProcessId != 0 && status.ProcessId != pid) ||
                (status.ProcessId == 0 && status.CurrentState != (uint)ServiceControllerStatus.StopPending))
            {
                throw new InvalidOperationException($"Cannot safely terminate service {svc.ServiceName}: PID changed or unavailable");
            }

            var current = QueryServiceProcess(svc);
            if (current.CurrentState == (uint)ServiceControllerStatus.Stopped)
            {
                return;
            }
            if (current.ServiceType != Win32OwnProcess ||
                (current.ProcessId != 0 && current.ProcessId != pid) ||
                (current.ProcessId == 0 && current.CurrentState != (uint)ServiceControllerStatus.StopPending))
            {
                throw new InvalidOperationException($"Service {svc.ServiceName} changed process during stop");
            }
            log?.Invoke($"Terminating service {svc.ServiceName} process {pid}");
            if (!TerminateProcess(originalProcess, 1))
            {
                throw new Win32Exception(Marshal.GetLastWin32Error());
            }
            var waitResult = WaitForSingleObject(originalProcess, 30000);
            if (waitResult == WaitTimeout)
            {
                throw new System.ServiceProcess.TimeoutException($"Timed out waiting for service {svc.ServiceName} process {pid} to exit");
            }
            if (waitResult != WaitObject0)
            {
                throw new Win32Exception(Marshal.GetLastWin32Error());
            }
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
