// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build !(linux && bpf)

package main

// Agentless mode needs dyninst's packages, which build with the bpf tag.

func agentlessRequested() bool { return false }

func runAgentless() error { return nil }
