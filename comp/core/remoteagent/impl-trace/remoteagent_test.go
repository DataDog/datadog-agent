// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package traceimpl

import (
	"context"
	"testing"
	"time"

	flarebuilder "github.com/DataDog/datadog-agent/comp/core/flare/builder"
	flaretypes "github.com/DataDog/datadog-agent/comp/core/flare/types"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	pbcore "github.com/DataDog/datadog-agent/pkg/proto/pbgo/core"
)

func newTestImpl(t *testing.T, providers ...func(context.Context, flarebuilder.FlareBuilder) error) *remoteagentImpl {
	t.Helper()

	fillers := make([]*flaretypes.FlareFiller, 0, len(providers))
	for _, p := range providers {
		fillers = append(fillers, flaretypes.NewFiller(p))
	}

	return &remoteagentImpl{
		log:             logmock.New(t),
		flareProviders:  fillers,
		providerTimeout: time.Second,
	}
}

func TestGetFlareFilesRunsProviders(t *testing.T) {
	resp, err := newTestImpl(t, func(_ context.Context, fb flarebuilder.FlareBuilder) error {
		return fb.AddFile("provider.txt", []byte("provider data"))
	}).GetFlareFiles(context.Background(), &pbcore.GetFlareFilesRequest{})
	if err != nil {
		t.Fatalf("GetFlareFiles returned an error: %v", err)
	}

	data, ok := resp.Files["provider.txt"]
	if !ok {
		t.Fatalf("expected provider.txt in the flare files, got %v", keys(resp.Files))
	}
	if string(data) != "provider data" {
		t.Errorf("expected provider.txt content %q, got %q", "provider data", data)
	}

	// The builder's own log file must come along.
	if _, ok := resp.Files["flare_creation.log"]; !ok {
		t.Errorf("expected a flare_creation.log file, got %v", keys(resp.Files))
	}
}

func keys(files map[string][]byte) []string {
	out := make([]string, 0, len(files))
	for k := range files {
		out = append(out, k)
	}
	return out
}
