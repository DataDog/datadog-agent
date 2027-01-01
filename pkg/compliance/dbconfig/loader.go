// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package dbconfig is a compliance submodule that is able to parse and export
// databases applications configurations.
package dbconfig

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/DataDog/datadog-agent/pkg/compliance/types"
	"github.com/DataDog/datadog-agent/pkg/compliance/utils"
	"github.com/DataDog/datadog-agent/pkg/util/log"

	"github.com/shirou/gopsutil/v4/process"
	yaml "go.yaml.in/yaml/v3"
)

const (
	maxFileSize = 1 * 1024 * 1024

	// maxYAMLKeys bounds the keys of a YAML mapping. The default cassandra.yaml
	// of Cassandra 5.0 has 99.
	maxYAMLKeys = 1000

	// maxYAMLComments bounds the number signs of a YAML document, which start its
	// comments. The default cassandra.yaml of Cassandra 5.0 has 2373.
	maxYAMLComments = 10_000

	// maxYAMLAliases bounds the aliases of a YAML document. The decoder compares
	// the keys of a mapping again for each alias that names it.
	maxYAMLAliases = 10

	// maxFiles bounds the files and directories that a PostgreSQL configuration
	// reads, and the paths that match an element of a pattern.
	maxFiles = 256

	cassandraLogbackPath = "/etc/cassandra/logback.xml"
	cassandraConfigGlob  = "/etc/cassandra/cassandra.y?ml"

	mongoDBConfigPath = "/etc/mongod.conf"
)

// GetProcResourceType returns the type of database resource associated with
// the given process.
func GetProcResourceType(proc *process.Process) (types.ResourceType, bool) {
	name, _ := proc.Name()
	switch name {
	case "postgres", "postmaster":
		return types.ResourceTypeDbPostgresql, true
	case "mongod":
		return types.ResourceTypeDbMongodb, true
	case "java":
		cmdline, _ := proc.CmdlineSlice()
		if len(cmdline) > 0 && cmdline[len(cmdline)-1] == "org.apache.cassandra.service.CassandraDaemon" {
			return types.ResourceTypeDbCassandra, true
		}
	}
	return "", false
}

// LoadConfiguration loads and returns an optional DBResource associated with the
// given process PID. An empty rootPath is the root of the Agent itself.
func LoadConfiguration(ctx context.Context, rootPath string, proc *process.Process) (types.ResourceType, *DBConfig, bool) {
	resourceType, ok := GetProcResourceType(proc)
	if !ok {
		return "", nil, false
	}
	rootPath = cmp.Or(rootPath, "/")
	var conf *DBConfig
	switch resourceType {
	case types.ResourceTypeDbPostgresql:
		conf, ok = LoadPostgreSQLConfig(ctx, rootPath, proc)
	case types.ResourceTypeDbMongodb:
		conf, ok = LoadMongoDBConfig(ctx, rootPath, proc)
	case types.ResourceTypeDbCassandra:
		conf, ok = LoadCassandraConfig(ctx, rootPath, proc)
	default:
		ok = false
	}
	if !ok || conf == nil {
		return "", nil, false
	}
	return resourceType, conf, true
}

// LoadDBResourceFromPID loads and returns an optional DBResource associated
// with the given process PID.
func LoadDBResourceFromPID(ctx context.Context, pid int32) (*DBResource, bool) {
	proc, err := process.NewProcessWithContext(ctx, pid)
	if err != nil {
		return nil, false
	}

	resourceType, ok := GetProcResourceType(proc)
	if !ok {
		return nil, false
	}
	if !checkProcExe(proc) {
		return nil, false
	}

	containerID, _ := utils.GetProcessContainerID(pid)
	hostroot, ok := utils.GetProcessRootPath(pid)
	if !ok || !filepath.IsAbs(hostroot) {
		return nil, false
	}

	var conf *DBConfig
	switch resourceType {
	case types.ResourceTypeDbPostgresql:
		conf, ok = LoadPostgreSQLConfig(ctx, hostroot, proc)
	case types.ResourceTypeDbMongodb:
		conf, ok = LoadMongoDBConfig(ctx, hostroot, proc)
	case types.ResourceTypeDbCassandra:
		conf, ok = LoadCassandraConfig(ctx, hostroot, proc)
	default:
		ok = false
	}
	if !ok || conf == nil {
		return nil, false
	}
	return &DBResource{
		Type:        resourceType,
		ContainerID: string(containerID),
		Config:      *conf,
	}, true
}

