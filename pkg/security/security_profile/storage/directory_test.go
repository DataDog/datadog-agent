// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package storage holds files related to storages for security profiles
package storage

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	adprotov1 "github.com/DataDog/agent-payload/v5/cws/dumpsv1"
	"github.com/DataDog/datadog-go/v5/statsd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/security/config"
	"github.com/DataDog/datadog-agent/pkg/security/metrics"
	cgroupModel "github.com/DataDog/datadog-agent/pkg/security/resolvers/cgroup/model"
	"github.com/DataDog/datadog-agent/pkg/security/security_profile/profile"
)

type profileWithSelector struct {
	profile  *profile.Profile
	selector cgroupModel.WorkloadSelector
}

func newProfileWithSelector(name string, imageName string, imageTag string) *profileWithSelector {
	pws := &profileWithSelector{}
	pws.selector.Image = imageName
	pws.selector.Tag = imageTag
	pws.profile = profile.New(profile.WithWorkloadSelector(pws.selector))
	pws.profile.Metadata.Name = name
	return pws
}

func TestDirectory(t *testing.T) {
	testDir := t.TempDir()
	const maxDirEntries = 2

	storageRequests := []config.StorageRequest{
		{
			Type:            config.LocalStorage,
			Format:          config.JSON,
			OutputDirectory: testDir,
		},
		{
			Type:            config.LocalStorage,
			Format:          config.Profile,
			OutputDirectory: testDir,
		},
	}

	profile1 := newProfileWithSelector("profile1", "image1", "tag1")
	profile2 := newProfileWithSelector("profile2", "image2", "tag2")
	profile3 := newProfileWithSelector("profile3", "image3", "tag3")

	d, err := NewDirectory(testDir, maxDirEntries)
	require.NoError(t, err)

	t.Run("persist", func(t *testing.T) {
		// Check that profiles can be persisted
		for _, p := range []*profileWithSelector{profile1, profile2, profile3} {
			for _, sr := range storageRequests {
				b, err := p.profile.Encode(sr.Format)
				require.NoErrorf(t, err, "failed to encode profile %s", p.profile.Metadata.Name)
				err = d.Persist(sr, p.profile, b)
				require.NoErrorf(t, err, "failed to persist profile %s", p.profile.Metadata.Name)
			}
		}
	})

	t.Run("load", func(t *testing.T) {
		// Check that profiles can be loaded
		for _, p := range []*profileWithSelector{profile2, profile3} {
			// Check that files for profile2 and profile3 exist in the directory
			for _, sr := range storageRequests {
				expectedPath := filepath.Join(testDir, p.profile.Metadata.Name+"."+sr.Format.String())
				fi, err := os.Stat(expectedPath)
				require.NoErrorf(t, err, "failed to stat file %s", expectedPath)
				assert.Greater(t, fi.Size(), int64(0), "file %s is empty", expectedPath)
			}

			// Check that profile2 and profile3 can be loaded
			loaded := profile.New()
			ok, err := d.Load(&p.selector, loaded)
			require.NoErrorf(t, err, "failed to load profile %s", p.profile.Metadata.Name)
			require.True(t, ok, "failed to load profile %s", p.profile.Metadata.Name)
			require.NotNilf(t, loaded.GetWorkloadSelector(), "failed to get selector for profile %s", p.profile.Metadata.Name)
			assert.Equalf(t, p.selector.Image, loaded.GetWorkloadSelector().Image, "failed to match image for profile %s", p.profile.Metadata.Name)
			assert.Equalf(t, p.selector.Tag, loaded.GetWorkloadSelector().Tag, "failed to match tag for profile %s", p.profile.Metadata.Name)
			assert.Equalf(t, p.profile.Metadata.Name, loaded.Metadata.Name, "failed to match name for profile %s", p.profile.Metadata.Name)
		}
	})

	t.Run("eviction", func(t *testing.T) {
		for _, p := range []*profileWithSelector{profile1} {
			// Check that profile1 cannot be loaded
			loaded := profile.New()
			ok, err := d.Load(&p.selector, loaded)
			require.NoErrorf(t, err, "no profile should not return any error %s", p.profile.Metadata.Name)
			assert.Falsef(t, ok, "profile should not be loaded %s", p.profile.Metadata.Name)

			// Check that profile1 files were removed from the directory
			for _, sr := range storageRequests {
				expectedPath := filepath.Join(testDir, p.profile.Metadata.Name+"."+sr.Format.String())
				_, err := os.Stat(expectedPath)
				assert.ErrorIsf(t, err, os.ErrNotExist, "file %s should not exist", expectedPath)
			}
		}
	})

	t.Run("wildcard", func(t *testing.T) {
		// Check that profile2 and profile3 can be loaded through a wildcard selector
		for _, p := range []*profileWithSelector{profile2, profile3} {
			loaded := profile.New()
			wildCardSelector := cgroupModel.WorkloadSelector{Image: p.selector.Image, Tag: "*"}
			ok, err := d.Load(&wildCardSelector, loaded)
			require.NoErrorf(t, err, "failed to load profile %s", p.profile.Metadata.Name)
			require.True(t, ok, "failed to load profile %s", p.profile.Metadata.Name)
			require.NotNilf(t, loaded.GetWorkloadSelector(), "failed to get selector for profile %s", p.profile.Metadata.Name)
			assert.Equalf(t, p.selector.Image, loaded.GetWorkloadSelector().Image, "failed to match image for profile %s", p.profile.Metadata.Name)
			assert.Equalf(t, p.selector.Tag, loaded.GetWorkloadSelector().Tag, "failed to match tag for profile %s", p.profile.Metadata.Name)
			assert.Equalf(t, p.profile.Metadata.Name, loaded.Metadata.Name, "failed to match name for profile %s", p.profile.Metadata.Name)
		}
	})

	t.Run("startup", func(t *testing.T) {
		// Check that profiles can be loaded at startup
		d1, err := NewDirectory(testDir, maxDirEntries)
		require.NoError(t, err)
		for _, p := range []*profileWithSelector{profile2, profile3} {
			// Check that profile2 and profile3 can be loaded
			loaded := profile.New()
			ok, err := d1.Load(&p.selector, loaded)
			require.NoErrorf(t, err, "failed to load profile %s", p.profile.Metadata.Name)
			require.True(t, ok, "failed to load profile %s", p.profile.Metadata.Name)
			require.NotNilf(t, loaded.GetWorkloadSelector(), "failed to get selector for profile %s", p.profile.Metadata.Name)
			assert.Equalf(t, p.selector.Image, loaded.GetWorkloadSelector().Image, "failed to match image for profile %s", p.profile.Metadata.Name)
			assert.Equalf(t, p.selector.Tag, loaded.GetWorkloadSelector().Tag, "failed to match tag for profile %s", p.profile.Metadata.Name)
			assert.Equalf(t, p.profile.Metadata.Name, loaded.Metadata.Name, "failed to match name for profile %s", p.profile.Metadata.Name)
		}
	})
}

