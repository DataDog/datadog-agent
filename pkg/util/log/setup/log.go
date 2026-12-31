// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package logs contain methods to configure Agent logs
package logs

import (
	"context"
	"errors"
	"io"
	stdslog "log/slog"
	"os"
	"strings"

	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/log/errortracking"
	"github.com/DataDog/datadog-agent/pkg/util/log/observer"
	"github.com/DataDog/datadog-agent/pkg/util/log/scrub"
	"github.com/DataDog/datadog-agent/pkg/util/log/slog"
	"github.com/DataDog/datadog-agent/pkg/util/log/slog/filewriter"
	"github.com/DataDog/datadog-agent/pkg/util/log/slog/handlers"
	"github.com/DataDog/datadog-agent/pkg/util/log/syslog"
	"github.com/DataDog/datadog-agent/pkg/util/log/types"
)

// LoggerName specifies the name of an instantiated logger.
type LoggerName string

// Constant values for LoggerName.
const (
	CoreLoggerName      LoggerName = "CORE"
	JMXLoggerName       LoggerName = "JMXFETCH"
	DogstatsDLoggerName LoggerName = "DOGSTATSD"
)

// modulePrefix is the Go import path substituted for a leading "." in
// relative package patterns (e.g. "./pkg/...=debug") in a log level rules
// specification.
const modulePrefix = "github.com/DataDog/datadog-agent"

// SetupLogger sets up a logger with the specified logger name and log level
// if a non empty logFile is provided, it will also log to the file
// a non empty syslogURI will enable syslog, and format them following RFC 5424 if specified
// you can also specify to log to the console and in JSON format
func SetupLogger(loggerName LoggerName, logLevelSpec, logFile, syslogURI string, syslogRFC, logToConsole, jsonFormat bool, cfg pkgconfigmodel.Reader) error {
	levelRules, err := types.ParseLevelRules(logLevelSpec, modulePrefix)
	if err != nil {
		return err
	}
	loggerInterface, rulesSync, err := buildLogger(loggerName, levelRules, logFile, syslogURI, syslogRFC, logToConsole, jsonFormat, cfg)
	if err != nil {
		return err
	}
	handler := loggerInterface.(*slog.Wrapper).Handler()
	stdslog.SetDefault(stdslog.New(handler))
	log.SetupLoggerWithLevelRules(loggerInterface, rulesSync)

	// Registering a callback in case of "log_level" update
	cfg.OnUpdate(func(setting string, _ pkgconfigmodel.Source, oldValue, newValue any, _ uint64, _ pkgconfigmodel.Source) {
		if setting != "log_level" || oldValue == newValue {
			return
		}
		logLevelSpec := newValue.(string)

		newLevelRules, err := types.ParseLevelRules(logLevelSpec, modulePrefix)
		if err != nil {
			log.Warnf("Unable to set new log level: %v", err)
			return
		}
		if err := log.ChangeLogLevelRules(newLevelRules); err != nil {
			log.Warnf("Unable to change log level: %v", err)
		}
	})
	return nil
}

// BuildJMXLogger returns a logger with JMX logger name and log level
// if a non empty logFile is provided, it will also log to the file
// a non empty syslogURI will enable syslog, and format them following RFC 5424 if specified
// you can also specify to log to the console and in JSON format
func BuildJMXLogger(logFile, syslogURI string, syslogRFC, logToConsole, jsonFormat bool, cfg pkgconfigmodel.Reader) (log.LoggerInterface, error) {
	// The JMX logger always logs at level "info", because JMXFetch does its
	// own level filtering and provides all messages to the logger at the info
	// or error levels, via log.JMXInfo and log.JMXError.
	logger, _, err := buildLogger(JMXLoggerName, types.NewLevelRules(log.InfoLvl), logFile, syslogURI, syslogRFC, logToConsole, jsonFormat, cfg)
	if err != nil {
		return nil, err
	}
	return logger, nil
}

// SetupDogstatsdLogger returns a logger with dogstatsd logger name and log level
// if a non empty logFile is provided, it will also log to the file
func SetupDogstatsdLogger(logFile string, cfg pkgconfigmodel.Reader) (log.LoggerInterface, error) {
	logger, _, err := buildDogstatsdLogger(DogstatsDLoggerName, types.NewLevelRules(log.InfoLvl), logFile, cfg)
	if err != nil {
		return nil, err
	}
	return logger, nil
}

