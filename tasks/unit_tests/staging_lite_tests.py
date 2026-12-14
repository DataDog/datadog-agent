import unittest

from tasks.libs.staging_lite_stack import _dependents


class TestDependents(unittest.TestCase):
    def test_dependents_of_remote_commands(self):
        resources = [
            {"urn": "vm"},
            {"urn": "kind-create", "dependencies": ["vm"]},
            {"urn": "kubeconfig", "dependencies": ["kind-create"]},
            {"urn": "k8s-provider", "propertyDependencies": {"kubeconfig": ["kubeconfig"]}},
            {"urn": "helm-release", "provider": "k8s-provider::1234"},
            {"urn": "helm-child", "parent": "helm-release"},
            {"urn": "fakeintake-service"},
        ]
        dropped = _dependents(resources, {"kind-create", "kubeconfig"})
        # What ran in the kind cluster goes with the commands; the VM and fakeintake stay to be refreshed or updated.
        self.assertEqual(dropped, {"kind-create", "kubeconfig", "k8s-provider", "helm-release", "helm-child"})
