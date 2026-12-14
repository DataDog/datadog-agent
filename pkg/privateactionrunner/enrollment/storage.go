// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package enrollment

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/gofrs/flock"

	configModel "github.com/DataDog/datadog-agent/pkg/config/model"
	configUtils "github.com/DataDog/datadog-agent/pkg/config/utils"
	par "github.com/DataDog/datadog-agent/pkg/privateactionrunner"
	log "github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/logging"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/runnerkey"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/util"
	"github.com/DataDog/datadog-agent/pkg/util/flavor"
)

// IdentityStorage loads and persists the runner identity.
type IdentityStorage interface {
	// Load returns the stored identity, or nil if there is none.
	Load(ctx context.Context) (*PersistedIdentity, error)
	Persist(ctx context.Context, result *Result) error
	// PersistEncryptionKey adds an encryption key to the stored identity with the given URN,
	// for identities persisted before the encryption key existed. It reports whether it
	// wrote the key: a Cluster Agent follower leaves the write to the leader.
	PersistEncryptionKey(ctx context.Context, urn string, key *runnerkey.Key) (bool, error)
	// LoadEncryptionKey returns the encryption key stored with the identity with the
	// given URN, or nil if there is none.
	LoadEncryptionKey(ctx context.Context, urn string) (*runnerkey.Key, error)
}

// LeaderSource reports whether this replica is the leader and notifies leadership changes.
type LeaderSource interface {
	IsLeader() bool
	Subscribe() (leadershipChange <-chan struct{}, isLeader func() bool)
}

// NewIdentityStorage returns the K8s secret storage on the Cluster Agent when configured, the identity file otherwise.
// leader is only used by the K8s secret storage.
func NewIdentityStorage(cfg configModel.Reader, leader LeaderSource) IdentityStorage {
	if cfg.GetBool(par.IdentityUseK8sSecret) && flavor.GetFlavor() == flavor.ClusterAgent {
		return newK8sIdentityStorage(cfg, leader)
	}
	return &fileIdentityStorage{cfg: cfg}
}

type fileIdentityStorage struct {
	cfg configModel.Reader
}

func (s *fileIdentityStorage) Load(_ context.Context) (*PersistedIdentity, error) {
	return getIdentityFromFile(s.cfg)
}

func (s *fileIdentityStorage) Persist(_ context.Context, result *Result) error {
	return persistIdentityToFile(s.cfg, result)
}

func (s *fileIdentityStorage) LoadEncryptionKey(_ context.Context, urn string) (*runnerkey.Key, error) {
	identity, err := getIdentityFromFile(s.cfg)
	if err != nil || identity == nil || identity.URN != urn || identity.EncryptionPrivateKey == "" {
		return nil, err
	}
	return runnerkey.Decode(identity.EncryptionPrivateKey)
}

// identityLockRetryDelay spaces attempts to take the identity file lock.
const identityLockRetryDelay = 100 * time.Millisecond

func (s *fileIdentityStorage) PersistEncryptionKey(ctx context.Context, urn string, key *runnerkey.Key) (written bool, err error) {
	// Another runner process using the same identity file (for example during an
	// upgrade) may be adding a key too. The lock and the check below keep the first key.
	fileLock := flock.New(GetIdentityFilePath(s.cfg) + ".lock")
	if _, err := fileLock.TryLockContext(ctx, identityLockRetryDelay); err != nil {
		return false, fmt.Errorf("failed to lock identity file: %w", err)
	}
	defer func() {
		if unlockErr := fileLock.Unlock(); unlockErr != nil && err == nil {
			err = fmt.Errorf("failed to unlock identity file: %w", unlockErr)
		}
	}()

	identity, err := getIdentityFromFile(s.cfg)
	if err != nil {
		return false, err
	}
	if identity == nil || identity.URN != urn {
		return false, errors.New("identity file does not hold the running identity")
	}
	if identity.EncryptionPrivateKey != "" {
		// Another process added a key first: the caller loads that one.
		return false, nil
	}
	encodedKey, err := key.Encode()
	if err != nil {
		return false, err
	}
	identity.EncryptionPrivateKey = encodedKey
	if err := writeIdentityFile(GetIdentityFilePath(s.cfg), identity); err != nil {
		return false, err
	}
	log.Infof("Private Runner encryption key persisted to %s", GetIdentityFilePath(s.cfg))
	return true, nil
}

