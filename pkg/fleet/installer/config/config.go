// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package config contains the logic to manage the config of the packages.
package config

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	patch "github.com/evanphx/json-patch/v5"
	"github.com/itchyny/gojq"
	"go.yaml.in/yaml/v2" // not v3 due to lenient duplicate mapping-key handling

	installerErrors "github.com/DataDog/datadog-agent/pkg/fleet/installer/errors"
)

// FileOperationType is the type of operation to perform on the config.
type FileOperationType string

const (
	// FileOperationPatch patches the config at the given path with the given JSON patch (RFC 6902).
	FileOperationPatch FileOperationType = "patch"
	// FileOperationMergePatch merges the config at the given path with the given JSON merge patch (RFC 7396).
	FileOperationMergePatch FileOperationType = "merge-patch"
	// FileOperationJQ transforms the config at the given path by running an arbitrary jq transform over it.
	FileOperationJQ FileOperationType = "jq"
	// FileOperationDelete deletes the config at the given path.
	FileOperationDelete FileOperationType = "delete"
	// FileOperationDeleteAll deletes the config at the given path and all its subdirectories.
	FileOperationDeleteAll FileOperationType = "delete-all"
	// FileOperationCopy copies the config at the given path to the given path.
	FileOperationCopy FileOperationType = "copy"
	// FileOperationMove moves the config at the given path to the given path.
	FileOperationMove FileOperationType = "move"
)

var (
	// secRegex matches SEC[...] placeholders in config patches
	secRegex = regexp.MustCompile(`SEC\[.*?\]`)
	// resRegex matches RES[...] placeholders in config patches
	resRegex = regexp.MustCompile(`RES\[([^\]"]*)\]`)
	// resQuotedRegex matches RES[...] placeholders that make up an entire JSON value
	resQuotedRegex = regexp.MustCompile(`"RES\[([^\]"]*)\]"`)
)

const (
	// defaultRestoreFile is the config file RES[...] placeholders read from when no file is given.
	defaultRestoreFile = "/datadog.yaml"
)

// Directories is the directories of the config.
type Directories struct {
	StablePath     string
	ExperimentPath string
}

// State is the state of the directories.
type State struct {
	StableDeploymentID     string
	ExperimentDeploymentID string
}

// WaitForExperimentRemoval waits until the experiment in progress when it is called is no
// longer recorded, because it was removed or replaced. It returns an error if that doesn't
// happen within the timeout.
func (d *Directories) WaitForExperimentRemoval(ctx context.Context, timeout, interval time.Duration) error {
	state, err := d.GetState()
	if err != nil {
		return fmt.Errorf("error getting state: %w", err)
	}
	experimentID := state.ExperimentDeploymentID
	if experimentID == "" {
		return nil
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return fmt.Errorf("experiment %s still in progress after %s", experimentID, timeout)
		case <-ticker.C:
			state, err := d.GetState()
			// Reading the state can fail while the experiment directory is being removed.
			if err == nil && state.ExperimentDeploymentID != experimentID {
				return nil
			}
		}
	}
}

// Operations is the list of operations to perform on the configs.
type Operations struct {
	DeploymentID   string          `json:"deployment_id"`
	FileOperations []FileOperation `json:"file_operations"`
}

// ReplaceSecrets replaces SEC[key] placeholders with decrypted values in the operations.
func ReplaceSecrets(operations *Operations, decryptedSecrets map[string]string) error {
	for key, decryptedValue := range decryptedSecrets {
		// Build the full key: SEC[key]
		fullKey := fmt.Sprintf("SEC[%s]", key)

		// Replace in all file operations. Patch and jq Arguments are both raw JSON blobs,
		// so secrets are substituted with a flat textual replacement that is agnostic to
		// nesting depth. For jq, secrets live in the arguments rather than the transform
		// text, so the transform stays a static program and secret values are never spliced
		// into the jq source.
		for i := range operations.FileOperations {
			if bytes.Contains(operations.FileOperations[i].Patch, []byte(fullKey)) {
				operations.FileOperations[i].Patch = bytes.ReplaceAll(
					operations.FileOperations[i].Patch,
					[]byte(fullKey),
					[]byte(decryptedValue),
				)
			}
			if bytes.Contains(operations.FileOperations[i].Arguments, []byte(fullKey)) {
				operations.FileOperations[i].Arguments = bytes.ReplaceAll(
					operations.FileOperations[i].Arguments,
					[]byte(fullKey),
					[]byte(decryptedValue),
				)
			}
		}
	}

	// Verify all secrets have been replaced. The transform text is also checked so that a
	// stray SEC[...] embedded directly in a transform (which is unsupported) fails loudly
	// rather than reaching gojq unsubstituted.
	for _, operation := range operations.FileOperations {
		if secRegex.Match(operation.Patch) || secRegex.MatchString(operation.Transform) || secRegex.Match(operation.Arguments) {
			return errors.New("secrets are not fully replaced, SEC[...] found in the config")
		}
	}

	return nil
}

