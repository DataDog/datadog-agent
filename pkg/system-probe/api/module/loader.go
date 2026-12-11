// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package module

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"runtime/pprof"
	"sync"
	"time"

	"github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	rcclient "github.com/DataDog/datadog-agent/comp/remote-config/rcclient/def"
	sysconfigtypes "github.com/DataDog/datadog-agent/pkg/system-probe/config/types"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

var l *loader

// ErrHostnameUnavailable marks a module creation error caused only by the hostname not being
// resolvable yet, e.g. because the core agent is not reachable. In split mode (cmd_socket_path
// set: system-probe in its own pod, possibly started before the core agent), the loader creates
// such modules again in the background once the hostname resolves. Factories wrap it with %w.
var ErrHostnameUnavailable = errors.New("hostname not available yet")

const (
	hostnameRetryInitialDelay = time.Second
	hostnameRetryMaxDelay     = 30 * time.Second
)

// hostnameWaitLogLimit rate-limits the "still waiting for the hostname" warning.
var hostnameWaitLogLimit = log.NewLogLimit(1, 10*time.Minute)

// retryOnHostname reports whether modules that failed with ErrHostnameUnavailable are
// created again later: only in split mode. Otherwise the failure is final, as before.
func retryOnHostname(deps FactoryDependencies) bool {
	return deps.CoreConfig != nil && deps.CoreConfig.GetString("cmd_socket_path") != ""
}

func init() {
	l = &loader{
		modules: make(map[sysconfigtypes.ModuleName]Module),
		errors:  make(map[sysconfigtypes.ModuleName]error),
		routers: make(map[sysconfigtypes.ModuleName]*Router),
	}
}

// loader is responsible for managing the lifecycle of each api.Module, which includes:
// * Module initialization;
// * Module termination;
// * Module telemetry consolidation;
type loader struct {
	sync.Mutex
	modules map[sysconfigtypes.ModuleName]Module
	errors  map[sysconfigtypes.ModuleName]error
	stats   map[string]any
	cfg     *sysconfigtypes.Config
	routers map[sysconfigtypes.ModuleName]*Router
	closed  bool

	statsUpdateTime  telemetry.Gauge
	statsUpdateCount telemetry.Counter
}

func (l *loader) forEachModule(fn func(name sysconfigtypes.ModuleName, mod Module)) {
	for name, mod := range l.modules {
		withModule(name, func() {
			fn(name, mod)
		})
	}
}

func (l *loader) configureTelemetry(tm telemetry.Component) {
	l.statsUpdateTime = tm.NewGauge("modules", "stats_update_time_seconds", []string{"module"}, "Time taken to update the stats, in seconds")
	l.statsUpdateCount = tm.NewCounter("modules", "stats_update_count", []string{"module"}, "Count of stats updates")
}

func withModule(name sysconfigtypes.ModuleName, fn func()) {
	pprof.Do(context.Background(), pprof.Labels("module", string(name)), func(_ context.Context) {
		fn()
	})
}

// Register a set of modules, which involves:
// * Initialization using the provided Factory;
// * Registering the HTTP endpoints of each module;
// * Register the gRPC server;
func Register(cfg *sysconfigtypes.Config, httpMux *http.ServeMux, factories []*Factory, rcclient rcclient.Component, deps FactoryDependencies) error {
	var enabledModulesFactories []*Factory
	for _, factory := range factories {
		if !cfg.ModuleIsEnabled(factory.Name) {
			log.Infof("module %s disabled", factory.Name)
			continue
		}
		enabledModulesFactories = append(enabledModulesFactories, factory)
	}

	if err := preRegister(cfg, rcclient, deps.Telemetry, enabledModulesFactories); err != nil {
		return fmt.Errorf("error in pre-register hook: %w", err)
	}

	var waitingForHostname []*Factory
	for _, factory := range enabledModulesFactories {
		var err error
		var module Module
		withModule(factory.Name, func() {
			module, err = factory.Fn(cfg, deps)
		})

		// In case a module failed to be started, do not make the whole `system-probe` abort.
		// Let `system-probe` run the other modules.
		if err != nil {
			l.moduleError(factory.Name, err)
			if errors.Is(err, ErrHostnameUnavailable) && retryOnHostname(deps) {
				log.Warnf("module %s waits for the hostname from the core agent and will be created once it resolves: %s", factory.Name, err)
				waitingForHostname = append(waitingForHostname, factory)
				continue
			}
			log.Errorf("error creating module %s: %s", factory.Name, err)
			continue
		}

		subRouter := NewRouter(string(factory.Name), httpMux)
		if err = module.Register(subRouter); err != nil {
			l.moduleError(factory.Name, err)
			log.Errorf("error registering HTTP endpoints for module %s: %s", factory.Name, err)
			continue
		}

		l.registerModule(factory.Name, module, subRouter)
		log.Infof("module %s started", factory.Name)
	}

	if err := postRegister(cfg, enabledModulesFactories); err != nil {
		return fmt.Errorf("error in post-register hook: %w", err)
	}

	l.Lock()
	l.cfg = cfg
	if len(l.modules) == 0 && len(waitingForHostname) == 0 {
		l.Unlock()
		return errors.New("no module could be loaded")
	}
	l.Unlock()

	l.configureTelemetry(deps.Telemetry)

	l.Lock()
	l.stats = make(map[string]any)
	l.forEachModule(func(name sysconfigtypes.ModuleName, mod Module) {
		go updateModuleStats(name, mod)
	})
	l.Unlock()
	go updateGlobalStats()

	// Started after the telemetry and the stats map are set up, which a late module uses.
	for _, factory := range waitingForHostname {
		go l.createWhenHostnameResolves(factory, cfg, httpMux, deps, hostnameRetryInitialDelay)
	}

	return nil
}

