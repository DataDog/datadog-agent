// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package taskverifier

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"testing"
	"time"

	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	privateactionspb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/privateactionrunner/privateactions"
)

type staticKeysManager struct {
	keys  map[string]types.DecodedKey
	proof *types.DirectorKeyProof
}

func (m *staticKeysManager) Start(context.Context) {}
func (m *staticKeysManager) GetKey(id string) (types.DecodedKey, *types.DirectorKeyProof) {
	return m.keys[id], m.proof
}
func (m *staticKeysManager) WaitForReady() {}

func TestSignedEnvelopeVerifierAttachesAuthenticatedPublicKey(t *testing.T) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	expiration := time.Now().Add(time.Minute).Truncate(time.Second)
	pbTask := &privateactionspb.PrivateActionTask{
		OrgId:          42,
		TaskId:         "task-id",
		BundleId:       "com.datadoghq.helm",
		ActionName:     "addRepo",
		ExecutionFqn:   "com.datadoghq.authoredscripts.helm.addRepo",
		Inputs:         &structpb.Struct{},
		ConnectionInfo: &privateactionspb.ConnectionInfo{RunnerId: "runner-id"},
		ExpirationTime: timestamppb.New(expiration),
	}
	data, err := proto.Marshal(pbTask)
	require.NoError(t, err)
	digest := sha256.Sum256(data)
	task := &types.Task{}
	task.Data.Attributes = &types.Attributes{ExecutionFQN: "com.datadoghq.other.action", SignedEnvelope: &privateactionspb.RemoteConfigSignatureEnvelope{
		Data: data, HashType: privateactionspb.HashType_SHA256,
		Signatures: []*privateactionspb.Signature{{
			KeyId: "key-id", KeyType: privateactionspb.KeyType_ED25519,
			Signature: ed25519.Sign(private, digest[:]),
		}},
	}}
	directorProof := &types.DirectorKeyProof{TargetPath: "datadog/42/AP_RUNNER_KEYS/key-id/config"}
	verifier := &signedEnvelopeTaskVerifier{
		keysManager: &staticKeysManager{keys: map[string]types.DecodedKey{
			"key-id": &types.ED25519Key{KeyType: types.KeyTypeED25519, Key: public},
		}, proof: directorProof},
		orgID:    42,
		runnerID: "runner-id",
	}

	got, err := verifier.UnwrapTask(task)

	require.NoError(t, err)
	require.NotNil(t, got)
	require.NotNil(t, got.Data.Attributes)
	assert.Equal(t, "com.datadoghq.helm.addRepo", got.GetFQN())
	assert.Equal(t, pbTask.ExecutionFqn, got.Data.Attributes.ExecutionFQN)
	require.NotNil(t, got.Data.Attributes.VerificationKey)
	assert.Equal(t, "key-id", got.Data.Attributes.VerificationKey.ID)
	assert.Equal(t, types.KeyTypeED25519, got.Data.Attributes.VerificationKey.KeyType)
	assert.Contains(t, got.Data.Attributes.VerificationKey.PEM, "BEGIN PUBLIC KEY")
	assert.Equal(t, directorProof, got.Data.Attributes.VerificationKey.DirectorProof)
	assert.True(t, expiration.Equal(got.Data.Attributes.ExpirationTime))
}

func TestMapPbTaskToStructMapsRemoteActionPolicyFields(t *testing.T) {
	task := &privateactionspb.PrivateActionTask{
		ActionName: "runCommand",
		BundleId:   "com.datadoghq.remoteaction.rshell",
		OrgId:      42,
		TaskId:     "task-id",
		Inputs:     &structpb.Struct{},
		SystemInputs: &privateactionspb.SystemInputs{
			Input: &privateactionspb.SystemInputs_RemoteAction{
				RemoteAction: &privateactionspb.RemoteAction{
					AllowedCommands: []string{"rshell:cat"},
					AllowedPaths:    []string{"/host/var/log"},
				},
			},
		},
	}

	got := mapPbTaskToStruct(task)

	assert.Equal(t, "task-id", got.Data.ID)
	assert.Equal(t, "runCommand", got.Data.Attributes.Name)
	require.NotNil(t, got.Data.Attributes.SystemInputs)
	remoteAction := got.Data.Attributes.SystemInputs.GetRemoteAction()
	require.NotNil(t, remoteAction)
	assert.Equal(t, []string{"rshell:cat"}, remoteAction.AllowedCommands)
	assert.Equal(t, []string{"/host/var/log"}, remoteAction.AllowedPaths)
}

func TestMapPbTaskToStructEmptyRemoteActionPolicyFields(t *testing.T) {
	got := mapPbTaskToStruct(&privateactionspb.PrivateActionTask{Inputs: &structpb.Struct{}})

	assert.Nil(t, got.Data.Attributes.SystemInputs)
	assert.Empty(t, got.Data.Attributes.ExecutionFQN)
}

func TestTaskVerifierRejectsUnsignedTask(t *testing.T) {
	task := &types.Task{}
	task.Data.Attributes = &types.Attributes{}

	_, err := NewTaskVerifier(nil, 0, "").UnwrapTask(task)

	require.ErrorContains(t, err, "task is missing signed envelope")
}

