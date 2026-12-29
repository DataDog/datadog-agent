// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024-present Datadog, Inc.

// Package hpflareextension defines the OpenTelemetry Extension implementation.
package hpflareextension

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"

	ipc "github.com/DataDog/datadog-agent/comp/core/ipc/def"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/component/componentstatus"
	"go.opentelemetry.io/collector/confmap"
	"go.opentelemetry.io/collector/extension/extensioncapabilities"
	"go.uber.org/zap"
	"go.yaml.in/yaml/v3"
)

var _ extensioncapabilities.ConfigSnapshotWatcher = (*DDExtension)(nil)
var _ http.Handler = (*DDExtension)(nil)

// Response is the response struct for API queries
type Response struct {
	Config string `json:"config"`
}

// DDExtension is a basic OpenTelemetry Collector extension.
type DDExtension struct {
	cfg *Config
	// config is written by NotifyConfigSnapshot while the server goroutine reads it.
	config    atomic.Pointer[string]
	telemetry component.TelemetrySettings
	server    *server
}

// NotifyConfigSnapshot implements the ConfigSnapshotWatcher interface, which allows this extension
// to be notified of the Collector's effective configuration. See interface:
// https://github.com/open-telemetry/opentelemetry-collector/blob/v0.165.0/extension/extensioncapabilities/interfaces.go#L88-L95.
// This method is called during the startup process by the Collector's Service right after
// calling Start.
func (ext *DDExtension) NotifyConfigSnapshot(_ context.Context, configSnapshot extensioncapabilities.ConfigSnapshot) error {
	var conf *confmap.Conf
	if configSnapshot != nil {
		conf = configSnapshot.Effective()
	}
	if conf == nil {
		msg := "received a nil config in ddExtension.NotifyConfigSnapshot"
		return errors.New(msg)
	}
	var err error
	confMap := conf.ToStringMap()
	enhancedBytes, err := yaml.Marshal(confMap)
	if err != nil {
		return err
	}
	config := string(enhancedBytes)
	ext.config.Store(&config)
	return nil
}

// NewExtension creates a new instance of the extension.
func NewExtension(cfg *Config, ipcComp ipc.Component, telemetry component.TelemetrySettings) (*DDExtension, error) {
	ext := &DDExtension{
		cfg:       cfg,
		telemetry: telemetry,
	}
	ext.server = newServer(cfg.HTTPConfig.NetAddr.Endpoint, ext, ipcComp)
	return ext, nil
}

func (ext *DDExtension) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	var config string
	if c := ext.config.Load(); c != nil {
		config = *c
	}
	j, err := json.MarshalIndent(Response{
		Config: config,
	}, "", "  ")
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprintf(w, "Unable to marshal output: %v\n", err)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	fmt.Fprint(w, string(j))
}

// Start is called when the extension is started.
func (ext *DDExtension) Start(_ context.Context, host component.Host) error {
	ext.telemetry.Logger.Info("Starting DD Extension HTTP server", zap.String("url", ext.cfg.HTTPConfig.NetAddr.Endpoint))

	// Bind in Start so that the collector gets the error, and so that an extension that does not start holds no port.
	if err := ext.server.listen(); err != nil {
		return fmt.Errorf("hpflare extension could not listen on %s: %w", ext.cfg.HTTPConfig.NetAddr.Endpoint, err)
	}

	go func() {
		if err := ext.server.serve(); err != nil && err != http.ErrServerClosed {
			componentstatus.ReportStatus(host, componentstatus.NewFatalErrorEvent(err))
			ext.telemetry.Logger.Info("DD Extension HTTP could not start", zap.String("err", err.Error()))
		}
	}()

	return nil
}

// Shutdown is called when the extension is shut down.
func (ext *DDExtension) Shutdown(ctx context.Context) error {
	return ext.server.shutdown(ctx)
}
