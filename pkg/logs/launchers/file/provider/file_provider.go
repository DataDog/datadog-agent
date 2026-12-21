// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package fileprovider provides file source provisioning for log launchers
package fileprovider

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/DataDog/datadog-agent/comp/logs-library/metrics"
	auditor "github.com/DataDog/datadog-agent/comp/logs/auditor/def"
	"github.com/DataDog/datadog-agent/pkg/logs/internal/util/opener"
	"github.com/DataDog/datadog-agent/pkg/logs/sources"
	"github.com/DataDog/datadog-agent/pkg/logs/status"
	tailer "github.com/DataDog/datadog-agent/pkg/logs/tailers/file"
	"github.com/DataDog/datadog-agent/pkg/util/log"

	"github.com/DataDog/datadog-agent/comp/logs/agent/config"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	"github.com/bmatcuk/doublestar/v4"
)

// OpenFilesLimitWarningType is the key of the message generated when too many
// files are tailed
const openFilesLimitWarningType = "open_files_limit_warning"

// rxContainerID is used in the shouldIgnore func to do a best-effort validation
// that the file currently scanned for a source is attached to the proper container.
// If the container ID we parse from the filename isn't matching this regexp, we *will*
// tail the file because we prefer a false-negative than a false-positive (best-effort).
var rxContainerID = regexp.MustCompile("^[a-fA-F0-9]{64}$")

// ContainersLogsDir is the directory in which we should find containers logsfile
// with the container ID in their filename.
// Public to be able to change it while running unit tests.
var ContainersLogsDir = "/var/log/containers"

// WildcardSelectionStrategy is used to specify if wildcard matches should be prioritized
// based on their filename or the modification time of each file
type WildcardSelectionStrategy int

const (
	// WildcardUseFileModTime means that the top 'filesLimit' most recently modified files
	// will be chosen from all wildcard matches
	WildcardUseFileModTime = iota
	// WildcardUseFileName means that wildcard matches will be chosen in a roughly reverse
	// lexicographical order
	WildcardUseFileName
)

// wildcardOrdering controls what ordering is applied to wildcard matches
type wildcardOrdering int

const (
	// wildcardReverseLexicographical is the default option and does a pseudo reverse alpha sort
	wildcardReverseLexicographical wildcardOrdering = iota
	// wildcardModTime sorts based on the most recently modified time for each matching wildcard file
	wildcardModTime
)

// selectionStrategy controls how the `filesLimit` slots we have are filled given a list of sources
type selectionStrategy int

const (
	// greedySelection will consider each source one-by-one, filling as many
	// slots as is possible from that source before proceeding to the next one
	greedySelection selectionStrategy = iota
	// globalSelection will consider files from all sources together and will choose the
	// top `filesLimit` files based on the `wildcardOrder` ordering
	globalSelection
)

// FileProvider implements the logic to retrieve at most filesLimit Files defined in sources
type FileProvider struct {
	filesLimit          int
	wildcardOrder       wildcardOrdering
	selectionMode       selectionStrategy
	shouldLogErrors     bool
	reachedNumFileLimit bool

	// When a scan last built the breakdown of files the limit left out.
	untailedRecordedAt time.Time
}

// untailedRecordInterval is how often a scan over the open files limit builds the
// Agent Health breakdown of the files it left out. Scans run every second, while
// the issue is read every 15 minutes and held for 30 minutes, so once a minute loses
// nothing.
const untailedRecordInterval = time.Minute

// NewFileProvider returns a new Provider
func NewFileProvider(filesLimit int, wildcardSelection WildcardSelectionStrategy) *FileProvider {
	wildcardOrder := wildcardReverseLexicographical
	selectionMode := greedySelection
	if wildcardSelection == WildcardUseFileModTime {
		wildcardOrder = wildcardModTime
		selectionMode = globalSelection
	}

	return &FileProvider{
		filesLimit:          filesLimit,
		wildcardOrder:       wildcardOrder,
		selectionMode:       selectionMode,
		shouldLogErrors:     true,
		reachedNumFileLimit: false,
	}
}

type matchCount struct {
	tracked int
	total   int
}

// wildcardFileCounter tracks how many files a wildcard source matches, and how many of those are actually tailed.
type wildcardFileCounter struct {
	counts map[*sources.LogSource]matchCount
}

func newWildcardFileCounter() wildcardFileCounter {
	return wildcardFileCounter{
		counts: map[*sources.LogSource]matchCount{},
	}
}

