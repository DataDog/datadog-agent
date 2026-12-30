// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package parser

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"unicode"

	"github.com/Masterminds/semver/v3"

	"github.com/DataDog/datadog-agent/pkg/process/metadata"
	javaparser "github.com/DataDog/datadog-agent/pkg/process/metadata/parser/java"
	nodejsparser "github.com/DataDog/datadog-agent/pkg/process/metadata/parser/nodejs"
	"github.com/DataDog/datadog-agent/pkg/process/procutil"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

type serviceExtractorFn func(serviceExtractor *ServiceExtractor, process *procutil.Process, args []string) string

const (
	javaJarFlag         = "-jar"
	javaJarExtension    = ".jar"
	javaModuleFlag      = "--module"
	javaModuleFlagShort = "-m"
	javaSnapshotSuffix  = "-SNAPSHOT"
	javaApachePrefix    = "org.apache."
	dllSuffix           = ".dll"
)

var (
	javaAllowedFlags = []string{javaJarFlag, javaModuleFlag, javaModuleFlagShort}
)

// List of binaries that usually have additional process context of what's running
var binsWithContext = map[string]serviceExtractorFn{
	"python":     parseCommandContextPython,
	"python2.7":  parseCommandContextPython,
	"python3":    parseCommandContextPython,
	"python3.7":  parseCommandContextPython,
	"ruby2.3":    parseCommandContext,
	"ruby":       parseCommandContext,
	"java":       parseCommandContextJava,
	"java.exe":   parseCommandContextJava,
	"sudo":       parseCommandContext,
	"node":       parseCommandContextNodeJs,
	"node.exe":   parseCommandContextNodeJs,
	"dotnet":     parseCommandContextDotnet,
	"dotnet.exe": parseCommandContextDotnet,
}

var _ metadata.Extractor = &ServiceExtractor{}

// ServiceExtractor infers a service tag by extracting it from a process
type ServiceExtractor struct {
	enabled               bool
	useImprovedAlgorithm  bool
	useWindowsServiceName bool
	serviceByPID          map[int32]*serviceMetadata
	scmReader             *scmReader

	mtx sync.RWMutex
}

type serviceMetadata struct {
	// The tag is kept until cmdline changes. A process can change its comm, and an upgrade can move its exe.
	cmdline        []string
	serviceContext string
}

// WindowsServiceInfo represents service data that is parsed from the SCM. On non-Windows platforms these fields should always be empty.
// On Windows, multiple services can be binpacked into a single `svchost.exe`, which is why `ServiceName` and `DisplayName` are slices.
type WindowsServiceInfo struct {
	ServiceName []string
	DisplayName []string
}

// NewServiceExtractor instantiates a new service discovery extractor
func NewServiceExtractor(enabled, useWindowsServiceName, useImprovedAlgorithm bool) *ServiceExtractor {
	return &ServiceExtractor{
		enabled:               enabled,
		useImprovedAlgorithm:  useImprovedAlgorithm,
		useWindowsServiceName: useWindowsServiceName,
		serviceByPID:          make(map[int32]*serviceMetadata),
		scmReader:             newSCMReader(),
	}
}

// Extract the process metadata from the processes
func (d *ServiceExtractor) Extract(processes map[int32]*procutil.Process) {
	if !d.enabled {
		return
	}
	d.mtx.Lock()
	defer d.mtx.Unlock()

	serviceByPID := make(map[int32]*serviceMetadata)

	for _, proc := range processes {
		if meta, seen := d.serviceByPID[proc.Pid]; seen && slices.Equal(proc.Cmdline, meta.cmdline) {
			serviceByPID[proc.Pid] = meta
			continue
		}
		meta := d.extractServiceMetadata(proc)
		if meta != nil {
			if log.ShouldLog(log.TraceLvl) {
				log.Tracef("detected service metadata: %v", meta)
			}
			serviceByPID[proc.Pid] = meta
		}
	}

	d.serviceByPID = serviceByPID
}