// checkProcExe reports whether a process has the name of its program. postmaster
// is a link to postgres.
func checkProcExe(proc *process.Process) bool {
	name, _ := proc.Name()
	path, _ := proc.Exe()
	exe := filepath.Base(path)
	return name == exe || name == "postmaster" && exe == "postgres"
}

// LoadMongoDBConfig loads and extracts the MongoDB configuration data found
// on the system.
func LoadMongoDBConfig(ctx context.Context, hostroot string, proc *process.Process) (*DBConfig, bool) {
	configLocalPath := mongoDBConfigPath
	result := newDBConfig(ctx, proc)
	cmdline, _ := proc.CmdlineSlice()
	for i, arg := range cmdline {
		if arg == "--config" && i+1 < len(cmdline) {
			configLocalPath = filepath.Clean(cmdline[i+1])
			break
		}
	}
	result.ProcessFlags = make(map[string]string)
	foreachFlags(cmdline, func(k, v string) {
		if strings.HasPrefix(k, "--") {
			if _, redacted := mongoDBRedactedFlags[k]; redacted || strings.Contains(strings.ToLower(k), "password") {
				result.ProcessFlags[k] = "<redacted>"
			} else {
				result.ProcessFlags[k] = v
			}
		}
	})

	root, err := os.OpenRoot(hostroot)
	if err != nil {
		return nil, false
	}
	defer root.Close()

	configRaw, fi, err := utils.ReadProcessFileLimit(proc, root, configLocalPath, maxFileSize)
	if err != nil {
		return nil, false
	}
	var configData mongoDBConfig
	if err := unmarshalYAML(configRaw, &configData); err != nil {
		log.Warnf("cannot decode the MongoDB configuration %.200q: %v", configLocalPath, err)
		return nil, false
	}
	setConfigFileMetadata(&result, fi, configLocalPath, &configData)
	return &result, true
}

// LoadCassandraConfig loads and extracts the Cassandra configuration data
// found on the system.
func LoadCassandraConfig(ctx context.Context, hostroot string, proc *process.Process) (*DBConfig, bool) {
	result := newDBConfig(ctx, proc)
	var configData *cassandraDBConfig
	root, err := os.OpenRoot(hostroot)
	if err != nil {
		return nil, false
	}
	defer root.Close()
	for _, configPath := range rootGlob(ctx, root, cassandraConfigGlob) {
		if ctx.Err() != nil {
			return nil, false
		}
		configRaw, fi, err := utils.ReadProcessFileLimit(proc, root, configPath, maxFileSize)
		if err != nil {
			continue
		}
		var data *cassandraDBConfig
		if err := unmarshalYAML(configRaw, &data); err != nil {
			log.Warnf("cannot decode the Cassandra configuration %q: %v", configPath, err)
			continue
		}
		configData = data
		setConfigFileMetadata(&result, fi, configPath, configData)
		break
	}
	if configData == nil {
		return nil, false
	}
	logbackRaw, _, err := utils.ReadProcessFileLimit(proc, root, cassandraLogbackPath, maxFileSize)
	if err == nil {
		configData.LogbackFilePath = cassandraLogbackPath
		var logbackConfig cassandraLogback
		if err := xml.Unmarshal(logbackRaw, &logbackConfig); err == nil {
			configData.Logback = &logbackConfig
		}
	}
	return &result, true
}