func (w *wildcardFileCounter) incrementTracked(src *sources.LogSource) {
	matchCnt := w.counts[src]
	matchCnt.tracked++
	w.counts[src] = matchCnt
}

func (w *wildcardFileCounter) setTotal(src *sources.LogSource, total int) {
	matchCnt := w.counts[src]
	matchCnt.total = total
	w.counts[src] = matchCnt
}

// untailedFileCounter tracks, per source, the files the open files limit left
// without a tailer during one scan. It allocates nothing until the limit is hit, so
// scans under the limit cost one nil check per file. A nil counter counts nothing:
// scans between two recordings skip the work.
type untailedFileCounter struct {
	// pastLimit is set once the scan reaches a file past the limit, counted or not.
	pastLimit bool
	untailed  map[*sources.LogSource]int
	order     []*sources.LogSource
	// keys counts each file once: a file several sources match is listed once per
	// source, but it is one file left without a tailer, kept under the first source.
	keys map[string]struct{}
}

func (u *untailedFileCounter) add(src *sources.LogSource, scanKey string) {
	if u == nil {
		return
	}
	if u.untailed == nil {
		u.untailed = map[*sources.LogSource]int{}
		u.keys = map[string]struct{}{}
	}
	if _, counted := u.keys[scanKey]; counted {
		return
	}
	u.keys[scanKey] = struct{}{}
	if _, ok := u.untailed[src]; !ok {
		u.order = append(u.order, src)
	}
	u.untailed[src]++
}

// recordUntailed records the breakdown u built, and starts the next minute without
// one whenever the scan reached a file past the limit, even if every such file was
// ignored: otherwise the ignore filter would run on every scan.
func (p *FileProvider) recordUntailed(u *untailedFileCounter, tailed int, filesToTail []*tailer.File) {
	if u == nil || !u.pastLimit {
		return
	}
	u.record(p.filesLimit, tailed, filesToTail)
	p.untailedRecordedAt = time.Now()
}

// record hands the scan to the Agent Health tracker, only when the limit left files
// out. tailed counts distinct files; a source's matched count is its untailed
// files plus its tailed ones.
func (u *untailedFileCounter) record(limit, tailed int, filesToTail []*tailer.File) {
	if u == nil || len(u.untailed) == 0 {
		return
	}
	tailedBySource := make(map[*sources.LogSource]int, len(u.untailed))
	for _, file := range filesToTail {
		src := file.Source.UnderlyingSource()
		if _, affected := u.untailed[src]; affected {
			tailedBySource[src]++
		}
	}
	untailed := make([]metrics.UntailedFilesSource, 0, len(u.order))
	for _, src := range u.order {
		source, service := tailer.ReportingIdentity(src.Config)
		untailed = append(untailed, metrics.UntailedFilesSource{
			Source:   source,
			Service:  service,
			Path:     src.Config.Path,
			Matched:  u.untailed[src] + tailedBySource[src],
			Untailed: u.untailed[src],
		})
	}
	metrics.RecordUntailedFiles(limit, tailed, untailed)
}

// addFilesToTailList adds inputFiles to filesToTail until the limit is reached. The limit applies to
// the distinct files, recorded by scan key in scanKeys: a file matched by several sources only gets
// one tailer, so every source matching it is listed and the launcher picks the one to apply.
func (p *FileProvider) addFilesToTailList(validatePodContainerID bool, symlinkResolver *ContainerLogSymlinkResolver, inputFiles, filesToTail []*tailer.File, scanKeys map[string]struct{}, w *wildcardFileCounter, u *untailedFileCounter, registry auditor.Registry) []*tailer.File {
	// Add each file one by one up to the limit
	for _, file := range inputFiles {
		// Unlike other tailers, there is a hard cap on the number of file tailers that can be concurrently active.
		// This means that we can't rely on the tailers themselves to keep the registry entries alive, and we need to
		// manually keep each valid file alive here.
		registry.KeepAlive(file.Identifier())

		_, listed := scanKeys[file.GetScanKey()]
		if listed || len(scanKeys) < p.filesLimit {
			if ShouldIgnore(validatePodContainerID, file, symlinkResolver) {
				continue
			}
			scanKeys[file.GetScanKey()] = struct{}{}
			filesToTail = append(filesToTail, file)
			src := file.Source.UnderlyingSource()
			if config.ContainsWildcard(src.Config.Path) {
				w.incrementTracked(src)
			}
		} else if u != nil {
			// u is nil on the scans that skip the breakdown, which then skip the
			// filter too.
			u.pastLimit = true
			// Same filter as a tailed file, so another container's log file never
			// counts as left out.
			if !ShouldIgnore(validatePodContainerID, file, symlinkResolver) {
				u.add(file.Source.UnderlyingSource(), file.GetScanKey())
			}
		}
	}

	if len(scanKeys) >= p.filesLimit {
		status.AddGlobalWarning(
			openFilesLimitWarningType,
			fmt.Sprintf(
				"The limit on the maximum number of files in use (%d) has been reached. If you aren't tailing the files you want to be tailing, increase this limit ("+
					"logs_config.open_files_limit in datadog.yaml), decrease the number of files you are tailing, or alter the logs_config.file_wildcard_selection_mode setting to by_modification_time.",
				p.filesLimit,
			),
		)
	} else {
		status.RemoveGlobalWarning(openFilesLimitWarningType)
	}
	return filesToTail
}

