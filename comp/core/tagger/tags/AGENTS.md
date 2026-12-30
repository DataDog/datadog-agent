# Tagger tag names

`tags.go` holds the names of the tags that the tagger attaches to entities.
Other packages import these constants too, so a name here is public: customers
use it in queries, monitors and dashboards.

## Where a constant goes

`tags.go` is split by cardinality (standard, low, orchestrator, high), then by
area (Kubernetes, Container, GPU, and so on). Pick the cardinality first, then
the area. Keep the areas in the same order in every section, and add an area
header only when it has entries.

The section must match how the tag is added in `../collectors/`:

| Section | Added with | Use for |
|---|---|---|
| Standard | `AddStandard` | Unified service tagging only: `env`, `service`, `version` |
| Low | `AddLow` | Few distinct values, or values shared by many pods or tasks, such as a QoS class or a Deployment |
| Orchestrator | `AddOrchestrator` | Values unique to a pod, task or scheduled workload |
| High | `AddHigh` | Values unique to a container |

A few tags, such as `kube_static_cpus`, are added by checks instead of the
collectors. Place those by the "Use for" column.

If a tag seems to fit two levels, use the higher one: cardinality affects the
number of metric contexts, and so customer billing.

## Naming

- Look for an existing tag with the same meaning before adding one.
- Use the prefix that the area already uses: `kube_`, `gpu_`, `ecs_`, `kueue_`,
  `kai_`, `job_scheduler`, `nomad_`.
- Prefix Kubernetes tags with `kube_` whenever possible.
- Don't rename a tag that has shipped, even to fix its prefix: it breaks
  customers' queries. Some Kubernetes tags predate the rule or are named after
  another product, such as `pod_name`, `pod_phase`, `persistentvolumeclaim`
  and `oshift_deployment`. Leave them as they are, and don't
  use them as a model for new Kubernetes tags.

## Other places to update

- **Public docs**: when you add or change a tag, leave a note in the PR
  description that the public docs need an update, and name the tag, its
  cardinality and the page:

  | Page | Source in [DataDog/documentation](https://github.com/DataDog/documentation) |
  |---|---|
  | [Kubernetes](https://docs.datadoghq.com/containers/kubernetes/tag/) | `hugo/content/en/containers/kubernetes/tag.md` |
  | [Docker](https://docs.datadoghq.com/containers/docker/tag/) | `hugo/content/en/containers/docker/tag.md` |
  | [Amazon ECS](https://docs.datadoghq.com/containers/amazon_ecs/tags/) | `hugo/content/en/containers/amazon_ecs/tags.md` |

- **Workload profiles**: add a tag that identifies one running instance (most
  orchestrator and high cardinality tags) to `instanceTagKeys` in
  `pkg/security/security_profile/profile/tags.go`. Otherwise its values pile up
  in the stored security profiles.
- **GPU tags**: declare a tag that GPU metrics carry in
  `pkg/collector/corechecks/gpu/spec/tags.yaml`.
