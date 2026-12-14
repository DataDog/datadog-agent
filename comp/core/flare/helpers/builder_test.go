// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package helpers

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	flarebuilder "github.com/DataDog/datadog-agent/comp/core/flare/builder"
	"github.com/DataDog/datadog-agent/pkg/util/archive"
	"github.com/DataDog/datadog-agent/pkg/util/hostname/validate"
)

var FromSlash = filepath.FromSlash

func setupDirWithData(t *testing.T) string {
	root := filepath.Join(t.TempDir(), "root")
	require.NoError(t, os.MkdirAll(filepath.Join(root, "depth1", "depth2"), os.ModePerm))

	f1 := filepath.Join(root, "test1")
	f2 := filepath.Join(root, "test2")
	f3 := filepath.Join(root, "depth1", "test3")
	f4 := filepath.Join(root, "depth1", "depth2", "test4")

	require.NoError(t, os.WriteFile(f1, []byte("some data"), os.ModePerm))
	require.NoError(t, os.WriteFile(f2, []byte("some data\napi_key: 123456789006789009"), os.ModePerm))
	require.NoError(t, os.WriteFile(f3, []byte("some data"), os.ModePerm))
	require.NoError(t, os.WriteFile(f4, []byte("some data"), os.ModePerm))

	return root
}

func assertFileContent(t *testing.T, fb *builder, expected string, path string) {
	path = filepath.Join(fb.flareDir, FromSlash(path))

	require.FileExists(t, path)
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, expected, string(content))
}

func getNewBuilder(t *testing.T) *builder {
	f, err := NewFlareBuilder("test-hostname", false, flarebuilder.FlareArgs{})
	require.NotNil(t, f)
	require.NoError(t, err)

	fb, success := f.(*builder)
	require.True(t, success, "FlareBuilder returned by FlareBuilder is not a *builder type")
	return fb
}

func TestNewFlareBuilderEmptyHostnameFallsBackToUnknown(t *testing.T) {
	fb, err := NewFlareBuilder("", false, flarebuilder.FlareArgs{})
	require.NoError(t, err)
	require.IsType(t, &builder{}, fb)
	b := fb.(*builder)

	// Not calling Save would leave the temp dir behind.
	t.Cleanup(func() {
		require.NoError(t, b.logFile.Close())
		require.NoError(t, os.RemoveAll(b.tmpDir))
	})

	require.Equal(t, filepath.Join(b.tmpDir, "unknown"), b.flareDir)
}

func TestNewFlareBuilder(t *testing.T) {
	fb := getNewBuilder(t)

	require.DirExists(t, fb.tmpDir)
	require.DirExists(t, fb.flareDir)
	require.FileExists(t, filepath.Join(fb.flareDir, "flare_creation.log"))

	archive, err := fb.Save()
	require.NoError(t, err)

	assert.Eventually(t, func() bool {
		info, err := os.Lstat(archive)
		return err == nil && !info.IsDir()
	}, 3*time.Second, 10*time.Millisecond, "unable to find file %q", archive)
	assert.FileExists(t, archive)
	os.RemoveAll(archive)

	assert.NoDirExists(t, fb.tmpDir)
	assert.NoDirExists(t, fb.flareDir)
}

func TestSave(t *testing.T) {
	fb := getNewBuilder(t)

	root := setupDirWithData(t)
	fb.CopyDirTo(root, "test", func(string) bool { return true })
	fb.AddFile("test.data", []byte("some data"))

	archivePath, err := fb.Save()
	require.NoError(t, err)
	assert.NoDirExists(t, fb.tmpDir)

	require.Eventually(t, func() bool {
		info, err := os.Lstat(archivePath)
		return err == nil && !info.IsDir()
	}, 3*time.Second, 10*time.Millisecond, "unable to find file %q", archivePath)
	require.FileExists(t, archivePath)

	defer os.RemoveAll(archivePath)

	tmpDir := t.TempDir()

	// getNewBuilder passes "test-hostname" to the builder.
	hostname := validate.CleanHostnameDir("test-hostname")

	err = archive.Unzip(archivePath, tmpDir)
	assert.Nil(t, err)

	for _, extracted := range []string{
		filepath.Join(tmpDir, hostname, "test.data"),
		filepath.Join(tmpDir, hostname, "test/depth1/depth2/test4"),
	} {
		assert.Eventually(t, func() bool {
			info, err := os.Lstat(extracted)
			return err == nil && !info.IsDir()
		}, 3*time.Second, 10*time.Millisecond, "unable to find file %q", extracted)
	}
}