// FilesToTail returns all the Files matching paths in sources,
// it cannot return more than filesLimit distinct Files, each one listed once per source matching it.
// Files are collected according to the fileProvider's wildcardOrder and selectionMode
func (p *FileProvider) FilesToTail(ctx context.Context, validatePodContainerID bool, inputSources []*sources.LogSource, registry auditor.Registry) []*tailer.File {
	var filesToTail []*tailer.File
	shouldLogErrors := p.shouldLogErrors
	p.shouldLogErrors = false // Let's log errors on first run only
	scanKeys := make(map[string]struct{})
	wildcardFileCounter := newWildcardFileCounter()
	var untailedCounter *untailedFileCounter
	if time.Since(p.untailedRecordedAt) >= untailedRecordInterval {
		untailedCounter = &untailedFileCounter{}
	}
	// Build the /var/log/containers symlink map at most once for the whole scan
	// rather than once per file. The map is resolved lazily, so no directory
	// scan happens unless a container source file is actually evaluated.
	symlinkResolver := NewContainerLogSymlinkResolver()

	if p.selectionMode == globalSelection {
		wildcardSources := make([]*sources.LogSource, 0, len(inputSources))

		// First pass - collect all wildcard sources and add files for non-wildcard sources
		for _, inputSource := range inputSources {
			select {
			case <-ctx.Done():
				log.Debugf("FileProvider context cancelled, not collecting files.")
				return nil
			default:
				source := inputSource
				isWildcardSource := config.ContainsWildcard(source.Config.Path)
				if isWildcardSource {
					wildcardSources = append(wildcardSources, source)
					continue
				}
				files, err := p.CollectFiles(source)
				if err != nil {
					source.Status().Error(err)
					if shouldLogErrors {
						log.Warnf("Could not collect files: %v", err)
					}
					continue
				}
				filesToTail = p.addFilesToTailList(validatePodContainerID, symlinkResolver, files, filesToTail, scanKeys, &wildcardFileCounter, untailedCounter, registry)
			}
		}

		// Second pass, resolve all wildcards and add them to one big list
		wildcardFiles := make([]*tailer.File, 0, p.filesLimit)
		for _, source := range wildcardSources {
			select {
			case <-ctx.Done():
				log.Debugf("FileProvider context cancelled, not collecting files.")
				return nil
			default:
				files, err := p.filesMatchingSource(source)
				wildcardFileCounter.setTotal(source, len(files))
				if err != nil {
					// Same treatment as the non-wildcard branches above: without this the files of a
					// wildcard source that stops matching are dropped without a trace, in the log and
					// on the status page alike.
					source.Status().Error(err)
					if shouldLogErrors {
						log.Warnf("Could not collect files: %v", err)
					}
					continue
				}
				wildcardFiles = append(wildcardFiles, files...)
			}
		}

		p.applyOrdering(wildcardFiles)
		filesToTail = p.addFilesToTailList(validatePodContainerID, symlinkResolver, wildcardFiles, filesToTail, scanKeys, &wildcardFileCounter, untailedCounter, registry)
	} else if p.selectionMode == greedySelection {
		// Consume all sources one-by-one, fitting as many as possible into 'filesToTail'
		for _, source := range inputSources {
			select {
			case <-ctx.Done():
				log.Debugf("FileProvider context cancelled, not collecting files.")
				return nil
			default:
				isWildcardSource := config.ContainsWildcard(source.Config.Path)
				files, err := p.CollectFiles(source)
				if isWildcardSource {
					wildcardFileCounter.setTotal(source, len(files))
				}
				if err != nil {
					source.Status().Error(err)
					if shouldLogErrors {
						log.Warnf("Could not collect files: %v", err)
					}
					continue
				}
				filesToTail = p.addFilesToTailList(validatePodContainerID, symlinkResolver, files, filesToTail, scanKeys, &wildcardFileCounter, untailedCounter, registry)
			}
		}
	} else {
		log.Errorf("Invalid file selection mode '%v', no files selected.", p.selectionMode)
	}

	// Record what ratio of files each wildcard source tracked
	for source, matchCnt := range wildcardFileCounter.counts {
		source.Messages.AddMessage(source.Config.Path, fmt.Sprintf("%d files tailed out of %d files matching", matchCnt.tracked, matchCnt.total))
	}

	p.recordUntailed(untailedCounter, len(scanKeys), filesToTail)

	if !p.reachedNumFileLimit && len(scanKeys) == p.filesLimit {
		log.Warn("Reached the limit on the maximum number of files in use: ", p.filesLimit)
		p.reachedNumFileLimit = true
	} else if len(scanKeys) < p.filesLimit {
		p.reachedNumFileLimit = false
	}

	return filesToTail
}

