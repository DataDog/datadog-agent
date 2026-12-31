// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package privilegedhelper

import (
	"path"
	"slices"
	"strings"
)

const (
	// CommandNamespacePrefix is the required namespace prefix for rshell commands.
	CommandNamespacePrefix = "rshell:"
	// CommandAllowAllWildcard matches every command in the rshell namespace.
	CommandAllowAllWildcard = CommandNamespacePrefix + "*"

	// PathAccessReadOnly marks an allowed path entry as read-only.
	PathAccessReadOnly = ":ro"
	// PathAccessReadWrite marks an allowed path entry as read-write.
	PathAccessReadWrite = ":rw"
	// PathAllowAll is the unsuffixed root sentinel matching all absolute paths.
	PathAllowAll = "/"
)

// FilterRshellCommands returns the commands prefixed with CommandNamespacePrefix,
// excluding the bare prefix ("rshell:") and the allow-all wildcard ("rshell:*").
// Duplicates are removed while preserving input order.
func FilterRshellCommands(commands []string) []string {
	filtered := make([]string, 0, len(commands))
	seen := make(map[string]struct{}, len(commands))
	for _, c := range commands {
		if !isValidRshellCommand(c) {
			continue
		}
		if _, ok := seen[c]; ok {
			continue
		}
		seen[c] = struct{}{}
		filtered = append(filtered, c)
	}
	return filtered
}

func isValidRshellCommand(c string) bool {
	return strings.HasPrefix(c, CommandNamespacePrefix) &&
		c != CommandAllowAllWildcard &&
		c != CommandNamespacePrefix
}

// IntersectAllowedCommands returns the valid rshell-namespaced commands from
// requested that are also permitted by configured. When configured contains
// CommandAllowAllWildcard ("rshell:*"), every valid rshell command from
// requested is returned. Duplicates are removed while preserving requested order.
func IntersectAllowedCommands(requested, configured []string) []string {
	validRequested := FilterRshellCommands(requested)
	if slices.Contains(configured, CommandAllowAllWildcard) {
		return validRequested
	}

	configuredSet := make(map[string]struct{}, len(configured))
	for _, c := range configured {
		if isValidRshellCommand(c) {
			configuredSet[c] = struct{}{}
		}
	}

	filtered := make([]string, 0, len(validRequested))
	for _, c := range validRequested {
		if _, ok := configuredSet[c]; ok {
			filtered = append(filtered, c)
		}
	}
	return filtered
}

// SplitPathAccessSuffix strips at most one terminal ":rw" or ":ro" access
// suffix from pathSpec, matching allowedpaths and Landlock:
// "/x:ro:rw" splits into ("/x:ro", ":rw").
func SplitPathAccessSuffix(pathSpec string) (pathPart string, accessSuffix string) {
	if before, ok := strings.CutSuffix(pathSpec, PathAccessReadWrite); ok {
		return before, PathAccessReadWrite
	}
	if before, ok := strings.CutSuffix(pathSpec, PathAccessReadOnly); ok {
		return before, PathAccessReadOnly
	}
	return pathSpec, ""
}

type pathPolicy struct {
	value     string
	suffix    string
	readWrite bool
}

func parsePathPolicy(value string) pathPolicy {
	pathPart, suffix := SplitPathAccessSuffix(value)
	return pathPolicy{
		value:     path.Clean(pathPart),
		suffix:    suffix,
		readWrite: suffix == PathAccessReadWrite,
	}
}

func containsPath(root, candidate string) bool {
	return root == PathAllowAll || candidate == root || strings.HasPrefix(candidate, root+"/")
}

// CleanPathList applies path.Clean to each element of paths and ensures that
// each path ends with a separator so "/var/log/" is a prefix of
// "/var/log/nginx/" but not of "/var/logger/". Terminal :ro/:rw access
// suffixes are preserved.
func CleanPathList(paths []string) []string {
	cleaned := make([]string, len(paths))
	for i, p := range paths {
		policy := parsePathPolicy(p)
		cleanedPath := policy.value
		if !strings.HasSuffix(cleanedPath, "/") {
			cleanedPath += "/"
		}
		cleaned[i] = cleanedPath + policy.suffix
	}
	return cleaned
}