// unmarshalYAML decodes the YAML document data into v. It refuses a document
// with more than maxYAMLComments number signs or maxYAMLAliases aliases, or with
// %TAG in it, and a mapping of more than maxYAMLKeys keys or with a duplicate key.
// The error is for the log, so it leaves out the text of the document, which can
// hold a password.
func unmarshalYAML(data []byte, v any) error {
	if bytes.Count(data, []byte("#")) > maxYAMLComments {
		return fmt.Errorf("more than %d number signs", maxYAMLComments)
	}
	if bytes.Contains(bytes.ReplaceAll(data, []byte{0}, nil), []byte("%TAG")) { // UTF-16 included
		return errors.New("%TAG in the document")
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		// Of the errors of the parser, this one alone quotes the document.
		if strings.Contains(err.Error(), "unknown anchor") {
			return errors.New("unknown anchor")
		}
		return err
	}
	aliases := 0
	if err := checkNode(&doc, &aliases); err != nil {
		return err
	}
	err := doc.Decode(v)
	if typeErr, ok := errors.AsType[*yaml.TypeError](err); ok {
		line, _, _ := strings.Cut(typeErr.Errors[0], ":")
		return errors.New(line + ": value of the wrong type")
	}
	if err != nil {
		return errors.New("malformed value")
	}
	return nil
}

// checkNode checks the keys of the mappings below n, up to the first duplicate,
// and counts the aliases.
func checkNode(n *yaml.Node, aliases *int) error {
	if n.Kind == yaml.AliasNode {
		if *aliases++; *aliases > maxYAMLAliases {
			return fmt.Errorf("line %d: more than %d aliases", n.Line, maxYAMLAliases)
		}
	}
	if n.Kind == yaml.MappingNode {
		if keys := len(n.Content) / 2; keys > maxYAMLKeys {
			return fmt.Errorf("line %d: mapping of %d keys", n.Line, keys)
		}
		type id struct {
			kind  yaml.Kind
			value string
		}
		seen := make(map[id]bool)
		for i := 0; i < len(n.Content); i += 2 {
			key := n.Content[i]
			if seen[id{key.Kind, key.Value}] {
				return fmt.Errorf("line %d: duplicate key", key.Line)
			}
			seen[id{key.Kind, key.Value}] = true
		}
	}
	for _, child := range n.Content {
		if err := checkNode(child, aliases); err != nil {
			return err
		}
	}
	return nil
}

// LoadPostgreSQLConfig loads and extracts the PostgreSQL configuration data found on the system.
func LoadPostgreSQLConfig(ctx context.Context, hostroot string, proc *process.Process) (*DBConfig, bool) {
	result := newDBConfig(ctx, proc)

	// The server reads the file that its last -c config_file= or --config_file=
	// gives, or else postgresql.conf in the data directory of -D. A short option
	// can be in one argument with its value.
	var configFile, dataFile string
	cmdline, _ := proc.CmdlineSlice()
	for i, arg := range cmdline {
		name, value, _ := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(arg, "-c"), "--"), "=")
		dir, isDir := strings.CutPrefix(arg, "-D")
		switch {
		case isDir && dir != "":
			dataFile = filepath.Join(dir, "postgresql.conf")
		case isDir && i+1 < len(cmdline):
			dataFile = filepath.Join(cmdline[i+1], "postgresql.conf")
		case arg == "--config-file" && i+1 < len(cmdline):
			configFile = filepath.Clean(cmdline[i+1])
		case value != "" && (name == "config_file" || name == "config-file"):
			configFile = filepath.Clean(value)
		}
	}

	root, err := os.OpenRoot(hostroot)
	if err != nil {
		return nil, false
	}
	defer root.Close()

	configData := make(map[string]string)
	parseCmdline := func(configData map[string]string) {
		foreachFlags(cmdline, func(k, v string) {
			if name, ok := strings.CutPrefix(k, "--"); ok {
				if _, ok := postgresKnownConfigKeys[name]; ok {
					configData[name] = v
				}
			}
		})
	}

	configPath, ok := locatePGConfigFile(ctx, root, proc, cmp.Or(configFile, dataFile))
	if ctx.Err() != nil {
		return nil, false
	}
	if !ok {
		// postgres can be setup without a configuration file.
		parseCmdline(configData)
		result.ConfigData = configData
		return &result, true
	}
	files := 0
	fi, ok := parsePGConfig(ctx, proc, root, configPath, configData, &files, 0)
	if !ok || ctx.Err() != nil {
		return nil, false
	}
	if files == maxFiles {
		log.Warnf("the PostgreSQL configuration %.200q reaches the limit of %d files", configPath, maxFiles)
	}
	parseCmdline(configData)
	setConfigFileMetadata(&result, fi, configPath, configData)
	return &result, true
}

