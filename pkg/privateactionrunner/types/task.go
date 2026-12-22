// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package types

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	actionsclientpb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/privateactionrunner/actionsclient"
	privateactionspb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/privateactionrunner/privateactions"
)

type Task struct {
	Data struct {
		ID         string      `json:"id,omitempty"`
		Type       string      `json:"type,omitempty"`
		Attributes *Attributes `json:"attributes,omitempty"`
	} `json:"data,omitempty"`
	Raw []byte `json:"-"`

	oauth2Tokens *oauth2TokenSink
}

// oauth2TokenSink holds the sealed OAuth2 token response a task produced.
type oauth2TokenSink struct {
	mu     sync.Mutex
	sealed []byte

	refreshOnce  sync.Once
	refreshToken string
	refreshErr   error
}

var errNoOAuth2TokenSink = errors.New("the runner does not return OAuth2 tokens for this task")

// EnableOAuth2TokenSink is called by runners that return SealedOAuth2Tokens
// with the task result. Actions must not consume a refresh token otherwise,
// since a rotated refresh token would be lost.
func (task *Task) EnableOAuth2TokenSink() {
	task.oauth2Tokens = &oauth2TokenSink{}
}

// CanReturnOAuth2Tokens reports whether the runner returns SealedOAuth2Tokens.
func (task *Task) CanReturnOAuth2Tokens() bool {
	return task.oauth2Tokens != nil
}

// SetSealedOAuth2Tokens records the sealed token response. The first one wins:
// a later refresh in the same task reuses the refresh token the first consumed.
func (task *Task) SetSealedOAuth2Tokens(sealed []byte) {
	if task.oauth2Tokens == nil {
		return
	}
	task.oauth2Tokens.mu.Lock()
	defer task.oauth2Tokens.mu.Unlock()
	if task.oauth2Tokens.sealed == nil {
		task.oauth2Tokens.sealed = sealed
	}
}

// RefreshOAuth2Once runs refresh at most once per task and gives every caller its result,
// so a task never spends a refresh token twice.
func (task *Task) RefreshOAuth2Once(refresh func() (string, error)) (string, error) {
	sink := task.oauth2Tokens
	if sink == nil {
		return "", errNoOAuth2TokenSink
	}
	sink.refreshOnce.Do(func() { sink.refreshToken, sink.refreshErr = refresh() })
	return sink.refreshToken, sink.refreshErr
}

// SealedOAuth2Tokens returns the sealed token response, or nil if there is none.
func (task *Task) SealedOAuth2Tokens() []byte {
	if task == nil || task.oauth2Tokens == nil {
		return nil
	}
	task.oauth2Tokens.mu.Lock()
	defer task.oauth2Tokens.mu.Unlock()
	return task.oauth2Tokens.sealed
}

type Attributes struct {
	Name                  string                                          `json:"name"`
	BundleID              string                                          `json:"bundle_id"`
	ExecutionFQN          string                                          `json:"execution_fqn,omitempty"`
	SecDatadogHeaderValue string                                          `json:"sec_datadog_header_value"`
	Inputs                map[string]interface{}                          `json:"inputs"`
	Client                actionsclientpb.Client                          `json:"client"`
	OrgId                 int64                                           `json:"org_id"`
	JobId                 string                                          `json:"job_id"`
	SignedEnvelope        *privateactionspb.RemoteConfigSignatureEnvelope `json:"signed_envelope"`
	ConnectionInfo        *privateactionspb.ConnectionInfo                `json:"connection_info"`
	TraceId               uint64                                          `json:"trace_id,omitempty"`
	SpanId                uint64                                          `json:"span_id,omitempty"`
	// SystemInputs carries backend-resolved policy and other backend-provided
	// inputs, separate from user-provided action inputs.
	SystemInputs    *privateactionspb.SystemInputs `json:"system_inputs,omitempty"`
	VerificationKey *TaskVerificationKey           `json:"-"`
	// ExpirationTime is the signed task expiration, set once the envelope is verified.
	ExpirationTime time.Time `json:"-"`
}

func (task *Task) GetFQN() string {
	return fmt.Sprintf("%s.%s", task.Data.Attributes.BundleID, task.Data.Attributes.Name)
}

// GetExecutionFQN returns the signed execution target, falling back to the public FQN for older tasks.
func (task *Task) GetExecutionFQN() string {
	if task.Data.Attributes.ExecutionFQN != "" {
		return task.Data.Attributes.ExecutionFQN
	}
	return task.GetFQN()
}

func (task *Task) Validate() error {
	if task == nil || task.Data.Attributes == nil {
		return errors.New("empty task provided")
	}
	if task.Data.Attributes.JobId == "" {
		return errors.New("no JobId provided")
	}
	return nil
}

func ExtractInputs[T any](task *Task) (T, error) {
	var res T
	jsonInputs, err := json.Marshal(task.Data.Attributes.Inputs)
	if err != nil {
		return res, fmt.Errorf("error marshaling inputs to JSON: %w, inputs: %v", err, task.Data.Attributes.Inputs)
	}
	if err := json.Unmarshal(jsonInputs, &res); err != nil {
		return res, fmt.Errorf("error unmarshaling inputs from JSON: %w, inputs: %s", err, string(jsonInputs))
	}
	return res, nil
}
