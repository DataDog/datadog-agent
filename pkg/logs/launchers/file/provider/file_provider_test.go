// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build !windows

package fileprovider

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	"github.com/DataDog/datadog-agent/comp/logs/agent/config"
	auditor "github.com/DataDog/datadog-agent/comp/logs/auditor/mock"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	configmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/logs/sources"
	"github.com/DataDog/datadog-agent/pkg/logs/status"
	tailer "github.com/DataDog/datadog-agent/pkg/logs/tailers/file"
	"github.com/DataDog/datadog-agent/pkg/logs/util/testutils"
)

const (
	fileLimitWarning = "The limit on the maximum number of files in use (%d) has been reached. If you aren't tailing the files you want to be tailing, increase this limit (logs_config.open_files_limit in datadog.yaml), decrease the number of files you are tailing, or alter the logs_config.file_wildcard_selection_mode setting to by_modification_time."
)

type tempFs struct {
	tempDir string
	t       testing.TB
}

func newTempFs(inT testing.TB) tempFs {
	dir := inT.TempDir()
	return tempFs{
		tempDir: dir,
		t:       inT,
	}
}

func (fs *tempFs) path(name string) string {
	return fmt.Sprintf("%s/%s", fs.tempDir, name)
}

func (fs *tempFs) createFileWithTime(name string, time time.Time) {
	_, err := os.Create(fs.path(name))
	if err != nil {
		fs.t.Errorf("Creating a file at path %q failed with err %v", fs.path(name), err)
		return
	}
	err = os.Chtimes(fs.path(name), time, time)
	if err != nil {
		fs.t.Errorf("Changing times of file at path %q failed with err %v", fs.path(name), err)
		return
	}
}

func (fs *tempFs) createFile(name string) {
	_, err := os.Create(fs.path(name))
	assert.Nil(fs.t, err)
}

func (fs *tempFs) mkDir(name string) {
	err := os.Mkdir(fs.path(name), os.ModePerm)
	if err != nil {
		fs.t.Errorf("Failed to create directory at %q", fs.path(name))
	}
}

type ProviderTestSuite struct {
	suite.Suite
	testDir    string
	filesLimit int
}

// newLogSources returns a new log source initialized with the right path.
func (suite *ProviderTestSuite) newLogSources(path string) []*sources.LogSource {
	return []*sources.LogSource{sources.NewLogSource("", &config.LogsConfig{Type: config.FileType, Path: path})}
}

func (suite *ProviderTestSuite) SetupTest() {
	suite.filesLimit = 3

	// Create temporary directory
	var err error
	suite.testDir = suite.T().TempDir()

	// Create directory tree:
	path := suite.testDir + "/1"
	err = os.Mkdir(path, os.ModePerm)
	suite.Nil(err)

	path = suite.testDir + "/1/1.log"
	_, err = os.Create(path)
	suite.Nil(err)

	path = suite.testDir + "/1/2.log"
	_, err = os.Create(path)
	suite.Nil(err)

	path = suite.testDir + "/1/3.log"
	_, err = os.Create(path)
	suite.Nil(err)

	path = suite.testDir + "/2"
	err = os.Mkdir(path, os.ModePerm)
	suite.Nil(err)

	path = suite.testDir + "/2/1.log"
	_, err = os.Create(path)
	suite.Nil(err)

	path = suite.testDir + "/2/2.log"
	_, err = os.Create(path)
	suite.Nil(err)
}

func (suite *ProviderTestSuite) TearDownTest() {
	status.Clear()
}

func (suite *ProviderTestSuite) TestFilesToTailReturnsSpecificFile() {
	path := suite.testDir + "/1/1.log"
	fileProvider := NewFileProvider(suite.filesLimit, WildcardUseFileName)
	logSources := suite.newLogSources(path)
	testutils.CreateSources(logSources)
	files := fileProvider.FilesToTail(context.Background(), true, logSources, auditor.NewMockAuditor())

	suite.Equal(1, len(files))
	suite.False(files[0].IsWildcardPath)
	suite.Equal(suite.testDir+"/1/1.log", files[0].Path)
	suite.Equal(make([]string, 0), logSources[0].Messages.GetMessages())
}

func (suite *ProviderTestSuite) TestFilesToTailReturnsAllFilesFromDirectory() {
	mockConfig := configmock.New(suite.T())

	path := suite.testDir + "/1/*.log"
	fileProvider := NewFileProvider(suite.filesLimit, WildcardUseFileName)
	logSources := suite.newLogSources(path)
	status.InitStatus(mockConfig, testutils.CreateSources(logSources))
	files := fileProvider.FilesToTail(context.Background(), true, logSources, auditor.NewMockAuditor())

	suite.Equal(3, len(files))
	suite.True(files[0].IsWildcardPath)
	suite.True(files[1].IsWildcardPath)
	suite.True(files[2].IsWildcardPath)
	suite.Equal(suite.testDir+"/1/3.log", files[0].Path)
	suite.Equal(suite.testDir+"/1/2.log", files[1].Path)
	suite.Equal(suite.testDir+"/1/1.log", files[2].Path)
	suite.Equal([]string{"3 files tailed out of 3 files matching"}, logSources[0].Messages.GetMessages())
	suite.Equal(
		[]string{
			fmt.Sprintf(fileLimitWarning, suite.filesLimit),
		},
		status.Get(false).Warnings,
	)
}

func (suite *ProviderTestSuite) TestCollectFilesWildcardFlag() {
	// with wildcard

	path := suite.testDir + "/1/*.log"
	fileProvider := NewFileProvider(suite.filesLimit, WildcardUseFileName)
	logSources := suite.newLogSources(path)
	files, err := fileProvider.CollectFiles(logSources[0])
	suite.NoError(err, "searching for files in this directory shouldn't fail")
	for _, file := range files {
		suite.True(file.IsWildcardPath, "this file has been found with a wildcard pattern.")
	}

	// without wildcard

	path = suite.testDir + "/1/1.log"
	fileProvider = NewFileProvider(suite.filesLimit, WildcardUseFileName)
	logSources = suite.newLogSources(path)
	files, err = fileProvider.CollectFiles(logSources[0])
	suite.NoError(err, "searching for files in this directory shouldn't fail")
	for _, file := range files {
		suite.False(file.IsWildcardPath, "this file has not been found using a wildcard pattern.")
	}
}

func (suite *ProviderTestSuite) TestFilesToTailReturnsAllFilesFromAnyDirectoryWithRightPermissions() {
	path := suite.testDir + "/*/*1.log"
	fileProvider := NewFileProvider(suite.filesLimit, WildcardUseFileName)
	logSources := suite.newLogSources(path)
	testutils.CreateSources(logSources)
	files := fileProvider.FilesToTail(context.Background(), true, logSources, auditor.NewMockAuditor())

	suite.Equal(2, len(files))
	suite.True(files[0].IsWildcardPath)
	suite.True(files[1].IsWildcardPath)
	suite.Equal(suite.testDir+"/2/1.log", files[0].Path)
	suite.Equal(suite.testDir+"/1/1.log", files[1].Path)
	suite.Equal([]string{"2 files tailed out of 2 files matching"}, logSources[0].Messages.GetMessages())
}

