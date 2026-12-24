// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package uptane

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/DataDog/go-tuf/data"
	"github.com/DataDog/go-tuf/pkg/keys"
	"github.com/DataDog/go-tuf/sign"
	"github.com/DataDog/go-tuf/util"
	"github.com/DataDog/go-tuf/verify"
	"github.com/stretchr/testify/assert"

	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/config/remote/meta"
	pbgo "github.com/DataDog/datadog-agent/pkg/proto/pbgo/core"
)

func getTestOrgUUIDProvider(orgID int) OrgUUIDProvider {
	return func() (string, error) {
		return getTestOrgUUIDFromID(orgID), nil
	}
}

func getTestOrgUUIDFromID(orgID int) string {
	return fmt.Sprintf("org-%d-uuid", orgID)
}

func newTestConfig(t testing.TB, repo testRepositories) model.Config {
	cfg := configmock.New(t)
	cfg.SetInTest("remote_configuration.director_root", repo.directorRoot)
	cfg.SetInTest("remote_configuration.config_root", repo.configRoot)
	return cfg
}

func newTestClient(ts *transactionalStore, cfg model.Config) (*CoreAgentClient, error) {
	opts := []ClientOption{
		WithOrgIDCheck(2),
		WithConfigRootOverride("datadoghq.com", cfg.GetString("remote_configuration.config_root")),
		WithDirectorRootOverride("datadoghq.com", cfg.GetString("remote_configuration.director_root")),
	}
	return newCoreAgentClient(ts, getTestOrgUUIDProvider(2), opts...)
}

func TestClientState(t *testing.T) {
	testRepository1 := newTestRepository(2, 1, nil, nil, nil)
	cfg := newTestConfig(t, testRepository1)
	ts := getTestTransactionalStore(t)
	client1, err := newTestClient(ts, cfg)
	assert.NoError(t, err)

	// Testing default state
	clientState, err := client1.State()
	assert.NoError(t, err)
	assert.Equal(t, meta.RootsConfig("datadoghq.com", cfg.GetString("remote_configuration.config_root")).Version(), clientState.ConfigRootVersion())
	assert.Equal(t, meta.RootsDirector("datadoghq.com", cfg.GetString("remote_configuration.director_root")).Version(), clientState.DirectorRootVersion())
	_, err = client1.TargetsMeta()
	assert.Error(t, err)
	_, err = client1.UnsafeTargetsMeta() // fails on the empty targets meta.
	assert.Error(t, err)

	// Testing state for a simple valid repository
	err = client1.Update(testRepository1.toUpdate())
	assert.NoError(t, err)
	clientState, err = client1.State()
	assert.NoError(t, err)
	assert.Equal(t, uint64(testRepository1.configSnapshotVersion), clientState.ConfigSnapshotVersion())
	assert.Equal(t, uint64(testRepository1.configRootVersion), clientState.ConfigRootVersion())
	assert.Equal(t, uint64(testRepository1.directorRootVersion), clientState.DirectorRootVersion())
	assert.Equal(t, uint64(testRepository1.directorTargetsVersion), clientState.DirectorTargetsVersion())
	targets1, err := client1.TargetsMeta()
	assert.NoError(t, err)
	assert.Equal(t, string(testRepository1.directorTargets), string(targets1))
	targets1u, err := client1.UnsafeTargetsMeta()
	assert.NoError(t, err)
	assert.Equal(t, targets1, targets1u)

	// Testing state is maintained between runs
	client2, err := newTestClient(ts, cfg)
	assert.NoError(t, err)
	clientState, err = client2.State()
	assert.NoError(t, err)
	assert.Equal(t, uint64(testRepository1.configSnapshotVersion), clientState.ConfigSnapshotVersion())
	assert.Equal(t, uint64(testRepository1.configRootVersion), clientState.ConfigRootVersion())
	assert.Equal(t, uint64(testRepository1.directorRootVersion), clientState.DirectorRootVersion())
	assert.Equal(t, uint64(testRepository1.directorTargetsVersion), clientState.DirectorTargetsVersion())
	targets1, err = client2.TargetsMeta()
	assert.NoError(t, err)
	assert.Equal(t, string(testRepository1.directorTargets), string(targets1))
	targets1u, err = client1.UnsafeTargetsMeta()
	assert.NoError(t, err)
	assert.Equal(t, targets1, targets1u)

}

func TestClientFullState(t *testing.T) {
	target1content, target1 := generateTarget()
	_, target2 := generateTarget()
	configTargets := data.TargetFiles{
		"datadog/2/APM_SAMPLING/id/1": target1,
		"datadog/2/APM_SAMPLING/id/2": target2,
	}
	directorTargets := data.TargetFiles{
		"datadog/2/APM_SAMPLING/id/1": target1,
	}
	testRepository := newTestRepository(2, 1, configTargets, directorTargets, []*pbgo.File{{Path: "datadog/2/APM_SAMPLING/id/1", Raw: target1content}})
	cfg := newTestConfig(t, testRepository)
	ts := getTestTransactionalStore(t)

	// Prepare
	client, err := newTestClient(ts, cfg)
	assert.NoError(t, err)
	err = client.Update(testRepository.toUpdate())
	assert.NoError(t, err)
	_, err = client.TargetFile("datadog/2/APM_SAMPLING/id/1")
	assert.NoError(t, err)

	// Check full state
	state, err := client.State()
	assert.NoError(t, err)
	assert.Equal(t, 4, len(state.ConfigState))
	assert.Equal(t, 4, len(state.DirectorState))
	assert.Equal(t, 1, len(state.TargetFilenames))

	assertMetaVersion(t, state.ConfigState, "root.json", 1)
	assertMetaVersion(t, state.ConfigState, "timestamp.json", 11)
	assertMetaVersion(t, state.ConfigState, "targets.json", 101)
	assertMetaVersion(t, state.ConfigState, "snapshot.json", 1001)

	assertMetaVersion(t, state.DirectorState, "root.json", 1)
	assertMetaVersion(t, state.DirectorState, "timestamp.json", 21)
	assertMetaVersion(t, state.DirectorState, "targets.json", 201)
	assertMetaVersion(t, state.DirectorState, "snapshot.json", 2001)
}