func newDBConfig(ctx context.Context, proc *process.Process) DBConfig {
	user, _ := proc.UsernameWithContext(ctx)
	name, _ := proc.NameWithContext(ctx)
	if user == "" {
		if uids, _ := proc.UidsWithContext(ctx); len(uids) > 0 {
			user = fmt.Sprintf("uid:%d", uids[0]) // RUID
		}
	}
	if user == "" {
		user = "<unknown>"
	}
	if name == "" {
		name = "<unknown>"
	}
	return DBConfig{
		ProcessUser: user,
		ProcessName: name,
	}
}

func setConfigFileMetadata(dbconfig *DBConfig, fi os.FileInfo, configPath string, configData interface{}) {
	fileUser := utils.GetFileUser(fi)
	fileGroup := utils.GetFileGroup(fi)
	fileMode := uint32(fi.Mode())
	dbconfig.ConfigFileUser = fileUser
	dbconfig.ConfigFileGroup = fileGroup
	dbconfig.ConfigFileMode = fileMode
	dbconfig.ConfigFilePath = configPath
	dbconfig.ConfigData = configData
}

func locatePGConfigFile(ctx context.Context, root *os.Root, proc *process.Process, hintPath string) (string, bool) {
	if hintPath != "" {
		if !filepath.IsAbs(hintPath) {
			cwd, _ := proc.Cwd()
			hintPath = filepath.Join(cwd, hintPath)
		}
		return hintPath, true
	}
	var pgConfigGlobs = []string{
		"/etc/postgresql/postgresql.conf",
		"/etc/postgresql/*/*/postgresql.conf",
		"/var/lib/pgsql/*/data/postgresql.conf",
		"/var/lib/pgsql/data/postgresql.conf",
		"/var/lib/postgresql/*/data/postgresql.conf",
	}
	for _, pattern := range pgConfigGlobs {
		if files := rootGlob(ctx, root, pattern); len(files) > 0 {
			return files[0], true
		}
	}
	return "", false
}