func (suite *ProviderTestSuite) TestFilesToTailReturnsSpecificFileWithWildcard() {
	mockConfig := configmock.New(suite.T())

	path := suite.testDir + "/1/?.log"
	fileProvider := NewFileProvider(suite.filesLimit, WildcardUseFileName)
	logSources := suite.newLogSources(path)
	status.InitStatus(mockConfig, testutils.CreateSources(logSources))
	files := fileProvider.FilesToTail(context.Background(), true, logSources, auditor.NewMockAuditor())

	suite.Equal(3, len(files))
	suite.True(files[0].IsWildcardPath)
	suite.True(files[1].IsWildcardPath)
	suite.True(files[2].IsWildcardPath)
	suite.Equal(suite.testDir+"/1/3.log", files[0].Path)
	suite.Equal(suite.testDir+"/1/2.log", files[1].Path)
	suite.Equal(suite.testDir+"/1/1.log", files[2].Path)
	suite.Equal([]string{"3 files tailed out of 3 files matching"}, logSources[0].Messages.GetMessages())
	suite.Equal(
		[]string{
			fmt.Sprintf(fileLimitWarning, suite.filesLimit),
		},
		status.Get(false).Warnings,
	)
}

func (suite *ProviderTestSuite) TestWildcardPathsAreSorted() {
	filesLimit := 6
	path := suite.testDir + "/*/*.log"
	fileProvider := NewFileProvider(filesLimit, WildcardUseFileName)
	logSources := suite.newLogSources(path)
	files := fileProvider.FilesToTail(context.Background(), true, logSources, auditor.NewMockAuditor())
	suite.Equal(5, len(files))
	for i := range files {
		suite.Assert().True(files[i].IsWildcardPath)
	}
	suite.Equal(suite.testDir+"/1/3.log", files[0].Path)
	suite.Equal(suite.testDir+"/2/2.log", files[1].Path)
	suite.Equal(suite.testDir+"/1/2.log", files[2].Path)
	suite.Equal(suite.testDir+"/2/1.log", files[3].Path)
	suite.Equal(suite.testDir+"/1/1.log", files[4].Path)
}

func (suite *ProviderTestSuite) TestNumberOfFilesToTailDoesNotExceedLimit() {
	mockConfig := configmock.New(suite.T())

	path := suite.testDir + "/*/*.log"
	fileProvider := NewFileProvider(suite.filesLimit, WildcardUseFileName)
	logSources := suite.newLogSources(path)
	status.InitStatus(mockConfig, testutils.CreateSources(logSources))
	files := fileProvider.FilesToTail(context.Background(), true, logSources, auditor.NewMockAuditor())
	suite.Equal(suite.filesLimit, len(files))
	suite.Equal([]string{"3 files tailed out of 5 files matching"}, logSources[0].Messages.GetMessages())
	suite.Equal(
		[]string{
			fmt.Sprintf(fileLimitWarning, suite.filesLimit),
		},
		status.Get(false).Warnings,
	)
}

func (suite *ProviderTestSuite) TestAllWildcardPathsAreUpdated() {
	mockConfig := configmock.New(suite.T())
	filesLimit := 2
	fileProvider := NewFileProvider(filesLimit, WildcardUseFileName)
	logSources := []*sources.LogSource{
		sources.NewLogSource("", &config.LogsConfig{Type: config.FileType, Path: suite.testDir + "/1/*.log"}),
		sources.NewLogSource("", &config.LogsConfig{Type: config.FileType, Path: suite.testDir + "/2/*.log"}),
	}
	status.InitStatus(mockConfig, testutils.CreateSources(logSources))
	files := fileProvider.FilesToTail(context.Background(), true, logSources, auditor.NewMockAuditor())
	suite.Equal(2, len(files))
	suite.Equal([]string{"2 files tailed out of 3 files matching"}, logSources[0].Messages.GetMessages())
	suite.Equal(
		[]string{
			fmt.Sprintf(fileLimitWarning, filesLimit),
		},
		status.Get(false).Warnings,
	)
	suite.Equal([]string{"0 files tailed out of 2 files matching"}, logSources[1].Messages.GetMessages())
	suite.Equal(
		[]string{
			fmt.Sprintf(fileLimitWarning, filesLimit),
		},
		status.Get(false).Warnings,
	)

	os.Remove(suite.testDir + "/1/2.log")
	os.Remove(suite.testDir + "/1/3.log")
	os.Remove(suite.testDir + "/2/2.log")
	files = fileProvider.FilesToTail(context.Background(), true, logSources, auditor.NewMockAuditor())
	suite.Equal(2, len(files))
	suite.Equal([]string{"1 files tailed out of 1 files matching"}, logSources[0].Messages.GetMessages())

	suite.Equal([]string{"1 files tailed out of 1 files matching"}, logSources[1].Messages.GetMessages())
	suite.Equal(
		[]string{
			fmt.Sprintf(fileLimitWarning, filesLimit),
		},
		status.Get(false).Warnings,
	)

	os.Remove(suite.testDir + "/2/1.log")

	files = fileProvider.FilesToTail(context.Background(), true, logSources, auditor.NewMockAuditor())
	suite.Equal(1, len(files))
	suite.Equal([]string{"1 files tailed out of 1 files matching"}, logSources[0].Messages.GetMessages())

	suite.Equal([]string{"0 files tailed out of 0 files matching"}, logSources[1].Messages.GetMessages())
}

func (suite *ProviderTestSuite) TestExcludePath() {
	filesLimit := 6
	path := suite.testDir + "/*/*.log"
	excludePaths := []string{suite.testDir + "/2/*.log"}
	fileProvider := NewFileProvider(filesLimit, WildcardUseFileName)
	logSources := []*sources.LogSource{
		sources.NewLogSource("", &config.LogsConfig{Type: config.FileType, Path: path, ExcludePaths: excludePaths}),
	}

	files := fileProvider.FilesToTail(context.Background(), true, logSources, auditor.NewMockAuditor())
	suite.Equal(3, len(files))
	for i := range files {
		suite.Assert().True(files[i].IsWildcardPath)
	}
	suite.Equal(suite.testDir+"/1/3.log", files[0].Path)
	suite.Equal(suite.testDir+"/1/2.log", files[1].Path)
	suite.Equal(suite.testDir+"/1/1.log", files[2].Path)
}

func TestProviderTestSuite(t *testing.T) {
	suite.Run(t, new(ProviderTestSuite))
}