// CollectFiles takes a 'LogSource' and produces a list of tailers matching this source
// with ordering defined by 'wildcardOrder'
func (p *FileProvider) CollectFiles(source *sources.LogSource) ([]*tailer.File, error) {
	path := source.Config.Path
	fi, err := opener.StatLogFile(path)
	switch {
	case err == nil:
		if fi.IsDir() {
			return nil, fmt.Errorf("path %s is a directory, not a file; specify a file path or a glob (e.g. %s) to tail files inside it", path, filepath.Join(path, "*"))
		}
		return []*tailer.File{
			tailer.NewFile(path, source, false),
		}, nil
	case config.ContainsWildcard(path):
		files, err := p.filesMatchingSource(source)
		if err != nil {
			return nil, err
		}
		p.applyOrdering(files)

		return files, err
	default:
		return nil, fmt.Errorf("cannot read file %s: %s", path, err)
	}
}

// filesMatchingSource returns all the files matching the source path pattern.
func (p *FileProvider) filesMatchingSource(source *sources.LogSource) ([]*tailer.File, error) {
	pattern := source.Config.Path
	recursiveGlobEnabled := pkgconfigsetup.Datadog().GetBool("logs_config.enable_recursive_glob")

	var paths []string
	var err error
	if recursiveGlobEnabled && strings.Contains(pattern, "**") {
		paths, err = doublestar.FilepathGlob(pattern)
	} else {
		paths, err = filepath.Glob(pattern)
	}
	if err != nil {
		return nil, fmt.Errorf("malformed pattern, could not find any file: %s", pattern)
	}
	// Filter out directories that the glob matched. Opening a directory as a file
	// produces misleading errors (e.g. "Access is denied" on Windows). Mixing
	// files and subdirectories in the same parent is normal, so this is silent
	// at the info level; trace level is available for debugging.
	filteredPaths := paths[:0]
	for _, path := range paths {
		fi, statErr := opener.StatLogFile(path)
		if statErr != nil {
			// can't stat; let downstream logic surface a clear error
			filteredPaths = append(filteredPaths, path)
			continue
		}
		if fi.IsDir() {
			log.Tracef("Skipping directory %q matched by pattern %q", path, pattern)
			continue
		}
		filteredPaths = append(filteredPaths, path)
	}
	paths = filteredPaths
	if len(paths) == 0 {
		// no file was found, its parent directories might have wrong permissions or it just does not exist
		return nil, fmt.Errorf("could not find any file matching pattern %s, check that all its subdirectories are executable", pattern)
	}

	excludedPaths := make(map[string]int)
	for _, excludePattern := range source.Config.ExcludePaths {
		var excludedGlob []string
		var err error
		if recursiveGlobEnabled && strings.Contains(excludePattern, "**") {
			excludedGlob, err = doublestar.FilepathGlob(excludePattern)
		} else {
			excludedGlob, err = filepath.Glob(excludePattern)
		}
		if err != nil {
			return nil, fmt.Errorf("malformed exclusion pattern: %s, %s", excludePattern, err)
		}
		for _, excludedPath := range excludedGlob {
			log.Debugf("Adding excluded path: %s", excludedPath)
			excludedPaths[excludedPath]++
			if excludedPaths[excludedPath] > 1 {
				log.Debugf("Overlapping excluded path: %s", excludedPath)
			}
		}
	}

	files := make([]*tailer.File, 0, len(paths))
	for _, path := range paths {
		if excludedPaths[path] == 0 {
			files = append(files, tailer.NewFile(path, source, true))
		}
	}

	return files, nil
}