func assertMetaVersion(t *testing.T, state map[string]MetaState, metaName string, version uint64) {
	metaState, found := state[metaName]
	assert.True(t, found)
	assert.Equal(t, version, metaState.Version)
}

func TestClientVerifyTUF(t *testing.T) {
	testRepository1 := newTestRepository(2, 1, nil, nil, nil)
	cfg := newTestConfig(t, testRepository1)
	ts := getTestTransactionalStore(t)

	previousConfigTargets := testRepository1.configTargets
	client1, err := newTestClient(ts, cfg)
	assert.NoError(t, err)
	testRepository1.configTargets = generateTargets(generateKey(), testRepository1.configTargetsVersion, nil, nil)
	err = client1.Update(testRepository1.toUpdate())
	assert.Error(t, err)

	testRepository1.configTargets = previousConfigTargets
	client2, err := newTestClient(ts, cfg)
	assert.NoError(t, err)
	testRepository1.directorTargets = generateTargets(generateKey(), testRepository1.directorTargetsVersion, nil, nil)
	err = client2.Update(testRepository1.toUpdate())
	assert.Error(t, err)
}

func TestClientVerifyUptane(t *testing.T) {
	target1content, target1 := generateTarget()
	target2content, target2 := generateTarget()
	configTargets1 := data.TargetFiles{
		"datadog/2/APM_SAMPLING/id/1": target1,
		"datadog/2/APM_SAMPLING/id/2": target2,
	}
	directorTargets1 := data.TargetFiles{
		"datadog/2/APM_SAMPLING/id/1": target1,
	}
	configTargets2 := data.TargetFiles{
		"datadog/2/APM_SAMPLING/id/1": target1,
	}
	directorTargets2 := data.TargetFiles{
		"datadog/2/APM_SAMPLING/id/1": target1,
		"datadog/2/APM_SAMPLING/id/2": target2,
	}
	testRepositoryValid := newTestRepository(2, 1, configTargets1, directorTargets1, []*pbgo.File{{Path: "datadog/2/APM_SAMPLING/id/1", Raw: target1content}})
	testRepositoryInvalid1 := newTestRepository(2, 1, configTargets2, directorTargets2, []*pbgo.File{{Path: "datadog/2/APM_SAMPLING/id/1", Raw: target1content}, {Path: "datadog/2/APM_SAMPLING/id/2", Raw: target2content}})

	cfgValid := newTestConfig(t, testRepositoryValid)
	ts := getTestTransactionalStore(t)

	client1, err := newTestClient(ts, cfgValid)
	assert.NoError(t, err)
	err = client1.Update(testRepositoryValid.toUpdate())
	assert.NoError(t, err)
	targetFile, err := client1.TargetFile("datadog/2/APM_SAMPLING/id/1")
	assert.NoError(t, err)
	assert.Equal(t, target1content, targetFile)

	cfgInvalid1 := newTestConfig(t, testRepositoryInvalid1)
	client2, err := newTestClient(ts, cfgInvalid1)
	assert.NoError(t, err)
	err = client2.Update(testRepositoryInvalid1.toUpdate())
	assert.Error(t, err)
	_, err = client1.TargetFile("datadog/2/APM_SAMPLING/id/2")
	assert.Error(t, err)
}

func TestClientVerifyOrgID(t *testing.T) {
	ts := getTestTransactionalStore(t)

	target1content, target1 := generateTarget()
	_, target2 := generateTarget()
	configTargets1 := data.TargetFiles{
		"datadog/2/APM_SAMPLING/id/1": target1,
		"datadog/2/APM_SAMPLING/id/2": target2,
	}
	directorTargets1 := data.TargetFiles{
		"datadog/2/APM_SAMPLING/id/1": target1,
	}
	configTargets2 := data.TargetFiles{
		"datadog/3/APM_SAMPLING/id/1": target1,
		"datadog/3/APM_SAMPLING/id/2": target2,
	}
	directorTargets2 := data.TargetFiles{
		"datadog/3/APM_SAMPLING/id/1": target1,
	}
	testRepositoryValid := newTestRepository(2, 1, configTargets1, directorTargets1, []*pbgo.File{{Path: "datadog/2/APM_SAMPLING/id/1", Raw: target1content}})
	testRepositoryInvalid := newTestRepository(2, 1, configTargets2, directorTargets2, []*pbgo.File{{Path: "datadog/3/APM_SAMPLING/id/1", Raw: target1content}})

	cfgValid := newTestConfig(t, testRepositoryValid)

	client1, err := newTestClient(ts, cfgValid)
	assert.NoError(t, err)
	err = client1.Update(testRepositoryValid.toUpdate())
	assert.NoError(t, err)

	cfgInvalid := newTestConfig(t, testRepositoryInvalid)
	client2, err := newTestClient(ts, cfgInvalid)
	assert.NoError(t, err)
	err = client2.Update(testRepositoryInvalid.toUpdate())
	assert.Error(t, err)
}