func TestCollectFiles(t *testing.T) {
	t.Run("Invalid Pattern", func(t *testing.T) {
		fileProvider := NewFileProvider(2, WildcardUseFileName)
		source := sources.NewLogSource("wildcard", &config.LogsConfig{Type: config.FileType, Path: "//\\///*"})
		files, err := fileProvider.CollectFiles(source)
		assert.Len(t, files, 0)
		assert.Error(t, err)
	})
	t.Run("ReverseLexicographical", func(t *testing.T) {
		fs := newTempFs(t)
		fs.createFile("a")
		fs.createFile("b")
		fs.createFile("c")
		fs.createFile("d")

		fileProvider := NewFileProvider(2, WildcardUseFileName)
		source := sources.NewLogSource("wildcard", &config.LogsConfig{Type: config.FileType, Path: fs.path("*")})
		files, err := fileProvider.CollectFiles(source)
		assert.Nil(t, err)
		assert.Len(t, files, 4)
		assert.Equal(t, fs.path("d"), files[0].Path)
		assert.Equal(t, fs.path("c"), files[1].Path)
		assert.Equal(t, fs.path("b"), files[2].Path)
		assert.Equal(t, fs.path("a"), files[3].Path)
	})

	t.Run("Mtime", func(t *testing.T) {
		baseTime := time.Date(2010, time.August, 10, 25, 0, 0, 0, time.UTC)
		fs := newTempFs(t)

		// Given 4 files with descending mtimes
		fs.createFileWithTime("a.log", baseTime.Add(time.Second*4))
		fs.createFileWithTime("q.log", baseTime.Add(time.Second*3))
		fs.createFileWithTime("t.log", baseTime.Add(time.Second*2))
		fs.createFileWithTime("z.log", baseTime.Add(time.Second*1))

		fileProvider := NewFileProvider(2, WildcardUseFileModTime)
		source := sources.NewLogSource("wildcard", &config.LogsConfig{Type: config.FileType, Path: fs.path("*")})
		files, err := fileProvider.CollectFiles(source)
		assert.Nil(t, err)
		assert.Len(t, files, 4)
		assert.Equal(t, fs.path("a.log"), files[0].Path)
		assert.Equal(t, fs.path("q.log"), files[1].Path)
		assert.Equal(t, fs.path("t.log"), files[2].Path)
		assert.Equal(t, fs.path("z.log"), files[3].Path)
	})

	t.Run("LiteralPathToDirectoryReturnsError", func(t *testing.T) {
		fs := newTempFs(t)
		fs.mkDir("logsdir")

		fileProvider := NewFileProvider(2, WildcardUseFileName)
		source := sources.NewLogSource("dir", &config.LogsConfig{Type: config.FileType, Path: fs.path("logsdir")})
		files, err := fileProvider.CollectFiles(source)
		assert.Empty(t, files)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "is a directory")
	})

	t.Run("WildcardMatchingOnlyDirectoriesReturnsError", func(t *testing.T) {
		fs := newTempFs(t)
		fs.mkDir("alpha")
		fs.mkDir("beta")

		fileProvider := NewFileProvider(2, WildcardUseFileName)
		source := sources.NewLogSource("dir-only", &config.LogsConfig{Type: config.FileType, Path: fs.path("*")})
		files, err := fileProvider.CollectFiles(source)
		assert.Empty(t, files)
		assert.Error(t, err)
		// Directories are filtered silently — a mix of files and subdirectories
		// is a normal layout and shouldn't generate per-scan noise.
		assert.Empty(t, source.Messages.GetMessages())
	})

	t.Run("WildcardSkipsDirectoriesAndKeepsFiles", func(t *testing.T) {
		fs := newTempFs(t)
		fs.mkDir("subdir")     // glob match that must be skipped
		fs.createFile("a.log") // real file
		fs.createFile("b.log") // real file

		fileProvider := NewFileProvider(5, WildcardUseFileName)
		source := sources.NewLogSource("mixed", &config.LogsConfig{Type: config.FileType, Path: fs.path("*")})
		files, err := fileProvider.CollectFiles(source)
		assert.NoError(t, err)
		assert.Len(t, files, 2)
		paths := []string{files[0].Path, files[1].Path}
		assert.Contains(t, paths, fs.path("a.log"))
		assert.Contains(t, paths, fs.path("b.log"))
		assert.NotContains(t, paths, fs.path("subdir"))

		assert.Empty(t, source.Messages.GetMessages())
	})

	t.Run("RecursiveGlobSkipsDirectoriesAndKeepsFiles", func(t *testing.T) {
		mockConfig := configmock.New(t)
		mockConfig.SetInTest("logs_config.enable_recursive_glob", true)

		fs := newTempFs(t)
		fs.mkDir("alpha")
		fs.createFile("alpha/a.log")
		fs.mkDir("alpha/beta")
		fs.createFile("alpha/beta/b.log")

		fileProvider := NewFileProvider(5, WildcardUseFileName)
		source := sources.NewLogSource("recursive", &config.LogsConfig{Type: config.FileType, Path: fs.path("**")})
		files, err := fileProvider.CollectFiles(source)
		assert.NoError(t, err)

		paths := make([]string, 0, len(files))
		for _, f := range files {
			paths = append(paths, f.Path)
		}
		assert.Contains(t, paths, fs.path("alpha/a.log"))
		assert.Contains(t, paths, fs.path("alpha/beta/b.log"))
		assert.NotContains(t, paths, fs.path("alpha"))
		assert.NotContains(t, paths, fs.path("alpha/beta"))
	})
}