// Apply applies the operations to the root.
func (o *Operations) Apply(ctx context.Context, rootPath string) error {
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return err
	}
	defer root.Close()
	// Restores must be resolved before any operation runs so they read the original files.
	err = replaceRestores(o, root)
	if err != nil {
		return fmt.Errorf("could not replace restores: %w", err)
	}
	for _, operation := range o.FileOperations {
		err := operation.apply(ctx, root)
		if err != nil && isSymlinkOutsideRoot(root, operation.FilePath) {
			return installerErrors.Wrap(
				installerErrors.ErrFilesystemIssue,
				fmt.Errorf("%s is a symbolic link to a file outside the configuration directory, which configuration deployments do not support: %w", operation.FilePath, err),
			)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// isSymlinkOutsideRoot reports whether file is a symlink that os.Root refuses to follow because
// it leads outside root. Following it would let the experiment write the stable configuration,
// or any file the link names.
func isSymlinkOutsideRoot(root *os.Root, file string) bool {
	path := strings.TrimPrefix(file, "/")
	info, err := root.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		return false
	}
	_, err = root.Stat(path)
	return err != nil && !os.IsNotExist(err)
}

// replaceRestores replaces RES[...] placeholders with values read from the config files
// under root as they are before any operation is applied.
//
// A placeholder is either RES[a.b.c], which reads the dotted key from /datadog.yaml, or
// RES[/conf.d/x.d/conf.yaml:a.b.c], which reads it from the given config file. A key part
// that traverses a list is a zero-based index, e.g. RES[instances.1.host]; an index past
// the end of a non-empty list selects its last element. A
// placeholder must make up an entire JSON string ("RES[...]") and is replaced by the
// original value as JSON, keeping its type; a missing file or key yields null, which removes
// the key in a merge patch.
func replaceRestores(operations *Operations, root *os.Root) error {
	files := make(map[string]map[string]any)
	lookup := func(ref string) (any, error) {
		file, key := defaultRestoreFile, ref
		if strings.HasPrefix(ref, "/") {
			var ok bool
			file, key, ok = strings.Cut(ref, ":")
			if !ok {
				return nil, fmt.Errorf("invalid restore %q: expected RES[/path/to/file.yaml:key]", ref)
			}
		}
		if key == "" {
			return nil, fmt.Errorf("invalid restore %q: empty key", ref)
		}
		if strings.HasPrefix(file, "/managed") || getConfigFileSpec(file) == nil {
			return nil, fmt.Errorf("invalid restore %q: reading config file %s is not allowed", ref, file)
		}
		content, ok := files[file]
		if !ok {
			var err error
			content, err = readConfigFile(root, file)
			if err != nil {
				return nil, err
			}
			files[file] = content
		}
		var value any = content
		for _, part := range strings.Split(key, ".") {
			switch v := value.(type) {
			case map[string]any:
				var ok bool
				value, ok = v[part]
				if !ok {
					return nil, nil
				}
			case []any:
				index, err := strconv.Atoi(part)
				if err != nil || index < 0 || len(v) == 0 {
					return nil, nil
				}
				value = v[min(index, len(v)-1)]
			default:
				return nil, nil
			}
		}
		return value, nil
	}
	replace := func(raw []byte) ([]byte, error) {
		if !resRegex.Match(raw) {
			return raw, nil
		}
		if resRegex.Match(resQuotedRegex.ReplaceAll(raw, nil)) {
			return nil, errors.New("restores must replace an entire value, RES[...] found inside a value")
		}
		var replaceErr error
		raw = resQuotedRegex.ReplaceAllFunc(raw, func(match []byte) []byte {
			value, err := lookup(string(resQuotedRegex.FindSubmatch(match)[1]))
			if err != nil {
				replaceErr = err
				return match
			}
			encoded, err := json.Marshal(value)
			if err != nil {
				replaceErr = err
				return match
			}
			return encoded
		})
		if replaceErr != nil {
			return nil, replaceErr
		}
		return raw, nil
	}
	for i := range operations.FileOperations {
		operation := &operations.FileOperations[i]
		if resRegex.MatchString(operation.Transform) {
			return errors.New("restores are not supported in jq transforms, use arguments instead")
		}
		var err error
		operation.Patch, err = replace(operation.Patch)
		if err != nil {
			return err
		}
		operation.Arguments, err = replace(operation.Arguments)
		if err != nil {
			return err
		}
	}
	return nil
}

// readConfigFile reads and parses the config file at the given path under root.
// A missing file is treated as empty.
func readConfigFile(root *os.Root, file string) (map[string]any, error) {
	contentBytes, err := root.ReadFile(strings.TrimPrefix(file, "/"))
	if os.IsNotExist(err) {
		return map[string]any{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("could not read config file %q: %w", file, err)
	}
	content := make(map[string]any)
	err = yaml.Unmarshal(contentBytes, &content)
	if err != nil {
		return nil, fmt.Errorf("could not parse config file %q as YAML (fix the syntax error reported below and retry): %w", file, err)
	}
	return convertYAML2UnmarshalToJSONMarshallable(content).(map[string]any), nil
}

// FileOperation is the operation to perform on a config.
type FileOperation struct {
	FileOperationType FileOperationType `json:"file_op"`
	FilePath          string            `json:"file_path"`
	DestinationPath   string            `json:"destination_path,omitempty"`
	Patch             json.RawMessage   `json:"patch,omitempty"`
	Transform         string            `json:"transform,omitempty"`
	Arguments         json.RawMessage   `json:"arguments,omitempty"`
}

func (a *FileOperation) apply(ctx context.Context, root *os.Root) error {
	spec := getConfigFileSpec(a.FilePath)
	if spec == nil {
		return fmt.Errorf("modifying config file %s is not allowed", a.FilePath)
	}
	path := strings.TrimPrefix(a.FilePath, "/")
	destinationPath := strings.TrimPrefix(a.DestinationPath, "/")

	switch a.FileOperationType {
	case FileOperationPatch, FileOperationMergePatch:
		err := ensureDir(root, path)
		if err != nil {
			return err
		}
		file, err := root.OpenFile(path, os.O_RDWR|os.O_CREATE, 0640)
		if err != nil {
			return err
		}
		defer file.Close()
		previousYAMLBytes, err := io.ReadAll(file)
		if err != nil {
			return err
		}
		previous := make(map[string]any)
		err = yaml.Unmarshal(previousYAMLBytes, &previous)
		if err != nil {
			return fmt.Errorf("could not parse config file %q as YAML (fix the syntax error reported below and retry): %w", a.FilePath, err)
		}
		previousJSONBytes, err := json.Marshal(convertYAML2UnmarshalToJSONMarshallable(previous))
		if err != nil {
			return fmt.Errorf("could not serialize config file %q: %w", a.FilePath, err)
		}
		var newJSONBytes []byte
		switch a.FileOperationType {
		case FileOperationPatch:
			patch, err := patch.DecodePatch(a.Patch)
			if err != nil {
				return fmt.Errorf("could not decode patch for config file %q: %w", a.FilePath, err)
			}
			newJSONBytes, err = patch.Apply(previousJSONBytes)
			if err != nil {
				return fmt.Errorf("could not apply patch to config file %q: %w", a.FilePath, err)
			}
		case FileOperationMergePatch:
			newJSONBytes, err = patch.MergePatch(previousJSONBytes, a.Patch)
			if err != nil {
				return fmt.Errorf("could not apply merge patch to config file %q: %w", a.FilePath, err)
			}
		}
		var current map[string]any
		err = yaml.Unmarshal(newJSONBytes, &current)
		if err != nil {
			return fmt.Errorf("could not parse patched config for file %q: %w", a.FilePath, err)
		}
		currentYAMLBytes, err := yaml.Marshal(current)
		if err != nil {
			return err
		}
		err = file.Truncate(0)
		if err != nil {
			return err
		}
		_, err = file.Seek(0, io.SeekStart)
		if err != nil {
			return err
		}
		_, err = file.Write(currentYAMLBytes)
		if err != nil {
			return err
		}
		// Set proper ownership and permissions for the file
		if err := setFileOwnershipAndPermissions(ctx, root, path, spec); err != nil {
			return err
		}
		return nil
	case FileOperationJQ:
		err := ensureDir(root, path)
		if err != nil {
			return err
		}
		file, err := root.OpenFile(path, os.O_RDWR|os.O_CREATE, 0640)
		if err != nil {
			return err
		}
		defer file.Close()
		previousYAMLBytes, err := io.ReadAll(file)
		if err != nil {
			return err
		}
		previous := make(map[string]any)
		err = yaml.Unmarshal(previousYAMLBytes, &previous)
		if err != nil {
			return err
		}
		parsed, err := gojq.Parse(a.Transform)
		if err != nil {
			return fmt.Errorf("failed to parse jq transform: %w", err)
		}
		// Arguments are exposed to the transform as named jq variables ($name), keeping
		// the transform a static program with its values supplied separately. gojq matches
		// variable names to values by position, so iterate the sorted keys for both.
		arguments := make(map[string]any)
		if len(a.Arguments) > 0 {
			if err := json.Unmarshal(a.Arguments, &arguments); err != nil {
				return fmt.Errorf("failed to parse jq arguments: %w", err)
			}
		}
		argNames := make([]string, 0, len(arguments))
		for name := range arguments {
			argNames = append(argNames, name)
		}
		sort.Strings(argNames)
		variables := make([]string, len(argNames))
		argValues := make([]any, len(argNames))
		for i, name := range argNames {
			variables[i] = "$" + name
			argValues[i] = arguments[name]
		}
		code, err := gojq.Compile(parsed, gojq.WithVariables(variables))
		if err != nil {
			return fmt.Errorf("failed to compile jq transform: %w", err)
		}
		// Run the transform over the normalized config. It may yield any number of
		// outputs; each one is written as its own YAML document so arbitrary
		// transformations (including those producing multiple documents) are supported.
		var buf bytes.Buffer
		encoder := yaml.NewEncoder(&buf)
		iter := code.RunWithContext(ctx, convertYAML2UnmarshalToJSONMarshallable(previous), argValues...)
		outputs := 0
		for {
			v, ok := iter.Next()
			if !ok {
				break
			}
			if err, ok := v.(error); ok {
				return fmt.Errorf("failed to run jq transform: %w", err)
			}
			if err := encoder.Encode(v); err != nil {
				return err
			}
			outputs++
		}
		if err := encoder.Close(); err != nil {
			return err
		}
		if outputs == 0 {
			return fmt.Errorf("jq transform %q produced no output", a.Transform)
		}
		err = file.Truncate(0)
		if err != nil {
			return err
		}
		_, err = file.Seek(0, io.SeekStart)
		if err != nil {
			return err
		}
		_, err = file.Write(buf.Bytes())
		if err != nil {
			return err
		}
		// Set proper ownership and permissions for the file
		if err := setFileOwnershipAndPermissions(ctx, root, path, spec); err != nil {
			return err
		}
		return nil
	case FileOperationCopy:
		destSpec := getConfigFileSpec(a.DestinationPath)
		if destSpec == nil {
			return fmt.Errorf("modifying config file %s is not allowed", a.DestinationPath)
		}

		err := ensureDir(root, destinationPath)
		if err != nil {
			return err
		}

		srcFile, err := root.Open(path)
		if err != nil {
			return err
		}
		defer srcFile.Close()

		srcContent, err := io.ReadAll(srcFile)
		if err != nil {
			return err
		}

		err = root.WriteFile(destinationPath, srcContent, 0640)
		if err != nil {
			return err
		}

		// Set proper ownership and permissions for the destination file
		if err := setFileOwnershipAndPermissions(ctx, root, destinationPath, destSpec); err != nil {
			return err
		}
		return nil
	case FileOperationMove:
		destSpec := getConfigFileSpec(a.DestinationPath)
		if destSpec == nil {
			return fmt.Errorf("modifying config file %s is not allowed", a.DestinationPath)
		}

		err := ensureDir(root, destinationPath)
		if err != nil {
			return err
		}

		err = root.Rename(path, destinationPath)
		if err != nil {
			return err
		}

		// Set proper ownership and permissions for the destination file
		if err := setFileOwnershipAndPermissions(ctx, root, destinationPath, destSpec); err != nil {
			return err
		}
		return nil
	case FileOperationDelete:
		err := root.Remove(path)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	case FileOperationDeleteAll:
		err := root.RemoveAll(path)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	default:
		return fmt.Errorf("unknown operation type: %s", a.FileOperationType)
	}
}

func ensureDir(root *os.Root, filePath string) error {
	// Normalize path to forward slashes and remove leading slash
	normalizedPath := filepath.ToSlash(strings.TrimPrefix(filePath, "/"))

	// Get the directory part
	dir := path.Dir(normalizedPath)
	if dir == "." {
		return nil
	}
	return root.MkdirAll(dir, 0755)
}

// configFileSpec specifies a config file pattern, its ownership, and permissions.
type configFileSpec struct {
	pattern string
	owner   string
	group   string
	mode    os.FileMode
}

var (
	allowedConfigFiles = []configFileSpec{
		{pattern: "/datadog.yaml", owner: AgentUser, group: AgentGroup, mode: 0640},
		{pattern: "/otel-config.yaml", owner: AgentUser, group: AgentGroup, mode: 0640},
		{pattern: "/security-agent.yaml", owner: "root", group: AgentGroup, mode: 0640},
		{pattern: "/system-probe.yaml", owner: "root", group: AgentGroup, mode: 0640},
		{pattern: "/application_monitoring.yaml", owner: "root", group: "root", mode: 0644},
		{pattern: "/conf.d/*.yaml", owner: AgentUser, group: AgentGroup, mode: 0640},
		{pattern: "/conf.d/*.d/*.yaml", owner: AgentUser, group: AgentGroup, mode: 0640},
		{pattern: "/conf.d/snmp.d/credentials/*.yaml", owner: AgentUser, group: AgentGroup, mode: 0640},
	}

	legacyPathPrefix = filepath.Join("managed", "datadog-agent", "stable")
)

func getConfigFileSpec(file string) *configFileSpec {
	normalizedFile := filepath.ToSlash(file)

	// Fallback for legacy files under the /managed directory
	if strings.HasPrefix(normalizedFile, "/managed") {
		filename := filepath.Base(normalizedFile)

		for _, spec := range allowedConfigFiles {
			// Skip patterns with nested paths (e.g., /conf.d/*.yaml)
			if strings.Count(spec.pattern, "/") > 1 {
				continue
			}

			// Extract just the filename from the pattern
			patternFilename := filepath.Base(spec.pattern)
			match, err := filepath.Match(patternFilename, filename)
			if err != nil {
				continue
			}
			if match {
				// Return a copy with the original pattern set to the full managed path
				return &configFileSpec{
					pattern: normalizedFile,
					owner:   spec.owner,
					group:   spec.group,
					mode:    spec.mode,
				}
			}
		}
		return &configFileSpec{pattern: normalizedFile, owner: AgentUser, group: AgentGroup, mode: 0640}
	}

	for _, spec := range allowedConfigFiles {
		match, err := filepath.Match(spec.pattern, normalizedFile)
		if err != nil {
			continue
		}
		if match {
			return &spec
		}
	}
	return nil
}

func buildOperationsFromLegacyInstaller(rootPath string) []FileOperation {
	var allOps []FileOperation

	// /etc/datadog-agent/
	realRootPath, err := filepath.EvalSymlinks(rootPath)
	if err != nil {
		return allOps
	}

	// Check if stable is a symlink or not. If it's not we can return early
	// because the migration is already done
	existingStablePath := filepath.Join(rootPath, legacyPathPrefix)
	info, err := os.Lstat(existingStablePath)
	if err != nil {
		if os.IsNotExist(err) {
			return allOps
		}
		return allOps
	}
	// If it's not a symlink, we can return early
	if info.Mode()&os.ModeSymlink == 0 {
		return allOps
	}

	// Eval legacyPathPrefix symlink from rootPath
	// /etc/datadog-agent/managed/datadog-agent/aaaa-bbbb-cccc
	stableDirPath, err := filepath.EvalSymlinks(filepath.Join(realRootPath, legacyPathPrefix))
	if err != nil {
		return allOps
	}

	// managed/datadog-agent/aaaa-bbbb-cccc
	managedDirSubPath, err := filepath.Rel(realRootPath, stableDirPath)
	if err != nil {
		return allOps
	}

	// Recursively delete targetPath/
	// RemoveAll removes symlinks but not the content they point to as it uses os.Remove first
	allOps = append(allOps, FileOperation{
		FileOperationType: FileOperationDeleteAll,
		FilePath:          "/managed",
	})

	err = filepath.WalkDir(stableDirPath, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}

		op, err := buildOperationsFromLegacyConfigFile(path, realRootPath, managedDirSubPath)
		if err != nil {
			return err
		}

		allOps = append(allOps, op)
		return nil
	})
	if err != nil {
		return []FileOperation{}
	}

	return allOps
}