func TestClientVerifyOrgUUID(t *testing.T) {
	ts := getTestTransactionalStore(t)

	target1content, target1 := generateTarget()
	_, target2 := generateTarget()
	configTargets := data.TargetFiles{
		"datadog/2/APM_SAMPLING/id/1": target1,
		"datadog/2/APM_SAMPLING/id/2": target2,
	}
	directorTargets := data.TargetFiles{
		"datadog/2/APM_SAMPLING/id/1": target1,
	}

	testRepositoryValid := newTestRepository(2, 1, configTargets, directorTargets, []*pbgo.File{{Path: "datadog/2/APM_SAMPLING/id/1", Raw: target1content}})
	testRepositoryValidNoUUID := newTestRepository(4, 1, configTargets, directorTargets, []*pbgo.File{{Path: "datadog/2/APM_SAMPLING/id/1", Raw: target1content}})
	testRepositoryInvalid := newTestRepository(3, 1, configTargets, directorTargets, []*pbgo.File{{Path: "datadog/2/APM_SAMPLING/id/1", Raw: target1content}})

	cfgValid := newTestConfig(t, testRepositoryValid)

	// Valid repository with an orgID and a UUID in the snapshot
	client1, err := newTestClient(ts, cfgValid)
	assert.NoError(t, err)
	err = client1.Update(testRepositoryValid.toUpdate())
	assert.NoError(t, err)

	cfgValidNoUUID := newTestConfig(t, testRepositoryValidNoUUID)
	// Valid repository with an orgID but no UUID in the snapshot
	ts2 := getTestTransactionalStore(t)
	client2, err := newTestClient(ts2, cfgValidNoUUID)
	assert.NoError(t, err)
	err = client2.Update(testRepositoryValidNoUUID.toUpdate())
	assert.Error(t, err)

	cfgInvalid := newTestConfig(t, testRepositoryInvalid)
	// Invalid repository : receives snapshot with orgUUID for org 2, but is org 3
	client3, err := newTestClient(ts, cfgInvalid)
	assert.NoError(t, err)
	err = client3.Update(testRepositoryInvalid.toUpdate())
	assert.Error(t, err)
}

func TestOrgStore(t *testing.T) {
	ts := getTestTransactionalStore(t)
	client, err := newCoreAgentClient(ts, getTestOrgUUIDProvider(2), WithOrgIDCheck(2))
	assert.NoError(t, err)

	// Store key
	err = client.orgStore.storeOrgUUID(0, "abc")
	assert.NoError(t, err)

	// Get stored key
	uuid, exists, err := client.orgStore.getOrgUUID(0)
	assert.NoError(t, err)
	assert.True(t, exists)
	assert.Equal(t, "abc", uuid)

	// Get non stored key
	uuid, exists, err = client.orgStore.getOrgUUID(1)
	assert.NoError(t, err) // Should not error except when store fails
	assert.False(t, exists)
	assert.Equal(t, "", uuid)

	// Root rotation!
	err = client.orgStore.storeOrgUUID(1, "def")
	assert.NoError(t, err)

	// Possibility to get new UUID
	uuid, exists, err = client.orgStore.getOrgUUID(1)
	assert.NoError(t, err)
	assert.True(t, exists)
	assert.Equal(t, "def", uuid)
}

// TestRollbackRejected asserts that a rollback attack is rejected
func TestRollbackRejected(t *testing.T) {
	target1content, target1 := generateTarget()
	_, target2 := generateTarget()
	target3Content, target3 := generateTarget()

	configTargets := data.TargetFiles{
		"datadog/2/APM_SAMPLING/id/1": target1,
		"datadog/2/APM_SAMPLING/id/2": target2,
	}
	directorTargets := data.TargetFiles{
		"datadog/2/APM_SAMPLING/id/1": target1,
	}
	targetFiles := []*pbgo.File{{Path: "datadog/2/APM_SAMPLING/id/1", Raw: target1content}}

	testRepository1 := newTestRepository(2, 1, configTargets, directorTargets, targetFiles)
	cfg := newTestConfig(t, testRepository1)

	ts := getTestTransactionalStore(t)

	client1, err := newTestClient(ts, cfg)
	assert.NoError(t, err)
	err = client1.Update(testRepository1.toUpdate())
	assert.NoError(t, err)

	configTargets = data.TargetFiles{
		"datadog/2/APM_SAMPLING/id/1": target1,
		"datadog/2/APM_SAMPLING/id/2": target2,
		"datadog/2/APM_SAMPLING/id/3": target3,
	}
	directorTargets = data.TargetFiles{
		"datadog/2/APM_SAMPLING/id/1": target1,
		"datadog/2/APM_SAMPLING/id/3": target3,
	}
	targetFiles = []*pbgo.File{{Path: "datadog/2/APM_SAMPLING/id/1", Raw: target1content}, {Path: "datadog/2/APM_SAMPLING/id/3", Raw: target3Content}}

	// Roll-forward to a high version with epoch-millis used for the versions of the targets/snapshot/timestamp versions.
	testRepository2 := testRepository1.incrementalChange(configTargets, directorTargets, targetFiles, nil, time.Now().UnixMilli())
	err = client1.Update(testRepository2.toUpdate())
	assert.NoError(t, err)

	// Roll-back to a lower version with epoch-seconds used for the versions of the targets/snapshot/timestamp versions.
	testRepository3 := testRepository2.incrementalChange(configTargets, directorTargets, targetFiles, nil, time.Now().Unix())
	err = client1.Update(testRepository3.toUpdate())
	assert.Error(t, err) // Update() fails when validating the incoming timestamp meta's version. It is lower than the last-known-good, and is rejected.
}

