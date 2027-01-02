// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package workloadmetaimpl

import (
	"context"
	"net/http"
	"sync"
	"time"

	api "github.com/DataDog/datadog-agent/comp/api/api/def"
	"github.com/DataDog/datadog-agent/comp/core/config"
	flaretypes "github.com/DataDog/datadog-agent/comp/core/flare/types"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	wmdef "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	"github.com/DataDog/datadog-agent/pkg/util/common"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
	httputils "github.com/DataDog/datadog-agent/pkg/util/http"
)

// pullInfo holds per-collector pull state.
type pullInfo struct {
	ongoingSince  time.Time // zero if not in progress
	lastPullStart time.Time
	interval      time.Duration
}

// store is a central storage of metadata about workloads. A workload is any
// unit of work being done by a piece of software, like a process, a container,
// a kubernetes pod, or a task in any cloud provider.
type workloadmeta struct {
	log    log.Component
	config config.Component

	// Store related
	storeMut sync.RWMutex
	store    map[wmdef.Kind]map[string]*cachedEntity // store[entity.Kind][entity.ID] = &cachedEntity{}

	// Protected by storeMut and updated atomically with the merged Workloads.
	kueueWorkloadsByJob map[kueueJob]map[string]struct{}

	subscribersMut sync.RWMutex
	subscribers    []subscriber

	collectorMut          sync.RWMutex
	candidates            map[string]wmdef.Collector
	collectors            map[string]wmdef.Collector
	collectorsInitialized wmdef.CollectorStatus

	// stopCancel cancels the context passed to start(), stopping all background goroutines.
	stopCancel context.CancelFunc
	// startWg tracks background goroutines spawned by start() so OnStop can wait for them to exit.
	startWg sync.WaitGroup

	// firstCollectorReady is closed when collector startup is resolved: at least
	// one collector has started, or all candidates have been processed without any
	// starting (e.g. no collector is applicable to the environment).
	firstCollectorReady     chan struct{}
	firstCollectorReadyOnce sync.Once

	eventCh chan []wmdef.CollectorEvent

	unexpectedSourceCh chan wmdef.Source

	pullsMut sync.Mutex
	pulls    map[string]*pullInfo

	completeness *completenessTracker
}

// Dependencies defines the dependencies of the workloadmeta component.
type Dependencies struct {
	Lc compdef.Lifecycle

	Log     log.Component
	Config  config.Component
	Catalog wmdef.CollectorList `group:"workloadmeta"`

	Params wmdef.Params
}

// Provider contains components provided by workloadmeta constructor.
type Provider struct {
	Comp          wmdef.Component
	FlareProvider flaretypes.Provider
	Endpoint      api.AgentEndpointProvider
}

// NewComponent creates a new workloadmeta component.
func NewComponent(deps Dependencies) Provider {
	candidates := make(map[string]wmdef.Collector)
	for _, c := range fxutil.GetAndFilterGroup(deps.Catalog) {
		if (c.GetTargetCatalog() & deps.Params.AgentType) > 0 {
			candidates[c.GetID()] = c
		}
	}

	wm := &workloadmeta{
		log:    deps.Log,
		config: deps.Config,

		store:                 make(map[wmdef.Kind]map[string]*cachedEntity),
		kueueWorkloadsByJob:   make(map[kueueJob]map[string]struct{}),
		candidates:            candidates,
		collectors:            make(map[string]wmdef.Collector),
		eventCh:               make(chan []wmdef.CollectorEvent, eventChBufferSize),
		unexpectedSourceCh:    make(chan wmdef.Source, len(collectorSources)),
		pulls:                 make(map[string]*pullInfo),
		collectorsInitialized: wmdef.CollectorsNotStarted,
		completeness:          newCompletenessTracker(deps.Params.AgentType, deps.Config),
	}

	for id, source := range collectorSources {
		if _, ok := candidates[id]; !ok {
			wm.completeness.removeSource(source)
		}
	}

	deps.Lc.Append(compdef.Hook{OnStart: func(_ context.Context) error {
		var err error

		mainCtx, _ := common.GetMainCtxCancel()
		ctx, cancel := context.WithCancel(mainCtx)
		wm.stopCancel = cancel

		if deps.Params.InitHelper != nil {
			err = deps.Params.InitHelper(ctx, wm, deps.Config)
			if err != nil {
				cancel()
				return err
			}
		}
		wm.start(ctx)
		return nil
	}})
	deps.Lc.Append(compdef.Hook{OnStop: func(context.Context) error {
		if wm.stopCancel != nil {
			wm.stopCancel()
			wm.startWg.Wait()
		}
		return nil
	}})

	return Provider{
		Comp:          wm,
		FlareProvider: flaretypes.NewProvider(wm.fillFlare),
		Endpoint:      api.NewAgentEndpointProvider(wm.writeResponse, "/workload-list", "GET"),
	}
}

func (w *workloadmeta) writeResponse(writer http.ResponseWriter, r *http.Request) {
	params := r.URL.Query()

	jsonDump, err := wmdef.BuildWorkloadResponse(
		w,
		params.Get("verbose") == "true",
		params.Get("search"),
		params.Get("format") == "json",
	)
	if err != nil {
		httputils.SetJSONError(writer, w.log.Errorf("Unable to build workload list response: %v", err), 500)
		return
	}

	writer.Header().Set("Content-Type", "application/json")
	writer.Write(jsonDump)
}