func buildOperationsFromLegacyConfigFile(fullFilePath, fullRootPath, managedDirSubPath string) (FileOperation, error) {
	// Read the stable config file
	stableDatadogYAML, err := os.ReadFile(fullFilePath)
	if err != nil {
		if os.IsNotExist(err) {
			return FileOperation{}, nil
		}
		return FileOperation{}, err
	}

	var stableDatadogJSON map[string]any
	err = yaml.Unmarshal(stableDatadogYAML, &stableDatadogJSON)
	if err != nil {
		return FileOperation{}, fmt.Errorf("could not parse config file %q as YAML (fix the syntax error reported below and retry): %w", fullFilePath, err)
	}
	stableDatadogJSONBytes, err := json.Marshal(convertYAML2UnmarshalToJSONMarshallable(stableDatadogJSON))
	if err != nil {
		return FileOperation{}, fmt.Errorf("could not serialize config file %q: %w", fullFilePath, err)
	}

	managedFilePath, err := filepath.Rel(fullRootPath, fullFilePath)
	if err != nil {
		return FileOperation{}, err
	}
	fPath, err := filepath.Rel(managedDirSubPath, managedFilePath)
	if err != nil {
		return FileOperation{}, err
	}

	op := FileOperation{
		FileOperationType: FileOperationType(FileOperationMergePatch),
		FilePath:          "/" + strings.TrimPrefix(fPath, "/"),
		Patch:             stableDatadogJSONBytes,
	}
	if fPath == "application_monitoring.yaml" {
		// Copy in managed directory
		op = FileOperation{
			FileOperationType: FileOperationMergePatch,
			FilePath:          "/" + filepath.Join("managed", "datadog-agent", "stable", fPath),
			Patch:             stableDatadogJSONBytes,
		}
	}

	return op, nil
}

// convertYAML2UnmarshalToJSONMarshallable converts a YAML unmarshalable to a JSON marshallable:
// yaml.v2 unmarshals nested maps to map[any]any, but json.Marshal expects map[string]any and
// fails for map[any]any. This function converts the map[any]any to map[string]any.
func convertYAML2UnmarshalToJSONMarshallable(i any) any {
	switch x := i.(type) {
	case map[any]any:
		m := map[string]any{}
		for k, v := range x {
			if strKey, ok := k.(string); ok {
				m[strKey] = convertYAML2UnmarshalToJSONMarshallable(v)
			}
			// Skip non-string keys as they cannot be represented in JSON
		}
		return m
	case map[string]any:
		m := map[string]any{}
		for k, v := range x {
			m[k] = convertYAML2UnmarshalToJSONMarshallable(v)
		}
		return m
	case []any:
		m := make([]any, len(x))
		for i, v := range x {
			m[i] = convertYAML2UnmarshalToJSONMarshallable(v)
		}
		return m
	case time.Time:
		// yaml.v2 unmarshals timestamps to time.Time, which gojq cannot handle.
		// Use RFC3339Nano to preserve sub-second precision, matching json.Marshal.
		return x.Format(time.RFC3339Nano)
	}
	return i
}