// TestConfigTargetsVersionSkipAccepted asserts that the config repository
// top-level targets version does not need to increase by exactly one.
func TestConfigTargetsVersionSkipAccepted(t *testing.T) {
	repo := newTestRepository(2, 1, nil, nil, nil)
	ts := getTestTransactionalStore(t)
	client, err := newTestClient(ts, newTestConfig(t, repo))
	assert.NoError(t, err)
	assert.NoError(t, client.Update(repo.toUpdate()))

	state, err := client.State()
	assert.NoError(t, err)
	assertMetaVersion(t, state.ConfigState, "targets.json", 101)

	repo = repo.withConfigTargets(158, nil)
	assert.NoError(t, client.Update(repo.toUpdate()))

	state, err = client.State()
	assert.NoError(t, err)
	assertMetaVersion(t, state.ConfigState, "targets.json", 158)
}

// TestConfigTargetsVersionDecreaseRejected asserts that a lower config
// repository top-level targets version is rejected as a rollback.
func TestConfigTargetsVersionDecreaseRejected(t *testing.T) {
	repo := newTestRepository(2, 1, nil, nil, nil)
	ts := getTestTransactionalStore(t)
	client, err := newTestClient(ts, newTestConfig(t, repo))
	assert.NoError(t, err)
	assert.NoError(t, client.Update(repo.toUpdate()))

	current := repo.configTargetsVersion
	repo = repo.withConfigTargets(current-1, nil)
	var lowVersion verify.ErrLowVersion
	assert.ErrorAs(t, client.Update(repo.toUpdate()), &lowVersion)

	state, err := client.State()
	assert.NoError(t, err)
	assertMetaVersion(t, state.ConfigState, "targets.json", uint64(current))
}

// TestConfigTargetsSameVersionDifferentContentAccepted asserts that a config
// repository top-level targets with the same version but different content
// replaces the stored one, as the snapshot lists its hash.
func TestConfigTargetsSameVersionDifferentContentAccepted(t *testing.T) {
	repo := newTestRepository(2, 1, nil, nil, nil)
	ts := getTestTransactionalStore(t)
	client, err := newTestClient(ts, newTestConfig(t, repo))
	assert.NoError(t, err)
	assert.NoError(t, client.Update(repo.toUpdate()))

	state, err := client.State()
	assert.NoError(t, err)
	assertMetaVersion(t, state.ConfigState, "targets.json", 101)
	oldHash := metaHash(repo.configTargets)
	assert.Equal(t, oldHash, state.ConfigState["targets.json"].Hash)

	_, target := generateTarget()
	repo = repo.withConfigTargets(101, data.TargetFiles{"datadog/2/APM_SAMPLING/id/1": target})
	newHash := metaHash(repo.configTargets)
	assert.NotEqual(t, oldHash, newHash)
	assert.NoError(t, client.Update(repo.toUpdate()))

	state, err = client.State()
	assert.NoError(t, err)
	assertMetaVersion(t, state.ConfigState, "targets.json", 101)
	assert.Equal(t, newHash, state.ConfigState["targets.json"].Hash)
}

// TestConfigTargetsSameVersionDifferentContentAcceptedAfterDCSwitch simulates a
// switch to another DC: the destination, serves the next root versions, lower snapshot and timestamp versions, and the source DC top-level targets version with different content. The config repo targets key is the same for all DCs so it is not revoked
func TestConfigTargetsSameVersionDifferentContentAcceptedAfterDCSwitch(t *testing.T) {
	repo := newTestRepository(2, 1, nil, nil, nil)
	ts := getTestTransactionalStore(t)
	client, err := newTestClient(ts, newTestConfig(t, repo))
	assert.NoError(t, err)
	assert.NoError(t, client.Update(repo.toUpdate()))

	state, err := client.State()
	assert.NoError(t, err)
	assert.Equal(t, uint64(1), state.ConfigRootVersion())
	assert.Equal(t, uint64(1), state.DirectorRootVersion())
	assertMetaVersion(t, state.ConfigState, "timestamp.json", 11)
	assertMetaVersion(t, state.ConfigState, "snapshot.json", 1001)
	assertMetaVersion(t, state.ConfigState, "targets.json", 101)
	assert.Equal(t, metaHash(repo.configTargets), state.ConfigState["targets.json"].Hash)

	_, target := generateTarget()
	repo = repo.withDCSwitch(5, 101, data.TargetFiles{"datadog/2/APM_SAMPLING/id/1": target})
	assert.NoError(t, client.Update(repo.toUpdate()))

	state, err = client.State()
	assert.NoError(t, err)
	assert.Equal(t, uint64(2), state.ConfigRootVersion())
	assert.Equal(t, uint64(2), state.DirectorRootVersion())
	assertMetaVersion(t, state.ConfigState, "timestamp.json", 5)
	assertMetaVersion(t, state.ConfigState, "snapshot.json", 5)
	assertMetaVersion(t, state.ConfigState, "targets.json", 101)
	assert.Equal(t, metaHash(repo.configTargets), state.ConfigState["targets.json"].Hash)
}