// parsePGConfig tries to load and parse the given configuration file path. It
// does not try to infer the inner types of the configuration and keep them as
// string just as configured in the document. The only applied transformations
// are on names, which are folded to lower case, and on boolean values that are
// all normalized to on / off nomenclature.
// Integer, floats, durations or sizes are kept intact. files counts what the
// configuration has read so far, against maxFiles.
//
// references:
//   - https://www.postgresql.org/docs/current/config-setting.html
//   - https://github.com/postgres/postgres/blob/5abbd97fef6f18eef91bfed7d2057c39bd204702/src/backend/utils/misc/guc-file.l#L317-L349
func parsePGConfig(ctx context.Context, proc *process.Process, root *os.Root, configPath string, config map[string]string, files *int, includeDepth int) (os.FileInfo, bool) {
	if filepath.Ext(configPath) != ".conf" {
		if includeDepth == 0 {
			log.Warnf("cannot load the PostgreSQL configuration %.200q: its name does not end in .conf", configPath)
		}
		return nil, false
	}

	// Let's protect ourselves from circular "includes" by limiting the number
	//	of possible include to 10. This is the same parameter as postgresql:
	//	https://github.com/postgres/postgres/blob/5abbd97fef6f18eef91bfed7d2057c39bd204702/src/include/utils/conffiles.h#L18
	if includeDepth > 10 || *files == maxFiles || ctx.Err() != nil {
		return nil, false
	}
	*files++

	b, fi, err := utils.ReadProcessFileLimit(proc, root, configPath, maxFileSize)
	if err != nil {
		return nil, false
	}

	s := bufio.NewScanner(bytes.NewReader(b))
	s.Split(bufio.ScanLines)
	for ctx.Err() == nil && s.Scan() {
		t := &pgConfLexer{
			buf: s.Bytes(),
		}
		if key, ok := t.next(); ok {
			key = strings.ToLower(key) // names are case-insensitive
			val, _ := t.next()
			if val == "=" { // skip optional equal token
				val, _ = t.next()
			}
			// 'include' directive allows to import another configuration file
			if key == "include" || key == "include_if_exists" {
				includedPath := val
				if !filepath.IsAbs(includedPath) {
					includedPath = filepath.Join(filepath.Dir(configPath), includedPath)
				}
				_, _ = parsePGConfig(ctx, proc, root, includedPath, config, files, includeDepth+1)
			} else if key == "include_dir" {
				if *files == maxFiles {
					continue
				}
				*files++
				includedPath := val
				if !filepath.IsAbs(includedPath) {
					includedPath = filepath.Join(filepath.Dir(configPath), includedPath)
				}
				// PostgreSQL leaves out the hidden files.
				for _, name := range matchingNames(ctx, root, includedPath, "[^.]*.conf") {
					_, _ = parsePGConfig(ctx, proc, root, filepath.Join(includedPath, name), config, files, includeDepth+1)
				}
			} else if _, ok := postgresKnownConfigKeys[key]; ok {
				if val == "on" || val == "true" || val == "yes" {
					config[key] = "on"
				} else if val == "off" || val == "false" || val == "no" {
					config[key] = "off"
				} else {
					config[key] = val
				}
			}
		}
	}

	return fi, true
}

// rootGlob returns the absolute paths in root that match pattern, in order. It
// follows the first maxFiles paths that match each element of the pattern, until
// ctx is done.
func rootGlob(ctx context.Context, root *os.Root, pattern string) []string {
	paths := []string{"/"}
	for elem := range strings.SplitSeq(strings.TrimPrefix(pattern, "/"), "/") {
		var next []string
		for _, dir := range paths {
			if ctx.Err() != nil {
				return nil
			}
			if strings.ContainsAny(elem, "*?") {
				for _, name := range matchingNames(ctx, root, dir, elem) {
					next = append(next, filepath.Join(dir, name))
				}
			} else if path := filepath.Join(dir, elem); exists(root, path) {
				next = append(next, path)
			}
			if len(next) >= maxFiles {
				next = next[:maxFiles]
				break
			}
		}
		paths = next
	}
	return paths
}

func exists(root *os.Root, name string) bool {
	path, err := utils.PathInRoot(root, name)
	if err != nil {
		return false
	}
	_, err = root.Lstat(path)
	return err == nil
}

// matchingNames returns the names of the directory dir of root that match
// pattern, in order, up to maxFiles.
func matchingNames(ctx context.Context, root *os.Root, dir, pattern string) []string {
	path, err := utils.PathInRoot(root, dir)
	if err != nil {
		return nil
	}
	d, err := root.Open(path + "/.") // "/." opens a directory alone
	if err != nil {
		return nil
	}
	defer d.Close()
	var matches []string
	for ctx.Err() == nil {
		names, err := d.Readdirnames(1024)
		for _, name := range names {
			if ok, _ := filepath.Match(pattern, name); ok {
				matches = append(matches, name)
			}
		}
		slices.Sort(matches)
		matches = matches[:min(len(matches), maxFiles)]
		if err != nil {
			break
		}
	}
	return matches
}

