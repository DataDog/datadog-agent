// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package helpers

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/DataDog/datadog-agent/comp/core/flare/types"
	"github.com/DataDog/datadog-agent/pkg/util/scrubber"
)

// Names of the builder's own log and permissions files.
const (
	creationLogFileName = "flare_creation.log"
	permissionsFileName = "permissions.log"
)

// MemoryFlareBuilder is a types.FlareBuilder that collects flare files
// in memory, so a remote agent can run its flare providers and return them
// over the remote-agent registry's FlareProvider service. IsLocal always
// returns false: the agent process is running.
//
// Files are handled like the on-disk builder (scrubbing, permissions), only
// stored differently.
type MemoryFlareBuilder struct {
	mu               sync.Mutex
	files            map[string][]byte
	logs             []string
	perms            permissionsInfos
	flareArgs        types.FlareArgs
	scrubber         *scrubber.Scrubber
	encAwareScrubber *scrubber.Scrubber
}

var _ types.FlareBuilder = (*MemoryFlareBuilder)(nil)

// NewMemoryFlareBuilder returns an in-memory flare builder.
func NewMemoryFlareBuilder(flareArgs types.FlareArgs) (*MemoryFlareBuilder, error) {
	scrub, encAwareScrubber := newFlareScrubbers()
	return &MemoryFlareBuilder{
		files:            make(map[string][]byte),
		perms:            permissionsInfos{},
		flareArgs:        flareArgs,
		scrubber:         scrub,
		encAwareScrubber: encAwareScrubber,
	}, nil
}

// Files returns the files collected so far, plus flare_creation.log and
// permissions.log when they have content. Safe for concurrent use.
func (fb *MemoryFlareBuilder) Files() map[string][]byte {
	fb.mu.Lock()
	defer fb.mu.Unlock()

	files := make(map[string][]byte, len(fb.files)+2)
	for name, content := range fb.files {
		files[name] = content
	}
	if len(fb.logs) > 0 {
		files[creationLogFileName] = []byte(strings.Join(fb.logs, "\n") + "\n")
	}
	if len(fb.perms) > 0 {
		if perms, err := fb.perms.commit(); err == nil {
			files[permissionsFileName] = perms
		}
	}
	return files
}

// IsLocal returns false: the data is collected from the running agent process.
func (fb *MemoryFlareBuilder) IsLocal() bool { return false }

// GetFlareArgs returns the arguments the flare was generated with.
func (fb *MemoryFlareBuilder) GetFlareArgs() types.FlareArgs { return fb.flareArgs }

// Save is not supported; the files are retrieved with Files.
func (fb *MemoryFlareBuilder) Save() (string, error) {
	return "", errors.New("Save is not supported by the in-memory flare builder")
}

func (fb *MemoryFlareBuilder) addFile(shouldScrub bool, destFile string, content []byte) error {
	if shouldScrub {
		var err error

		// We use the YAML scrubber when needed. This handles nested keys, list, maps and such.
		if strings.Contains(destFile, ".yaml") {
			content, err = fb.encAwareScrubber.ScrubYaml(content)
		} else {
			content, err = fb.scrubber.ScrubBytes(content)
		}

		if err != nil {
			return fb.logf("error scrubbing content for '%s': %s", destFile, err)
		}
	}

	fb.mu.Lock()
	defer fb.mu.Unlock()
	fb.files[destFile] = content
	return nil
}

// AddFile creates a new file in the flare with the scrubbed content.
func (fb *MemoryFlareBuilder) AddFile(destFile string, content []byte) error {
	return fb.addFile(true, destFile, content)
}

// AddFileWithoutScrubbing creates a new file in the flare with the content as-is.
func (fb *MemoryFlareBuilder) AddFileWithoutScrubbing(destFile string, content []byte) error {
	return fb.addFile(false, destFile, content)
}

// AddFileFromFunc creates a new file with the scrubbed content returned by the callback.
func (fb *MemoryFlareBuilder) AddFileFromFunc(destFile string, cb func() ([]byte, error)) error {
	content, err := cb()
	if err != nil {
		return err
	}
	return fb.addFile(true, destFile, content)
}

// CopyFile copies the scrubbed content of 'srcFile' to the root of the flare.
func (fb *MemoryFlareBuilder) CopyFile(srcFile string) error {
	return fb.CopyFileTo(srcFile, filepath.Base(srcFile))
}