// TestKeyRotationRollback asserts that we can rotate signing keys to recover from a fast-forward attack
func TestKeyRotationRollback(t *testing.T) {
	target1content, target1 := generateTarget()
	_, target2 := generateTarget()
	target3Content, target3 := generateTarget()

	configTargets := data.TargetFiles{
		"datadog/2/APM_SAMPLING/id/1": target1,
		"datadog/2/APM_SAMPLING/id/2": target2,
	}
	directorTargets := data.TargetFiles{
		"datadog/2/APM_SAMPLING/id/1": target1,
	}
	targetFiles := []*pbgo.File{{Path: "datadog/2/APM_SAMPLING/id/1", Raw: target1content}}

	testRepository1 := newTestRepository(2, 10, configTargets, directorTargets, targetFiles)
	cfg := newTestConfig(t, testRepository1)
	ts := getTestTransactionalStore(t)

	client1, err := newTestClient(ts, cfg)

	assert.NoError(t, err)
	err = client1.Update(testRepository1.toUpdate())
	assert.NoError(t, err)

	// Roll-forward attack with epoch-millis used for the versions of the targets/snapshot/timestamp versions.
	testRepository2 := testRepository1.incrementalChange(configTargets, directorTargets, targetFiles, nil, time.Now().UnixMilli())
	err = client1.Update(testRepository2.toUpdate())
	assert.NoError(t, err)

	configTargets = data.TargetFiles{
		"datadog/2/APM_SAMPLING/id/1": target1,
		"datadog/2/APM_SAMPLING/id/2": target2,
		"datadog/2/APM_SAMPLING/id/3": target3,
	}
	directorTargets = data.TargetFiles{
		"datadog/2/APM_SAMPLING/id/1": target1,
		"datadog/2/APM_SAMPLING/id/3": target3,
	}
	targetFiles = []*pbgo.File{{Path: "datadog/2/APM_SAMPLING/id/1", Raw: target1content}, {Path: "datadog/2/APM_SAMPLING/id/3", Raw: target3Content}}

	// Update with revoked/rotated targets/snapshot/timestamp keys, and a downgraded version for those roles (to epoch-seconds, down from epoch-millis)
	testRepository3 := testRepository2.incrementalChangeWithKeyRotation(configTargets, directorTargets, targetFiles, time.Now().Unix())
	err = client1.Update(testRepository3.toUpdate())
	assert.NoError(t, err) // Despite the downgrade of the timestamp, snapshot and targets versions, the key rotations allow the update to succeed.
}

func generateKey() keys.Signer {
	key, _ := keys.GenerateEd25519Key()
	return key
}

type testRepositories struct {
	snapshotOrgID int

	configTimestampKey   keys.Signer
	configTargetsKey     keys.Signer
	configSnapshotKey    keys.Signer
	configRootKey        keys.Signer
	directorTimestampKey keys.Signer
	directorTargetsKey   keys.Signer
	directorSnapshotKey  keys.Signer
	directorRootKey      keys.Signer

	configTimestampVersion   int64
	configTargetsVersion     int64
	configSnapshotVersion    int64
	configRootVersion        int64
	directorTimestampVersion int64
	directorTargetsVersion   int64
	directorSnapshotVersion  int64
	directorRootVersion      int64

	configTimestamp   []byte
	configTargets     []byte
	configSnapshot    []byte
	configRoot        []byte
	directorTimestamp []byte
	directorTargets   []byte
	directorSnapshot  []byte
	directorRoot      []byte

	targetFiles []*pbgo.File
}

func (r testRepositories) incrementalChange(configTargetFiles data.TargetFiles, directorTargetFiles data.TargetFiles, targetFiles []*pbgo.File, expires *time.Time, version int64) testRepositories {
	r.configTimestampVersion++
	r.configTargetsVersion++
	r.configSnapshotVersion++

	r.directorTimestampVersion = version
	r.directorTargetsVersion = version
	r.directorSnapshotVersion = version

	r.configTargets = generateTargets(r.configTargetsKey, r.configTargetsVersion, configTargetFiles, expires)
	r.configSnapshot = generateSnapshot(r.snapshotOrgID, r.configSnapshotKey, r.configSnapshotVersion, r.configTargetsVersion, expires)
	r.configTimestamp = generateTimestamp(r.configTimestampKey, r.configTimestampVersion, r.configSnapshotVersion, r.configSnapshot, expires)

	r.directorTargets = generateTargets(r.directorTargetsKey, r.directorTargetsVersion, directorTargetFiles, expires)
	r.directorSnapshot = generateSnapshot(r.snapshotOrgID, r.directorSnapshotKey, r.directorSnapshotVersion, r.directorTargetsVersion, expires)
	r.directorTimestamp = generateTimestamp(r.directorTimestampKey, r.directorTimestampVersion, r.directorSnapshotVersion, r.directorSnapshot, expires)

	r.targetFiles = targetFiles
	return r
}

// withConfigTargets re-signs the config repository top-level targets at the
// given version with the given targets, keeping the director repository
// unchanged. Like rc-signer, the snapshot lists the targets length and hashes.
func (r testRepositories) withConfigTargets(version int64, targets data.TargetFiles) testRepositories {
	r.configTimestampVersion++
	r.configSnapshotVersion++
	r.configTargetsVersion = version
	return r.signConfigTargets(targets)
}