func TestDirectoryShortImagesBySelector(t *testing.T) {
	dir := t.TempDir()
	request := config.StorageRequest{Type: config.LocalStorage, Format: config.Profile}

	d, err := NewDirectory(dir, 10)
	require.NoError(t, err)

	withShortImage := newProfileWithSelector("with", "image1", "*")
	withShortImage.profile.PrepareNewVersion("v1", []string{"short_image:app"}, 4, 1)
	withoutShortImage := newProfileWithSelector("without", "image2", "*")

	for _, p := range []*profileWithSelector{withShortImage, withoutShortImage} {
		b, err := p.profile.Encode(request.Format)
		require.NoError(t, err)
		require.NoError(t, d.Persist(request, p.profile, b))
	}

	expected := map[cgroupModel.WorkloadSelector]string{withShortImage.selector: "app"}
	assert.Equal(t, expected, d.ShortImagesBySelector())

	reloaded, err := NewDirectory(dir, 10)
	require.NoError(t, err)
	assert.Equal(t, expected, reloaded.ShortImagesBySelector())
}

func TestDirectoryContainerAndCGroupIsolation(t *testing.T) {
	dir := t.TempDir()
	request := config.StorageRequest{Type: config.LocalStorage, Format: config.Profile}

	d, err := NewDirectory(dir, 10)
	require.NoError(t, err)

	ctrSelector := cgroupModel.WorkloadSelector{Image: "nginx", Tag: "*", IsCGroup: false}
	ctrProfile := profile.New(profile.WithWorkloadSelector(ctrSelector))
	ctrProfile.Metadata.Name = "container-nginx"
	ctrProfile.Metadata.ContainerID = "1111111111111111111111111111111111111111111111111111111111111111"
	ctrProfile.PrepareNewVersion("1.0", []string{"image_name:nginx", "image_tag:1.0"}, 4, 1)

	cgSelector := cgroupModel.WorkloadSelector{Image: "nginx", Tag: "*", IsCGroup: true}
	cgProfile := profile.New(profile.WithWorkloadSelector(cgSelector))
	cgProfile.Metadata.Name = "cgroup-nginx"
	cgProfile.Metadata.CGroupContext.CGroupID = "/system.slice/nginx.service"
	cgProfile.PrepareNewVersion("latest", []string{"service:nginx", "version:latest"}, 4, 1)

	for _, p := range []*profile.Profile{ctrProfile, cgProfile} {
		b, err := p.Encode(request.Format)
		require.NoError(t, err)
		require.NoError(t, d.Persist(request, p, b))
	}

	assert.Len(t, d.SizesBySelector(), 2)

	reloaded, err := NewDirectory(dir, 10)
	require.NoError(t, err)
	assert.Len(t, reloaded.SizesBySelector(), 2)

	loadedCtr := profile.New()
	ok, err := reloaded.Load(&ctrSelector, loadedCtr)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "container-nginx", loadedCtr.Metadata.Name)
	assert.False(t, loadedCtr.GetWorkloadSelector().IsCGroup)

	loadedCg := profile.New()
	ok, err = reloaded.Load(&cgSelector, loadedCg)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "cgroup-nginx", loadedCg.Metadata.Name)
	assert.True(t, loadedCg.GetWorkloadSelector().IsCGroup)
}

