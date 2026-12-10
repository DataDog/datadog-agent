// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build !windows

package config

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"syscall"

	installerErrors "github.com/DataDog/datadog-agent/pkg/fleet/installer/errors"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/packages/file"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/paths"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/symlink"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/telemetry"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const (
	deploymentIDFile = ".deployment-id"
)

// exchangeDirectories swaps two directories in one step. It is a variable so tests can force the
// fallback path.
var exchangeDirectories = exchangeDirectoriesImpl

var isMountPoint = isMountPointImpl

// GetState returns the state of the directories.
func (d *Directories) GetState() (State, error) {
	stablePath := filepath.Join(d.StablePath, deploymentIDFile)
	experimentPath := filepath.Join(d.ExperimentPath, deploymentIDFile)
	stableDeploymentID, err := os.ReadFile(stablePath)
	if err != nil && !os.IsNotExist(err) {
		return State{}, err
	}
	experimentDeploymentID, err := os.ReadFile(experimentPath)
	if err != nil && !os.IsNotExist(err) {
		return State{}, err
	}
	stableExists := len(stableDeploymentID) > 0
	experimentExists := len(experimentDeploymentID) > 0
	// If experiment is symlinked to stable, it means the experiment is not installed.
	if stableExists && experimentExists && isSameFile(stablePath, experimentPath) {
		experimentDeploymentID = nil
	}
	return State{
		StableDeploymentID:     string(stableDeploymentID),
		ExperimentDeploymentID: string(experimentDeploymentID),
	}, nil
}

// WriteExperiment writes the experiment to the directories.
func (d *Directories) WriteExperiment(ctx context.Context, operations Operations) error {
	// The promote renames the stable directory, which the kernel refuses for a mount point. Refuse
	// before the Agent restarts on an experiment that could never be promoted.
	if mounted, err := isMountPoint(d.StablePath); err == nil && mounted {
		return installerErrors.Wrap(
			installerErrors.ErrFilesystemIssue,
			fmt.Errorf("%s is a mount point: remote configuration changes need it to be a regular directory", d.StablePath),
		)
	}
	err := paths.RemoveAll(ctx, d.ExperimentPath)
	if err != nil {
		return err
	}
	err = copyDirectory(ctx, d.StablePath, d.ExperimentPath)
	if err != nil {
		return err
	}

	// macOS never had the legacy installer's managed/ layout, so there is nothing to migrate there.
	if runtime.GOOS != "darwin" {
		operations.FileOperations = append(buildOperationsFromLegacyInstaller(d.StablePath), operations.FileOperations...)
	}

	err = operations.Apply(ctx, d.ExperimentPath)
	if err != nil {
		return err
	}
	err = os.WriteFile(filepath.Join(d.ExperimentPath, deploymentIDFile), []byte(operations.DeploymentID), 0640)
	if err != nil {
		return err
	}
	return nil
}

// PromoteExperiment promotes the experiment to the stable.
func (d *Directories) PromoteExperiment(ctx context.Context) error {
	info, err := os.Lstat(d.ExperimentPath)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("no configuration experiment is deployed at %s", d.ExperimentPath)
	}
	// A write that did not complete leaves a directory without a deployment ID.
	if id, err := os.ReadFile(filepath.Join(d.ExperimentPath, deploymentIDFile)); err != nil || len(id) == 0 {
		return fmt.Errorf("the configuration experiment at %s is incomplete", d.ExperimentPath)
	}
	err = exchangeDirectories(d.StablePath, d.ExperimentPath)
	if errors.Is(err, errors.ErrUnsupported) {
		err = replaceConfigDirectory(d.StablePath, d.ExperimentPath)
	}
	if err != nil {
		return err
	}
	// The exchange leaves the previous stable directory at the experiment path.
	return d.RemoveExperiment(ctx)
}

// RemoveExperiment removes the experiment from the directories.
func (d *Directories) RemoveExperiment(ctx context.Context) error {
	err := paths.RemoveAll(ctx, d.ExperimentPath)
	if err != nil {
		return err
	}
	err = symlink.Set(d.ExperimentPath, d.StablePath)
	if err != nil {
		return err
	}
	return nil
}

// copyDirectory copies a directory from source to target.
// It preserves the directory structure and file permissions.
func copyDirectory(ctx context.Context, sourcePath, targetPath string) error {
	cp := "cp"
	if runtime.GOOS == "darwin" {
		// The system cp: one earlier in PATH, such as Homebrew's coreutils, does not copy access
		// control lists, extended attributes and file flags the same way.
		cp = "/bin/cp"
	}
	cmd := telemetry.CommandContext(ctx, cp, "-a", sourcePath, targetPath)
	if err := cmd.Run(); err != nil {
		return err
	}
	// Linux's fs.protected_hardlinks already keeps the Agent's account from linking files it does
	// not own into its tree; macOS has no such protection.
	if runtime.GOOS == "darwin" {
		return checkCopy(sourcePath, targetPath)
	}
	return nil
}

