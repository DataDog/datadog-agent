// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

package agentprobes

import (
	"context"
	"fmt"
	"log"
	"net/url"
	"os"
	"runtime/debug"
	"time"

	"github.com/google/uuid"

	"github.com/DataDog/datadog-agent/pkg/dyninst/object"
	"github.com/DataDog/datadog-agent/pkg/dyninst/symdb"
	symdbuploader "github.com/DataDog/datadog-agent/pkg/dyninst/symdb/uploader"
	"github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/handoff"
	"github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/internal/binfo"
)

const symdbPath = "/symdb/v1/input"

// setSymbolUpload uploads the program's symbols to the Symbol Database, in
// the background, the first time it is enabled; as system-probe does, the
// symbols of the main module and of the other modules of its organization.
// Disabling it cancels an upload in progress.
func (a *process) setSymbolUpload(enabled bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !enabled {
		if a.symdbCancel != nil {
			a.symdbCancel()
			a.symdbCancel = nil
		}
		return
	}
	if a.symdbUploaded || a.symdbCancel != nil {
		return
	}
	select {
	case <-a.stop:
		return
	default:
	}
	// The upload reads the executable through a descriptor of its own:
	// closing the process closes the connection's, and the number could
	// then name another file by the time the upload opens it.
	f, err := os.Open(a.conn.ExePath())
	if err != nil {
		log.Printf("agentprobes: symbol upload: %v", err)
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	a.symdbCancel = cancel
	h, exe, agent := a.hello, fmt.Sprintf("/proc/self/fd/%d", f.Fd()), *a.cfg.AgentURL
	go func() {
		defer f.Close()
		err := uploadSymbols(ctx, h, exe, agent)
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

func uploadSymbols(ctx context.Context, h handoff.Hello, exe string,
	u url.URL) (retErr error) {
	// A bug in the symbol extraction must not take the agent down.
	defer func() {
		if r := recover(); r != nil {
			retErr = fmt.Errorf("panic: %v\n%s", r, debug.Stack())
			log.Printf("agentprobes: symbol upload: %v", retErr)
		}
	}()
	start := time.Now()
	// The executable is the target's: the same limits apply as to the
	// agent's own reads of it.
	if err := binfo.Check(exe); err != nil {
		log.Printf("agentprobes: symbol upload: %v", err)
		return err
	}
	u.Path = symdbPath
	it := symdb.PackagesIterator(exe, object.NewInMemoryLoader(),
		symdb.ExtractOptions{Scope: symdb.ExtractScopeModulesFromSameOrg})
	enc, err := symdbuploader.NewBatchEncoder(u.String(),
		h.Service, h.AppVersion, h.RuntimeID, uuid.New(),
		nil /* diskCache */, nil /* headers */)
	if err != nil {
		log.Printf("agentprobes: symbol upload: %v", err)
		return err
	}
	defer func() { _ = enc.Close() }()
	st, err := symdbuploader.RunUploadLoop(ctx, enc, it, "", /* agentVersion */
		symdbuploader.DefaultFlushThresholdBytes)
	if err != nil {
		log.Printf("agentprobes: symbol upload: %v", err)
		return err
	}
	bump(func(s *Stats) { s.SymbolUploads++ })
	log.Printf("agentprobes: uploaded symbols: %d packages, %d functions, "+
		"%d chunks in %v", st.Packages, st.Functions, st.Batches,
		time.Since(start).Round(time.Millisecond))
	return nil
}