// signConfigTargets signs the config repository top-level targets, snapshot
// and timestamp at their current versions.
func (r testRepositories) signConfigTargets(targets data.TargetFiles) testRepositories {
	r.configTargets = generateTargets(r.configTargetsKey, r.configTargetsVersion, targets, nil)
	targetsMeta, _ := util.GenerateSnapshotFileMeta(bytes.NewReader(r.configTargets), "sha256")
	r.configSnapshot = generateSnapshotWithMeta(r.snapshotOrgID, r.configSnapshotKey, r.configSnapshotVersion, targetsMeta, nil)
	r.configTimestamp = generateTimestamp(r.configTimestampKey, r.configTimestampVersion, r.configSnapshotVersion, r.configSnapshot, nil)
	return r
}

// withDCSwitch serves the repositories of another DC, in the production key
// layout: both roots go one version up and keep their root keys, the config
// top-level targets key is shared by every DC, while the config snapshot and
// timestamp keys and the director online key are per DC. The config snapshot
// and timestamp are signed at snapshotVersion (rc-signer gives the timestamp
// the snapshot version), and the config top-level targets at targetsVersion
// with the given targets. The director repository is re-signed with no targets.
func (r testRepositories) withDCSwitch(snapshotVersion int64, targetsVersion int64, targets data.TargetFiles) testRepositories {
	r.configRootVersion++
	r.configTimestampKey = generateKey()
	r.configSnapshotKey = generateKey()
	r.configRoot = generateRoot(r.configRootKey, r.configRootVersion, r.configTimestampKey, r.configTargetsKey, r.configSnapshotKey, nil, nil)
	r.configTimestampVersion = snapshotVersion
	r.configSnapshotVersion = snapshotVersion
	r.configTargetsVersion = targetsVersion

	r.directorRootVersion++
	r.directorTimestampVersion++
	r.directorTargetsVersion++
	r.directorSnapshotVersion++
	directorKey := generateKey()
	r.directorTimestampKey = directorKey
	r.directorTargetsKey = directorKey
	r.directorSnapshotKey = directorKey
	r.directorRoot = generateRoot(r.directorRootKey, r.directorRootVersion, r.directorTimestampKey, r.directorTargetsKey, r.directorSnapshotKey, nil, nil)
	r.directorTargets = generateTargets(r.directorTargetsKey, r.directorTargetsVersion, nil, nil)
	r.directorSnapshot = generateSnapshot(r.snapshotOrgID, r.directorSnapshotKey, r.directorSnapshotVersion, r.directorTargetsVersion, nil)
	r.directorTimestamp = generateTimestamp(r.directorTimestampKey, r.directorTimestampVersion, r.directorSnapshotVersion, r.directorSnapshot, nil)

	return r.signConfigTargets(targets)
}

func (r testRepositories) incrementalChangeWithKeyRotation(configTargetFiles data.TargetFiles, directorTargetFiles data.TargetFiles, targetFiles []*pbgo.File, version int64) testRepositories {
	// Increment the config versions
	r.configTimestampVersion++
	r.configTargetsVersion++
	r.configSnapshotVersion++
	r.configRootVersion++

	// Update the director versions
	r.directorTimestampVersion = version
	r.directorSnapshotVersion = version
	r.directorTargetsVersion = version
	r.directorRootVersion++

	prevConfigRootKey := r.configRootKey
	r.configRootKey = generateKey()
	r.configRoot = generateRoot(r.configRootKey, r.configRootVersion, r.configTimestampKey, r.configTargetsKey, r.configSnapshotKey, prevConfigRootKey, nil)
	r.configTargets = generateTargets(r.configTargetsKey, r.configTargetsVersion, configTargetFiles, nil)
	r.configSnapshot = generateSnapshot(r.snapshotOrgID, r.configSnapshotKey, r.configSnapshotVersion, r.configTargetsVersion, nil)
	r.configTimestamp = generateTimestamp(r.configTimestampKey, r.configTimestampVersion, r.configSnapshotVersion, r.configSnapshot, nil)

	// rotate director keys
	prevDirectorRootKey := r.directorRootKey
	r.directorRootKey = generateKey()

	directorTargetSnapshotDirectorKey := generateKey()
	r.directorTargetsKey = directorTargetSnapshotDirectorKey
	r.directorTimestampKey = directorTargetSnapshotDirectorKey
	r.directorSnapshotKey = directorTargetSnapshotDirectorKey

	r.directorRoot = generateRoot(r.directorRootKey, r.directorRootVersion, r.directorTimestampKey, r.directorTargetsKey, r.directorSnapshotKey, prevDirectorRootKey, nil)
	r.directorTargets = generateTargets(r.directorTargetsKey, r.directorTargetsVersion, directorTargetFiles, nil)
	r.directorSnapshot = generateSnapshot(r.snapshotOrgID, r.directorSnapshotKey, r.directorSnapshotVersion, r.directorTargetsVersion, nil)
	r.directorTimestamp = generateTimestamp(r.directorTimestampKey, r.directorTimestampVersion, r.directorSnapshotVersion, r.directorSnapshot, nil)

	r.targetFiles = targetFiles
	return r
}

