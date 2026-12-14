// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package authoredscripts

import (
	"context"
	"errors"
	"fmt"

	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/artifactstore"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const (
	artifactDigestIDPrefix       = "sha256-"
	authoredScriptCacheDirectory = "dd-authored-script"
	// defaultMaxCacheBytes is the approximate cache size above which the least
	// recently used artifacts are evicted. TODO: make it configurable
	defaultMaxCacheBytes = int64(4 << 30) // 4 GiB
)

// PackageMaterializer materializes an authored-script package. MaterializationID must
// identify every materialization choice not represented by the package digest.
type PackageMaterializer interface {
	MaterializationID() string
	Materialize(ctx context.Context, descriptor Descriptor, destination string) error
}

// ArtifactResolver resolves descriptors to validated local artifacts.
type ArtifactResolver struct {
	store             *artifactstore.Store
	materializer      PackageMaterializer
	materializationID string
	maxCacheBytes     int64
}

// NewArtifactResolver creates an authored-script artifact resolver.
func NewArtifactResolver(rootDirectory string, materializer PackageMaterializer) (*ArtifactResolver, error) {
	if materializer == nil {
		return nil, errors.New("authored-script package materializer is required")
	}
	materializationID := materializer.MaterializationID()
	if materializationID == "" {
		return nil, errors.New("authored-script package materialization ID is required")
	}
	store, err := artifactstore.New(rootDirectory)
	if err != nil {
		return nil, fmt.Errorf("could not create authored-script artifact store: %w", err)
	}
	return &ArtifactResolver{
		store:             store,
		materializer:      materializer,
		materializationID: materializationID,
		maxCacheBytes:     defaultMaxCacheBytes,
	}, nil
}

// NewDefaultArtifactResolver creates an artifact resolver rooted in the
// platform-specific authored-script cache directory.
func NewDefaultArtifactResolver(materializer PackageMaterializer) (*ArtifactResolver, error) {
	rootDirectory, err := defaultArtifactStoreRoot()
	if err != nil {
		return nil, err
	}
	return NewArtifactResolver(rootDirectory, materializer)
}

// NewUserArtifactResolver creates an artifact resolver rooted in the current user's
// authored-script cache directory.
func NewUserArtifactResolver(materializer PackageMaterializer) (*ArtifactResolver, error) {
	return NewDefaultArtifactResolver(materializer)
}

// Resolve returns a leased, validated local artifact, downloading and publishing
// it on a cache miss. The descriptor must already be authorized by the catalog.
func (r *ArtifactResolver) Resolve(ctx context.Context, descriptor Descriptor) (*ResolvedArtifact, error) {
	if err := descriptor.Validate(); err != nil {
		return nil, err
	}

	downloaded := false
	lease, err := r.store.Acquire(
		ctx,
		r.artifactKey(descriptor),
		func(ctx context.Context, destination string) error {
			downloaded = true
			return r.materializer.Materialize(ctx, descriptor, destination)
		},
		func(ctx context.Context, directory string) error {
			return validateCachedPackage(ctx, descriptor, directory)
		},
	)
	if err != nil {
		return nil, fmt.Errorf("could not ensure authored-script package %q version %q: %w", descriptor.Package, descriptor.Version, err)
	}
	if downloaded {
		// Only downloads grow the cache, so enforce the budget after them.
		// The artifact just resolved is leased and therefore kept.
		r.pruneCache(ctx)
	}
	return &ResolvedArtifact{
		LocalArtifact: LocalArtifact{Directory: lease.Directory},
		lease:         lease,
	}, nil
}

// pruneCache evicts least recently used artifacts while the cache exceeds its
// budget. Failures are logged; they never fail resolution.
func (r *ArtifactResolver) pruneCache(ctx context.Context) {
	result, err := r.store.Prune(ctx, r.maxCacheBytes)
	if err != nil {
		log.Warnf("authored-script cache prune aborted: %v", err)
	}
	for _, entryErr := range result.Errors {
		log.Warnf("authored-script cache prune error: %v", entryErr)
	}
	if result.Evicted > 0 {
		log.Infof("authored-script cache evicted %d artifact(s), %d bytes remaining", result.Evicted, result.RemainingBytes)
	}
}

func (r *ArtifactResolver) artifactKey(descriptor Descriptor) artifactstore.Key {
	return artifactstore.Key{
		Namespace: descriptor.Package,
		ID:        artifactDigestIDPrefix + descriptor.SHA256,
		Variant:   r.materializationID,
	}
}

func validateCachedPackage(ctx context.Context, descriptor Descriptor, directory string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := LoadPackage(descriptor.FQN, descriptor, LocalArtifact{Directory: directory})
	if err != nil {
		return fmt.Errorf("could not validate downloaded authored-script package: %w", err)
	}
	return ctx.Err()
}