// createWhenHostnameResolves waits, with a capped exponential backoff and rate-limited
// logging, until the hostname resolves, then creates and registers the module. It gives up
// when the loader is closed or the module fails for another reason.
func (l *loader) createWhenHostnameResolves(factory *Factory, cfg *sysconfigtypes.Config, httpMux *http.ServeMux, deps FactoryDependencies, delay time.Duration) {
	for {
		time.Sleep(delay)
		delay = min(2*delay, hostnameRetryMaxDelay)
		if l.IsClosed() {
			return
		}

		if _, err := deps.Hostname.Get(context.Background()); err != nil {
			if hostnameWaitLogLimit.ShouldLog() {
				log.Warnf("module %s is still waiting for the hostname from the core agent: %s", factory.Name, err)
			} else {
				log.Debugf("module %s is still waiting for the hostname: %s", factory.Name, err)
			}
			continue
		}

		var err error
		var module Module
		withModule(factory.Name, func() {
			module, err = factory.Fn(cfg, deps)
		})
		if errors.Is(err, ErrHostnameUnavailable) {
			continue
		}
		if err != nil {
			l.moduleError(factory.Name, err)
			log.Errorf("error creating module %s: %s", factory.Name, err)
			return
		}

		subRouter := NewRouter(string(factory.Name), httpMux)
		if err = module.Register(subRouter); err != nil {
			l.moduleError(factory.Name, err)
			log.Errorf("error registering HTTP endpoints for module %s: %s", factory.Name, err)
			return
		}

		l.Lock()
		if l.closed {
			l.Unlock()
			subRouter.Unregister()
			module.Close()
			return
		}
		l.routers[factory.Name] = subRouter
		l.modules[factory.Name] = module
		delete(l.errors, factory.Name)
		l.Unlock()

		log.Infof("module %s started once the hostname resolved", factory.Name)
		// Register's postRegister already ran: free what this module loaded (e.g. BTF) again.
		postLateRegister(factory)
		go updateModuleStats(factory.Name, module)
		return
	}
}

func (l *loader) registerModule(name sysconfigtypes.ModuleName, module Module, subRouter *Router) {
	l.Lock()
	defer l.Unlock()
	l.routers[name] = subRouter
	l.modules[name] = module
}

func (l *loader) moduleError(name sysconfigtypes.ModuleName, err error) {
	l.Lock()
	defer l.Unlock()
	l.errors[name] = err
}

// IsLoaded returns whether the named module has successfully loaded
func IsLoaded(name sysconfigtypes.ModuleName) bool {
	l.Lock()
	defer l.Unlock()

	_, found := l.modules[name]
	return found
}

// GetStats returns the stats from all modules, namespaced by their names
func GetStats() map[string]any {
	l.Lock()
	defer l.Unlock()

	// Copy the stats map to avoid race conditions
	return maps.Clone(l.stats)
}

// Close each registered module
func Close() {
	l.Lock()
	defer l.Unlock()

	if l.closed {
		return
	}

	l.closed = true
	l.forEachModule(func(name sysconfigtypes.ModuleName, mod Module) {
		currentRouter, ok := l.routers[name]
		if ok {
			currentRouter.Unregister()
		}
		mod.Close()
		delete(l.modules, name)
	})
}

// IsClosed returns true if the loader is closed, thread-safe
func (l *loader) IsClosed() bool {
	l.Lock()
	defer l.Unlock()
	return l.closed
}

func updateModuleStats(name sysconfigtypes.ModuleName, mod Module) {
	nameStr := string(name)
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()

	for {
		if l.IsClosed() {
			return
		}

		startUpdateTs := time.Now()
		stats := mod.GetStats()
		updateTimeSeconds := time.Since(startUpdateTs).Seconds()
		l.statsUpdateTime.Set(updateTimeSeconds, nameStr)
		l.statsUpdateCount.Inc(nameStr)

		l.Lock()
		l.stats[nameStr] = stats
		l.Unlock()

		<-ticker.C
	}
}

func updateGlobalStats() {
	start := time.Now()
	lastUpdate := start
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()

	for {
		if l.IsClosed() {
			return
		}

		l.Lock()
		for name, err := range l.errors {
			l.stats[string(name)] = map[string]string{"Error": err.Error()}
		}

		l.stats["updated_at"] = time.Now().Unix()
		l.stats["delta_seconds"] = time.Since(lastUpdate).Seconds()
		l.stats["uptime"] = time.Since(start).String()
		l.Unlock()

		lastUpdate = time.Now()
		<-ticker.C
	}
}