// IntersectAllowedPathsByAccess keeps narrower paths shared by operatorAllowed
// and backendAllowed, then reduces the result to the broadest non-redundant
// paths. Both slices must be normalized with CleanPathList.
// Paths only match within the same access group, except unsuffixed operator
// root ("/") which admits absolute backend paths with their original suffix.
func IntersectAllowedPathsByAccess(operatorAllowed, backendAllowed []string) []string {
	filtered := make([]string, 0, len(operatorAllowed))
	seen := make(map[string]struct{}, len(operatorAllowed))

	for _, agentPath := range operatorAllowed {
		for _, backendPath := range backendAllowed {
			pathToKeep, ok := narrowerPathWithSameAccess(agentPath, backendPath)
			if !ok {
				continue
			}
			if _, ok := seen[pathToKeep]; ok {
				continue
			}
			filtered = append(filtered, pathToKeep)
			seen[pathToKeep] = struct{}{}
		}
	}
	return ReducePathListToBroadest(filtered)
}

func pathAccessGroup(pathSpec string) string {
	_, accessSuffix := SplitPathAccessSuffix(pathSpec)
	if accessSuffix == PathAccessReadWrite {
		return PathAccessReadWrite
	}
	return PathAccessReadOnly
}

func pathSpecPath(pathSpec string) string {
	pathPart, _ := SplitPathAccessSuffix(pathSpec)
	return pathPart
}

func narrowerPathWithSameAccess(a, b string) (pathToKeep string, ok bool) {
	aPath := pathSpecPath(a)
	bPath := pathSpecPath(b)
	if isUnsuffixedRootPath(a) {
		if isAbsolutePathSpecPath(bPath) {
			return b, true
		}
		return "", false
	}

	if pathAccessGroup(a) != pathAccessGroup(b) {
		return "", false
	}
	switch {
	case aPath == bPath || strings.HasPrefix(aPath, bPath):
		return a, true
	case strings.HasPrefix(bPath, aPath):
		return b, true
	default:
		return "", false
	}
}

func isUnsuffixedRootPath(pathSpec string) bool {
	pathPart, accessSuffix := SplitPathAccessSuffix(pathSpec)
	return pathPart == PathAllowAll && accessSuffix == ""
}

func isAbsolutePathSpecPath(pathPart string) bool {
	return isPOSIXAbsolutePathSpecPath(pathPart) || isWindowsAbsolutePathSpecPath(pathPart)
}

func isPOSIXAbsolutePathSpecPath(pathPart string) bool {
	return strings.HasPrefix(pathPart, "/")
}

func isWindowsAbsolutePathSpecPath(pathPart string) bool {
	// Windows absolute paths are always in the format `C:/` where the drive letter
	// can be any valid uppercase or lowercase letter.
	if len(pathPart) < 3 {
		return false
	}
	driveLetter := pathPart[0]
	return ((driveLetter >= 'A' && driveLetter <= 'Z') || (driveLetter >= 'a' && driveLetter <= 'z')) &&
		pathPart[1] == ':' &&
		pathPart[2] == '/'
}

// ReducePathListToBroadest reduces paths by removing duplicates and keeping the
// broadest path for each common prefix. Read-only and read-write paths are
// reduced independently so write access does not collapse into a broader
// read-only path with the same prefix. When the same path exists in both
// groups, the read-write path is kept because it already permits read access.
//
// All inputs must be normalized with CleanPathList.
func ReducePathListToBroadest(paths []string) []string {
	if len(paths) == 0 {
		return []string{}
	}

	readOnlyPaths, readWritePaths := splitPathListByAccess(paths)
	reducedReadOnly := reducePathSpecsToBroadest(readOnlyPaths)
	reducedReadWrite := reducePathSpecsToBroadest(readWritePaths)

	reduced := dedupeSamePathPreferReadWrite(slices.Concat(reducedReadOnly, reducedReadWrite))

	slices.Sort(reduced)
	return slices.Compact(reduced)
}

// dedupeSamePathPreferReadWrite drops read-only entries when the same path also has read-write access.
func dedupeSamePathPreferReadWrite(paths []string) []string {
	readWritePaths := make(map[string]struct{}, len(paths))
	for _, p := range paths {
		if pathAccessGroup(p) == PathAccessReadWrite {
			readWritePaths[pathSpecPath(p)] = struct{}{}
		}
	}

	deduped := make([]string, 0, len(paths))
	for _, p := range paths {
		if pathAccessGroup(p) == PathAccessReadOnly {
			if _, ok := readWritePaths[pathSpecPath(p)]; ok {
				continue
			}
		}
		deduped = append(deduped, p)
	}
	return deduped
}