func newTestRepository(snapshotOrgID int, version int64, configTargets data.TargetFiles, directorTargets data.TargetFiles, targetFiles []*pbgo.File) testRepositories {
	directorTimestampSnapshotTargetKey := generateKey()
	repos := testRepositories{
		snapshotOrgID:        snapshotOrgID,
		configTimestampKey:   generateKey(),
		configTargetsKey:     generateKey(),
		configSnapshotKey:    generateKey(),
		configRootKey:        generateKey(),
		directorTimestampKey: directorTimestampSnapshotTargetKey,
		directorTargetsKey:   directorTimestampSnapshotTargetKey,
		directorSnapshotKey:  directorTimestampSnapshotTargetKey,
		directorRootKey:      generateKey(),
		targetFiles:          targetFiles,
	}
	repos.configRootVersion = version
	repos.configTimestampVersion = 10 + version
	repos.configTargetsVersion = 100 + version
	repos.configSnapshotVersion = 1000 + version
	repos.directorRootVersion = version
	repos.directorTimestampVersion = 20 + version
	repos.directorTargetsVersion = 200 + version
	repos.directorSnapshotVersion = 2000 + version
	repos.configRoot = generateRoot(repos.configRootKey, version, repos.configTimestampKey, repos.configTargetsKey, repos.configSnapshotKey, nil, nil)
	repos.configTargets = generateTargets(repos.configTargetsKey, 100+version, configTargets, nil)
	repos.configSnapshot = generateSnapshot(snapshotOrgID, repos.configSnapshotKey, 1000+version, repos.configTargetsVersion, nil)
	repos.configTimestamp = generateTimestamp(repos.configTimestampKey, 10+version, repos.configSnapshotVersion, repos.configSnapshot, nil)
	repos.directorRoot = generateRoot(repos.directorRootKey, version, repos.directorTimestampKey, repos.directorTargetsKey, repos.directorSnapshotKey, nil, nil)
	repos.directorTargets = generateTargets(repos.directorTargetsKey, 200+version, directorTargets, nil)
	repos.directorSnapshot = generateSnapshot(snapshotOrgID, repos.directorSnapshotKey, 2000+version, repos.directorTargetsVersion, nil)
	repos.directorTimestamp = generateTimestamp(repos.directorTimestampKey, 20+version, repos.directorSnapshotVersion, repos.directorSnapshot, nil)
	return repos
}

// newTestEmbeddedRepository models the open-source TUF roots embedded in the
// agent: one root version shared by every DC, before any DC-local key rotation.
func newTestEmbeddedRepository(snapshotOrgID int, sharedRootVersion int64, configTargets data.TargetFiles, directorTargets data.TargetFiles, targetFiles []*pbgo.File) testRepositories {
	return newTestRepository(snapshotOrgID, sharedRootVersion, configTargets, directorTargets, targetFiles)
}

// rotateForDC rotates an embedded-style repository once to DC-local keys, the way
// every DC migrated from the shared open-source roots to its own keys: the root
// version moves to sharedRootVersion+1 and is cross-signed by the previous (shared)
// root key so the rotation step verifies from the embedded root. All the signing
// keys become DC-local, and the timestamp/targets/snapshot versions are set
// independently (from dcVersion) to model per-DC version counters.
func (r testRepositories) rotateForDC(snapshotOrgID int, configTargetFiles data.TargetFiles, directorTargetFiles data.TargetFiles, targetFiles []*pbgo.File, dcVersion int64) testRepositories {
	r.snapshotOrgID = snapshotOrgID

	// Rotate the config repository to DC-local keys
	prevConfigRootKey := r.configRootKey
	r.configRootKey = generateKey()
	r.configTimestampKey = generateKey()
	r.configTargetsKey = generateKey()
	r.configSnapshotKey = generateKey()

	r.configRootVersion++
	r.configTimestampVersion = 10 + dcVersion
	r.configTargetsVersion = 100 + dcVersion
	r.configSnapshotVersion = 1000 + dcVersion

	r.configRoot = generateRoot(r.configRootKey, r.configRootVersion, r.configTimestampKey, r.configTargetsKey, r.configSnapshotKey, prevConfigRootKey, nil)
	r.configTargets = generateTargets(r.configTargetsKey, r.configTargetsVersion, configTargetFiles, nil)
	r.configSnapshot = generateSnapshot(r.snapshotOrgID, r.configSnapshotKey, r.configSnapshotVersion, r.configTargetsVersion, nil)
	r.configTimestamp = generateTimestamp(r.configTimestampKey, r.configTimestampVersion, r.configSnapshotVersion, r.configSnapshot, nil)

	// Rotate the director repository to DC-local keys
	prevDirectorRootKey := r.directorRootKey
	r.directorRootKey = generateKey()
	directorTimestampSnapshotTargetKey := generateKey()
	r.directorTimestampKey = directorTimestampSnapshotTargetKey
	r.directorTargetsKey = directorTimestampSnapshotTargetKey
	r.directorSnapshotKey = directorTimestampSnapshotTargetKey

	r.directorRootVersion++
	r.directorTimestampVersion = 20 + dcVersion
	r.directorTargetsVersion = 200 + dcVersion
	r.directorSnapshotVersion = 2000 + dcVersion

	r.directorRoot = generateRoot(r.directorRootKey, r.directorRootVersion, r.directorTimestampKey, r.directorTargetsKey, r.directorSnapshotKey, prevDirectorRootKey, nil)
	r.directorTargets = generateTargets(r.directorTargetsKey, r.directorTargetsVersion, directorTargetFiles, nil)
	r.directorSnapshot = generateSnapshot(r.snapshotOrgID, r.directorSnapshotKey, r.directorSnapshotVersion, r.directorTargetsVersion, nil)
	r.directorTimestamp = generateTimestamp(r.directorTimestampKey, r.directorTimestampVersion, r.directorSnapshotVersion, r.directorSnapshot, nil)

	r.targetFiles = targetFiles
	return r
}

