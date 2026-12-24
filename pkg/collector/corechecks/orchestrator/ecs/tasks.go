// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package ecs

import (
	"fmt"
	"runtime/debug"
	"slices"
	"strconv"

	"k8s.io/apimachinery/pkg/types"

	model "github.com/DataDog/agent-payload/v5/process"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/orchestrator"
	"github.com/DataDog/datadog-agent/pkg/process/util"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// taskMessages returns the payloads of the tasks that changed since they were last sent.
func (c *Check) taskMessages() (messages []model.MessageBody) {
	defer func() {
		if r := recover(); r != nil {
			log.Errorc(fmt.Sprintf("unable to process ECS tasks (panic!): %s", debug.Stack()), orchestrator.ExtraLogContext...)
			messages = nil
		}
	}()

	listed := c.workloadmetaStore.ListECSTasks()
	tasks := make([]*model.ECSTask, 0, len(listed))
	weights := make([]int, 0, len(listed))
	for _, task := range listed {
		withContainers := c.withContainers(task)
		taskModel := extractTask(withContainers, c.tagger)
		if orchestrator.SkipKubernetesResource(types.UID(task.EntityID.ID), taskModel.ResourceVersion, orchestrator.ECSTask) {
			continue
		}
		// The size of the task with its containers weighs it in the payloads.
		content, err := json.Marshal(withContainers)
		if err != nil {
			log.Warnc(fmt.Sprintf("unable to marshal ECS task %s: %s", task.EntityID.ID, err), orchestrator.ExtraLogContext...)
			continue
		}
		tasks = append(tasks, taskModel)
		weights = append(weights, len(content))
	}
	log.Debugf("ECS task collection: listed=%d sent=%d", len(listed), len(tasks))

	chunks := chunk(tasks, weights, c.config.MaxPerMessage, c.config.MaxWeightPerMessageBytes)
	awsAccountID, err := strconv.ParseInt(c.awsAccountID, 10, 64)
	if err != nil {
		log.Errorf("failed to parse AWS account ID %s: %v", c.awsAccountID, err)
	}
	groupID := c.groupID.Inc()
	messages = make([]model.MessageBody, 0, len(chunks))
	for _, tasks := range chunks {
		messages = append(messages, &model.CollectorECSTask{
			AwsAccountID: awsAccountID,
			ClusterName:  c.clusterName,
			ClusterId:    c.clusterID,
			Region:       c.region,
			GroupId:      groupID,
			GroupSize:    int32(len(chunks)),
			Tasks:        tasks,
			Info:         c.systemInfo,
			HostName:     c.hostName,
			Tags:         payloadTags(c.config.ExtraTags),
			AgentVersion: c.agentVersion,
		})
	}
	return messages
}

// withContainers returns a task with its containers from the workloadmeta store.
func (c *Check) withContainers(task *workloadmeta.ECSTask) taskWithContainers {
	withContainers := taskWithContainers{Task: task, Containers: make([]*workloadmeta.Container, 0, len(task.Containers))}
	for _, container := range task.Containers {
		found, err := c.workloadmetaStore.GetContainer(container.ID)
		if err != nil {
			// The internal pause containers of the tasks with the awsvpc network mode are not in the workloadmeta store.
			log.Debugc(err.Error(), orchestrator.ExtraLogContext...)
			continue
		}
		withContainers.Containers = append(withContainers.Containers, found)
	}
	return withContainers
}

// chunk splits the tasks into payloads of at most maxCount tasks and maxWeight bytes.
func chunk(tasks []*model.ECSTask, weights []int, maxCount, maxWeight int) [][]*model.ECSTask {
	if len(tasks) == 0 {
		return nil
	}
	chunker := &util.ChunkAllocator[[]*model.ECSTask, *model.ECSTask]{
		AppendToChunk: func(chunk *[]*model.ECSTask, tasks []*model.ECSTask) { *chunk = append(*chunk, tasks...) },
	}
	list := &util.PayloadList[*model.ECSTask]{Items: tasks, WeightAt: func(i int) int { return weights[i] }}
	util.ChunkPayloadsBySizeAndWeight[[]*model.ECSTask, *model.ECSTask](list, chunker, maxCount, maxWeight)
	return *chunker.GetChunks()
}

// payloadTags returns a copy of the tags of the payloads, so that a payload never shares the configured slice.
func payloadTags(extraTags []string) []string {
	if len(extraTags) == 0 {
		return nil
	}
	return slices.Clone(extraTags)
}