func TestGetArchiveNameIsUniqueWithinSameSecond(t *testing.T) {
	timestamp := time.Date(2026, time.August, 14, 12, 0, 0, 0, time.UTC)
	names := make(map[string]struct{})

	for range 100 {
		name := getArchiveNameForTime(timestamp, newArchiveNameID())
		if _, found := names[name]; found {
			t.Fatalf("archive name %q was generated more than once", name)
		}
		names[name] = struct{}{}
	}
}

// TestGetArchiveNameIsUniqueUnderConcurrency exercises the same race that a real Agent can hit in
// production: the /agent/flare HTTP handler and the remote-config listener can independently call
// Save() around the same time, each generating an archive name via getArchiveName(). Releasing many
// goroutines through a shared barrier makes them call getArchiveName() as close to simultaneously as
// the Go scheduler allows.
func TestGetArchiveNameIsUniqueUnderConcurrency(t *testing.T) {
	const totalConcurrentRuns = 200

	start := make(chan struct{})
	names := make(chan string, totalConcurrentRuns)
	var wg sync.WaitGroup
	for i := 0; i < totalConcurrentRuns; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			names <- getArchiveName()
		}()
	}
	close(start)
	wg.Wait()
	close(names)

	seen := make(map[string]struct{}, totalConcurrentRuns)
	for name := range names {
		if _, dup := seen[name]; dup {
			t.Fatalf("duplicate archive name: %s", name)
		}
		seen[name] = struct{}{}
	}
}

func TestAddFileFromFunc(t *testing.T) {
	fb := getNewBuilder(t)
	defer fb.clean()

	fb.AddFileFromFunc(FromSlash("test/AddFileFromFunc"), func() ([]byte, error) {
		return []byte("some data"), nil
	})
	assertFileContent(t, fb, "some data", "test/AddFileFromFunc")

	fb.AddFileFromFunc(FromSlash("test/AddFileFromFunc_nil"), func() ([]byte, error) {
		return nil, nil
	})
	assertFileContent(t, fb, "", "test/AddFileFromFunc_nil")

	err := fb.AddFileFromFunc(FromSlash("test/AddFileFromFunc_error"), func() ([]byte, error) {
		return nil, errors.New("some error")
	})
	assert.Error(t, err)
	assert.Equal(t, FromSlash("error collecting data for 'test/AddFileFromFunc_error': some error"), err.Error())
	assert.NoFileExists(t, filepath.Join(fb.flareDir, "test", "AddFileFromFunc_error"))
}

func TestAddFile(t *testing.T) {
	fb := getNewBuilder(t)
	defer fb.clean()

	fb.AddFile(FromSlash("test/AddFile"), []byte("some data"))
	assertFileContent(t, fb, "some data", "test/AddFile")

	fb.AddFile(FromSlash("test/AddFile_scrubbed_api_key"), []byte("api_key : 123456789006789009"))
	assertFileContent(t, fb, "api_key: \"********\"", "test/AddFile_scrubbed_api_key")
}