// RotateIdentity persists a new identity for explicit rotation.
func RotateIdentity(ctx context.Context, cfg configModel.Reader, result *Result) error {
	if cfg.GetBool(par.IdentityUseK8sSecret) && flavor.GetFlavor() == flavor.ClusterAgent {
		return persistIdentityToK8sSecretNoLeader(ctx, cfg, result)
	}
	return persistIdentityToFile(cfg, result)
}

// getIdentityFromFile returns the identity of the private action runner from the identity file. Returns nil if the identity file does not exist
func getIdentityFromFile(cfg configModel.Reader) (*PersistedIdentity, error) {
	filePath := GetIdentityFilePath(cfg)
	if _, err := os.Stat(filePath); os.IsNotExist(err) {
		return nil, nil
	}

	data, err := os.ReadFile(filePath)
	if err != nil {
		return nil, fmt.Errorf("failed to read identity file: %w", err)
	}

	var identityContent PersistedIdentity
	if err := json.Unmarshal(data, &identityContent); err != nil {
		return nil, fmt.Errorf("failed to parse identity file JSON: %w", err)
	}

	if identityContent.URN == "" {
		return nil, errors.New("URN is empty in identity file")
	}
	if identityContent.PrivateKey == "" {
		return nil, errors.New("private key is empty in identity file")
	}

	return &identityContent, nil
}

// persistIdentityToFile saves the enrollment result to the identity file
func persistIdentityToFile(cfg configModel.Reader, result *Result) error {
	filePath := GetIdentityFilePath(cfg)

	privateKeyJWK, err := util.EcdsaToJWK(result.PrivateKey)
	if err != nil {
		return fmt.Errorf("failed to convert private key to JWK: %w", err)
	}
	marshalledPrivateKey, err := privateKeyJWK.MarshalJSON()
	if err != nil {
		return fmt.Errorf("failed to marshal private key to JSON: %w", err)
	}
	encodedEncryptionKey, err := ensureEncryptionKey(result)
	if err != nil {
		return err
	}

	if err := writeIdentityFile(filePath, &PersistedIdentity{
		PrivateKey:           base64.RawURLEncoding.EncodeToString(marshalledPrivateKey),
		URN:                  result.URN,
		Hostname:             result.Hostname,
		APIKeyHash:           result.APIKeyHash,
		WIFOrgUUID:           result.WIFOrgUUID,
		WIFSite:              result.WIFSite,
		EncryptionPrivateKey: encodedEncryptionKey,
	}); err != nil {
		return err
	}

	log.Infof("Private Runner identity successfully persisted to %s", filePath)
	return nil
}

func writeIdentityFile(filePath string, identity *PersistedIdentity) error {
	jsonData, err := json.Marshal(identity)
	if err != nil {
		return fmt.Errorf("failed to marshal identity content to JSON: %w", err)
	}

	filePath = resolveSymlinks(filePath)

	// Write a temporary file and rename it over the identity, so a failed write never
	// leaves a truncated identity behind. CreateTemp creates the file with mode 0600.
	tmp, err := os.CreateTemp(filepath.Dir(filePath), filepath.Base(filePath)+".tmp-")
	if err != nil {
		return fmt.Errorf("failed to create temporary identity file: %w", err)
	}
	tmpName := tmp.Name()
	_, err = tmp.Write(jsonData)
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmpName, filePath)
	}
	if err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("failed to write identity file: %w", err)
	}
	return nil
}

// maxSymlinkHops bounds symlink resolution, so a link cycle cannot loop forever.
const maxSymlinkHops = 40

// resolveSymlinks follows a symlinked identity path to its target, even one that does
// not exist yet, so the identity is written through the link as os.WriteFile did:
// renaming over the link itself would replace it.
func resolveSymlinks(filePath string) string {
	for range maxSymlinkHops {
		info, err := os.Lstat(filePath)
		if err != nil || info.Mode()&os.ModeSymlink == 0 {
			return filePath
		}
		target, err := os.Readlink(filePath)
		if err != nil {
			return filePath
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(filePath), target)
		}
		filePath = target
	}
	return filePath
}

// GetIdentityFilePath returns the path used to persist the runner's self-enrollment identity.
func GetIdentityFilePath(cfg configModel.Reader) string {
	if configPath := cfg.GetString(par.IdentityFilePath); configPath != "" {
		return configPath
	}
	// similarly to pkg/api/security/cert/cert_getter.go we also check if auth_token_file_path as a fallback since customers would probably want these files to be next to each other
	if cfg.GetString("auth_token_file_path") != "" {
		return filepath.Join(filepath.Dir(cfg.GetString("auth_token_file_path")), defaultIdentityFileName)
	}
	return filepath.Join(configUtils.ConfFileDirectory(cfg), defaultIdentityFileName)
}