func TestFilesToTail(t *testing.T) {
	t.Run("Reverse Lexicographical - Greedy", func(t *testing.T) {
		t.Run("Two sources", func(t *testing.T) {
			fs := newTempFs(t)

			fs.mkDir("a")
			fs.createFile("a/a")
			fs.createFile("a/b")
			fs.createFile("a/z")
			fs.mkDir("b")
			fs.createFile("b/a")
			fs.createFile("b/b")
			fs.createFile("b/z")

			fileProvider := NewFileProvider(2, WildcardUseFileName)
			sources := []*sources.LogSource{
				sources.NewLogSource("wildcard", &config.LogsConfig{Type: config.FileType, Path: fs.path("a/*")}),
				sources.NewLogSource("wildcardTwo", &config.LogsConfig{Type: config.FileType, Path: fs.path("b/*")}),
			}
			files := fileProvider.FilesToTail(context.Background(), true, sources, auditor.NewMockAuditor())
			assert.Len(t, files, 2)
			assert.Equal(t, fs.path("a/z"), files[0].Path)
			assert.Equal(t, fs.path("a/b"), files[1].Path)
		})
		t.Run("Many sources", func(t *testing.T) {
			fs := newTempFs(t)

			fs.mkDir("a")
			fs.createFile("a/aaaa")
			fs.createFile("a/abbb")
			fs.createFile("a/accc")
			fs.createFile("a/addd")
			fs.createFile("a/baaa")
			fs.createFile("a/bbbb")
			fs.createFile("a/bccc")
			fs.createFile("a/bddd")
			fs.mkDir("b")
			fs.createFile("b/a")
			fs.createFile("b/b")
			fs.createFile("b/z")

			fileProvider := NewFileProvider(2, WildcardUseFileName)
			sources := []*sources.LogSource{
				sources.NewLogSource("wildcardA", &config.LogsConfig{Type: config.FileType, Path: fs.path("a/a*")}),
				sources.NewLogSource("wildcardB", &config.LogsConfig{Type: config.FileType, Path: fs.path("a/b*")}),
				sources.NewLogSource("wildcardC", &config.LogsConfig{Type: config.FileType, Path: fs.path("a/c*")}),
				sources.NewLogSource("wildcardTwo", &config.LogsConfig{Type: config.FileType, Path: fs.path("b/*")}),
			}
			files := fileProvider.FilesToTail(context.Background(), true, sources, auditor.NewMockAuditor())
			assert.Len(t, files, 2)
			assert.Equal(t, fs.path("a/addd"), files[0].Path)
			assert.Equal(t, fs.path("a/accc"), files[1].Path)
		})
	})
	t.Run("Mtime - Greedy", func(t *testing.T) {
		t.Run("Single Source", func(t *testing.T) {
			fs := newTempFs(t)
			baseTime := time.Date(2010, time.August, 10, 25, 0, 0, 0, time.UTC)

			// Given 4 files with descending mtimes
			fs.createFileWithTime("a.log", baseTime.Add(time.Second*4))
			fs.createFileWithTime("q.log", baseTime.Add(time.Second*3))
			fs.createFileWithTime("t.log", baseTime.Add(time.Second*2))
			fs.createFileWithTime("z.log", baseTime.Add(time.Second*1))

			fileProvider := NewFileProvider(2, WildcardUseFileModTime)
			sources := []*sources.LogSource{
				sources.NewLogSource("wildcard", &config.LogsConfig{Type: config.FileType, Path: fs.path("*")}),
			}
			files := fileProvider.FilesToTail(context.Background(), true, sources, auditor.NewMockAuditor())
			assert.Len(t, files, 2)
			assert.Equal(t, fs.path("a.log"), files[0].Path)
			assert.Equal(t, fs.path("q.log"), files[1].Path)
		})
		t.Run("A few sources", func(t *testing.T) {
			fs := newTempFs(t)
			baseTime := time.Date(2010, time.August, 10, 25, 0, 0, 0, time.UTC)

			// Given 4 files with descending mtimes
			fs.createFileWithTime("abb.log", baseTime.Add(time.Second*4))
			fs.createFileWithTime("aaa.log", baseTime.Add(time.Second*3))
			fs.createFileWithTime("bbb.log", baseTime.Add(time.Second*2))
			fs.createFileWithTime("baa.log", baseTime.Add(time.Second*1))

			fileProvider := NewFileProvider(2, WildcardUseFileModTime)
			sources := []*sources.LogSource{
				sources.NewLogSource("wildcard a", &config.LogsConfig{Type: config.FileType, Path: fs.path("a*")}),
				sources.NewLogSource("wildcard b", &config.LogsConfig{Type: config.FileType, Path: fs.path("b*")}),
			}
			files := fileProvider.FilesToTail(context.Background(), true, sources, auditor.NewMockAuditor())
			assert.Len(t, files, 2)
			assert.Equal(t, fs.path("abb.log"), files[0].Path)
			assert.Equal(t, fs.path("aaa.log"), files[1].Path)
		})
	})
	t.Run("Mtime - Global", func(t *testing.T) {
		fs := newTempFs(t)
		baseTime := time.Date(2010, time.August, 10, 25, 0, 0, 0, time.UTC)

		fs.mkDir("a")
		fs.createFileWithTime("a/a", baseTime.Add(time.Second*4))
		fs.createFileWithTime("a/b", baseTime.Add(time.Second*3))
		fs.createFileWithTime("a/c", baseTime.Add(time.Second*8))
		fs.mkDir("b")
		fs.createFileWithTime("b/a", baseTime.Add(time.Second*6))
		fs.createFileWithTime("b/b", baseTime.Add(time.Second*7))
		fs.createFileWithTime("b/c", baseTime.Add(time.Second*8))

		fileProvider := NewFileProvider(2, WildcardUseFileModTime)
		sources := []*sources.LogSource{
			sources.NewLogSource("wildcard", &config.LogsConfig{Type: config.FileType, Path: fs.path("a/*")}),
			sources.NewLogSource("wildcardTwo", &config.LogsConfig{Type: config.FileType, Path: fs.path("b/*")}),
		}
		files := fileProvider.FilesToTail(context.Background(), true, sources, auditor.NewMockAuditor())
		assert.Len(t, files, 2)
		assert.Equal(t, fs.path("a/c"), files[0].Path)
		assert.Equal(t, fs.path("b/c"), files[1].Path)
	})
}

// TestFilesToTailReportsWildcardMatchingNothing checks that a wildcard source resolving to no files is
// reported rather than dropped. Both modes are covered because by_modification_time resolves wildcards
// in a pass of its own, separate from the one every other source goes through, so it can regress alone.
func TestFilesToTailReportsWildcardMatchingNothing(t *testing.T) {
	modes := []struct {
		name              string
		wildcardSelection WildcardSelectionStrategy
	}{
		{"by_name", WildcardUseFileName},
		{"by_modification_time", WildcardUseFileModTime},
	}

	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			fs := newTempFs(t)
			// A directory the application has not written to yet, as opposed to a missing one, so the
			// pattern is only unmatched rather than unreachable.
			fs.mkDir("empty")

			source := sources.NewLogSource("wildcard", &config.LogsConfig{Type: config.FileType, Path: fs.path("empty/*.log")})
			fileProvider := NewFileProvider(2, mode.wildcardSelection)

			files := fileProvider.FilesToTail(context.Background(), true, []*sources.LogSource{source}, auditor.NewMockAuditor())

			assert.Empty(t, files)
			assert.True(t, source.Status().IsError(), "a wildcard matching no files has to be reported on the status page")
			assert.Contains(t, source.Status().GetError(), "could not find any file matching pattern")
		})
	}
}

// TestFilesToTailClearsOpenFilesLimitWarningWhenNoFileMatches reproduces the status page keeping the open
// files limit warning after every matching file is gone: a scan reaches the limit, then a scan in which
// no source yields a file has to clear the warning while still reporting the source error, and a later
// scan under the limit keeps it cleared.
func TestFilesToTailClearsOpenFilesLimitWarningWhenNoFileMatches(t *testing.T) {
	const filesLimit = 2
	limitWarning := []string{fmt.Sprintf(fileLimitWarning, filesLimit)}

	modes := []struct {
		name              string
		wildcardSelection WildcardSelectionStrategy
	}{
		{"by_name", WildcardUseFileName},
		{"by_modification_time", WildcardUseFileModTime},
	}
	layouts := []struct {
		name string
		// paths returns the source paths and the files that make them match filesLimit files.
		paths func(fs tempFs) (sourcePaths []string, files []string)
	}{
		{"one wildcard source", func(fs tempFs) ([]string, []string) {
			return []string{fs.path("*/*.log")}, []string{fs.path("a/1.log"), fs.path("a/2.log")}
		}},
		{"two wildcard sources", func(fs tempFs) ([]string, []string) {
			return []string{fs.path("a/*.log"), fs.path("b/*.log")}, []string{fs.path("a/1.log"), fs.path("b/1.log")}
		}},
		{"two file sources", func(fs tempFs) ([]string, []string) {
			return []string{fs.path("a/1.log"), fs.path("b/1.log")}, []string{fs.path("a/1.log"), fs.path("b/1.log")}
		}},
	}

	for _, mode := range modes {
		for _, layout := range layouts {
			t.Run(mode.name+"/"+layout.name, func(t *testing.T) {
				fs := newTempFs(t)
				fs.mkDir("a")
				fs.mkDir("b")
				sourcePaths, files := layout.paths(fs)

				logSources := make([]*sources.LogSource, 0, len(sourcePaths))
				for _, path := range sourcePaths {
					logSources = append(logSources, sources.NewLogSource("", &config.LogsConfig{Type: config.FileType, Path: path}))
				}
				status.InitStatus(configmock.New(t), testutils.CreateSources(logSources))
				t.Cleanup(status.Clear)
				fileProvider := NewFileProvider(filesLimit, mode.wildcardSelection)
				scan := func() []*tailer.File {
					return fileProvider.FilesToTail(t.Context(), true, logSources, auditor.NewMockAuditor())
				}

				for _, file := range files {
					require.NoError(t, os.WriteFile(file, nil, 0o644))
				}
				assert.Len(t, scan(), filesLimit)
				assert.Equal(t, limitWarning, status.Get(false).Warnings, "the limit is reached")

				for _, file := range files {
					require.NoError(t, os.Remove(file))
				}
				assert.Empty(t, scan())
				assert.Empty(t, status.Get(false).Warnings, "no file matches any more, so the limit is no longer reached")
				for _, source := range logSources {
					assert.True(t, source.Status().IsError(), "the missing files are still reported on the source")
				}

				require.NoError(t, os.WriteFile(files[0], nil, 0o644))
				assert.Len(t, scan(), 1)
				assert.Empty(t, status.Get(false).Warnings)
			})
		}
	}

	// A source that fails after another one filled every slot must not clear the warning.
	for _, mode := range modes {
		t.Run(mode.name+"/limit reached before a failing source", func(t *testing.T) {
			fs := newTempFs(t)
			fs.mkDir("a")
			fs.createFile("a/1.log")
			fs.createFile("a/2.log")
			logSources := []*sources.LogSource{
				sources.NewLogSource("", &config.LogsConfig{Type: config.FileType, Path: fs.path("a/*.log")}),
				sources.NewLogSource("", &config.LogsConfig{Type: config.FileType, Path: fs.path("missing/*.log")}),
			}
			status.InitStatus(configmock.New(t), testutils.CreateSources(logSources))
			t.Cleanup(status.Clear)
			fileProvider := NewFileProvider(filesLimit, mode.wildcardSelection)

			files := fileProvider.FilesToTail(t.Context(), true, logSources, auditor.NewMockAuditor())

			assert.Len(t, files, filesLimit)
			assert.Equal(t, limitWarning, status.Get(false).Warnings)
			assert.True(t, logSources[1].Status().IsError())
		})
	}
}