func TestAddNonLocalFileFlare(t *testing.T) {
	fb := getNewBuilder(t)
	defer fb.clean()

	expectedError := "the destination path is not local to the flare root path"

	err := fb.AddFile(FromSlash("../test/AddFile"), []byte{})
	assert.ErrorContains(t, err, expectedError)

	err = fb.AddFileWithoutScrubbing(FromSlash("../test/AddFile"), []byte{})
	assert.ErrorContains(t, err, expectedError)

	err = fb.AddFileFromFunc(FromSlash("../test/AddFile"), func() ([]byte, error) { return []byte{}, nil })
	assert.ErrorContains(t, err, expectedError)

	path := filepath.Join(t.TempDir(), "test.data")
	os.WriteFile(path, []byte("some data"), os.ModePerm)
	err = fb.CopyFileTo(path, FromSlash("../test/AddFile"))
	assert.ErrorContains(t, err, expectedError)

	root := setupDirWithData(t)
	err = fb.CopyDirTo(root, "../test", func(string) bool { return true })
	assert.ErrorContains(t, err, expectedError)

	err = fb.CopyDirToWithoutScrubbing(root, "../test", func(string) bool { return true })
	assert.ErrorContains(t, err, expectedError)

	_, err = fb.PrepareFilePath("../test")
	assert.ErrorContains(t, err, expectedError)
}

func TestAddFileWithoutScrubbing(t *testing.T) {
	fb := getNewBuilder(t)
	defer fb.clean()

	fb.AddFileWithoutScrubbing(FromSlash("test/AddFile"), []byte("some data"))
	assertFileContent(t, fb, "some data", "test/AddFile")

	fb.AddFileWithoutScrubbing(FromSlash("test/AddFile_scrubbed_api_key"), []byte("api_key: 123456789006789009"))
	assertFileContent(t, fb, "api_key: 123456789006789009", "test/AddFile_scrubbed_api_key")
}

// Test that writeScrubbedFile actually scrubs third-party API keys.
func TestRedactingOtherServicesApiKey(t *testing.T) {
	fb := getNewBuilder(t)
	defer fb.clean()

	clear := []byte(`init_config:
instances:
- host: 127.0.0.1
  api_key: aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
  port: 8082
  api_key: dGhpc2++lzM+XBhc3N3b3JkW113aXRo/c29tZWN]oYXJzMTIzCg==
  version: 4 # omit this line if you're running pdns_recursor version 3.x`)
	redacted := `init_config:
instances:
- host: 127.0.0.1
  api_key: "****************************aaaa"
  port: 8082
  api_key: "********"
  version: 4 # omit this line if you're running pdns_recursor version 3.x`

	fb.AddFile("test.conf", clear)
	assertFileContent(t, fb, redacted, "test.conf")
}

func TestAddFileYamlDetection(t *testing.T) {
	fb := getNewBuilder(t)
	defer fb.clean()

	clear := []byte(`instances:
- host: 127.0.0.1
  token:
    - abcdef
    - abcdef
    - abcdef`)
	redacted := `instances:
  - host: 127.0.0.1
    token: "********"`

	fb.AddFile("test.yaml", clear)
	assertFileContent(t, fb, redacted, "test.yaml")
}

func TestCopyFileTo(t *testing.T) {
	fb := getNewBuilder(t)
	defer fb.clean()

	path := filepath.Join(t.TempDir(), "test.data")
	os.WriteFile(path, []byte("some data"), os.ModePerm)

	assert.NoError(t, fb.CopyFileTo(path, FromSlash("test/copy/test.data")))
	assertFileContent(t, fb, "some data", "test/copy/test.data")
	assert.NoError(t, fb.CopyFileTo(path, FromSlash("test/copy2/new.data")))
	assertFileContent(t, fb, "some data", "test/copy2/new.data")
	assert.NoError(t, fb.CopyFileTo(path, FromSlash("new.data")))
	assertFileContent(t, fb, "some data", "new.data")
}

func TestCopyFile(t *testing.T) {
	fb := getNewBuilder(t)
	defer fb.clean()

	path := filepath.Join(t.TempDir(), "test.data")
	os.WriteFile(path, []byte("some data"), os.ModePerm)

	assert.NoError(t, fb.CopyFile(path))
	assertFileContent(t, fb, "some data", "test.data")
}