func buildDogstatsdLogger(loggerName LoggerName, levelRules *types.LevelRules, logFile string, cfg pkgconfigmodel.Reader) (log.LoggerInterface, *types.RulesSync, error) {
	dogstatsdLogFileMaxRolls := cfg.GetInt("dogstatsd_log_file_max_rolls")
	if dogstatsdLogFileMaxRolls < 0 {
		dogstatsdLogFileMaxRolls = 3
		log.Warnf("Invalid value for dogstatsd_log_file_max_rolls, please make sure the value is equal or higher than 0")
	}

	return buildSlogLogger(
		levelRules,
		false,
		logFile, cfg.GetSizeInBytes("dogstatsd_log_file_max_size"), uint(dogstatsdLogFileMaxRolls),
		"",
		commonFormatter(loggerName, cfg), nil,
	)
}

func buildLogger(loggerName LoggerName, levelRules *types.LevelRules, logFile, syslogURI string, syslogRFC, logToConsole, jsonFormat bool, cfg pkgconfigmodel.Reader) (log.LoggerInterface, *types.RulesSync, error) {
	var formatter func(context.Context, stdslog.Record) string
	if jsonFormat {
		formatter = jsonFormatter(loggerName, cfg)
	} else {
		formatter = commonFormatter(loggerName, cfg)
	}

	var syslogFmt func(context.Context, stdslog.Record) string
	if syslogURI != "" {
		if jsonFormat {
			syslogFmt = jsonSyslogFormatter(string(loggerName), syslogRFC)
		} else {
			syslogFmt = commonSyslogFormatter(string(loggerName), syslogRFC)
		}
	}

	return buildSlogLogger(
		levelRules,
		logToConsole,
		logFile, cfg.GetSizeInBytes("log_file_max_size"), uint(cfg.GetInt("log_file_max_rolls")),
		syslogURI,
		formatter, syslogFmt,
	)
}

// buildSlogLogger builds a slog logger writing to console, file, and/or syslog outputs.
// formatter is used for console and file output; syslogFormatter is used for syslog output
// and may be nil when syslogURI is empty.
func buildSlogLogger(
	levelRules *types.LevelRules,
	logToConsole bool,
	logFile string,
	maxsize uint,
	maxrolls uint,
	syslogURI string,
	formatter func(context.Context, stdslog.Record) string,
	syslogFormatter func(context.Context, stdslog.Record) string,
) (log.LoggerInterface, *types.RulesSync, error) {
	if !logToConsole && logFile == "" && syslogURI == "" {
		return nil, nil, errors.New("no logging configuration provided")
	}

	var closeFuncs []func()

	var writers []io.Writer
	if logToConsole {
		writers = append(writers, os.Stdout)
	}

	if logFile != "" {
		fw, err := filewriter.NewRollingFileWriterSize(logFile, int64(maxsize), int(maxrolls), filewriter.RollingNameModePostfix)
		if err != nil {
			return nil, nil, err
		}
		writers = append(writers, fw)
		closeFuncs = append(closeFuncs, func() { fw.Close() })
	}

	var handlerList []stdslog.Handler
	handlerList = append(handlerList, observer.NewHandler())

	if len(writers) > 0 {
		handlerList = append(handlerList, handlers.NewFormat(formatter, newSplitWriter(writers...)))
	}

	if syslogURI != "" {
		syslogReceiver, err := syslog.NewReceiver(syslogURI)
		if err != nil {
			return nil, nil, err
		}
		handlerList = append(handlerList, handlers.NewFormat(syslogFormatter, syslogReceiver))
		closeFuncs = append(closeFuncs, func() { syslogReceiver.Close() })
	}

	multiHandler := handlers.NewMulti(handlerList...)
	asyncHandler := handlers.NewAsync(scrub.NewHandler(multiHandler))

	// errortracking branch is a sibling of asyncHandler under the
	// global level filter. The Handler atomic-loads the current Submitter
	// (and per-PC Bouncer) on every record, so the chain is correctly wired
	// whether or not the agenttelemetry component has registered yet; its
	// Enabled returns false when no Submitter is registered, short-circuiting
	// the multi-handler.
	errortrackingHandler := errortracking.NewHandler(loadErrortrackingSubmitter).
		WithBouncerLoader(loadErrortrackingBouncer)
	topHandler := handlers.NewMulti(asyncHandler, errortrackingHandler)

	rulesSync := types.NewRulesSync(levelRules)
	levelHandler := handlers.NewLevel(rulesSync, topHandler)

	// Close async handler first so it drains and stops writing, then close writers.
	// Otherwise the async goroutine can still call Write() while the file writer is closed (data race).
	closeFunc := func() {
		asyncHandler.Close()
		for _, cf := range closeFuncs {
			cf()
		}
	}

	logger := slog.NewWrapperWithCloseAndFlush(levelHandler, asyncHandler.Flush, closeFunc)
	return logger, rulesSync, nil
}

