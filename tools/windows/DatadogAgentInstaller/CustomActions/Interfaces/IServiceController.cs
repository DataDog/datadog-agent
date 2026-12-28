using Datadog.CustomActions.Native;
using System;
using System.Collections.Generic;
using System.Security.AccessControl;
using System.ServiceProcess;

namespace Datadog.CustomActions.Interfaces
{
    public interface IServiceController
    {
        IReadOnlyList<IWindowsService> Services { get; }
        ServiceControllerStatus? ServiceStatus(string serviceName);
        void SetCredentials(string serviceName, string username, string password);
        void SetStartType(string serviceName, ServiceStartMode startType);
        void SetDelayedAutoStart(string serviceName, bool delayed);
        void StopService(string serviceName, TimeSpan timeout);
        void StopService(string serviceName, TimeSpan timeout, Action<string> log);
        void StartService(string serviceName, TimeSpan timeout);
        public CommonSecurityDescriptor GetAccessSecurity(string serviceName);
        public void SetAccessSecurity(string serviceName, CommonSecurityDescriptor sd);
    }
}