// ExtractSingle extracts process metadata from a single process
func (d *ServiceExtractor) ExtractSingle(proc *procutil.Process) {
	if !d.enabled {
		return
	}
	d.mtx.Lock()
	defer d.mtx.Unlock()

	if meta, seen := d.serviceByPID[proc.Pid]; seen && slices.Equal(proc.Cmdline, meta.cmdline) {
		return
	}
	meta := d.extractServiceMetadata(proc)
	if meta != nil {
		if log.ShouldLog(log.TraceLvl) {
			log.Tracef("detected service metadata: %v", meta)
		}
		d.serviceByPID[proc.Pid] = meta
	} else if slices.ContainsFunc(proc.Cmdline, func(arg string) bool { return arg != "" }) {
		// drop the tag of an earlier command line, such as the parent's at a fork. A zombie has an
		// empty command line and keeps its tag for its last connections.
		delete(d.serviceByPID, proc.Pid)
	}
}

// Remove deletes process metadata for the provided PID
func (d *ServiceExtractor) Remove(pid int32) {
	if !d.enabled {
		return
	}
	d.mtx.Lock()
	defer d.mtx.Unlock()

	delete(d.serviceByPID, pid)
}

// GetServiceContext returns the service context for the PID
func (d *ServiceExtractor) GetServiceContext(pid int32) []string {
	if !d.enabled {
		return nil
	}
	d.mtx.RLock()
	defer d.mtx.RUnlock()

	if runtime.GOOS == "windows" && d.useWindowsServiceName {
		tags, err := d.getWindowsServiceTags(pid)
		if err != nil {
			log.Warnf("Failed to get service data from SCM for pid %v:%v", pid, err.Error())
		}

		// Service tag was found from the SCM, return it.
		if len(tags) > 0 {
			if log.ShouldLog(log.TraceLvl) {
				log.Tracef("Found process_context from SCM for pid:%v service tags:%v", pid, tags)
			}
			return tags
		}
	}

	if meta, ok := d.serviceByPID[pid]; ok {
		return []string{meta.serviceContext}
	}
	return nil
}

func (d *ServiceExtractor) extractServiceMetadata(process *procutil.Process) *serviceMetadata {
	cmd := process.Cmdline
	if len(cmd) == 0 || len(cmd[0]) == 0 {
		return nil
	}

	// check if all args are packed into the first argument
	if len(cmd) == 1 {
		cmd = strings.Split(cmd[0], " ")
	}
	meta := &serviceMetadata{cmdline: process.Cmdline}
	envs, exe, args := splitCommand(cmd, process)
	if len(envs) > 0 { // evaluate and skip the envs
		svc, ok := ChooseServiceNameFromEnvs(envs)
		if ok {
			meta.serviceContext = "process_context:" + svc
			return meta
		}
	}

	// Extract executable from commandline args
	exe = trimColonRight(removeFilePath(exe))
	if !isRuneLetterAt(exe, 0) {
		exe = parseExeStartWithSymbol(exe)
	}

	if contextFn, ok := binsWithContext[exe]; ok {
		tag := contextFn(d, process, args)
		if tag != "" {
			meta.serviceContext = "process_context:" + tag
			return meta
		}
	}

	// trim trailing file extensions
	if i := strings.LastIndex(exe, "."); i > 0 {
		exe = exe[:i]
	}

	if exe != "" {
		meta.serviceContext = "process_context:" + exe
		return meta
	}
	return nil
}

// GetWindowsServiceTags returns the process_context associated with a process by scraping the SCM.
// If the service name is not found in the scm, a nil slice is returned.
func (d *ServiceExtractor) getWindowsServiceTags(pid int32) ([]string, error) {
	entry, err := d.scmReader.getServiceInfo(uint64(pid))
	if err != nil {
		return nil, err
	}
	if entry == nil {
		return nil, nil
	}

	serviceTags := make([]string, 0, len(entry.ServiceName))
	for _, serviceName := range entry.ServiceName {
		if serviceName != "" {
			serviceTags = append(serviceTags, "process_context:"+serviceName)
		}
	}
	return serviceTags, nil
}

