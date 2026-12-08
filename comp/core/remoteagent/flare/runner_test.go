// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package flare

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	flarehelpers "github.com/DataDog/datadog-agent/comp/core/flare/helpers"
	flaretypes "github.com/DataDog/datadog-agent/comp/core/flare/types"
	logdef "github.com/DataDog/datadog-agent/comp/core/log/def"
)

// synctestLogger is a no-op logger: the seelog-based mock logger doesn't
// survive a testing/synctest bubble.
type synctestLogger struct{}

func (synctestLogger) Trace(...interface{})          {}
func (synctestLogger) Tracef(string, ...interface{}) {}
func (synctestLogger) Debug(...interface{})          {}
func (synctestLogger) Debugf(string, ...interface{}) {}
func (synctestLogger) Info(...interface{})           {}
func (synctestLogger) Infof(string, ...interface{})  {}
func (synctestLogger) Flush()                        {}

func (l synctestLogger) Warn(v ...interface{}) error { return errors.New(fmt.Sprint(v...)) }
func (l synctestLogger) Warnf(format string, params ...interface{}) error {
	return fmt.Errorf(format, params...)
}
func (l synctestLogger) Error(v ...interface{}) error { return errors.New(fmt.Sprint(v...)) }
func (l synctestLogger) Errorf(format string, params ...interface{}) error {
	return fmt.Errorf(format, params...)
}
func (l synctestLogger) Critical(v ...interface{}) error { return errors.New(fmt.Sprint(v...)) }
func (l synctestLogger) Criticalf(format string, params ...interface{}) error {
	return fmt.Errorf(format, params...)
}

var _ logdef.Component = synctestLogger{}

func TestRunProviders(t *testing.T) {
	logger := synctestLogger{}

	ok := flaretypes.NewFiller(func(_ context.Context, fb flaretypes.FlareBuilder) error {
		return fb.AddFile("ok.txt", []byte("ok"))
	})
	failing := flaretypes.NewFiller(func(_ context.Context, _ flaretypes.FlareBuilder) error {
		return errTest("provider failure")
	})
	later := flaretypes.NewFiller(func(_ context.Context, fb flaretypes.FlareBuilder) error {
		return fb.AddFile("later.txt", []byte("later"))
	})

	// The providers run in a synctest bubble: the 10ms provider timeout
	// elapses in virtual time, so a busy test runner can't make the fast
	// providers miss their deadline.
	synctest.Test(t, func(t *testing.T) {
		// Block the slow provider on a test-controlled channel so the timeout is
		// deterministic (unlike blocking on ctx.Done, which races with the
		// timeout). The channel must be created inside the bubble: a goroutine
		// blocked on an object from outside it is never durably blocked, which
		// keeps the bubble's clock from advancing.
		release := make(chan struct{})
		slow := flaretypes.NewFiller(func(_ context.Context, _ flaretypes.FlareBuilder) error {
			<-release
			return nil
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
	})
}

type errTest string

func (e errTest) Error() string { return string(e) }

func TestCollect(t *testing.T) {
	provider := flaretypes.NewFiller(func(_ context.Context, fb flaretypes.FlareBuilder) error {
		return fb.AddFile("collect.txt", []byte("collected"))
	})

	files, err := Collect(context.Background(), synctestLogger{}, []*flaretypes.FlareFiller{provider}, time.Second)
	if err != nil {
		t.Fatalf("Collect returned an error: %v", err)
	}
	if string(files["collect.txt"]) != "collected" {
		t.Errorf("expected collect.txt with %q, got %v", "collected", files)
	}
}