func TestTaskVerifierRejectsSignedTaskWithoutConnectionInfo(t *testing.T) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	data, err := proto.Marshal(&privateactionspb.PrivateActionTask{
		OrgId:          42,
		TaskId:         "task-id",
		Inputs:         &structpb.Struct{},
		ExpirationTime: timestamppb.New(time.Now().Add(time.Minute)),
	})
	require.NoError(t, err)
	digest := sha256.Sum256(data)
	task := &types.Task{}
	task.Data.Attributes = &types.Attributes{SignedEnvelope: &privateactionspb.RemoteConfigSignatureEnvelope{
		Data: data, HashType: privateactionspb.HashType_SHA256,
		Signatures: []*privateactionspb.Signature{{
			KeyId: "key-id", KeyType: privateactionspb.KeyType_ED25519,
			Signature: ed25519.Sign(private, digest[:]),
		}},
	}}
	verifier := &signedEnvelopeTaskVerifier{
		keysManager: &staticKeysManager{keys: map[string]types.DecodedKey{
			"key-id": &types.ED25519Key{KeyType: types.KeyTypeED25519, Key: public},
		}},
		orgID:    42,
		runnerID: "runner-id",
	}

	got, err := verifier.UnwrapTask(task)

	require.ErrorContains(t, err, "connection info is missing")
	assert.Nil(t, got)
}

func TestSignedEnvelopeVerifierEnforcesEnvelopeExpiration(t *testing.T) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	data, err := proto.Marshal(&privateactionspb.PrivateActionTask{
		OrgId:          42,
		TaskId:         "task-id",
		Inputs:         &structpb.Struct{},
		ConnectionInfo: &privateactionspb.ConnectionInfo{RunnerId: "runner-id"},
		ExpirationTime: timestamppb.New(time.Now().Add(time.Hour)),
	})
	require.NoError(t, err)
	digest := sha256.Sum256(data)
	verifier := &signedEnvelopeTaskVerifier{
		keysManager: &staticKeysManager{keys: map[string]types.DecodedKey{
			"key-id": &types.ED25519Key{KeyType: types.KeyTypeED25519, Key: public},
		}},
		orgID:    42,
		runnerID: "runner-id",
	}
	newTask := func(envelopeExpiration time.Time) *types.Task {
		task := &types.Task{}
		task.Data.Attributes = &types.Attributes{SignedEnvelope: &privateactionspb.RemoteConfigSignatureEnvelope{
			Data: data, HashType: privateactionspb.HashType_SHA256,
			ExpirationTime: timestamppb.New(envelopeExpiration),
			Signatures: []*privateactionspb.Signature{{
				KeyId: "key-id", KeyType: privateactionspb.KeyType_ED25519,
				Signature: ed25519.Sign(private, digest[:]),
			}},
		}}
		return task
	}

	_, err = verifier.UnwrapTask(newTask(time.Now().Add(time.Minute)))
	require.NoError(t, err)

	_, err = verifier.UnwrapTask(newTask(time.Now().Add(-time.Minute)))
	require.ErrorContains(t, err, "task envelope is expired")
}

func TestTaskVerifierTakesConnectionFromSystemInputs(t *testing.T) {
	taskConnection := &privateactionspb.ConnectionInfo{ConnectionId: "task-connection", RunnerId: "runner-id"}
	systemConnection := func(runnerID string) *privateactionspb.SystemInputs {
		return &privateactionspb.SystemInputs{Input: &privateactionspb.SystemInputs_Connection{
			Connection: &privateactionspb.ConnectionInfo{ConnectionId: "system-connection", RunnerId: runnerID},
		}}
	}
	tests := []struct {
		name             string
		connectionInfo   *privateactionspb.ConnectionInfo
		systemInputs     *privateactionspb.SystemInputs
		wantConnectionID string
		wantErr          string
	}{
		{name: "connection info only", connectionInfo: taskConnection, wantConnectionID: "task-connection"},
		{name: "system inputs connection only", systemInputs: systemConnection("runner-id"), wantConnectionID: "system-connection"},
		{name: "system inputs connection wins", connectionInfo: taskConnection, systemInputs: systemConnection("runner-id"), wantConnectionID: "system-connection"},
		{name: "system inputs connection for another runner", connectionInfo: taskConnection, systemInputs: systemConnection("other-runner"), wantErr: "connection runnerId doesn't match"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			public, private, err := ed25519.GenerateKey(rand.Reader)
			require.NoError(t, err)
			data, err := proto.Marshal(&privateactionspb.PrivateActionTask{
				OrgId:          42,
				TaskId:         "task-id",
				Inputs:         &structpb.Struct{},
				ConnectionInfo: test.connectionInfo,
				SystemInputs:   test.systemInputs,
				ExpirationTime: timestamppb.New(time.Now().Add(time.Minute)),
			})
			require.NoError(t, err)
			digest := sha256.Sum256(data)
			task := &types.Task{}
			task.Data.Attributes = &types.Attributes{SignedEnvelope: &privateactionspb.RemoteConfigSignatureEnvelope{
				Data: data, HashType: privateactionspb.HashType_SHA256,
				Signatures: []*privateactionspb.Signature{{
					KeyId: "key-id", KeyType: privateactionspb.KeyType_ED25519,
					Signature: ed25519.Sign(private, digest[:]),
				}},
			}}
			verifier := &signedEnvelopeTaskVerifier{
				keysManager: &staticKeysManager{keys: map[string]types.DecodedKey{
					"key-id": &types.ED25519Key{KeyType: types.KeyTypeED25519, Key: public},
				}},
				orgID:    42,
				runnerID: "runner-id",
			}

			got, err := verifier.UnwrapTask(task)

			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.wantConnectionID, got.Data.Attributes.ConnectionInfo.GetConnectionId())
		})
	}
}