func applyModTimeOrdering(files []*tailer.File) {
	statResults := make(map[*tailer.File]time.Time, len(files))
	for _, file := range files {
		statRes, err := os.Stat(file.Path)
		if err != nil {
			// File has moved, de-prioritize this file to avoid selecting it
			// If it is selected anyway, Launcher#startNewTailer will fail and log a warning
			statResults[file] = time.Date(1900, time.January, 1, 0, 0, 0, 0, time.UTC)
		} else {
			statResults[file] = statRes.ModTime()
		}
	}
	// sort paths descending by mtime
	sort.SliceStable(files, func(i, j int) bool {
		return statResults[files[i]].After(statResults[files[j]])
	})
}

func applyReverseLexicographicalOrdering(files []*tailer.File) {
	// FIXME - this codepath assumes that the 'paths' will arrive in lexicographical order
	// This is true in the current go implementation, but it is unsafe to assume
	// https://cs.opensource.google/go/go/+/refs/tags/go1.19:src/path/filepath/match.go;l=330;drc=e4b624eae5fa3c51b8ca808da29442d3e3aaef04
	// https://github.com/golang/go/issues/17153
	//
	// Files are sorted because of a heuristic on the filename: often the filename and/or the folder name
	// contains information in the file datetime. Most of the time we want the most recent files.
	// Here, we reverse paths to have stable sort keep reverse lexicographical order w.r.t dir names. Example:
	// [/tmp/1/2017.log, /tmp/1/2018.log, /tmp/2/2018.log] becomes [/tmp/2/2018.log, /tmp/1/2018.log, /tmp/1/2017.log]
	// then kept as is by the sort below.

	// https://github.com/golang/go/wiki/SliceTricks#reversing
	for i := len(files)/2 - 1; i >= 0; i-- {
		opp := len(files) - 1 - i
		files[i], files[opp] = files[opp], files[i]
	}
	// sort paths by descending filenames
	sort.SliceStable(files, func(i, j int) bool {
		return filepath.Base(files[i].Path) > filepath.Base(files[j].Path)
	})
}

// applyOrdering sorts the 'files' slice in-place by the currently configured 'wildcardOrder'
func (p *FileProvider) applyOrdering(files []*tailer.File) {
	if p.wildcardOrder == wildcardModTime {
		applyModTimeOrdering(files)
	} else if p.wildcardOrder == wildcardReverseLexicographical {
		applyReverseLexicographicalOrdering(files)
	}
}

// ContainerLogSymlinkResolver lazily builds and caches the mapping between the
// symlinks found in ContainersLogsDir and the /var/log/pods files they point to.
//
// ContainersLogsDir is scanned at most once over the lifetime of a resolver, so a
// single resolver should be created per scan and shared across every file evaluated
// in that scan. This avoids re-walking the directory (which can hold one symlink per
// running container) for each candidate file.
type ContainerLogSymlinkResolver struct {
	once  sync.Once
	links map[string]string
	err   error
}

// NewContainerLogSymlinkResolver returns a resolver that scans ContainersLogsDir
// lazily on first use.
func NewContainerLogSymlinkResolver() *ContainerLogSymlinkResolver {
	return &ContainerLogSymlinkResolver{}
}

// containerLogFor returns the symlink in ContainersLogsDir whose target is podLogPath.
// The second return value reports whether the directory scan succeeded; when false the
// caller should not attempt to validate the container ID (matching the previous
// behavior of bailing out when the directory could not be walked).
func (r *ContainerLogSymlinkResolver) containerLogFor(podLogPath string) (string, bool) {
	r.once.Do(func() {
		r.links, r.err = buildContainerLogSymlinkMap()
	})
	if r.err != nil {
		return "", false
	}
	return r.links[podLogPath], true
}

