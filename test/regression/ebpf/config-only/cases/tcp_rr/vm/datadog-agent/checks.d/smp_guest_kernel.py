import platform

from datadog_checks.checks import AgentCheck


class SmpGuestKernelCheck(AgentCheck):
    """Record the kernel the SMP guest runs; the agent shares the VM's kernel."""

    def check(self, _instance):
        release = platform.release()
        self.log.info("smp guest kernel release: %s", release)
        self.gauge('smp.guest.kernel_info', 1, tags=['kernel_release:' + release])