// checkCopy checks the copy cp made against the source tree, which the Agent's account owns and
// can change while root copies it:
//   - a regular file must come from a source file with a single link. Otherwise it may be a hard
//     link the account made to a file it cannot read, which cp turned into an independent copy;
//   - a regular file the tree's owner does not own is read again from the source, through a handle
//     that does not follow a link, and must match its owner and mode. It then holds only what a
//     file of that owner at that path holds, even if the source changed after cp read it.
func checkCopy(sourcePath, targetPath string) error {
	src, err := os.OpenRoot(sourcePath)
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := os.OpenRoot(targetPath)
	if err != nil {
		return err
	}
	defer dst.Close()
	rootInfo, err := dst.Lstat(".")
	if err != nil {
		return err
	}
	rootStat, ok := rootInfo.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("could not read the ownership of %s", targetPath)
	}
	return fs.WalkDir(dst.FS(), ".", func(rel string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() {
			return err
		}
		source, err := src.OpenFile(rel, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if err != nil {
			return fmt.Errorf("refusing to copy %s: %w", rel, err)
		}
		defer source.Close()
		sourceInfo, err := source.Stat()
		if err != nil {
			return err
		}
		sourceStat, ok := sourceInfo.Sys().(*syscall.Stat_t)
		if !ok || !sourceInfo.Mode().IsRegular() || sourceStat.Nlink != 1 {
			return fmt.Errorf("refusing to copy %s: it is linked from elsewhere, or is no longer a regular file", rel)
		}
		copiedInfo, err := entry.Info()
		if err != nil {
			return err
		}
		copiedStat, ok := copiedInfo.Sys().(*syscall.Stat_t)
		if !ok {
			return fmt.Errorf("could not read the ownership of the copy of %s", rel)
		}
		if copiedStat.Uid == rootStat.Uid {
			return nil
		}
		if sourceStat.Uid != copiedStat.Uid || sourceStat.Gid != copiedStat.Gid || sourceInfo.Mode().Perm() != copiedInfo.Mode().Perm() {
			return fmt.Errorf("refusing to copy %s: it changed while it was copied", rel)
		}
		copied, err := dst.OpenFile(rel, os.O_WRONLY|os.O_TRUNC|syscall.O_NOFOLLOW, 0)
		if err != nil {
			return fmt.Errorf("could not rewrite the copy of %s: %w", rel, err)
		}
		if _, err := io.Copy(copied, source); err != nil {
			copied.Close()
			return fmt.Errorf("could not rewrite the copy of %s: %w", rel, err)
		}
		if err := copied.Close(); err != nil {
			return err
		}
		return dst.Chtimes(rel, sourceInfo.ModTime(), sourceInfo.ModTime())
	})
}

func isOnOtherDevice(path string) (bool, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return false, err
	}
	parentInfo, err := os.Lstat(filepath.Dir(path))
	if err != nil {
		return false, err
	}
	return info.Sys().(*syscall.Stat_t).Dev != parentInfo.Sys().(*syscall.Stat_t).Dev, nil
}

func isSameFile(file1, file2 string) bool {
	stat1, err := os.Stat(file1)
	if err != nil {
		return false
	}
	stat2, err := os.Stat(file2)
	if err != nil {
		return false
	}
	return os.SameFile(stat1, stat2)
}

// replaceConfigDirectory replaces the contents of two directories.
func replaceConfigDirectory(oldDir, newDir string) (err error) {
	backupDir, err := os.MkdirTemp(filepath.Dir(oldDir), "datadog-backup")
	if err != nil {
		return fmt.Errorf("could not create backup directory: %w", err)
	}
	defer os.RemoveAll(backupDir)
	backupPath := filepath.Join(backupDir, filepath.Base(oldDir))
	err = os.Rename(oldDir, backupPath)
	if err != nil {
		return fmt.Errorf("could not rename old directory: %w", err)
	}
	defer func() {
		if err != nil {
			rollbackErr := os.Rename(backupPath, oldDir)
			if rollbackErr != nil {
				err = fmt.Errorf("%w, rollback error: %w", err, rollbackErr)
			}
		}
	}()
	err = os.Rename(newDir, oldDir)
	if err != nil {
		return fmt.Errorf("could not rename new directory: %w", err)
	}
	return nil
}

// setFileOwnershipAndPermissions sets the ownership and permissions for a file based on its configFileSpec.
// If the user doesn't exist (e.g., in tests) or if we don't have permission
// to change ownership, the function logs a warning and continues without failing.
func setFileOwnershipAndPermissions(ctx context.Context, root *os.Root, path string, spec *configFileSpec) error {
	// Set file permissions
	if spec.mode != 0 {
		if err := root.Chmod(path, spec.mode); err != nil {
			return fmt.Errorf("error setting file permissions for %s: %w", path, err)
		}
	}

	// Set file ownership
	err := file.Chown(ctx, filepath.Join(root.Name(), path), spec.owner, spec.group)
	if err != nil {
		log.Warnf("error setting file ownership for %s: %v", path, err)
	}

	return nil
}
