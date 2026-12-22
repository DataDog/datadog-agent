// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

//go:build test && otlp && !serverless

package agentimpl

import (
	"context"
	"io"
	stdhttp "net/http"
	"net/http/httptest"
	"os"
	"strings"
	"time"

	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
)

func (suite *RestartTestSuite) TestEndpointSelectorFileCheckpointAcrossRestart() {
	received := make(chan string, 8)
	intake := httptest.NewServer(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(stdhttp.StatusBadRequest)
			return
		}
		received <- string(body)
		w.WriteHeader(stdhttp.StatusOK)
	}))
	suite.T().Cleanup(intake.Close)
	suite.configOverrides["logs_config.primary_endpoint"] = map[string]any{
		"experimental": map[string]any{"include_if": map[string]any{"ottl": `IsMatch(body, "^test log1")`}},
	}
	suite.configOverrides["logs_config.logs_dd_url"] = intake.URL
	suite.configOverrides["logs_config.api_key"] = "primary-key"
	cfg := configmock.New(suite.T())
	for key, value := range suite.configOverrides {
		cfg.SetInTest(key, value)
	}
	endpoints, err := buildHTTPEndpointsForRestart(cfg)
	suite.Require().NoError(err)
	agent, sources, _ := createTestAgent(suite, endpoints)
	agent.startPipeline()
	sources.AddSource(suite.source)
	id := "file:" + suite.testLogFile
	select {
	case body := <-received:
		suite.Contains(body, "test log1")
		suite.NotContains(body, "test log2")
	case <-time.After(10 * time.Second):
		suite.FailNow("filtered primary did not receive the matching record")
	}
	suite.Eventually(func() bool {
		return agent.auditor.GetOffset(id) == "21"
	}, 10*time.Second, 20*time.Millisecond)
	suite.Require().NoError(agent.restart(context.Background(), endpoints))
	fd, err := os.OpenFile(suite.testLogFile, os.O_APPEND|os.O_WRONLY, 0)
	suite.Require().NoError(err)
	_, err = fd.WriteString("test log1 after restart\n")
	suite.Require().NoError(err)
	suite.Require().NoError(fd.Close())
	select {
	case body := <-received:
		suite.Contains(body, "test log1 after restart")
	case <-time.After(10 * time.Second):
		suite.FailNow("rebuilt pipeline did not receive the new matching record")
	}
}

func (suite *RestartTestSuite) TestBestEffortSelectorOutageDoesNotHoldCheckpoint() {
	primary, optional := make(chan string, 8), make(chan string, 8)
	intake := func(received chan string, status int) string {
		server := httptest.NewServer(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				w.WriteHeader(stdhttp.StatusBadRequest)
				return
			}
			select {
			case received <- string(body):
			default:
			}
			w.WriteHeader(status)
		}))
		suite.T().Cleanup(server.Close)
		return server.URL
	}
	suite.configOverrides["logs_config.logs_dd_url"] = intake(primary, stdhttp.StatusOK)
	suite.configOverrides["logs_config.api_key"] = "primary-key"
	optionalURL := strings.TrimPrefix(intake(optional, stdhttp.StatusServiceUnavailable), "http://")
	suite.configOverrides["logs_config.additional_endpoints"] = []map[string]any{{
		"host": optionalURL, "api_key": "optional-key", "is_reliable": false, "use_ssl": false,
		"experimental": map[string]any{"include_if": map[string]any{"ottl": `IsMatch(body, "log2$")`}},
	}}
	cfg := configmock.New(suite.T())
	for key, value := range suite.configOverrides {
		cfg.SetInTest(key, value)
	}
	endpoints, err := buildHTTPEndpointsForRestart(cfg)
	suite.Require().NoError(err)
	agent, sources, _ := createTestAgent(suite, endpoints)
	agent.startPipeline()
	sources.AddSource(suite.source)
	id := "file:" + suite.testLogFile
	suite.Require().Eventually(func() bool { return agent.auditor.GetOffset(id) == "21" }, 10*time.Second, 20*time.Millisecond)
	primaryBody := ""
	deadline := time.After(10 * time.Second)
	for !strings.Contains(primaryBody, "test log1") || !strings.Contains(primaryBody, "test log2") {
		select {
		case body := <-primary:
			primaryBody += body
		case <-deadline:
			suite.FailNow("primary did not receive both records")
		}
	}
	select {
	case body := <-optional:
		suite.Contains(body, "test log2")
		suite.NotContains(body, "test log1")
	case <-deadline:
		suite.FailNow("optional endpoint did not receive the matching record")
	}
}
