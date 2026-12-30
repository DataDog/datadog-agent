# Tagger tag names

## Where a constant goes

Pick the cardinality section in `tags.go` first, then the area. The section must
match how `../collectors/` adds the tag:

| Section | Added with | Use for |
|---|---|---|
| Standard | `AddStandard` | `env`, `service` and `version` only |
| Low | `AddLow` | Few distinct values, or values shared by many pods or tasks |
| Orchestrator | `AddOrchestrator` | Values unique to a pod, task or scheduled workload |
| High | `AddHigh` | Values unique to a container |

## Naming

- Reuse an existing tag if one has the same meaning.
- Keep the prefix of the area (`gpu_`, `ecs_`, `kueue_`). Kubernetes tags use
  `kube_` whenever possible.
- Never rename a shipped tag: it breaks customers' queries. This includes
  Kubernetes tags without the prefix, such as `pod_name`, `pod_phase`,
  `persistentvolumeclaim` and `oshift_deployment`.

## When you add or change a tag

- Leave a note in the PR description that the public docs need an update for it:
  [Kubernetes](https://docs.datadoghq.com/containers/kubernetes/tag/),
  [Docker](https://docs.datadoghq.com/containers/docker/tag/) or
  [Amazon ECS](https://docs.datadoghq.com/containers/amazon_ecs/tags/)
  (source: [DataDog/documentation](https://github.com/DataDog/documentation)).
- If it identifies one running instance, such as a pod or container, add it to
  `instanceTagKeys` in `pkg/security/security_profile/profile/tags.go`, so its
  values don't pile up in stored security profiles.
- If GPU metrics carry it, declare it in
  `pkg/collector/corechecks/gpu/spec/tags.yaml`.
