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

        /// <summary>
        /// Returns the current status of a service or driver, or null if SCM reports it does not exist.
        /// </summary>
        /// <remarks>
        /// Opens the service by name instead of enumerating, so a service deleted between
        /// enumeration and the status query is reported as missing rather than throwing.
        /// OpenService accepts both Win32 services and kernel drivers.
        /// </remarks>
        public ServiceControllerStatus? ServiceStatus(string serviceName)
        {
            using var svc = new System.ServiceProcess.ServiceController(serviceName);
            try
            {
                return svc.Status;
            }
            catch (InvalidOperationException e) when (HasWin32Error(e, ErrorServiceDoesNotExist))
            {
                return null;
            }
        }

        private const int ErrorServiceDoesNotExist = 1060;

        private static bool HasWin32Error(Exception error, int code)
        {
            for (var current = error; current != null; current = current.InnerException)
            {
                if (current is Win32Exception win32 && win32.NativeErrorCode == code)
                {
                    return true;
                }
            }
            return false;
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
        /// Stops <paramref name="serviceName"/> and waits up to <paramref name="timeout"/> for it
        /// to reach the <see cref="ServiceControllerStatus.Stopped"/> state, retrying transient
        /// dependency-state races. If graceful stop fails and <c>TerminatePolicy</c> allows it,
        /// forcibly terminates the verified service process and waits up to 30 seconds for process
        /// exit plus 30 seconds for SCM to report <see cref="ServiceControllerStatus.Stopped"/>.
        /// </summary>
        public void StopService(string serviceName, TimeSpan timeout)
        {
            StopService(serviceName, timeout, null);
        }

        /// <summary>
        /// Stops <paramref name="serviceName"/> with optional diagnostic logging, retrying
        /// transient dependency-state races within <paramref name="timeout"/> and falling back to
        /// verified process termination (up to 30 seconds for process exit plus 30 seconds for SCM
        /// to report <see cref="ServiceControllerStatus.Stopped"/>) when permitted by
        /// <c>TerminatePolicy</c>.
        /// </summary>
        public void StopService(string serviceName, TimeSpan timeout, Action<string> log)
        {
            using var svc = new System.ServiceProcess.ServiceController(serviceName);
            var stopwatch = Stopwatch.StartNew();
            SafeWaitHandle originalProcess = null;
            uint originalPid = 0;
            var terminationAllowed = false;
            try
            {
                try
                {
                    svc.Refresh();
                    if (svc.Status == ServiceControllerStatus.Stopped)
                    {
                        return;
                    }
                    terminationAllowed = IsTerminationAllowed();
                    if (terminationAllowed)
                    {
                        TryCaptureServiceProcess(svc, ref originalProcess, ref originalPid, log);
                    }
                    svc.Refresh();
                    if (svc.Status == ServiceControllerStatus.Stopped)
                    {
                        return;
                    }
                    if (svc.Status == ServiceControllerStatus.StartPending)
                    {
                        var startWait = timeout - stopwatch.Elapsed;
                        if (startWait <= TimeSpan.Zero)
                        {
                            throw new System.ServiceProcess.TimeoutException();
                        }
                        _ = WaitForStatusChange(svc, ServiceControllerStatus.StartPending, startWait).GetAwaiter().GetResult();
                        // SCM may not publish a PID until the process starts, so capture
                        // again before requesting the stop.
                        if (terminationAllowed && originalProcess == null)
                        {
                            TryCaptureServiceProcess(svc, ref originalProcess, ref originalPid, log);
                        }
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
                        throw new AggregateException($"Failed to stop service {serviceName}", stopError, terminationError);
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
                    if (dependencyErrors == 1)
                    {
                        log?.Invoke($"Stop of service {service.ServiceName} failed after a dependency changed: {stopError}; refreshing and retrying");
                    }
                    else if (dependencyErrors <= 5 || dependencyErrors % 20 == 0)
                    {
                        log?.Invoke($"Stop of service {service.ServiceName} still retrying after dependency change (attempt {dependencyErrors}, Win32 error {RetryableServiceStopErrorCode(stopError)})");
                    }
                }
            }
        }

        internal static bool IsRetryableServiceStopError(Exception error) =>
            RetryableServiceStopErrorCode(error) != null;

        private static int? RetryableServiceStopErrorCode(Exception error)
        {
            for (var current = error; current != null; current = current.InnerException)
            {
                if (current is Win32Exception win32 &&
                    (win32.NativeErrorCode == 1051 || // ERROR_DEPENDENT_SERVICES_RUNNING
                     win32.NativeErrorCode == ErrorServiceDoesNotExist ||
                     win32.NativeErrorCode == 1061 || // ERROR_SERVICE_CANNOT_ACCEPT_CTRL
                     win32.NativeErrorCode == 1062))  // ERROR_SERVICE_NOT_ACTIVE
                {
                    return win32.NativeErrorCode;
                }
            }
            return null;
        }

        // Like Fleet, accept a nonzero SCM PID in a pending state, but retain a
        // handle and verify the service still reports that PID. The PID may become
        // zero after a stop is requested, so the handle must be captured first.
        private static void TryCaptureServiceProcess(System.ServiceProcess.ServiceController svc,
            ref SafeWaitHandle originalProcess, ref uint originalPid, Action<string> log)
        {
            SafeWaitHandle handle = null;
            try
            {
                var initial = QueryServiceProcess(svc);
                if (!CanTerminate(initial))
                {
                    return;
                }
                handle = OpenProcess(ProcessTerminate | Synchronize | ProcessQueryLimitedInformation,
                    false, initial.ProcessId);
                if (handle == null || handle.IsInvalid)
                {
                    throw new Win32Exception(Marshal.GetLastWin32Error());
                }
                var confirmed = QueryServiceProcess(svc);
                if (confirmed.ServiceType != Win32OwnProcess || confirmed.ProcessId != initial.ProcessId)
                {
                    return;
                }
                originalProcess = handle;
                originalPid = initial.ProcessId;
                handle = null;
                log?.Invoke($"Captured process {originalPid} for service {svc.ServiceName}");
            }
            catch (Exception e)
            {
                log?.Invoke($"Could not capture process for service {svc.ServiceName} before stopping: {e}");
            }
            finally
            {
                handle?.Dispose();
            }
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

        private const uint ScManagerConnect = 0x0001;
        private const uint ServiceQueryStatus = 0x0004;
        private const uint ScStatusProcessInfo = 0;
        private const uint Win32OwnProcess = 0x10;
        private const uint ProcessTerminate = 0x0001;
        private const uint ProcessQueryLimitedInformation = 0x1000;
        private const uint Synchronize = 0x00100000;
        private const uint WaitObject0 = 0;
        private const uint WaitTimeout = 258;

        [StructLayout(LayoutKind.Sequential)]
        internal struct ServiceStatusProcess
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

        private sealed class SafeServiceHandle : SafeHandleZeroOrMinusOneIsInvalid
        {
            private SafeServiceHandle() : base(true)
            {
            }

            protected override bool ReleaseHandle() => CloseServiceHandle(handle);
        }

        [DllImport("advapi32.dll", CharSet = CharSet.Unicode, SetLastError = true)]
        private static extern SafeServiceHandle OpenSCManagerW(string machineName, string databaseName, uint desiredAccess);

        [DllImport("advapi32.dll", CharSet = CharSet.Unicode, SetLastError = true)]
        private static extern SafeServiceHandle OpenServiceW(SafeServiceHandle scManager, string serviceName, uint desiredAccess);

        [DllImport("advapi32.dll", SetLastError = true)]
        [return: MarshalAs(UnmanagedType.Bool)]
        private static extern bool CloseServiceHandle(IntPtr handle);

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

        internal static ServiceStatusProcess QueryServiceProcess(System.ServiceProcess.ServiceController svc)
        {
            using var scm = OpenSCManagerW(null, null, ScManagerConnect);
            if (scm == null || scm.IsInvalid)
            {
                throw new Win32Exception(Marshal.GetLastWin32Error());
            }
            using var serviceHandle = OpenServiceW(scm, svc.ServiceName, ServiceQueryStatus);
            if (serviceHandle == null || serviceHandle.IsInvalid)
            {
                throw new Win32Exception(Marshal.GetLastWin32Error());
            }
            if (!QueryServiceStatusEx(serviceHandle, ScStatusProcessInfo, out var status,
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
            // Only terminate a process whose handle was captured and verified before
            // stopping. SCM may no longer publish a PID in StopPending.
            if (originalProcess == null || originalProcess.IsInvalid || pid == 0 || pid == (uint)Process.GetCurrentProcess().Id)
            {
                throw new InvalidOperationException($"Cannot safely terminate service {svc.ServiceName}: PID unavailable");
            }

            // Recheck identity immediately before terminating through the held handle.
            var current = QueryServiceProcess(svc);
            if (current.CurrentState == (uint)ServiceControllerStatus.Stopped)
            {
                return;
            }
            if (current.ServiceType != Win32OwnProcess)
            {
                throw new InvalidOperationException($"Service {svc.ServiceName} is not a dedicated user-mode process");
            }
            if ((current.ProcessId != 0 && current.ProcessId != pid) ||
                (current.ProcessId == 0 && current.CurrentState != (uint)ServiceControllerStatus.StopPending))
            {
                throw new InvalidOperationException($"Service {svc.ServiceName} changed process during stop");
            }
            log?.Invoke($"Terminating service {svc.ServiceName} process {pid}");
            TerminateAndWait(
                () => TerminateProcess(originalProcess, 1),
                Marshal.GetLastWin32Error,
                milliseconds => WaitForSingleObject(originalProcess, milliseconds),
                $"service {svc.ServiceName} process {pid}",
                log);
        }

        internal const uint ProcessExitWaitMilliseconds = 30000;

        /// <summary>
        /// Terminates a process through a held handle and waits for it to exit.
        /// </summary>
        /// <remarks>
        /// TerminateProcess fails with access denied if the process has already exited
        /// while a handle to it is still open. On failure, treat a signaled handle as
        /// success so the caller goes on to wait for SCM to report Stopped.
        /// </remarks>
        internal static void TerminateAndWait(Func<bool> terminate, Func<int> lastError, Func<uint, uint> wait,
            string description, Action<string> log)
        {
            if (!terminate())
            {
                var terminateError = lastError();
                if (wait(0) == WaitObject0)
                {
                    log?.Invoke($"Termination of {description} failed with error {terminateError}, but the process has already exited");
                    return;
                }
                throw new Win32Exception(terminateError);
            }
            var waitResult = wait(ProcessExitWaitMilliseconds);
            if (waitResult == WaitTimeout)
            {
                throw new System.ServiceProcess.TimeoutException($"Timed out waiting for {description} to exit");
            }
            if (waitResult != WaitObject0)
            {
                throw new Win32Exception(lastError());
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