func TestClearLocalProfilesOnStart(t *testing.T) {
	write := func(t *testing.T, dir, name, contents string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, []byte(contents), 0600))
		return path
	}

	t.Run("deletes stored profiles but keeps unrelated files", func(t *testing.T) {
		dir := t.TempDir()
		profilePath := write(t, dir, "old.profile", "profile")
		gzPath := write(t, dir, "old.profile.gz", "gz")
		jsonPath := write(t, dir, "old.json", "json")
		notesPath := write(t, dir, "notes.txt", "keep me")

		require.NoError(t, ClearLocalProfilesOnStart(dir))

		for _, p := range []string{profilePath, gzPath, jsonPath} {
			_, err := os.Stat(p)
			assert.ErrorIs(t, err, os.ErrNotExist)
		}
		_, err := os.Stat(notesPath)
		require.NoError(t, err, "unrelated files must not be deleted")
	})

	t.Run("missing directory is a no-op", func(t *testing.T) {
		require.NoError(t, ClearLocalProfilesOnStart(filepath.Join(t.TempDir(), "profiles")))
	})
}

func TestDirectoryPersistRejectsUnsafeNames(t *testing.T) {
	rootDir := t.TempDir()
	profilesDir := filepath.Join(rootDir, "profiles")

	d, err := NewDirectory(profilesDir, 10)
	require.NoError(t, err)

	request := config.StorageRequest{
		Type:   config.LocalStorage,
		Format: config.Protobuf,
	}

	for _, name := range []string{"", ".", "..", "../escaped", "sub/dir", "..\\escaped", "nul\x00byte"} {
		p := newProfileWithSelector(name, "image", "tag")
		b, err := p.profile.Encode(request.Format)
		require.NoError(t, err)
		assert.Errorf(t, d.Persist(request, p.profile, b), "profile name %q should be rejected", name)
	}

	_, err = os.Stat(filepath.Join(rootDir, "escaped."+request.Format.String()))
	assert.ErrorIs(t, err, os.ErrNotExist, "no file must be written outside of the profiles directory")
}

