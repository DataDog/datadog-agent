// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Command weblog is a cut-down copy of system-tests' Go net-http weblog that
// keeps only what the debugger scenarios use: the health check and the
// /debugger endpoints. debugger.go is system-tests' file, unchanged, so that
// the lines the tests probe stay where the tests expect them. With the bpf
// tag the tracer applies Live Debugger probes itself (tracerprobes.go), so the
// scenarios run without system-probe.
package main

import (
	"encoding/json"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
)

func main() {
	if err := tracer.Start(); err != nil {
		panic(err)
	}
	defer tracer.Stop()

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		w.Write([]byte("Hello world!\n"))
	})
	mux.HandleFunc("/healthcheck", healthcheck)

	var d DebuggerController
	mux.HandleFunc("/debugger/log", d.logProbe)
	mux.HandleFunc("/debugger/mix", d.mixProbe)
	mux.HandleFunc("/debugger/expression", d.expression)
	mux.HandleFunc("/debugger/budgets/{count}", func(w http.ResponseWriter, r *http.Request) {
		loops, _ := strconv.Atoi(r.PathValue("count"))
		d.budgets(w, r, loops)
	})
	mux.HandleFunc("/debugger/correlation", d.correlation)
	mux.HandleFunc("/debugger/correlation/loop/{count}", func(w http.ResponseWriter, r *http.Request) {
		loops, _ := strconv.Atoi(r.PathValue("count"))
		d.correlationLoop(w, r, loops)
	})

	srv := &http.Server{Addr: ":7777", Handler: traced(mux)}
	go func() {
		if err := srv.ListenAndServe(); err != http.ErrServerClosed {
			panic(err)
		}
	}()

	c := make(chan os.Signal, 1)
	signal.Notify(c, syscall.SIGTERM, syscall.SIGINT)
	<-c
	_ = srv.Close()
}

// healthcheck reports the library the way system-tests' weblogs do.
func healthcheck(w http.ResponseWriter, _ *http.Request) {
	version, err := os.ReadFile("SYSTEM_TESTS_LIBRARY_VERSION")
	if err != nil {
		http.Error(w, "can't read SYSTEM_TESTS_LIBRARY_VERSION", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status": "ok",
		"library": map[string]string{
			"name":    "golang",
			"version": strings.TrimSpace(string(version)),
		},
	})
}

// traced gives each request a web span, standing in for the contrib
// net/http integration, which lives in a module of its own.
func traced(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		span, ctx := tracer.StartSpanFromContext(r.Context(), "http.request",
			tracer.ResourceName(r.Method+" "+r.URL.Path),
			tracer.SpanType(ext.SpanTypeWeb),
			tracer.Tag(ext.HTTPMethod, r.Method),
			tracer.Tag(ext.HTTPURL, r.URL.Path),
		)
		defer span.Finish()
		h.ServeHTTP(w, r.WithContext(ctx))
	})
}