// TestFilesToTailSharesOpenFilesLimitWarningBetweenProviders checks the warning when several providers
// run in one process (anomaly detection runs a file launcher next to the logs agent one): the warning
// is global, so it stays while any provider is at its limit and clears once none is.
func TestFilesToTailSharesOpenFilesLimitWarningBetweenProviders(t *testing.T) {
	const filesLimit = 2
	limitWarning := []string{fmt.Sprintf(fileLimitWarning, filesLimit)}
	modes := []struct {
		name              string
		wildcardSelection WildcardSelectionStrategy
	}{
		{"by_name", WildcardUseFileName},
		{"by_modification_time", WildcardUseFileModTime},
	}
	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			fs := newTempFs(t)
			fs.mkDir("a")
			fs.mkDir("b")
			files := []string{fs.path("a/1.log"), fs.path("a/2.log"), fs.path("b/1.log"), fs.path("b/2.log")}
			for _, file := range files {
				require.NoError(t, os.WriteFile(file, nil, 0o644))
			}
			sourcesA := []*sources.LogSource{sources.NewLogSource("", &config.LogsConfig{Type: config.FileType, Path: fs.path("a/*.log")})}
			sourcesB := []*sources.LogSource{sources.NewLogSource("", &config.LogsConfig{Type: config.FileType, Path: fs.path("b/*.log")})}
			status.InitStatus(configmock.New(t), testutils.CreateSources(append(sourcesA, sourcesB...)))
			t.Cleanup(status.Clear)
			providerA := NewFileProvider(filesLimit, mode.wildcardSelection)
			providerB := NewFileProvider(filesLimit, mode.wildcardSelection)
			idle := NewFileProvider(filesLimit, mode.wildcardSelection)
			scan := func(p *FileProvider, s []*sources.LogSource) {
				p.FilesToTail(t.Context(), true, s, auditor.NewMockAuditor())
			}

			scan(providerA, sourcesA)
			scan(providerB, sourcesB)
			scan(idle, nil)
			assert.Equal(t, limitWarning, status.Get(false).Warnings, "a provider that never reached the limit leaves the warning alone")

			require.NoError(t, os.Remove(files[0]))
			require.NoError(t, os.Remove(files[1]))
			scan(providerA, sourcesA)
			assert.Equal(t, limitWarning, status.Get(false).Warnings, "provider B is still at its limit")

			require.NoError(t, os.Remove(files[2]))
			scan(providerB, sourcesB)
			assert.Empty(t, status.Get(false).Warnings, "no provider is at its limit any more")

			require.NoError(t, os.WriteFile(files[0], nil, 0o644))
			require.NoError(t, os.WriteFile(files[1], nil, 0o644))
			scan(providerA, sourcesA)
			assert.Equal(t, limitWarning, status.Get(false).Warnings, "provider A reaches its limit again")
		})
	}
}

// TestFilesToTailIgnoresIncompleteScansForOpenFilesLimitWarning checks that a cancelled scan, and a scan
// that ends after its launcher stopped, leave the warning alone: the launcher does not wait for an
// in-flight scan when it stops, and a report from a stopped provider would never be withdrawn.
func TestFilesToTailIgnoresIncompleteScansForOpenFilesLimitWarning(t *testing.T) {
	const filesLimit = 2
	limitWarning := []string{fmt.Sprintf(fileLimitWarning, filesLimit)}
	modes := []struct {
		name              string
		wildcardSelection WildcardSelectionStrategy
	}{
		{"by_name", WildcardUseFileName},
		{"by_modification_time", WildcardUseFileModTime},
	}
	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			fs := newTempFs(t)
			fs.mkDir("a")
			fs.createFile("a/1.log")
			fs.createFile("a/2.log")
			logSources := []*sources.LogSource{sources.NewLogSource("", &config.LogsConfig{Type: config.FileType, Path: fs.path("a/*.log")})}
			status.InitStatus(configmock.New(t), testutils.CreateSources(logSources))
			t.Cleanup(status.Clear)
			fileProvider := NewFileProvider(filesLimit, mode.wildcardSelection)

			fileProvider.FilesToTail(t.Context(), true, logSources, auditor.NewMockAuditor())
			require.Equal(t, limitWarning, status.Get(false).Warnings)

			// With no source left to check the context against, the scan runs to its end.
			cancelled, cancel := context.WithCancel(t.Context())
			cancel()
			fileProvider.FilesToTail(cancelled, true, nil, auditor.NewMockAuditor())
			assert.Equal(t, limitWarning, status.Get(false).Warnings, "a cancelled scan does not withdraw the warning")

			fileProvider.Stop()
			assert.Empty(t, status.Get(false).Warnings, "Stop withdraws the warning")

			// A scan still in flight when its launcher stopped.
			assert.Len(t, fileProvider.FilesToTail(t.Context(), true, logSources, auditor.NewMockAuditor()), filesLimit)
			assert.Empty(t, status.Get(false).Warnings, "a stopped provider does not report the warning again")
		})
	}
}