// splitCommand returns the env var declarations before the command, the text that names the
// process, with its quotes trimmed, and the arguments.
func splitCommand(cmd []string, process *procutil.Process) (envs []string, exe string, args []string) {
	for i, arg := range cmd {
		arg = strings.Trim(arg, "\"")
		exe, args = arg, cmd[i+1:]
		// The executable's own path names the process, whatever its directories hold. What follows a
		// colon in the file name can be a title, and what follows an =, a value.
		if strings.EqualFold(arg, exePath(process)) && !strings.ContainsAny(removeFilePath(arg), ":=") {
			return cmd[:i], exe, args
		}
		// A title is an argument with whitespace, other than a path to the executable, or one whose
		// first word has a colon after its last slash. Its first word alone names the process.
		word := firstWord(strings.TrimSpace(arg))
		if strings.ContainsRune(removeFilePath(word), ':') || (word != arg && !namesExecutable(arg, process)) {
			exe, args = word, nil
		}
		// a path to the executable can hold = in a directory, as in /srv/build=42/bin/server
		if !strings.ContainsRune(exe, '=') || namesExecutable(exe, process) {
			return cmd[:i], exe, args
		}
		// a title of several words that starts with a declaration gives no name
		if len(strings.Fields(arg)) > 1 {
			return cmd[:i+1], "", nil
		}
	}
	return cmd, "", nil
}

// namesExecutable reports whether path reads as one path to the executable: its last element is the
// executable's file name, with or without .exe, or, after a directory, the comm or one word ending
// in .exe. A bare name must match the file name, since a process can copy its title into the comm.
func namesExecutable(path string, process *procutil.Process) bool {
	name := removeFilePath(path)
	first, _, _ := strings.Cut(firstWord(path), "=")
	if strings.ContainsRune(name, '=') || (name != path && removeFilePath(first) == first) {
		return false // as in /srv/pass=hunter2, JAVA_HOME=/opt/java or worker bin/python3
	}
	for i, word := range strings.Fields(path) {
		// another path or a word with a value, as in ./worker --dir=/srv/node /usr/bin/node
		if i > 0 && (os.IsPathSeparator(word[0]) || filepath.IsAbs(word) || strings.ContainsRune(word, '=')) {
			return false
		}
	}
	file := removeFilePath(exePath(process))
	return strings.EqualFold(name, file) || strings.EqualFold(name+".exe", file) ||
		(name != path && (name == process.Comm || (firstWord(name) == name && strings.EqualFold(filepath.Ext(name), ".exe"))))
}

// exePath returns the path of the executable. Linux adds (deleted) to the link of one replaced
// since the process started.
func exePath(process *procutil.Process) string {
	return strings.TrimSuffix(process.Exe, " (deleted)")
}

// firstWord returns s up to its first whitespace.
func firstWord(s string) string {
	if i := strings.IndexFunc(s, unicode.IsSpace); i >= 0 {
		return s[:i]
	}
	return s
}

func removeFilePath(s string) string {
	if s != "" {
		return filepath.Base(s)
	}
	return s
}

// trimColonRight will remove any colon and it's associated value right of the string
func trimColonRight(s string) string {
	if i := strings.Index(s, ":"); i > 0 {
		return s[:i]
	}

	return s
}

func isRuneLetterAt(s string, position int) bool {
	return len(s) > position && unicode.IsLetter(rune(s[position]))
}