func TestNewDirectoryRemovesInvalidProfileFiles(t *testing.T) {
	testDir := t.TempDir()

	corruptedPath := filepath.Join(testDir, "corrupted.profile")
	require.NoError(t, os.WriteFile(corruptedPath, []byte("not-valid-protobuf"), 0400))

	noMetadataRaw, err := (&adprotov1.SecurityProfile{
		Selector: &adprotov1.ProfileSelector{ImageName: "img", ImageTag: "tag"},
	}).MarshalVT()
	require.NoError(t, err)
	noMetadataPath := filepath.Join(testDir, "no-metadata.profile")
	require.NoError(t, os.WriteFile(noMetadataPath, noMetadataRaw, 0400))

	noSelectorRaw, err := (&adprotov1.SecurityProfile{
		Metadata: &adprotov1.Metadata{Name: "no-selector"},
	}).MarshalVT()
	require.NoError(t, err)
	noSelectorPath := filepath.Join(testDir, "no-selector.profile")
	require.NoError(t, os.WriteFile(noSelectorPath, noSelectorRaw, 0400))

	valid := newProfileWithSelector("valid", "image1", "tag1")
	validBuf, err := valid.profile.Encode(config.Profile)
	require.NoError(t, err)
	validPath := filepath.Join(testDir, "valid.profile")
	require.NoError(t, os.WriteFile(validPath, validBuf.Bytes(), 0400))

	var unreadablePath string
	if os.Geteuid() != 0 {
		unreadablePath = filepath.Join(testDir, "unreadable.profile")
		require.NoError(t, os.WriteFile(unreadablePath, validBuf.Bytes(), 0000))
	}

	d, err := NewDirectory(testDir, 10)
	require.NoError(t, err)

	for _, invalidPath := range []string{corruptedPath, noMetadataPath, noSelectorPath} {
		_, err := os.Stat(invalidPath)
		assert.ErrorIsf(t, err, os.ErrNotExist, "invalid profile file %s should be removed", invalidPath)
	}

	if unreadablePath != "" {
		_, err = os.Stat(unreadablePath)
		require.NoError(t, err, "unreadable profile file must not be removed")
	}

	_, err = profile.LoadProtoFromFile(filepath.Join(testDir, "missing.profile"))
	require.Error(t, err)
	assert.NotErrorIs(t, err, profile.ErrDecodeProtobufProfile)

	_, err = os.Stat(validPath)
	require.NoError(t, err)

	loaded := profile.New()
	ok, err := d.Load(&valid.selector, loaded)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, valid.profile.Metadata.Name, loaded.Metadata.Name)
}

func TestDirectoryPersistWithoutImageTags(t *testing.T) {
	d, err := NewDirectory(t.TempDir(), 10)
	require.NoError(t, err)

	request := config.StorageRequest{
		Type:   config.LocalStorage,
		Format: config.Protobuf,
	}

	p := profile.New()
	p.Metadata.Name = "no-image-tags"
	p.Metadata.ContainerID = "0123456789abcdef"
	require.Nil(t, p.GetWorkloadSelector())

	b, err := p.Encode(request.Format)
	require.NoError(t, err)
	require.NotPanics(t, func() { err = d.Persist(request, p, b) })
	require.ErrorIs(t, err, ErrUnresolvedWorkloadSelector)

	_, err = os.Stat(filepath.Join(d.directoryPath, "no-image-tags."+request.Format.String()))
	assert.ErrorIs(t, err, os.ErrNotExist)
	assert.Zero(t, d.profiles.Len())
}

// countRecorder records the counts sent through Count, per tags.
type countRecorder struct {
	statsd.NoOpClient
	counts map[string]int64
}

func (r *countRecorder) Count(name string, value int64, tags []string, _ float64) error {
	slices.Sort(tags)
	r.counts[name+"|"+strings.Join(tags, ",")] += value
	return nil
}

// A profile evicted by the LRU is counted as deleted with its workload and the max_profiles reason, once.
func TestDirectoryDeletedTelemetry(t *testing.T) {
	testDir := t.TempDir()
	d, err := NewDirectory(testDir, 1)
	require.NoError(t, err)

	request := config.StorageRequest{Type: config.LocalStorage, Format: config.Profile, OutputDirectory: testDir}
	for _, p := range []*profileWithSelector{newProfileWithSelector("profile1", "image1", "tag1"), newProfileWithSelector("profile2", "image2", "tag2")} {
		b, err := p.profile.Encode(request.Format)
		require.NoError(t, err)
		require.NoError(t, d.Persist(request, p.profile, b))
	}

	recorder := &countRecorder{counts: map[string]int64{}}
	d.SendDeletedTelemetry(recorder, metrics.MetricSecurityProfileV2LocalStorageProfilesDeleted)
	assert.Equal(t, map[string]int64{
		metrics.MetricSecurityProfileV2LocalStorageProfilesDeleted + "|profile_image_name:image1,profile_image_tag:tag1,reason:max_profiles": 1,
	}, recorder.counts)

	recorder.counts = map[string]int64{}
	d.SendDeletedTelemetry(recorder, metrics.MetricSecurityProfileV2LocalStorageProfilesDeleted)
	assert.Empty(t, recorder.counts, "a deletion is sent once")
}