// CopyFileTo copies the scrubbed content of 'srcFile' to 'destFile' in the flare.
func (fb *MemoryFlareBuilder) CopyFileTo(srcFile string, destFile string) error {
	content, err := os.ReadFile(srcFile)
	if err != nil {
		return fb.logf("error reading file '%s' to be copy to '%s': %s", srcFile, destFile, err)
	}

	var scrubErr error
	// We use the YAML scrubber when needed. This handles nested keys, list, maps and such.
	if strings.Contains(srcFile, ".yaml") || strings.Contains(destFile, ".yaml") {
		content, scrubErr = fb.encAwareScrubber.ScrubYaml(content)
	} else {
		content, scrubErr = fb.scrubber.ScrubBytes(content)
	}
	if scrubErr != nil {
		return fb.logf("error scrubbing content for file '%s': %s", destFile, scrubErr)
	}

	fb.mu.Lock()
	defer fb.mu.Unlock()
	fb.perms.add(srcFile)
	fb.files[destFile] = content
	return nil
}

func (fb *MemoryFlareBuilder) copyDirTo(shouldScrub bool, srcDir string, destDir string, shouldInclude func(string) bool) error {
	srcDir, err := filepath.Abs(srcDir)
	if err != nil {
		return fb.logf("error getting absolute path for '%s': %s", srcDir, err)
	}

	fb.RegisterFilePerm(srcDir)

	// Best-effort walk like the on-disk builder: an unreadable file doesn't
	// drop the others.
	return filepath.WalkDir(srcDir, func(src string, d os.DirEntry, err error) error {
		if err != nil {
			_ = fb.logf("error walking '%s': %s", src, err)
			return nil
		}
		if d == nil || d.IsDir() || !shouldInclude(src) {
			return nil
		}

		targetFile := filepath.Join(destDir, strings.Replace(src, srcDir, "", 1))
		content, err := os.ReadFile(src)
		if err != nil {
			_ = fb.logf("error reading file '%s' to be copy to '%s': %s", src, targetFile, err)
			return nil
		}
		if err := fb.addFile(shouldScrub, targetFile, content); err != nil {
			return err
		}
		fb.RegisterFilePerm(src)
		return nil
	})
}

// CopyDirTo copies the scrubbed content of the files of 'srcDir' accepted by
// 'shouldInclude' to 'destDir' in the flare.
func (fb *MemoryFlareBuilder) CopyDirTo(srcDir string, destDir string, shouldInclude func(string) bool) error {
	return fb.copyDirTo(true, srcDir, destDir, shouldInclude)
}

// CopyDirToWithoutScrubbing is CopyDirTo without scrubbing; only files that are
// already scrubbed should be added this way.
func (fb *MemoryFlareBuilder) CopyDirToWithoutScrubbing(srcDir string, destDir string, shouldInclude func(string) bool) error {
	return fb.copyDirTo(false, srcDir, destDir, shouldInclude)
}

// PrepareFilePath is not supported: there is no directory for an external
// program to write into.
func (fb *MemoryFlareBuilder) PrepareFilePath(string) (string, error) {
	return "", errors.New("PrepareFilePath is not supported by the in-memory flare builder")
}

// RegisterFilePerm records a file's permissions for the permissions file.
func (fb *MemoryFlareBuilder) RegisterFilePerm(path string) {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	fb.perms.add(path)
}

// RegisterDirPerm records the permissions of all the files in a directory.
func (fb *MemoryFlareBuilder) RegisterDirPerm(path string) {
	_ = filepath.WalkDir(path, func(src string, d os.DirEntry, _ error) error {
		if d != nil {
			fb.RegisterFilePerm(src)
		}
		return nil
	})
}

// logf logs to the flare log and returns the formatted error.
func (fb *MemoryFlareBuilder) logf(format string, params ...interface{}) error {
	entry := fmt.Sprintf(format, params...)

	fb.mu.Lock()
	defer fb.mu.Unlock()
	fb.logs = append(fb.logs, entry)
	return fmt.Errorf(format, params...)
}

// Logf adds a formatted log entry to the builder's flare_creation.log file.
func (fb *MemoryFlareBuilder) Logf(format string, params ...interface{}) error {
	_ = fb.logf(format, params...)
	return nil
}