func splitPathListByAccess(paths []string) (readOnly []string, readWrite []string) {
	for _, p := range paths {
		_, accessSuffix := SplitPathAccessSuffix(p)
		if accessSuffix == PathAccessReadWrite {
			readWrite = append(readWrite, p)
			continue
		}
		readOnly = append(readOnly, p)
	}
	return readOnly, readWrite
}

func reducePathSpecsToBroadest(paths []string) []string {
	reduced := make([]string, 0, len(paths))
	for _, p := range paths {
		added := false
		for j := range reduced {
			if broadest, ok := broadestPathSpec(p, reduced[j]); ok {
				// The path p has a common prefix with the already present path reduced[j],
				// so we replace the already present path with the broader common prefix.
				reduced[j] = broadest
				added = true
			}
		}

		// The path p has nothing in common with existing reduced paths,
		// so it is a new path to add to the list of reduced paths.
		if !added {
			reduced = append(reduced, p)
		}
	}

	// Remove duplicates.
	slices.Sort(reduced)
	return slices.Compact(reduced)
}

func broadestPathSpec(a, b string) (string, bool) {
	aPath := pathSpecPath(a)
	bPath := pathSpecPath(b)

	switch {
	case aPath == bPath:
		if strings.HasSuffix(a, PathAccessReadOnly) {
			return a, true
		}
		if strings.HasSuffix(b, PathAccessReadOnly) {
			return b, true
		}
		return a, true
	case strings.HasPrefix(aPath, bPath):
		return b, true
	case strings.HasPrefix(bPath, aPath):
		return a, true
	default:
		return "", false
	}
}

func intersectPaths(requested, configured []string) []string {
	result := make([]string, 0, len(requested))
	for _, requestedValue := range requested {
		req := parsePathPolicy(requestedValue)
		if !path.IsAbs(req.value) {
			continue
		}
		for _, configuredValue := range configured {
			cfg := parsePathPolicy(configuredValue)
			if !path.IsAbs(cfg.value) {
				continue
			}
			var narrower string
			switch {
			case containsPath(cfg.value, req.value):
				narrower = req.value
			case containsPath(req.value, cfg.value):
				narrower = cfg.value
			default:
				continue
			}
			if req.readWrite && cfg.readWrite {
				narrower += PathAccessReadWrite
			} else if strings.HasSuffix(narrower, PathAccessReadOnly) || strings.HasSuffix(narrower, PathAccessReadWrite) {
				// Downstream parsers always treat a terminal suffix as an
				// access mode, so a read-only directory literally named
				// "x:rw" must keep an explicit ":ro" or it becomes a
				// read-write grant on "x".
				narrower += PathAccessReadOnly
			}
			narrowerPolicy := parsePathPolicy(narrower)
			existing := -1
			for i, value := range result {
				if parsePathPolicy(value).value == narrowerPolicy.value {
					existing = i
					break
				}
			}
			if existing == -1 {
				result = append(result, narrower)
			} else if narrowerPolicy.readWrite {
				// Each candidate is already the intersection of one signed
				// and one local grant. If any candidate grants read-write,
				// retain it when collapsing duplicate normalized paths.
				// This prevents an earlier read-only duplicate from
				// shadowing the mutually authorized write grant.
				result[existing] = narrower
			}
		}
	}
	return result
}

// normalizeEffectivePaths merges duplicate paths, preferring read-write:
// ["/:ro", "/:rw"] and ["/:rw", "/:ro"] both become ["/:rw"].
// Parent and child paths remain distinct. Landlock rejects
// ["/tmp:rw", "/tmp/readonly:ro"] because its additive grants cannot make a
// child read-only beneath a writable parent.
func normalizeEffectivePaths(values []string) []string {
	if values == nil {
		return nil
	}
	result := make([]string, 0, len(values))
	indexes := make(map[string]int, len(values))
	for _, value := range values {
		policy := parsePathPolicy(value)
		if !path.IsAbs(policy.value) {
			// Preserve invalid paths for fail-closed sandbox validation.
			result = append(result, value)
			continue
		}
		index, exists := indexes[policy.value]
		if !exists {
			indexes[policy.value] = len(result)
			result = append(result, value)
			continue
		}
		if policy.readWrite {
			result[index] = value
		}
	}
	return result
}
