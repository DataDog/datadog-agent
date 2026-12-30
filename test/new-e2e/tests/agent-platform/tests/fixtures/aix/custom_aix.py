from datadog_checks.base import AgentCheck


class CustomAixCheck(AgentCheck):
    def check(self, instance):
        self.gauge('custom.aix.check', 42)