// ChooseServiceNameFromEnvs extracts the service name from usual tracer env variables (DD_SERVICE, DD_TAGS).
// A name ends at its first whitespace.
// returns the service name, true if found, otherwise "", false
func ChooseServiceNameFromEnvs(envs []string) (string, bool) {
	for _, env := range envs {
		if rawService, ok := strings.CutPrefix(env, "DD_SERVICE="); ok {
			service := firstWord(rawService)
			return service, len(service) > 0
		}
		if strings.HasPrefix(env, "DD_TAGS=") && strings.Contains(env, "service:") {
			parts := strings.SplitSeq(strings.TrimPrefix(env, "DD_TAGS="), ",")
			for p := range parts {
				if rawService, ok := strings.CutPrefix(p, "service:"); ok {
					service := firstWord(rawService)
					return service, len(service) > 0
				}
			}
		}
	}
	return "", false
}

// parseExeStartWithSymbol deals with exe that starts with special chars like "(", "-" or "["
func parseExeStartWithSymbol(exe string) string {
	if exe == "" {
		return exe
	}
	// drop the first character
	result := exe[1:]
	// if last character is also special character, also drop it
	if result != "" && !isRuneLetterAt(result, len(result)-1) {
		result = result[:len(result)-1]
	}
	return result
}

// In most cases, the best context is the first non-argument / environment variable, if it exists
func parseCommandContext(_ *ServiceExtractor, _ *procutil.Process, args []string) string {
	var prevArgIsFlag bool

	for _, a := range args {
		hasFlagPrefix, isEnvVariable := strings.HasPrefix(a, "-"), strings.ContainsRune(a, '=')
		shouldSkipArg := prevArgIsFlag || hasFlagPrefix || isEnvVariable

		if !shouldSkipArg {
			if c := trimColonRight(removeFilePath(a)); isRuneLetterAt(c, 0) {
				return c
			}
		}

		prevArgIsFlag = hasFlagPrefix
	}

	return ""
}

func parseCommandContextPython(se *ServiceExtractor, _ *procutil.Process, args []string) string {
	var (
		prevArgIsFlag bool
		moduleFlag    bool
	)

	for _, a := range args {
		hasFlagPrefix, isEnvVariable := strings.HasPrefix(a, "-"), strings.ContainsRune(a, '=')

		shouldSkipArg := prevArgIsFlag || hasFlagPrefix || isEnvVariable

		if !shouldSkipArg || moduleFlag {
			if c := trimColonRight(removeFilePath(a)); isRuneLetterAt(c, 0) {
				if se.useImprovedAlgorithm && !moduleFlag {
					return strings.TrimSuffix(c, filepath.Ext(c))
				}
				return c
			}
		}

		if hasFlagPrefix && a == "-m" {
			moduleFlag = true
		}

		prevArgIsFlag = hasFlagPrefix
	}

	return ""
}

func parseCommandContextJava(se *ServiceExtractor, process *procutil.Process, args []string) string {
	prevArgIsFlag := false

	// Look for dd.service
	if index := slices.IndexFunc(args, func(arg string) bool { return strings.HasPrefix(arg, "-Ddd.service=") }); index != -1 {
		return strings.TrimPrefix(args[index], "-Ddd.service=")
	}

	for _, a := range args {
		hasFlagPrefix := strings.HasPrefix(a, "-")
		includesAssignment := strings.ContainsRune(a, '=') ||
			strings.HasPrefix(a, "-X") ||
			strings.HasPrefix(a, "-javaagent:") ||
			strings.HasPrefix(a, "-verbose:")
		shouldSkipArg := prevArgIsFlag || hasFlagPrefix || includesAssignment
		if !shouldSkipArg {
			arg := removeFilePath(a)

			if arg = trimColonRight(arg); isRuneLetterAt(arg, 0) {
				if strings.HasSuffix(arg, javaJarExtension) {
					value, ok := advancedGuessJavaServiceName(se, process, args, a)
					if ok {
						return value
					}
					// return the jar
					jarName := arg[:len(arg)-len(javaJarExtension)]
					if !strings.HasSuffix(jarName, javaSnapshotSuffix) {
						return jarName
					}
					jarName = jarName[:len(jarName)-len(javaSnapshotSuffix)]

					if idx := strings.LastIndex(jarName, "-"); idx != -1 {
						if _, err := semver.NewVersion(jarName[idx+1:]); err == nil {
							return jarName[:idx]
						}
					}
					return jarName
				}

				if strings.HasPrefix(arg, javaApachePrefix) {
					// take the project name after the package 'org.apache.' while stripping off the remaining package
					// and class name
					arg = arg[len(javaApachePrefix):]
					if before, _, ok := strings.Cut(arg, "."); ok {
						return before
					}
				}
				if idx := strings.LastIndex(arg, "."); idx != -1 && idx+1 < len(arg) {
					// take just the class name without the package
					return arg[idx+1:]
				}

				return arg
			}
		}

		prevArgIsFlag = hasFlagPrefix && !includesAssignment && !slices.Contains(javaAllowedFlags, a)
	}

	return "java"
}

