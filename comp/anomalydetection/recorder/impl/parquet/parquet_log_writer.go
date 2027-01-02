// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build anomalydetection_recorder

package parquet

import (
	"fmt"
	"os"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/arrow-go/v18/parquet"
	"github.com/apache/arrow-go/v18/parquet/compress"

	"github.com/DataDog/datadog-agent/comp/anomalydetection/internal/logging"
	recorder "github.com/DataDog/datadog-agent/comp/anomalydetection/recorder/def"
)

// logParquetWriter writes observer logs to parquet files created on each flush.
// Files are only created when there is data to write; empty files are never produced.
type logParquetWriter struct {
	parquetWriter
	typedBuilder *logBatchBuilder
}

// newLogParquetWriter creates a writer for log data.
func newLogParquetWriter(outputDir string, flushInterval, retentionDuration time.Duration) (*logParquetWriter, error) {
	if err := os.MkdirAll(outputDir, 0755); err != nil {
		return nil, fmt.Errorf("creating output directory: %w", err)
	}

	// Schema for logs
	schema := arrow.NewSchema(
		[]arrow.Field{
			{Name: "RunID", Type: arrow.BinaryTypes.String},
			{Name: "Time", Type: arrow.PrimitiveTypes.Int64},
			{Name: "Content", Type: arrow.BinaryTypes.Binary},
			{Name: "Status", Type: arrow.BinaryTypes.String},
			{Name: "Hostname", Type: arrow.BinaryTypes.String},
			{Name: "Tags", Type: arrow.ListOf(arrow.BinaryTypes.String)},
			{Name: "Service", Type: arrow.BinaryTypes.String},
		},
		nil,
	)

	props := parquet.NewWriterProperties(
		parquet.WithVersion(parquet.V2_LATEST),
		parquet.WithCompression(compress.Codecs.Zstd),
		parquet.WithBloomFilterEnabledFor("Status", true),
		parquet.WithBloomFilterFPPFor("Status", 0.01),
	)

	builder := newLogBatchBuilder(schema)
	lw := &logParquetWriter{
		parquetWriter: parquetWriter{
			outputDir:         outputDir,
			filePrefix:        "observer-logs",
			schema:            schema,
			writerProps:       props,
			builder:           builder,
			flushInterval:     flushInterval,
			retentionDuration: retentionDuration,
			stopCh:            make(chan struct{}),
			now:               time.Now,
		},
		typedBuilder: builder,
	}
	lw.start()

	logging.Infof("Log parquet writer initialized: dir=%s flush=%v retention=%v", outputDir, flushInterval, retentionDuration)
	return lw, nil
}

// WriteLog adds a stable log snapshot to the next batch.
func (lw *logParquetWriter) WriteLog(log recorder.LogData) bool {
	lw.mu.Lock()
	defer lw.mu.Unlock()

	if lw.closed {
		return false
	}
	lw.typedBuilder.add(log)
	return true
}

// logBatchBuilder accumulates log data into Arrow record batches.
type logBatchBuilder struct {
	schema *arrow.Schema

	runIDs    []string
	times     []int64
	contents  [][]byte
	statuses  []string
	hostnames []string
	tags      [][]string
	services  []string
}

func newLogBatchBuilder(schema *arrow.Schema) *logBatchBuilder {
	return &logBatchBuilder{schema: schema}
}

func (b *logBatchBuilder) add(log recorder.LogData) {
	b.runIDs = append(b.runIDs, log.Source)
	b.times = append(b.times, log.TimestampMs)
	b.contents = append(b.contents, log.Content)
	b.statuses = append(b.statuses, log.Status)
	b.hostnames = append(b.hostnames, log.Hostname)
	b.tags = append(b.tags, log.Tags)
	b.services = append(b.services, log.Service)
}

func (b *logBatchBuilder) build() arrow.RecordBatch {
	if len(b.runIDs) == 0 {
		return nil
	}

	recordBuilder := array.NewRecordBuilder(memory.DefaultAllocator, b.schema)

	runIDBuilder := recordBuilder.Field(0).(*array.StringBuilder)
	timeBuilder := recordBuilder.Field(1).(*array.Int64Builder)
	contentBuilder := recordBuilder.Field(2).(*array.BinaryBuilder)
	statusBuilder := recordBuilder.Field(3).(*array.StringBuilder)
	hostnameBuilder := recordBuilder.Field(4).(*array.StringBuilder)
	tagsBuilder := recordBuilder.Field(5).(*array.ListBuilder)
	tagsValueBuilder := tagsBuilder.ValueBuilder().(*array.StringBuilder)
	serviceBuilder := recordBuilder.Field(6).(*array.StringBuilder)

	for _, v := range b.runIDs {
		runIDBuilder.Append(v)
	}
	timeBuilder.AppendValues(b.times, nil)
	for _, v := range b.contents {
		contentBuilder.Append(v)
	}
	for _, v := range b.statuses {
		statusBuilder.Append(v)
	}
	for _, v := range b.hostnames {
		hostnameBuilder.Append(v)
	}
	for _, tagList := range b.tags {
		tagsBuilder.Append(true)
		for _, tag := range tagList {
			tagsValueBuilder.Append(tag)
		}
	}
	for _, v := range b.services {
		serviceBuilder.Append(v)
	}

	record := recordBuilder.NewRecordBatch()
	recordBuilder.Release()

	// Reset builder
	b.runIDs = nil
	b.times = nil
	b.contents = nil
	b.statuses = nil
	b.hostnames = nil
	b.tags = nil
	b.services = nil

	return record
}