// TestFilesToTailOpenFilesLimitWarningWithZeroLimit checks that a limit of zero, which the configuration
// allows, or a negative one, which it does not reject unless the schema is enforced, only reports the
// warning when it leaves out a matching file: every scan selects no file, so "selected files >= limit"
// alone would report it on empty scans too.
func TestFilesToTailOpenFilesLimitWarningWithZeroLimit(t *testing.T) {
	modes := []struct {
		name              string
		wildcardSelection WildcardSelectionStrategy
	}{
		{"by_name", WildcardUseFileName},
		{"by_modification_time", WildcardUseFileModTime},
	}
	for _, filesLimit := range []int{0, -1} {
		for _, mode := range modes {
			t.Run(fmt.Sprintf("limit %d/%s", filesLimit, mode.name), func(t *testing.T) {
				fs := newTempFs(t)
				fs.mkDir("a")
				logSources := []*sources.LogSource{sources.NewLogSource("", &config.LogsConfig{Type: config.FileType, Path: fs.path("a/*.log")})}
				status.InitStatus(configmock.New(t), testutils.CreateSources(logSources))
				t.Cleanup(status.Clear)
				fileProvider := NewFileProvider(filesLimit, mode.wildcardSelection)
				scan := func(s []*sources.LogSource) []*tailer.File {
					return fileProvider.FilesToTail(t.Context(), true, s, auditor.NewMockAuditor())
				}

				assert.Empty(t, scan(nil))
				assert.Empty(t, status.Get(false).Warnings, "no source")
				assert.Empty(t, scan(logSources))
				assert.Empty(t, status.Get(false).Warnings, "no matching file")

				fs.createFile("a/1.log")
				assert.Empty(t, scan(logSources))
				assert.Equal(t, []string{fmt.Sprintf(fileLimitWarning, filesLimit)}, status.Get(false).Warnings, "the limit leaves out a matching file")

				require.NoError(t, os.Remove(fs.path("a/1.log")))
				assert.Empty(t, scan(logSources))
				assert.Empty(t, status.Get(false).Warnings, "no matching file any more")
			})
		}
	}
}

func BenchmarkApplyOrdering(b *testing.B) {
	b.Run("Mtime", func(b *testing.B) {
		fs := newTempFs(b)
		baseTime := time.Date(2010, time.August, 25, 0, 0, 0, 0, time.UTC)

		fs.createFileWithTime("a.log", baseTime.Add(time.Second*4))
		fs.createFileWithTime("b.log", baseTime.Add(time.Second*2))
		fs.createFileWithTime("c.log", baseTime.Add(time.Second*5))
		fs.createFileWithTime("d.log", baseTime.Add(time.Second*5))

		fileProvider := NewFileProvider(2, WildcardUseFileModTime)
		files := []*tailer.File{
			{Path: fs.path("a.log")},
			{Path: fs.path("b.log")},
			{Path: fs.path("c.log")},
			{Path: fs.path("d.log")},
		}
		for n := 0; n < b.N; n++ {
			fileProvider.applyOrdering(files)
		}
	})

	b.Run("ReverseLexicographical", func(b *testing.B) {
		fs := newTempFs(b)
		baseTime := time.Date(2010, time.August, 25, 0, 0, 0, 0, time.UTC)

		fs.createFileWithTime("a.log", baseTime.Add(time.Second*4))
		fs.createFileWithTime("b.log", baseTime.Add(time.Second*2))
		fs.createFileWithTime("c.log", baseTime.Add(time.Second*5))
		fs.createFileWithTime("d.log", baseTime.Add(time.Second*5))

		fileProvider := NewFileProvider(2, WildcardUseFileName)
		files := []*tailer.File{
			{Path: fs.path("a.log")},
			{Path: fs.path("b.log")},
			{Path: fs.path("c.log")},
			{Path: fs.path("d.log")},
		}
		for n := 0; n < b.N; n++ {
			fileProvider.applyOrdering(files)
		}
	})
}

func TestApplyOrdering(t *testing.T) {
	t.Run("Mtime", func(t *testing.T) {
		fs := newTempFs(t)
		baseTime := time.Date(2010, time.August, 25, 0, 0, 0, 0, time.UTC)

		// Given 4 files with descending mtimes
		fs.createFileWithTime("a.log", baseTime.Add(time.Second*4))
		fs.createFileWithTime("t.log", baseTime.Add(time.Second*2))
		fs.createFileWithTime("q.log", baseTime.Add(time.Second*3))
		fs.createFileWithTime("z.log", baseTime.Add(time.Second*1))

		files := []*tailer.File{
			{Path: fs.path("t.log")},
			{Path: fs.path("a.log")},
			{Path: fs.path("z.log")},
			{Path: fs.path("q.log")},
		}
		// When we apply ordering
		applyModTimeOrdering(files)

		// Then we should see all files in descending mtime order
		assert.Len(t, files, 4)
		assert.Equal(t, fs.path("a.log"), files[0].Path)
		assert.Equal(t, fs.path("q.log"), files[1].Path)
		assert.Equal(t, fs.path("t.log"), files[2].Path)
		assert.Equal(t, fs.path("z.log"), files[3].Path)
	})
	t.Run("Invalid Files with Mtime", func(t *testing.T) {
		fs := newTempFs(t)
		baseTime := time.Date(2010, time.August, 25, 0, 0, 0, 0, time.UTC)

		// Given 3 files with descending mtimes
		fs.createFileWithTime("a.log", baseTime.Add(time.Second*4))
		fs.createFileWithTime("b.log", baseTime.Add(time.Second*3))
		fs.createFileWithTime("c.log", baseTime.Add(time.Second*1))

		files := []*tailer.File{
			{Path: fs.path("z.log")},
			{Path: fs.path("a.log")},
			{Path: fs.path("c.log")},
			{Path: fs.path("b.log")},
		}
		// When we apply ordering
		applyModTimeOrdering(files)
		// Then we should see all files in descending mtime order
		assert.Len(t, files, 4)
		assert.Equal(t, fs.path("a.log"), files[0].Path)
		assert.Equal(t, fs.path("b.log"), files[1].Path)
		assert.Equal(t, fs.path("c.log"), files[2].Path)
		// Even though `z.log` does not exist, it was properly sorted into last place
		assert.Equal(t, fs.path("z.log"), files[3].Path)
	})

	t.Run("Reverse Lexicographical", func(t *testing.T) {
		t.Run("Flat Directory", func(t *testing.T) {
			files := []*tailer.File{
				{Path: "a.log"},
				{Path: "t.log"},
				{Path: "q.log"},
				{Path: "z.log"},
			}
			applyReverseLexicographicalOrdering(files)

			assert.Len(t, files, 4)
			assert.Equal(t, "z.log", files[0].Path)
			assert.Equal(t, "t.log", files[1].Path)
			assert.Equal(t, "q.log", files[2].Path)
			assert.Equal(t, "a.log", files[3].Path)
		})
		t.Run("Multiple Directories dated log file", func(t *testing.T) {
			files := []*tailer.File{
				{Path: "/tmp/1/2018.log"},
				{Path: "/tmp/1/2017.log"},
				{Path: "/tmp/2/2018.log"},
				{Path: "/tmp/1/2016.log"},
			}
			applyReverseLexicographicalOrdering(files)
			assert.Equal(t, "/tmp/2/2018.log", files[0].Path)
			assert.Equal(t, "/tmp/1/2018.log", files[1].Path)
			assert.Equal(t, "/tmp/1/2017.log", files[2].Path)
			assert.Equal(t, "/tmp/1/2016.log", files[3].Path)
		})

		t.Run("Multiple Directories - dated directory", func(t *testing.T) {
			files := []*tailer.File{
				{Path: "/tmp/2020-02-20/error.log"},
				{Path: "/tmp/2020-02-21/error.log"},
				{Path: "/tmp/2020-02-22/error.log"},
			}
			applyReverseLexicographicalOrdering(files)
			assert.Equal(t, "/tmp/2020-02-22/error.log", files[0].Path)
			assert.Equal(t, "/tmp/2020-02-21/error.log", files[1].Path)
			assert.Equal(t, "/tmp/2020-02-20/error.log", files[2].Path)
		})
		t.Run("Multiple Directories - Out of order input", func(t *testing.T) {
			t.Skip() // See FIXME in 'applyOrdering', this test currently fails
			files := []*tailer.File{
				{Path: "/tmp/1/2018.log"},
				{Path: "/tmp/2/2018.log"},
				{Path: "/tmp/3/2016.log"},
				{Path: "/tmp/3/2018.log"},
				{Path: "/tmp/1/2017.log"},
			}
			applyReverseLexicographicalOrdering(files)

			assert.Equal(t, "/tmp/3/2018.log", files[0].Path)
			assert.Equal(t, "/tmp/3/2016.log", files[1].Path)
			assert.Equal(t, "/tmp/2/2018.log", files[2].Path)
			assert.Equal(t, "/tmp/1/2018.log", files[3].Path)
			assert.Equal(t, "/tmp/1/2017.log", files[4].Path)
		})
	})
}

