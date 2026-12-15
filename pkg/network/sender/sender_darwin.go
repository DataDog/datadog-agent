// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package sender

func fetchServiceData(_ ConnectionsSource) (map[string][]string, map[uint32][]string, map[listenKey]int32) {
	return nil, nil, nil
}

func getProcessTags(_ int32, _ map[uint32][]string, _ func(int32) ([]string, error)) []string {
	return nil
}
