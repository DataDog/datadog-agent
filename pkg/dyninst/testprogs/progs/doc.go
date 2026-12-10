// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package progs anchors the workspace module containing dyninst's fixture
// applications. Their libraries resolve through the Agent's shared dependency
// graph; Bazel selects a Go compiler separately for each fixture.
package progs
