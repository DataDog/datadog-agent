// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

package tracerprobes

import (
	"context"
	"fmt"
	"log"
	"runtime/debug"
	"time"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer/liveprobes"
	"github.com/google/uuid"

	"github.com/DataDog/datadog-agent/pkg/dyninst/object"
	"github.com/DataDog/datadog-agent/pkg/dyninst/symdb"
	symdbuploader "github.com/DataDog/datadog-agent/pkg/dyninst/symdb/uploader"
)

const symdbPath = "/symdb/v1/input"

var _ liveprobes.SymbolUploader = (*applier)(nil)

// SetSymbolUpload uploads the program's symbols to the Symbol Database, in
// the background, the first time it is enabled; as system-probe does, the
// symbols of the main module and of the other modules of its organization.
// Disabling it cancels an upload in progress.
func (a *applier) SetSymbolUpload(enabled bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !enabled {
		if a.symdbCancel != nil {
			a.symdbCancel()
			a.symdbCancel = nil
		}
		return
	}
	if a.symdbUploaded || a.symdbCancel != nil || a.stop == nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	a.symdbCancel = cancel
	env := a.env
	go func() {
		err := uploadSymbols(ctx, env)
		a.mu.Lock()
		defer a.mu.Unlock()
		if err == nil {
			a.symdbUploaded = true
		}
		if ctx.Err() == nil {
			a.symdbCancel = nil
		}
		cancel()
	}()
}

func uploadSymbols(ctx context.Context, env liveprobes.Env) (retErr error) {
	// A bug in the symbol extraction must not take the process down.
	defer func() {
		if r := recover(); r != nil {
			retErr = fmt.Errorf("panic: %v\n%s", r, debug.Stack())
			log.Printf("tracerprobes: symbol upload: %v", retErr)
		}
	}()
	start := time.Now()
	u := *env.AgentURL
	u.Path = symdbPath
	it := symdb.PackagesIterator("/proc/self/exe", object.NewInMemoryLoader(),
		symdb.ExtractOptions{Scope: symdb.ExtractScopeModulesFromSameOrg})
	enc, err := symdbuploader.NewBatchEncoder(u.String(),
		env.Service, env.Version, env.RuntimeID, uuid.New(),
		nil /* diskCache */, nil /* headers */)
	if err != nil {
		log.Printf("tracerprobes: symbol upload: %v", err)
		return err
	}
	defer func() { _ = enc.Close() }()
	st, err := symdbuploader.RunUploadLoop(ctx, enc, it, "", /* agentVersion */
		symdbuploader.DefaultFlushThresholdBytes)
	if err != nil {
		log.Printf("tracerprobes: symbol upload: %v", err)
		return err
	}
	bump(func(s *Stats) { s.SymbolUploads++ })
	log.Printf("tracerprobes: uploaded symbols: %d packages, %d functions, "+
		"%d chunks in %v", st.Packages, st.Functions, st.Batches,
		time.Since(start).Round(time.Millisecond))
	return nil
}