func (r testRepositories) toUpdate() *pbgo.LatestConfigsResponse {
	return &pbgo.LatestConfigsResponse{
		ConfigMetas: &pbgo.ConfigMetas{
			Roots:      []*pbgo.TopMeta{{Version: uint64(r.configRootVersion), Raw: r.configRoot}},
			Timestamp:  &pbgo.TopMeta{Version: uint64(r.configTimestampVersion), Raw: r.configTimestamp},
			Snapshot:   &pbgo.TopMeta{Version: uint64(r.configSnapshotVersion), Raw: r.configSnapshot},
			TopTargets: &pbgo.TopMeta{Version: uint64(r.configTargetsVersion), Raw: r.configTargets},
		},
		DirectorMetas: &pbgo.DirectorMetas{
			Roots:     []*pbgo.TopMeta{{Version: uint64(r.directorRootVersion), Raw: r.directorRoot}},
			Timestamp: &pbgo.TopMeta{Version: uint64(r.directorTimestampVersion), Raw: r.directorTimestamp},
			Snapshot:  &pbgo.TopMeta{Version: uint64(r.directorSnapshotVersion), Raw: r.directorSnapshot},
			Targets:   &pbgo.TopMeta{Version: uint64(r.directorTargetsVersion), Raw: r.directorTargets},
		},
		TargetFiles: r.targetFiles,
	}
}

// toUpdateNoRoots returns the update response a DC sends when the client reports
// the same root version as the DC's current one: no root files at all.
func (r testRepositories) toUpdateNoRoots() *pbgo.LatestConfigsResponse {
	update := r.toUpdate()
	update.ConfigMetas.Roots = nil
	update.DirectorMetas.Roots = nil
	return update
}

func generateRoot(key keys.Signer, version int64, timestampKey keys.Signer, targetsKey keys.Signer, snapshotKey keys.Signer, previousRootKey keys.Signer, expires *time.Time) []byte {
	root := data.NewRoot()
	root.Version = version
	root.Expires = time.Now().Add(1 * time.Hour)
	if expires != nil {
		root.Expires = *expires
	}
	root.AddKey(key.PublicData())
	root.AddKey(timestampKey.PublicData())
	root.AddKey(targetsKey.PublicData())
	root.AddKey(snapshotKey.PublicData())
	root.Roles["root"] = &data.Role{
		KeyIDs:    key.PublicData().IDs(),
		Threshold: 1,
	}
	root.Roles["timestamp"] = &data.Role{
		KeyIDs:    timestampKey.PublicData().IDs(),
		Threshold: 1,
	}
	root.Roles["targets"] = &data.Role{
		KeyIDs:    targetsKey.PublicData().IDs(),
		Threshold: 1,
	}
	root.Roles["snapshot"] = &data.Role{
		KeyIDs:    snapshotKey.PublicData().IDs(),
		Threshold: 1,
	}

	rootSigners := []keys.Signer{key}
	if previousRootKey != nil {
		rootSigners = append(rootSigners, previousRootKey)
	}

	signedRoot, _ := sign.Marshal(&root, rootSigners...)
	serializedRoot, _ := json.Marshal(signedRoot)
	return serializedRoot
}

func generateTimestamp(key keys.Signer, version int64, snapshotVersion int64, snapshot []byte, expires *time.Time) []byte {
	meta := data.NewTimestamp()
	meta.Expires = time.Now().Add(1 * time.Hour)
	if expires != nil {
		meta.Expires = *expires
	}
	meta.Version = version
	meta.Meta["snapshot.json"] = data.TimestampFileMeta{Version: snapshotVersion, Length: int64(len(snapshot)), Hashes: data.Hashes{
		"sha256": hashSha256(snapshot),
	}}
	signed, _ := sign.Marshal(&meta, key)
	serialized, _ := json.Marshal(signed)
	return serialized
}

func generateTargets(key keys.Signer, version int64, targets data.TargetFiles, expires *time.Time) []byte {
	meta := data.NewTargets()
	meta.Expires = time.Now().Add(1 * time.Hour)
	if expires != nil {
		meta.Expires = *expires
	}
	meta.Version = version
	meta.Targets = targets
	signed, _ := sign.Marshal(&meta, key)
	serialized, _ := json.Marshal(signed)
	return serialized
}

func generateSnapshot(orgID int, key keys.Signer, version int64, targetsVersion int64, expires *time.Time) []byte {
	return generateSnapshotWithMeta(orgID, key, version, data.SnapshotFileMeta{Version: targetsVersion}, expires)
}

func generateSnapshotWithMeta(orgID int, key keys.Signer, version int64, targetsMeta data.SnapshotFileMeta, expires *time.Time) []byte {
	meta := data.NewSnapshot()
	meta.Expires = time.Now().Add(1 * time.Hour)
	if expires != nil {
		meta.Expires = *expires
	}
	meta.Version = version
	meta.Meta["targets.json"] = targetsMeta

	if orgID != 0 {
		uuid := getTestOrgUUIDFromID(orgID)
		customData := &snapshotCustomData{OrgUUID: &uuid}
		customDataBytes, _ := json.Marshal(customData)
		customDataBytesRaw := json.RawMessage(customDataBytes)
		meta.Custom = &customDataBytesRaw
	}

	signed, _ := sign.Marshal(&meta, key)
	serialized, _ := json.Marshal(signed)
	return serialized
}

func hashSha256(data []byte) []byte {
	hash := sha256.Sum256(data)
	return hash[:]
}

func generateTarget() ([]byte, data.TargetFileMeta) {
	file := make([]byte, 128)
	rand.Read(file)
	return file, data.TargetFileMeta{
		FileMeta: data.FileMeta{
			Length: int64(len(file)),
			Hashes: data.Hashes{
				"sha256": hashSha256(file),
			},
		},
	}
}
