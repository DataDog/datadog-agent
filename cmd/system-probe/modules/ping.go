// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package modules

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"

	pingcheck "github.com/DataDog/datadog-agent/pkg/networkdevice/pinger"
	"github.com/DataDog/datadog-agent/pkg/system-probe/api/module"
	sysconfigtypes "github.com/DataDog/datadog-agent/pkg/system-probe/config/types"
	"github.com/DataDog/datadog-agent/pkg/system-probe/utils"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

func init() { registerModule(Pinger) }

const (
	countParam    = "count"
	intervalParam = "interval"
	timeoutParam  = "timeout"
)

type pinger struct{}

// Pinger is a factory for NDMs Ping module
var Pinger = &module.Factory{
	Name: sysconfigtypes.PingModule,
	Fn: func(_ *sysconfigtypes.Config, _ module.FactoryDependencies) (module.Module, error) {
		return &pinger{}, nil
	},
	NeedsEBPF: func() bool {
		return false
	},
}

var _ module.Module = &pinger{}

// runPing is the ping function the handler calls; tests replace it.
var runPing = pingcheck.RunPing

func (p *pinger) GetStats() map[string]interface{} {
	return nil
}

func (p *pinger) Register(httpMux *module.Router) error {
	var runCounter atomic.Uint64

	httpMux.HandleFunc("/ping/{host}", func(w http.ResponseWriter, req *http.Request) {
		start := time.Now()
		id := utils.GetClientID(req)
		host := req.PathValue("host")

		count, err := getIntParam(countParam, req)
		if err != nil {
			log.Errorf("unable to run ping invalid count %s: %s", host, err)
			w.Write([]byte("invalid count"))
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		interval, err := getIntParam(intervalParam, req)
		if err != nil {
			log.Errorf("unable to run ping invalid interval %s: %s", host, err)
			w.Write([]byte("invalid interval"))
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		timeout, err := getIntParam(timeoutParam, req)
		if err != nil {
			log.Errorf("unable to run ping invalid timeout %s: %s", host, err)
			w.Write([]byte("invalid timeout"))
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		cfg := pingcheck.Config{
			UseRawSocket: true,
			Interval:     time.Duration(interval),
			Timeout:      time.Duration(timeout),
			Count:        count,
		}

		// Run ping using raw socket
		result, err := runPing(req.Context(), &cfg, host)
		if ctxErr := req.Context().Err(); ctxErr != nil && errors.Is(err, ctxErr) {
			log.Debugf("ping for host %s stopped: %s", host, err)
			return
		}
		if err != nil {
			log.Errorf("unable to run ping for host %s: %s", host, err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}

		resp, err := json.Marshal(result)
		if err != nil {
			log.Errorf("unable to marshall ping stats: %s", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, err = w.Write(resp)
		if err != nil {
			log.Errorf("unable to write ping response: %s", err)
		}

		runCount := runCounter.Add(1)
		logPingRequests(host, id, count, interval, timeout, runCount, start)
	})

	return nil
}

func (p *pinger) Close() {}

func logPingRequests(host string, client string, count int, interval int, timeout int, runCount uint64, start time.Time) {
	args := []interface{}{host, client, count, interval, timeout, runCount, time.Since(start)}
	msg := "Got request on /ping/%s?client_id=%s&count=%d&interval=%d&timeout=%d (count: %d): retrieved ping in %s"
	switch {
	case runCount <= 5, runCount%20 == 0:
		log.Infof(msg, args...)
	default:
		log.Debugf(msg, args...)
	}
}

func getIntParam(name string, req *http.Request) (int, error) {
	// only return an error if the param is present
	if req.URL.Query().Has(name) {
		return strconv.Atoi(req.URL.Query().Get(name))
	}

	return 0, nil
}