func TestCollectFiles_RecursiveGlobEnabled(t *testing.T) {
	fs := newTempFs(t)
	fs.mkDir("alpha")
	fs.mkDir("alpha/beta")
	fs.mkDir("gamma")
	fs.createFile("root.log")
	fs.createFile("alpha/beta/ab.log")
	fs.createFile("gamma/g.log")

	fileProvider := NewFileProvider(10, WildcardUseFileName)
	source := sources.NewLogSource("recursive", &config.LogsConfig{
		Type: config.FileType,
		Path: fs.path("**/*.log"),
	})
	cfg := configmock.New(t)
	cfg.Set("logs_config.enable_recursive_glob", true, configmodel.SourceCLI)
	status.InitStatus(cfg, testutils.CreateSources([]*sources.LogSource{source}))
	files, err := fileProvider.CollectFiles(source)
	assert.NoError(t, err)
	paths := make(map[string]bool)
	for _, f := range files {
		paths[f.Path] = true
	}
	assert.True(t, paths[fs.path("root.log")], "should match top-level file")
	assert.True(t, paths[fs.path("alpha/beta/ab.log")], "should match nested file")
	assert.True(t, paths[fs.path("gamma/g.log")], "should match nested file")
}

func TestCollectFiles_RecursiveGlobDisabled(t *testing.T) {
	fs := newTempFs(t)
	fs.mkDir("alpha")
	fs.mkDir("alpha/beta")
	fs.createFile("root.log")
	fs.createFile("alpha/beta/ab.log")

	fileProvider := NewFileProvider(10, WildcardUseFileName)
	source := sources.NewLogSource("recursive-off", &config.LogsConfig{
		Type: config.FileType,
		Path: fs.path("**/*.log"),
	})
	cfg := configmock.New(t)
	cfg.Set("logs_config.enable_recursive_glob", false, configmodel.SourceCLI)
	status.InitStatus(cfg, testutils.CreateSources([]*sources.LogSource{source}))
	files, err := fileProvider.CollectFiles(source)
	// When recursive glob is disabled, a '**' pattern should not expand; expect an error and no matches.
	assert.Error(t, err)
	assert.Len(t, files, 0)
}

func TestContainerIDInContainerLogFile(t *testing.T) {
	assert := assert.New(t)

	logSource := sources.NewLogSource("mylogsource", nil)
	logSource.SetSourceType(sources.DockerSourceType)
	logSource.Config = &config.LogsConfig{
		Type: config.FileType,
		Path: "/var/log/pods/file-uuid-foo-bar.log",

		Identifier: "abcdefabcdefabcdabcdefabcdefabcdabcdefabcdefabcdabcdefabcdefabcd",
	}

	// create an empty file that will represent the log file that would have been found in /var/log/containers
	ContainersLogsDir = "/tmp/"
	os.Remove("/tmp/myapp_my-namespace_myapp-abcdefabcdefabcdabcdefabcdefabcdabcdefabcdefabcdabcdefabcdefabcd.log")

	err := os.Symlink("/var/log/pods/file-uuid-foo-bar.log", "/tmp/myapp_my-namespace_myapp-abcdefabcdefabcdabcdefabcdefabcdabcdefabcdefabcdabcdefabcdefabcd.log")
	defer func() {
		// cleaning up after the test run
		os.Remove("/tmp/myapp_my-namespace_myapp-abcdefabcdefabcdabcdefabcdefabcdabcdefabcdefabcdabcdefabcdefabcd.log")
		os.Remove("/tmp/myapp_my-namespace_myapp-thisisnotacontainerIDevenifthisispointingtothecorrectfile.log")
	}()

	assert.NoError(err, "error while creating the temporary file")

	file := tailer.File{
		Path:           "/var/log/pods/file-uuid-foo-bar.log",
		IsWildcardPath: false,
		Source:         sources.NewReplaceableSource(logSource),
	}

	// we've found a symlink validating that the file we have just scanned is concerning the container we're currently processing for this source
	assert.False(ShouldIgnore(true, &file, NewContainerLogSymlinkResolver()), "the file existing in ContainersLogsDir is pointing to the same container, scanned file should be tailed")

	// now, let's change the container for which we are trying to scan files,
	// because the symlink is pointing from another container, we should ignore
	// that log file
	file.Source.Config().Identifier = "1234123412341234123412341234123412341234123412341234123412341234"
	assert.True(ShouldIgnore(true, &file, NewContainerLogSymlinkResolver()), "the file existing in ContainersLogsDir is not pointing to the same container, scanned file should be ignored")

	// in this scenario, no link is found in /var/log/containers, thus, we should not ignore the file
	os.Remove("/tmp/myapp_my-namespace_myapp-abcdefabcdefabcdabcdefabcdefabcdabcdefabcdefabcdabcdefabcdefabcd.log")
	assert.False(ShouldIgnore(true, &file, NewContainerLogSymlinkResolver()), "no files existing in ContainersLogsDir, we should not ignore the file we have just scanned")

	// in this scenario, the file we've found doesn't look like a container ID
	os.Symlink("/var/log/pods/file-uuid-foo-bar.log", "/tmp/myapp_my-namespace_myapp-thisisnotacontainerIDevenifthisispointingtothecorrectfile.log")
	assert.False(ShouldIgnore(true, &file, NewContainerLogSymlinkResolver()), "no container ID found, we don't want to ignore this scanned file")
}