// advancedGuessJavaServiceName inspects a jvm process to extract framework specific metadata that could be used as service name
// if found the function will return the service name and true. Otherwise, "",false
func advancedGuessJavaServiceName(se *ServiceExtractor, process *procutil.Process, args []string, jarname string) (string, bool) {
	if !se.useImprovedAlgorithm {
		return "", false
	}
	// try to introspect the jar to get service name from spring application name
	// TODO: pass process envs
	springAppName, err := javaparser.GetSpringBootAppName(process.Cwd, jarname, args)
	if err == nil {
		return springAppName, true
	}
	log.Tracef("Error while trying to extract properties from potential spring boot application: %v", err)

	return "", false
}

func parseCommandContextNodeJs(se *ServiceExtractor, process *procutil.Process, args []string) string {
	if !se.useImprovedAlgorithm {
		return "node"
	}
	skipNext := false
	for _, a := range args {
		if skipNext {
			skipNext = false
			continue
		}
		if strings.HasPrefix(a, "-") {
			if a == "-r" || a == "--require" {
				// next arg can be a js file but not the entry point. skip it
				skipNext = !strings.ContainsRune(a, '=') // in this case the value is already in this arg
				continue
			}
		} else if strings.HasSuffix(strings.ToLower(a), ".js") {
			absFile := abs(filepath.Clean(a), process.Cwd)
			if _, err := os.Stat(absFile); err == nil {
				value, ok := nodejsparser.FindNameFromNearestPackageJSON(absFile)
				if ok {
					return value
				}
				break
			}
		}
	}
	return "node"
}

// abs returns the path itself if already absolute or the absolute path by joining cwd with path
// This is a variant of filepath.Abs since on windows it likely returns false when the drive/volume is missing
// hence, since we accept also paths, we test if the first char is a path separator
func abs(path string, cwd string) string {
	if !(filepath.IsAbs(path) || path[0] == os.PathSeparator) && len(cwd) > 0 {
		return filepath.Join(cwd, path)
	}
	return path
}

// parseCommandContextDotnet extracts metadata from a dotnet launcher command line
func parseCommandContextDotnet(se *ServiceExtractor, _ *procutil.Process, args []string) string {
	if !se.useImprovedAlgorithm {
		return "dotnet"
	}
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			continue
		}
		// when running assembly's dll, the cli must be executed without command
		// https://learn.microsoft.com/en-us/dotnet/core/tools/dotnet-run#description
		if strings.HasSuffix(strings.ToLower(a), dllSuffix) {
			_, file := filepath.Split(a)
			return file[:len(file)-len(dllSuffix)]
		}
		// dotnet cli syntax is something like `dotnet <cmd> <args> <dll> <prog args>`
		// if the first non arg (`-v, --something, ...) is not a dll file, exit early since nothing is matching a dll execute case
		break
	}
	return "dotnet"
}
