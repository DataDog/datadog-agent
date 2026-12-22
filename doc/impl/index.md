# Implementation

Implementation contains the documentation needed to implement and extend Agent functionality: shared frameworks, extension points, interface contracts, code conventions, and guidance for individual subsystems.

Each topic keeps its concepts, tutorials, task guides, conventions, and reference material together. Start with the topic overview for its recommended reading path.

| Area | Available topics |
| --- | --- |
| Shared frameworks | [Component framework](framework/component/index.md) and [configuration schemas and settings](framework/config/index.md). |
| Integrations and checks | [Run checks with JMXFetch](check/jmxfetch.md). |
| Subsystem development | [DogStatsD internals](subsystem/telemetry/dogstatsd.md), [OTTL log processing rules](subsystem/telemetry/log/ottl.md), and [generate Kubernetes private actions](subsystem/action/kubernetes-generator.md). |
| Platforms and interoperability | [Add nested Go modules](platform/go-module/add.md). |

For runtime behavior and system interactions, see [Architecture](../arch/index.md). For setup, builds, testing, and debugging, see [Development](../dev/index.md). Repository-wide requirements are in [Contributing](../contrib/index.md).