// buildContainerLogSymlinkMap walks ContainersLogsDir once and returns a map from each
// symlink target (a /var/log/pods file path) to the symlink path itself. The traversal
// intentionally mirrors the original per-file implementation (a recursive filepath.WalkDir
// following only symlinks) so the resulting map is identical; the only change is that it
// is now built a single time per scan instead of once for every candidate file.
func buildContainerLogSymlinkMap() (map[string]string, error) {
	infos := make(map[string]string)
	err := filepath.WalkDir(ContainersLogsDir, func(containerLogFilename string, d os.DirEntry, err error) error {
		// we only wants to follow symlinks
		if d == nil || d.Type()&os.ModeSymlink != os.ModeSymlink || d.IsDir() {
			// not a symlink, we are not interested in this file
			return nil
		}

		// resolve the symlink
		podLogFilename, err2 := os.Readlink(containerLogFilename)
		if err2 != nil {
			log.Debug("Error while resolving symlink of", containerLogFilename, ":", err)
			return nil
		}

		infos[podLogFilename] = containerLogFilename
		return nil
	})

	// this is not an error if we are not currently looking for container logs files,
	// so not problem and just return false.
	// Still, we write a debug message to be able to troubleshoot that
	// in cases we're legitimately looking for containers logs.
	if err != nil {
		log.Debug("Can't look for symlinks in /var/log/containers:", err)
		return nil, err
	}
	return infos, nil
}

// ShouldIgnore resolves symlinks in /var/log/containers in order to use that redirection
// to validate that we will be reading a file for the correct container.
//
// We have to make sure that the file we just detected is tagged with the correct
// container ID if the source is a container source and `logs_config.validate_pod_container_id`
// is enabled`. The way k8s is storing files in /var/log/pods doesn't let us do that properly
// (the filename doesn't contain the container ID). However, the symlinks present in
// /var/log/containers are pointing to /var/log/pods files does, meaning that we can use them
// to validate that the file we have found is concerning us. That's what the function
// shouldIgnore is trying to do when the directory exists and is readable.
//
// symlinkResolver caches the ContainersLogsDir scan so it can be reused across all
// files evaluated in a single scan; pass a resolver from NewContainerLogSymlinkResolver.
// A nil resolver is allowed and results in a one-off scan. Aside from that caching, the
// validation logic below is intentionally identical to the original implementation.
// See these links for more info:
//   - https://github.com/kubernetes/kubernetes/issues/58638
//   - https://github.com/fabric8io/fluent-plugin-kubernetes_metadata_filter/issues/105
func ShouldIgnore(validatePodContainerID bool, file *tailer.File, symlinkResolver *ContainerLogSymlinkResolver) bool {
	// this method needs a source config to detect whether we should ignore that file or not
	if file == nil || file.Source == nil || file.Source.Config() == nil {
		return false
	}

	if !validatePodContainerID {
		return false
	}

	if file.Source.GetSourceType() != sources.KubernetesSourceType && file.Source.GetSourceType() != sources.DockerSourceType {
		return false
	}

	if symlinkResolver == nil {
		symlinkResolver = NewContainerLogSymlinkResolver()
	}

	// The (cached) scan of ContainersLogsDir gives us the symlink pointing at the file
	// we're about to tail. A failed scan is not treated as an error: we simply don't
	// ignore the file, exactly as before.
	containerLogFilename, ok := symlinkResolver.containerLogFor(file.Path)
	if !ok {
		return false
	}

	// container id extracted from the file found in /var/log/containers
	base := filepath.Base(containerLogFilename) // only the file
	ext := filepath.Ext(base)                   // file extension
	parts := strings.Split(base, "-")           // get only the container ID part from the file
	var containerIDFromFilename string
	if len(parts) > 1 {
		containerIDFromFilename = strings.TrimSuffix(parts[len(parts)-1], ext)
	}

	// basic validation of the ID that has been parsed, if it doesn't look like
	// an ID we don't want to compare another ID to it
	if containerIDFromFilename == "" || !rxContainerID.Match([]byte(containerIDFromFilename)) {
		return false
	}

	if file.Source.Config().Identifier != "" && containerIDFromFilename != "" {
		if strings.TrimSpace(strings.ToLower(containerIDFromFilename)) != strings.TrimSpace(strings.ToLower(file.Source.Config().Identifier)) {
			log.Debugf("We were about to tail a file attached to the wrong container (%s != %s), probably due to short-lived containers.",
				containerIDFromFilename, file.Source.Config().Identifier)
			// ignore this file, it is not concerning the container stored in file.Source
			return true
		}
	}

	return false
}
