// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

//go:build kubeapiserver

package enrollment

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"testing"
	"time"

	"sync/atomic"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/runnerkey"

	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

const testPollInterval = 10 * time.Millisecond

func makeTestSecret(ns, name string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: ns,
		},
		Data: map[string][]byte{
			privateKeyField: []byte("test-key"),
			urnField:        []byte("urn:test"),
		},
	}
}

func newServerTimeoutError() *k8serrors.StatusError {
	return k8serrors.NewServerTimeout(
		schema.GroupResource{Group: "", Resource: "secrets"},
		"get",
		5,
	)
}

func acceptAnySecret(*corev1.Secret) bool { return true }

type fakeLeader struct {
	leader atomic.Bool
	notify chan struct{}
}

func newFakeLeader(isLeader bool) *fakeLeader {
	l := &fakeLeader{notify: make(chan struct{}, 1)}
	l.leader.Store(isLeader)
	return l
}

func (l *fakeLeader) IsLeader() bool { return l.leader.Load() }

func (l *fakeLeader) Subscribe() (<-chan struct{}, func() bool) { return l.notify, l.IsLeader }

func TestWaitForLeaderAndSecret_RetriesTransientThenSucceeds(t *testing.T) {
	secret := makeTestSecret("default", "test-secret")

	client := fake.NewSimpleClientset()
	callCount := 0
	client.PrependReactor("get", "secrets", func(action k8stesting.Action) (bool, runtime.Object, error) {
		callCount++
		if callCount <= 3 {
			return true, nil, newServerTimeoutError()
		}
		return true, secret, nil
	})

	leadershipChange := make(chan struct{})
	isLeader := func() bool { return false }

	ctx := context.Background()
	result, err := waitForLeaderAndSecret(
		ctx, leadershipChange, isLeader, client, "default", "test-secret",
		testPollInterval, acceptAnySecret,
	)

	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, "test-secret", result.Name)
	assert.GreaterOrEqual(t, callCount, 4)
}

// Tests that alternating between transient errors and NotFound responses
// doesn't break the function — it continues waiting and eventually succeeds.
func TestWaitForLeaderAndSecret_HandlesAlternatingTransientAndNotFound(t *testing.T) {
	secret := makeTestSecret("default", "test-secret")

	client := fake.NewSimpleClientset()
	callCount := 0
	client.PrependReactor("get", "secrets", func(action k8stesting.Action) (bool, runtime.Object, error) {
		callCount++
		switch {
		case callCount <= 2:
			return true, nil, newServerTimeoutError()
		case callCount <= 4:
			return true, nil, k8serrors.NewNotFound(schema.GroupResource{Resource: "secrets"}, "test-secret")
		case callCount == 5:
			return true, nil, newServerTimeoutError()
		default:
			return true, secret, nil
		}
	})

	leadershipChange := make(chan struct{})
	isLeader := func() bool { return false }

	ctx := context.Background()
	result, err := waitForLeaderAndSecret(
		ctx, leadershipChange, isLeader, client, "default", "test-secret",
		testPollInterval, acceptAnySecret,
	)

	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, "test-secret", result.Name)
}

func TestWaitForLeaderAndSecret_ExitsOnContextCancel(t *testing.T) {
	client := fake.NewSimpleClientset()
	client.PrependReactor("get", "secrets", func(action k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, newServerTimeoutError()
	})

	leadershipChange := make(chan struct{})
	isLeader := func() bool { return false }

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()

	result, err := waitForLeaderAndSecret(
		ctx, leadershipChange, isLeader, client, "default", "test-secret",
		testPollInterval, acceptAnySecret,
	)

	require.Error(t, err)
	require.Nil(t, result)
	assert.ErrorIs(t, err, context.Canceled)
}

func TestWaitForLeaderAndSecret_ReturnsNilWhenBecomesLeader(t *testing.T) {
	client := fake.NewSimpleClientset()
	client.PrependReactor("get", "secrets", func(action k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, k8serrors.NewNotFound(schema.GroupResource{Resource: "secrets"}, "test-secret")
	})

	leadershipChange := make(chan struct{}, 1)
	var leader atomic.Bool
	isLeader := func() bool { return leader.Load() }

	go func() {
		time.Sleep(30 * time.Millisecond)
		leader.Store(true)
		leadershipChange <- struct{}{}
	}()

	ctx := context.Background()
	result, err := waitForLeaderAndSecret(
		ctx, leadershipChange, isLeader, client, "default", "test-secret",
		testPollInterval, acceptAnySecret,
	)

	require.NoError(t, err)
	require.Nil(t, result)
}

