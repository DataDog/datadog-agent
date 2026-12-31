using System.ServiceProcess;

namespace Datadog.CustomActions.Interfaces
{
    public interface IWindowsService
    {
        string ServiceName { get; }
        string DisplayName { get; }

        ServiceControllerStatus Status { get; }
        ServiceStartMode StartType { get; }

        /// <summary>
        /// Account the service logs on as, as stored by the SCM (e.g. LocalSystem, .\user, DOMAIN\user).
        /// </summary>
        string StartName { get; }

        void Refresh();
        void Stop();
    }
}
