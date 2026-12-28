// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package test

import (
	"errors"
	"sync"
	"testing"
)

func TestAgentRunnerExited(t *testing.T) {
	cases := []struct {
		name    string
		wantErr error
	}{
		{name: "error exit", wantErr: errors.New("exit status 66")},
		{name: "clean exit", wantErr: nil},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var runner agentRunner

			if exited, err := runner.Exited(); exited || err != nil {
				t.Fatalf("before start: Exited() = (%v, %v), want (false, nil)", exited, err)
			}

			release := make(chan struct{})
			done := runner.watchExit(42, func() error {
				<-release
				return tc.wantErr
			})

			if exited, err := runner.Exited(); exited || err != nil {
				t.Fatalf("while running: Exited() = (%v, %v), want (false, nil)", exited, err)
			}

			// Poll concurrently across the exit transition to verify synchronization under -race.
			var transWG sync.WaitGroup
			for range 8 {
				transWG.Go(func() {
					for {
						exited, err := runner.Exited()
						if exited {
							if err != tc.wantErr {
								t.Errorf("during transition: Exited() err = %v, want %v", err, tc.wantErr)
							}
							return
						}
					}
				})
			}
			close(release)
			<-done
			transWG.Wait()

			// Sequential repeated calls must all return the same exit result.
			for i := range 5 {
				exited, err := runner.Exited()
				if !exited || err != tc.wantErr {
					t.Fatalf("sequential call %d: Exited() = (%v, %v), want (true, %v)", i, exited, err, tc.wantErr)
				}
			}

			// Concurrent repeated calls must all observe the same exit result.
			var wg sync.WaitGroup
			for range 32 {
				wg.Go(func() {
					for range 100 {
						exited, err := runner.Exited()
						if !exited || err != tc.wantErr {
							t.Errorf("concurrent call: Exited() = (%v, %v), want (true, %v)", exited, err, tc.wantErr)
							return
						}
					}
				})
			}
			wg.Wait()
		})
	}
}