func TestWaitForLeaderAndSecret_ReturnsNilIfAlreadyLeader(t *testing.T) {
	client := fake.NewSimpleClientset()

	leadershipChange := make(chan struct{})
	isLeader := func() bool { return true }

	ctx := context.Background()
	result, err := waitForLeaderAndSecret(
		ctx, leadershipChange, isLeader, client, "default", "test-secret",
		testPollInterval, acceptAnySecret,
	)

	require.NoError(t, err)
	require.Nil(t, result)
}

func TestWaitForLeaderAndSecret_FailsImmediatelyOnNonTransientError(t *testing.T) {
	client := fake.NewSimpleClientset()
	client.PrependReactor("get", "secrets", func(action k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, k8serrors.NewForbidden(
			schema.GroupResource{Resource: "secrets"}, "test-secret", errors.New("RBAC denied"))
	})

	leadershipChange := make(chan struct{})
	isLeader := func() bool { return false }

	ctx := context.Background()
	result, err := waitForLeaderAndSecret(
		ctx, leadershipChange, isLeader, client, "default", "test-secret",
		testPollInterval, acceptAnySecret,
	)

	require.Error(t, err)
	require.Nil(t, result)
	assert.True(t, k8serrors.IsForbidden(errors.Unwrap(err)))
}

func makeTestResult(t *testing.T) *Result {
	t.Helper()
	privateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	return &Result{
		PrivateKey:    privateKey,
		URN:           "urn:ddog:us1:org123:runner456",
		OrchClusterID: "cluster-abc",
	}
}

func TestWriteIdentitySecret_CreatesSecret(t *testing.T) {
	client := fake.NewSimpleClientset()
	result := makeTestResult(t)

	err := writeIdentitySecret(context.Background(), client, "default", "par-identity", result)
	require.NoError(t, err)

	secret, err := client.CoreV1().Secrets("default").Get(context.Background(), "par-identity", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, result.URN, string(secret.Data[urnField]))
	assert.Equal(t, result.OrchClusterID, string(secret.Data[orchClusterIDField]))
	assert.NotEmpty(t, secret.Data[privateKeyField])
	assert.Equal(t, "datadog-cluster-agent", secret.Labels["app.kubernetes.io/name"])
	assert.NotContains(t, secret.Data, wifOrgUUIDField)
	assert.NotContains(t, secret.Data, wifSiteField)
	identity, err := parseSecretData(secret, "default", "par-identity")
	require.NoError(t, err)
	assert.Empty(t, identity.WIFOrgUUID, "existing secrets without WIF metadata remain readable")
	assert.Empty(t, identity.WIFSite)
}

func TestWriteIdentitySecret_UpdatesExistingSecret(t *testing.T) {
	existing := makeTestSecret("default", "par-identity")
	existing.ResourceVersion = "42"
	client := fake.NewSimpleClientset(existing)
	result := makeTestResult(t)

	client.PrependReactor("update", "secrets", func(action k8stesting.Action) (bool, runtime.Object, error) {
		ua := action.(k8stesting.UpdateAction)
		s := ua.GetObject().(*corev1.Secret)
		if s.ResourceVersion != "42" {
			return true, nil, k8serrors.NewConflict(
				schema.GroupResource{Resource: "secrets"}, "par-identity",
				errors.New("resourceVersion does not match"))
		}
		return false, nil, nil
	})

	err := writeIdentitySecret(context.Background(), client, "default", "par-identity", result)
	require.NoError(t, err)

	secret, err := client.CoreV1().Secrets("default").Get(context.Background(), "par-identity", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, result.URN, string(secret.Data[urnField]))
	assert.Equal(t, result.OrchClusterID, string(secret.Data[orchClusterIDField]))
}

func TestWriteIdentitySecret_ReturnsErrorOnFailure(t *testing.T) {
	client := fake.NewSimpleClientset()
	client.PrependReactor("create", "secrets", func(_ k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, k8serrors.NewForbidden(
			schema.GroupResource{Resource: "secrets"}, "par-identity", errors.New("RBAC denied"))
	})

	err := writeIdentitySecret(context.Background(), client, "default", "par-identity", makeTestResult(t))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to create secret")
}