// Simple ASCII lexer for postgresql configuration files (aka. GUC)
type pgConfLexer struct {
	buf []byte
	pos int
}

func (t *pgConfLexer) next() (string, bool) {
	t.skipWhitespace()
	if t.pos >= len(t.buf) {
		return "", false
	}
	c := t.buf[t.pos]
	if c == '#' {
		return "", false
	} else if c == '=' {
		t.pos++
		return string(c), true
	} else if isIdentifierChar(c) {
		return t.scanIdentifier()
	} else if c == '\'' {
		return t.scanQuotedString()
	}
	return "", false
}

func (t *pgConfLexer) scanIdentifier() (string, bool) {
	from := t.pos
	for t.pos < len(t.buf) {
		c := t.buf[t.pos]
		if !isIdentifierChar(c) {
			break
		}
		t.pos++
	}
	if t.pos > from {
		return string(t.buf[from:t.pos]), true
	}
	return "", false
}

// reference: https://github.com/postgres/postgres/blob/5abbd97fef6f18eef91bfed7d2057c39bd204702/src/backend/utils/misc/guc-file.l#L641-L734
func (t *pgConfLexer) scanQuotedString() (string, bool) {
	t.pos++ // skipping the first quote
	var out strings.Builder
	for ; t.pos < len(t.buf); t.pos++ {
		c := t.buf[t.pos]
		// we can peek at the next character in the buffer for escape sequences
		if t.pos+1 < len(t.buf) {
			peeked := t.buf[t.pos+1]
			// backslash escapes
			if c == '\\' {
				t.pos++
				switch peeked {
				case 'b':
					out.WriteByte('\b')
				case 'f':
					out.WriteByte('\f')
				case 'n':
					out.WriteByte('\n')
				case 'r':
					out.WriteByte('\r')
				case 't':
					out.WriteByte('\t')
				case '0', '1', '2', '3', '4', '5', '6', '7':
					// skip octals
				default:
					out.WriteByte(peeked)
				}
				continue
			}
			// doubly quotes escapes
			if c == '\'' && peeked == '\'' {
				t.pos++
				out.WriteByte('\'')
				continue
			}
		}
		if c == '\'' {
			return out.String(), true
		}
		out.WriteByte(c)
	}
	return "", false
}

func (t *pgConfLexer) skipWhitespace() {
	for t.pos < len(t.buf) {
		c := t.buf[t.pos]
		if !isWhiteSpace(c) {
			break
		}
		t.pos++
	}
}

func isWhiteSpace(c uint8) bool {
	return c == ' ' || c == '\t' || c == '\r'
}

func isIdentifierChar(c uint8) bool {
	return (c >= 'a' && c <= 'z') ||
		(c >= 'A' && c <= 'Z') ||
		(c >= '0' && c <= '9') ||
		c == '-' ||
		c == '_' ||
		c == '.' ||
		c == ':' ||
		c == '/'
}

func foreachFlags(cmdline []string, f func(k, v string)) {
	if len(cmdline) <= 1 {
		return
	}
	cmdline = cmdline[1:]
	pendingFlagValue := false
	for i, arg := range cmdline {
		if strings.HasPrefix(arg, "--") && len(arg) > 2 {
			if pendingFlagValue {
				f(cmdline[i-1], "true")
			}
			pendingFlagValue = false
			parts := strings.SplitN(arg, "=", 2)
			if len(parts) == 2 {
				f(parts[0], parts[1])
			} else {
				f(parts[0], "")
				pendingFlagValue = true
			}
		} else if arg != "--" {
			if pendingFlagValue {
				pendingFlagValue = false
				f(cmdline[i-1], arg)
			} else {
				f(arg, "")
			}
		}
	}
	if pendingFlagValue {
		f(cmdline[len(cmdline)-1], "true")
	}
}
