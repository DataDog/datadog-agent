// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package flare

import (
	"context"
	"strings"
	"testing"
	"time"

	flarehelpers "github.com/DataDog/datadog-agent/comp/core/flare/helpers"
	flaretypes "github.com/DataDog/datadog-agent/comp/core/flare/types"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
)

func TestRunProviders(t *testing.T) {
	logger := logmock.New(t)

	ok := flaretypes.NewFiller(func(_ context.Context, fb flaretypes.FlareBuilder) error {
		return fb.AddFile("ok.txt", []byte("ok"))
	})
	failing := flaretypes.NewFiller(func(_ context.Context, _ flaretypes.FlareBuilder) error {
		return errTest("provider failure")
	})
	// Block on a test-controlled channel so the timeout is deterministic
	// (unlike blocking on ctx.Done, which races with the timeout).
	release := make(chan struct{})
	slow := flaretypes.NewFiller(func(_ context.Context, _ flaretypes.FlareBuilder) error {
		<-release
		return nil
	})
	later := flaretypes.NewFiller(func(_ context.Context, fb flaretypes.FlareBuilder) error {
		return fb.AddFile("later.txt", []byte("later"))
	})

	fb, err := flarehelpers.NewMemoryFlareBuilder(flaretypes.FlareArgs{})
	if err != nil {
		t.Fatal(err)
	}
	RunProviders(context.Background(), logger, fb, []*flaretypes.FlareFiller{ok, failing, slow, later}, 10*time.Millisecond)
	close(release)

	files := fb.Files()
	if _, ok := files["ok.txt"]; !ok {
		t.Errorf("expected ok.txt in the flare files, got %v", files)
	}
	if _, ok := files["later.txt"]; !ok {
		t.Errorf("a failing or timed out provider must not stop the others, missing later.txt in %v", files)
	}

	logContent := string(files["flare_creation.log"])
	if !strings.Contains(logContent, "timedout") {
		t.Errorf("expected a timeout entry in the flare log, got:\n%s", logContent)
	}
	if !strings.Contains(logContent, "provider failure") {
		t.Errorf("expected the provider error in the flare log, got:\n%s", logContent)
	}
}

type errTest string

func (e errTest) Error() string { return string(e) }

func TestCollect(t *testing.T) {
	provider := flaretypes.NewFiller(func(_ context.Context, fb flaretypes.FlareBuilder) error {
		return fb.AddFile("collect.txt", []byte("collected"))
	})

	files, err := Collect(context.Background(), logmock.New(t), []*flaretypes.FlareFiller{provider}, time.Second)
	if err != nil {
		t.Fatalf("Collect returned an error: %v", err)
	}
	if string(files["collect.txt"]) != "collected" {
		t.Errorf("expected collect.txt with %q, got %v", "collected", files)
	}
}