func TestCopyDirTo(t *testing.T) {
	fb := getNewBuilder(t)
	defer fb.clean()

	root := setupDirWithData(t)

	require.NoError(t, fb.CopyDirTo(
		root,
		"test",
		func(f string) bool {
			return filepath.Base(f) != "test3"
		},
	))

	assertFileContent(t, fb, "some data", filepath.Join("test", "test1"))
	assertFileContent(t, fb, "some data\napi_key: \"********\"", filepath.Join("test", "test2"))
	assert.NoFileExists(t, filepath.Join(fb.flareDir, "test", "depth1", "test3"))
	assertFileContent(t, fb, "some data", filepath.Join("test", "depth1", "depth2", "test4"))
}

func TestCopyDirToWithoutScrubbing(t *testing.T) {
	fb := getNewBuilder(t)
	defer fb.clean()

	root := setupDirWithData(t)

	require.NoError(t, fb.CopyDirToWithoutScrubbing(
		root,
		"test",
		func(f string) bool {
			return filepath.Base(f) != "test3"
		},
	))

	assertFileContent(t, fb, "some data", filepath.Join("test", "test1"))
	assertFileContent(t, fb, "some data\napi_key: 123456789006789009", filepath.Join("test", "test2"))
	assert.NoFileExists(t, filepath.Join(fb.flareDir, "test", "depth1", "test3"))
	assertFileContent(t, fb, "some data", filepath.Join("test", "depth1", "depth2", "test4"))
}

func TestCopyFileYamlDetection(t *testing.T) {
	fb := getNewBuilder(t)
	defer fb.clean()

	input := []byte(`instances:
- host: 127.0.0.1
  token:
    - abcdef
    - abcdef
    - abcdef`)
	redacted := `instances:
  - host: 127.0.0.1
    token: "********"`

	path1 := filepath.Join(t.TempDir(), "test.yaml")
	os.WriteFile(path1, []byte(input), os.ModePerm)
	path2 := filepath.Join(t.TempDir(), "test.data")
	os.WriteFile(path2, []byte(input), os.ModePerm)

	assert.NoError(t, fb.CopyFile(path1))
	assertFileContent(t, fb, redacted, "test.yaml")

	assert.NoError(t, fb.CopyFileTo(path2, "test2.yaml"))
	assertFileContent(t, fb, redacted, "test2.yaml")
}

func TestPrepareFilePath(t *testing.T) {
	fb := getNewBuilder(t)
	defer fb.clean()

	fb.PrepareFilePath("a")
	assert.NoDirExists(t, filepath.Join(fb.flareDir, "a"))

	fb.PrepareFilePath(FromSlash("a/"))
	assert.NoDirExists(t, filepath.Join(fb.flareDir, "a"))

	fb.PrepareFilePath(FromSlash("a/file"))
	assert.DirExists(t, filepath.Join(fb.flareDir, "a"))

	fb.PrepareFilePath(FromSlash("a/b/c/d/file"))
	assert.DirExists(t, filepath.Join(fb.flareDir, "a", "b", "c", "d"))
}

func TestRegisterDirPerm(t *testing.T) {
	fb := getNewBuilder(t)
	defer fb.clean()

	root := setupDirWithData(t)

	fb.RegisterDirPerm(root)

	expectedPaths := []string{
		filepath.Join(root),
		filepath.Join(root, "test1"),
		filepath.Join(root, "test2"),
		filepath.Join(root, "depth1"),
		filepath.Join(root, "depth1", "test3"),
		filepath.Join(root, "depth1", "depth2"),
		filepath.Join(root, "depth1", "depth2", "test4"),
	}

	require.Len(t, fb.permsInfos, len(expectedPaths))
	for _, path := range expectedPaths {
		assert.Contains(t, fb.permsInfos, path)
	}
}