func TestIdentitySecretStoreLoad(t *testing.T) {
	const ns, name = "default", "par-identity"
	secretWithHash := func(hash string) *corev1.Secret {
		s := makeTestSecret(ns, name)
		if hash != "" {
			s.Data[apiKeyHashField] = []byte(hash)
		}
		return s
	}
	updateSecret := func(c *fake.Clientset, s *corev1.Secret) {
		_, err := c.CoreV1().Secrets(ns).Update(context.Background(), s, metav1.UpdateOptions{})
		require.NoError(t, err)
	}

	tests := []struct {
		name       string
		secretHash string
		selfEnroll bool
		leader     bool
		afterStart func(c *fake.Clientset, l *fakeLeader)
		wantURN    string
	}{
		{name: "matching hash", secretHash: HashAPIKey("key-a"), selfEnroll: true, wantURN: "urn:test"},
		{name: "no hash", selfEnroll: true, wantURN: "urn:test"},
		{name: "mismatched hash, leader", secretHash: HashAPIKey("key-b"), selfEnroll: true, leader: true},
		{name: "mismatched hash, self-enroll disabled", secretHash: HashAPIKey("key-b")},
		{
			name: "mismatched hash, follower, secret later matches", secretHash: HashAPIKey("key-b"), selfEnroll: true,
			afterStart: func(c *fake.Clientset, _ *fakeLeader) {
				updated := secretWithHash(HashAPIKey("key-a"))
				updated.Data[urnField] = []byte("urn:updated")
				updateSecret(c, updated)
			},
			wantURN: "urn:updated",
		},
		{
			name: "mismatched hash, follower, leadership gained with notification", secretHash: HashAPIKey("key-b"), selfEnroll: true,
			afterStart: func(_ *fake.Clientset, l *fakeLeader) {
				l.leader.Store(true)
				l.notify <- struct{}{}
			},
		},
		{
			name: "mismatched hash, follower, leadership gained without notification", secretHash: HashAPIKey("key-b"), selfEnroll: true,
			afterStart: func(_ *fake.Clientset, l *fakeLeader) { l.leader.Store(true) },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := fake.NewSimpleClientset(secretWithHash(tt.secretHash))
			leader := newFakeLeader(tt.leader)
			storage := &k8sIdentityStorage{
				cfg:          configmock.New(t),
				kubeClient:   func() (kubernetes.Interface, error) { return client, nil },
				namespace:    ns,
				secretName:   name,
				leader:       leader,
				pollInterval: testPollInterval,
				apiKeyHash:   HashAPIKey("key-a"),
				selfEnroll:   tt.selfEnroll,
			}
			if tt.afterStart != nil {
				time.AfterFunc(5*testPollInterval, func() { tt.afterStart(client, leader) })
			}

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			identity, err := storage.Load(ctx)

			require.NoError(t, err)
			if tt.wantURN != "" {
				require.NotNil(t, identity)
				assert.Equal(t, tt.wantURN, identity.URN)
			} else {
				assert.Nil(t, identity)
			}
		})
	}
}

func TestIsNonTransientK8sError(t *testing.T) {
	gr := schema.GroupResource{Resource: "secrets"}

	nonTransient := []struct {
		name string
		err  error
	}{
		{"Forbidden", k8serrors.NewForbidden(gr, "s", errors.New("denied"))},
		{"Unauthorized", k8serrors.NewUnauthorized("bad token")},
		{"BadRequest", k8serrors.NewBadRequest("malformed")},
		{"MethodNotSupported", k8serrors.NewMethodNotSupported(gr, "PATCH")},
		{"Gone", k8serrors.NewGone("expired")}, //nolint:staticcheck // SA1019 test needs StatusReasonGone, not StatusReasonExpired
	}
	for _, tc := range nonTransient {
		t.Run(tc.name, func(t *testing.T) {
			assert.True(t, isNonTransientK8sError(tc.err), "expected %s to be non-transient", tc.name)
		})
	}

	transient := []struct {
		name string
		err  error
	}{
		{"ServerTimeout", k8serrors.NewServerTimeout(gr, "get", 5)},
		{"TooManyRequests", k8serrors.NewTooManyRequests("slow down", 1)},
		{"ServiceUnavailable", k8serrors.NewServiceUnavailable("down")},
		{"InternalError", k8serrors.NewInternalError(errors.New("oops"))},
		{"NotFound", k8serrors.NewNotFound(gr, "s")},
		{"NetworkError", errors.New("connection refused")},
	}
	for _, tc := range transient {
		t.Run(tc.name, func(t *testing.T) {
			assert.False(t, isNonTransientK8sError(tc.err), "expected %s to be transient", tc.name)
		})
	}
}

