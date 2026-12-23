// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package collector

import (
	"errors"

	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	processors "github.com/DataDog/datadog-agent/pkg/collector/corechecks/orchestrator/ecs/processor"
	transformers "github.com/DataDog/datadog-agent/pkg/collector/corechecks/orchestrator/ecs/transformer"
	"github.com/DataDog/datadog-agent/pkg/orchestrator"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// TaskCollector is a collector for ECS tasks.
type TaskCollector struct {
	metadata  *CollectorMetadata
	processor *processors.Processor
}

// NewTaskCollector creates a new collector for the ECS Task resource.
func NewTaskCollector(tagger tagger.Component) *TaskCollector {
	return &TaskCollector{
		metadata: &CollectorMetadata{
			Name:     "ecstasks",
			NodeType: orchestrator.ECSTask,
		},
		processor: processors.NewProcessor(processors.NewTaskHandlers(tagger)),
	}
}

// Metadata is used to access information about the collector.
func (t *TaskCollector) Metadata() *CollectorMetadata {
	return t.metadata
}

// Init is used to initialize the collector.
//
//nolint:revive // TODO(CAPP) Fix revive linter
func (t *TaskCollector) Init(rcfg *CollectorRunConfig) {}

// Run triggers the collection process.
func (t *TaskCollector) Run(rcfg *CollectorRunConfig) (*CollectorRunResult, error) {
	list := rcfg.WorkloadmetaStore.ListECSTasks()
	tasks := make([]transformers.TaskWithContainers, 0, len(list))
	for _, task := range list {
		newTask := task
		tasks = append(tasks, t.fetchContainers(rcfg, newTask))
	}

	return t.Process(rcfg, tasks)
}

// Process is used to process the resources.
func (t *TaskCollector) Process(rcfg *CollectorRunConfig, list interface{}) (*CollectorRunResult, error) {
	ctx := &processors.ECSProcessorContext{
		BaseProcessorContext: processors.BaseProcessorContext{
			Cfg:           rcfg.Config,
			MsgGroupID:    rcfg.MsgGroupRef.Inc(),
			NodeType:      t.metadata.NodeType,
			ClusterID:     rcfg.ClusterID,
			CollectorTags: nil,
			AgentVersion:  rcfg.AgentVersion,
		},
		AWSAccountID: rcfg.AWSAccountID,
		ClusterName:  rcfg.ClusterName,
		Region:       rcfg.Region,
		SystemInfo:   rcfg.SystemInfo,
		Hostname:     rcfg.HostName,
	}

	processResult, listed, processed := t.processor.Process(ctx, list)

	if processed == -1 {
		return nil, errors.New("unable to process resources: a panic occurred")
	}

	result := &CollectorRunResult{
		Result:             processResult,
		ResourcesListed:    listed,
		ResourcesProcessed: processed,
	}

	return result, nil
}

// fetchContainers fetches the containers from workloadmeta store for a given task.
func (t *TaskCollector) fetchContainers(rcfg *CollectorRunConfig, task *workloadmeta.ECSTask) transformers.TaskWithContainers {
	ecsTask := transformers.TaskWithContainers{
		Task:       task,
		Containers: make([]*workloadmeta.Container, 0, len(task.Containers)),
	}

	for _, container := range task.Containers {
		c, err := rcfg.WorkloadmetaStore.GetContainer(container.ID)
		if err != nil {
			// ECS can create internal pause containers that are not available in the workloadmeta store.
			// https://github.com/DataDog/datadog-agent/blob/7.58.0/pkg/util/containers/filter.go#L184
			// It is standard for tasks running with the awsvpc network mode
			// https://github.com/aws/amazon-ecs-agent/blob/v1.88.0/agent/api/task/task.go#L68
			// We can ignore the error and continue as there is nothing we can do about it.
			log.Debugc(err.Error(), orchestrator.ExtraLogContext...)
			continue
		}
		ecsTask.Containers = append(ecsTask.Containers, c)
	}

	return ecsTask
}
