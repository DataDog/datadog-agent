// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package processor

import (
	"strconv"

	"k8s.io/apimachinery/pkg/types"

	model "github.com/DataDog/agent-payload/v5/process"

	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	transformers "github.com/DataDog/datadog-agent/pkg/collector/corechecks/orchestrator/ecs/transformer"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// TaskHandlers implements the Handlers interface for ECS Tasks.
type TaskHandlers struct {
	BaseHandlers
	tagger tagger.Component
}

// NewTaskHandlers returns a new TaskHandlers.
func NewTaskHandlers(tagger tagger.Component) *TaskHandlers {
	return &TaskHandlers{
		tagger: tagger,
	}
}

// BuildMessageBody is a handler called to build a message body out of a list of extracted resources.
func (t *TaskHandlers) BuildMessageBody(ctx ProcessorContext, resourceModels []interface{}, groupSize int) model.MessageBody {
	pctx := ctx.(*ECSProcessorContext)
	models := make([]*model.ECSTask, 0, len(resourceModels))

	for _, m := range resourceModels {
		models = append(models, m.(*model.ECSTask))
	}

	awsAccountID, err := strconv.ParseInt(pctx.AWSAccountID, 10, 64)
	if err != nil {
		log.Errorf("failed to parse AWS account ID %s: %v", pctx.AWSAccountID, err)
	}

	return &model.CollectorECSTask{
		AwsAccountID: awsAccountID,
		ClusterName:  pctx.ClusterName,
		ClusterId:    pctx.ClusterID,
		Region:       pctx.Region,
		GroupId:      pctx.MsgGroupID,
		GroupSize:    int32(groupSize),
		Tasks:        models,
		Info:         pctx.SystemInfo,
		HostName:     pctx.Hostname,
		Tags:         ImmutableTagsJoin(pctx.Cfg.ExtraTags, pctx.GetCollectorTags()),
		AgentVersion: ctx.GetAgentVersion(),
	}
}

// ExtractResource is a handler called to extract the resource model out of a raw resource.
//
//nolint:revive // TODO(CAPP) Fix revive linter
func (t *TaskHandlers) ExtractResource(ctx ProcessorContext, resource interface{}) (resourceModel interface{}) {
	r := resource.(transformers.TaskWithContainers)
	return transformers.ExtractECSTask(r, t.tagger)
}

// ResourceList is a handler called to convert a list passed as a generic
// interface to a list of generic interfaces.
//
//nolint:revive // TODO(CAPP) Fix revive linter
func (t *TaskHandlers) ResourceList(ctx ProcessorContext, list interface{}) (resources []interface{}) {
	resourceList := list.([]transformers.TaskWithContainers)

	resources = make([]interface{}, 0, len(resourceList))

	for _, resource := range resourceList {
		resources = append(resources, resource)
	}

	return resources
}

// ResourceUID is a handler called to retrieve the resource UID.
//
//nolint:revive // TODO(CAPP) Fix revive linter
func (t *TaskHandlers) ResourceUID(ctx ProcessorContext, resource interface{}) types.UID {
	return types.UID(resource.(transformers.TaskWithContainers).Task.EntityID.ID)
}

// ResourceVersion sets and returns custom resource version for an ECS task.
//
//nolint:revive // TODO(CAPP) Fix revive linter
func (t *TaskHandlers) ResourceVersion(ctx ProcessorContext, resource, resourceModel interface{}) string {
	return resourceModel.(*model.ECSTask).ResourceVersion
}

// AfterMarshalling is a handler called after resource marshalling.
//
//nolint:revive // TODO(CAPP) Fix revive linter
func (h *TaskHandlers) AfterMarshalling(ctx ProcessorContext, resource, resourceModel interface{}, yaml []byte) (skip bool) {
	return
}

// ScrubBeforeExtraction is a handler called to redact the raw resource before
// it is extracted as an internal resource model.
//
//nolint:revive // TODO(CAPP) Fix revive linter
func (h *TaskHandlers) ScrubBeforeExtraction(ctx ProcessorContext, resource interface{}) {
}