func TestWriteIdentitySecret_GeneratesEncryptionKey(t *testing.T) {
	client := fake.NewSimpleClientset()
	result := makeTestResult(t)

	require.NoError(t, writeIdentitySecret(context.Background(), client, "default", "par-identity", result))

	require.NotNil(t, result.EncryptionKey, "the result carries the generated key")
	secret, err := client.CoreV1().Secrets("default").Get(context.Background(), "par-identity", metav1.GetOptions{})
	require.NoError(t, err)
	identity, err := parseSecretData(secret, "default", "par-identity")
	require.NoError(t, err)
	stored, err := runnerkey.Decode(identity.EncryptionPrivateKey)
	require.NoError(t, err)
	assert.Equal(t, result.EncryptionKey.ID(), stored.ID())
}

func TestK8sIdentityStorage_EncryptionKeyBackfill(t *testing.T) {
	const ns, name = "default", "par-identity"
	newStorage := func(client kubernetes.Interface, isLeader bool) *k8sIdentityStorage {
		return &k8sIdentityStorage{
			cfg:          configmock.New(t),
			kubeClient:   func() (kubernetes.Interface, error) { return client, nil },
			namespace:    ns,
			secretName:   name,
			leader:       newFakeLeader(isLeader),
			pollInterval: testPollInterval,
		}
	}
	ctx := context.Background()
	key, err := runnerkey.Generate()
	require.NoError(t, err)

	t.Run("leader writes the key and keeps the identity", func(t *testing.T) {
		client := fake.NewSimpleClientset(makeTestSecret(ns, name))
		storage := newStorage(client, true)

		written, err := storage.PersistEncryptionKey(ctx, "urn:test", key)
		require.NoError(t, err)
		assert.True(t, written)

		loaded, err := storage.LoadEncryptionKey(ctx, "urn:test")
		require.NoError(t, err)
		require.NotNil(t, loaded)
		assert.Equal(t, key.ID(), loaded.ID())
		secret, err := client.CoreV1().Secrets(ns).Get(ctx, name, metav1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, "test-key", string(secret.Data[privateKeyField]))
	})

	t.Run("follower leaves the write to the leader", func(t *testing.T) {
		client := fake.NewSimpleClientset(makeTestSecret(ns, name))
		written, err := newStorage(client, false).PersistEncryptionKey(ctx, "urn:test", key)
		require.NoError(t, err)
		assert.False(t, written)

		loaded, err := newStorage(client, false).LoadEncryptionKey(ctx, "urn:test")
		require.NoError(t, err)
		assert.Nil(t, loaded)
	})

	t.Run("existing key is not overwritten", func(t *testing.T) {
		client := fake.NewSimpleClientset(makeTestSecret(ns, name))
		storage := newStorage(client, true)
		_, err := storage.PersistEncryptionKey(ctx, "urn:test", key)
		require.NoError(t, err)
		other, err := runnerkey.Generate()
		require.NoError(t, err)

		written, err := storage.PersistEncryptionKey(ctx, "urn:test", other)
		require.NoError(t, err)
		assert.False(t, written)
		loaded, err := storage.LoadEncryptionKey(ctx, "urn:test")
		require.NoError(t, err)
		assert.Equal(t, key.ID(), loaded.ID())
	})

	t.Run("secret for another identity", func(t *testing.T) {
		client := fake.NewSimpleClientset(makeTestSecret(ns, name))
		storage := newStorage(client, true)
		_, err := storage.PersistEncryptionKey(ctx, "urn:other", key)
		assert.Error(t, err)
		loaded, err := storage.LoadEncryptionKey(ctx, "urn:other")
		require.NoError(t, err)
		assert.Nil(t, loaded)
	})
}