func TestContainerPathsAreCorrectlyIgnored(t *testing.T) {
	fs := newTempFs(t)

	ContainersLogsDir = "/tmp/"
	fs.mkDir("a")
	fs.createFile("a/a.log")
	fs.createFile("a/b.log")
	os.Remove("/tmp/myapp_my-namespace_myapp-abcdefabcdefabcdabcdefabcdefabcdabcdefabcdefabcdabcdefabcdefabcd.log")
	os.Remove("/tmp/myapp_my-namespace_myapp-cbadefabcdefabcdabcdefabcdefabcdabcdefabcdefabcdabcdefabcdefabcd.log")

	// File we want include
	_ = os.Symlink(fs.path("a/a.log"), "/tmp/myapp_my-namespace_myapp-abcdefabcdefabcdabcdefabcdefabcdabcdefabcdefabcdabcdefabcdefabcd.log")
	// File we want to ignore (the id is different)
	_ = os.Symlink(fs.path("a/b.log"), "/tmp/myapp_my-namespace_myapp-cbadefabcdefabcdabcdefabcdefabcdabcdefabcdefabcdabcdefabcdefabcd.log")
	defer func() {
		// cleaning up after the test run
		os.Remove("/tmp/myapp_my-namespace_myapp-abcdefabcdefabcdabcdefabcdefabcdabcdefabcdefabcdabcdefabcdefabcd.log")
		os.Remove("/tmp/myapp_my-namespace_myapp-cbadefabcdefabcdabcdefabcdefabcdabcdefabcdefabcdabcdefabcdefabcd.log")
	}()

	fs.mkDir("b")
	fs.createFile("b/b")

	kubeSource := sources.NewLogSource("mylogsource", nil)
	kubeSource.SetSourceType(sources.KubernetesSourceType)
	kubeSource.Config = &config.LogsConfig{
		Type: config.FileType,
		Path: fs.path("a/*.log"),

		Identifier: "abcdefabcdefabcdabcdefabcdefabcdabcdefabcdefabcdabcdefabcdefabcd",
	}

	fileProvider := NewFileProvider(6, WildcardUseFileName)
	sources := []*sources.LogSource{
		kubeSource,
		sources.NewLogSource("wildcardTwo", &config.LogsConfig{Type: config.FileType, Path: fs.path("b/*")}),
	}
	files := fileProvider.FilesToTail(context.Background(), true, sources, auditor.NewMockAuditor())
	assert.Len(t, files, 2) // 1 file from k8s source, 1 file from regular file source.
}

// containerLogSource builds a Kubernetes container log source/file pair pointing at
// podLogPath with the given container identifier, for exercising ShouldIgnore.
func containerLogSource(podLogPath, identifier string) *tailer.File {
	logSource := sources.NewLogSource("mylogsource", nil)
	logSource.SetSourceType(sources.KubernetesSourceType)
	logSource.Config = &config.LogsConfig{
		Type:       config.FileType,
		Path:       podLogPath,
		Identifier: identifier,
	}
	return &tailer.File{Path: podLogPath, Source: sources.NewReplaceableSource(logSource)}
}

const (
	testMatchingContainerID = "abcdefabcdefabcdabcdefabcdefabcdabcdefabcdefabcdabcdefabcdefabcd"
	testOtherContainerID    = "1234123412341234123412341234123412341234123412341234123412341234"
)

// TestContainerLogSymlinkResolverCaching verifies the core behavior introduced by the
// resolver: the ContainersLogsDir scan happens once and is reused for the lifetime of a
// single resolver, while a fresh resolver rescans. This is what makes the scan run at
// most once per launcher scan cycle instead of once per file.
func TestContainerLogSymlinkResolverCaching(t *testing.T) {
	origDir := ContainersLogsDir
	defer func() { ContainersLogsDir = origDir }()

	containersDir := t.TempDir()
	ContainersLogsDir = containersDir + "/"

	podLog := "/var/log/pods/file-uuid-foo-bar.log"
	symlink := filepath.Join(containersDir, "myapp_my-namespace_myapp-"+testMatchingContainerID+".log")
	require.NoError(t, os.Symlink(podLog, symlink))

	// The source identifier deliberately differs from the container ID encoded in the
	// symlink, so a successful scan classifies the file as "ignore".
	file := containerLogSource(podLog, testOtherContainerID)

	resolver := NewContainerLogSymlinkResolver()
	// First call builds and caches the map; mismatch -> ignore.
	assert.True(t, ShouldIgnore(true, file, resolver))

	// Remove the symlink. A shared resolver must NOT rescan, so it keeps ignoring
	// based on its cached map.
	require.NoError(t, os.Remove(symlink))
	assert.True(t, ShouldIgnore(true, file, resolver),
		"a reused resolver should serve its cached scan and not observe the removed symlink")

	// A fresh resolver rescans, no longer finds the symlink, and therefore stops ignoring.
	assert.False(t, ShouldIgnore(true, file, NewContainerLogSymlinkResolver()),
		"a new resolver should rescan and reflect the removed symlink")
}

// TestShouldIgnoreNilResolver documents the public contract that a nil resolver is
// allowed and results in a one-off scan.
func TestShouldIgnoreNilResolver(t *testing.T) {
	origDir := ContainersLogsDir
	defer func() { ContainersLogsDir = origDir }()

	containersDir := t.TempDir()
	ContainersLogsDir = containersDir + "/"

	podLog := "/var/log/pods/file-uuid-foo-bar.log"
	require.NoError(t, os.Symlink(podLog, filepath.Join(containersDir, "myapp_my-namespace_myapp-"+testMatchingContainerID+".log")))

	file := containerLogSource(podLog, testMatchingContainerID)
	// Matching identifier with a nil resolver -> tail.
	assert.False(t, ShouldIgnore(true, file, nil))

	// Mismatched identifier with a nil resolver -> ignore.
	file.Source.Config().Identifier = testOtherContainerID
	assert.True(t, ShouldIgnore(true, file, nil))
}

// TestShouldIgnoreMissingContainersDir guards the realistic case of a container source on
// a host without /var/log/containers: the file should be tailed rather than ignored.
func TestShouldIgnoreMissingContainersDir(t *testing.T) {
	origDir := ContainersLogsDir
	defer func() { ContainersLogsDir = origDir }()

	ContainersLogsDir = filepath.Join(t.TempDir(), "does-not-exist") + "/"

	file := containerLogSource("/var/log/pods/file-uuid-foo-bar.log", testMatchingContainerID)
	assert.False(t, ShouldIgnore(true, file, NewContainerLogSymlinkResolver()),
		"a missing containers directory should not cause files to be ignored")
}

func TestCollectFiles_RecursiveGlobWithExcludePaths(t *testing.T) {
	fs := newTempFs(t)
	fs.mkDir("alpha")
	fs.mkDir("alpha/beta")
	fs.mkDir("gamma")
	fs.createFile("root.log")
	fs.createFile("alpha/beta/ab.log")
	fs.createFile("gamma/g.log")

	fileProvider := NewFileProvider(10, WildcardUseFileName)
	source := sources.NewLogSource("recursive-exclude", &config.LogsConfig{
		Type:         config.FileType,
		Path:         fs.path("**/*.log"),
		ExcludePaths: []string{fs.path("alpha/**/*.log")},
	})
	cfg := configmock.New(t)
	cfg.Set("logs_config.enable_recursive_glob", true, configmodel.SourceCLI)
	status.InitStatus(cfg, testutils.CreateSources([]*sources.LogSource{source}))

	files, err := fileProvider.CollectFiles(source)
	assert.NoError(t, err)
	paths := make(map[string]bool)
	for _, f := range files {
		paths[f.Path] = true
	}
	// Included
	assert.True(t, paths[fs.path("root.log")], "root should be included")
	assert.True(t, paths[fs.path("gamma/g.log")], "gamma should be included")
	// Excluded by pattern
	assert.False(t, paths[fs.path("alpha/beta/ab.log")], "alpha subtree should be excluded by ExcludePaths")
}
