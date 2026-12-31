// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package processor

// BaseHandlers implements the handlers that do nothing for a resource type.
type BaseHandlers struct{}

//nolint:revive // TODO(CAPP) Fix revive linter
func (BaseHandlers) EnrichModel(ctx ProcessorContext, resource, resourceModel interface{}) (skip bool) {
	return
}

//nolint:revive // TODO(CAPP) Fix revive linter
func (BaseHandlers) BeforeMarshalling(ctx ProcessorContext, resource, resourceModel interface{}) (skip bool) {
	return
}

//nolint:revive // TODO(CAPP) Fix revive linter
func (BaseHandlers) ScrubBeforeMarshalling(ctx ProcessorContext, resource interface{}) {}

//nolint:revive // TODO(CAPP) Fix revive linter
func (BaseHandlers) GetNodeName(ctx ProcessorContext, resource interface{}) string {
	return ""
}

//nolint:revive // TODO(CAPP) Fix revive linter
func (BaseHandlers) GetMetadataTags(ctx ProcessorContext, resource interface{}) []string {
	return nil
}