// logWriter is a Writer that logs all written messages with the global logger
type logWriter struct {
	additionalDepth int
	logFunc         func(int, ...interface{})
}

// NewLogWriter logs written messages at logLevel. A depth of 0 reports the
// caller of Write; an unknown level returns an error.
func NewLogWriter(additionalDepth int, logLevel log.LogLevel) (io.Writer, error) {
	writer := &logWriter{
		additionalDepth: additionalDepth + 1, // Skip Write.
	}

	switch logLevel {
	case log.TraceLvl:
		writer.logFunc = log.TraceStackDepth
	case log.DebugLvl:
		writer.logFunc = log.DebugStackDepth
	case log.InfoLvl:
		writer.logFunc = log.InfoStackDepth
	case log.WarnLvl:
		writer.logFunc = func(dept int, v ...interface{}) {
			_ = log.WarnStackDepth(dept, v...)
		}
		writer.additionalDepth++
	case log.ErrorLvl:
		writer.logFunc = func(dept int, v ...interface{}) {
			_ = log.ErrorStackDepth(dept, v...)
		}
		writer.additionalDepth++
	case log.CriticalLvl:
		writer.logFunc = func(dept int, v ...interface{}) {
			_ = log.CriticalStackDepth(dept, v...)
		}
		writer.additionalDepth++
	default:
		return nil, errors.New("unknown loglevel in logwriter creation")
	}

	return writer, nil
}

func (s *logWriter) Write(p []byte) (n int, err error) {
	s.logFunc(s.additionalDepth, strings.TrimSpace(string(p)))
	return len(p), nil
}

const tlsHandshakeErrorKeyword = "http: TLS handshake error"

// tlsHandshakeErrorWriter writes TLS handshake errors to log with
// debug level, to avoid flooding of tls handshake errors.
type tlsHandshakeErrorWriter struct {
	writer io.Writer
}

// NewTLSHandshakeErrorWriter reports handshake errors at debug level from Write's caller.
// For other messages, additionalDepth skips frames past Write's caller.
func NewTLSHandshakeErrorWriter(additionalDepth int, logLevel log.LogLevel) (io.Writer, error) {
	logWriter, err := NewLogWriter(additionalDepth+1, logLevel)
	if err != nil {
		return nil, err
	}
	tlsWriter := &tlsHandshakeErrorWriter{
		writer: logWriter,
	}
	return tlsWriter, nil
}

// Write writes TLS handshake errors to log with debug level.
func (t *tlsHandshakeErrorWriter) Write(p []byte) (n int, err error) {
	if strings.Contains(string(p), tlsHandshakeErrorKeyword) {
		log.DebugStackDepth(1, strings.TrimSpace(string(p)))
		return len(p), nil
	}
	return t.writer.Write(p)
}

// loadErrortrackingSubmitter is the closure handed to errortracking.NewHandler.
// It atomically loads the current Submitter on every Handle call; returning
// nil signals "no submitter registered yet" and the handler drops the record
// silently.
func loadErrortrackingSubmitter() errortracking.Submitter {
	p := errortrackingSubmitterSlot.Load()
	if p == nil {
		return nil
	}
	return *p
}

// loadErrortrackingBouncer atomically loads the registered Bouncer
// (or nil if none). Handed to the errortracking.Handler so it can
// check dedup on every Error record without a slow-path mutex.
func loadErrortrackingBouncer() *errortracking.Bouncer {
	return errortrackingBouncerSlot.Load()
}
