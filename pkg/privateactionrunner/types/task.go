// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package types

import (
	"encoding/json"
	"errors"
	"fmt"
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

	systemsOutput         SystemsOutput
	systemsOutputDisabled bool
}

// SystemsOutput is what a task returns to Datadog beside its action's result.
type SystemsOutput struct {
	// SealedOAuth2Tokens is an OAuth2 token response sealed to Datadog.
	SealedOAuth2Tokens []byte `json:"sealed_oauth2_tokens"`
}

// GetSealedOAuth2Tokens is nil-safe.
func (o *SystemsOutput) GetSealedOAuth2Tokens() []byte {
	if o == nil {
		return nil
	}
	return o.SealedOAuth2Tokens
}

// DisableSystemsOutput is called by runners that can't send the SystemsOutput with the task result.
func (task *Task) DisableSystemsOutput() {
	task.systemsOutputDisabled = true
}

// SystemsOutput is nil when the task's runner can't send one.
func (task *Task) SystemsOutput() *SystemsOutput {
	if task == nil || task.systemsOutputDisabled {
		return nil
	}
	return &task.systemsOutput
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
