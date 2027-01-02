// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package metrics

import (
	"bytes"
	"errors"

	jsoniter "github.com/json-iterator/go"

	"github.com/DataDog/datadog-agent/comp/core/config"
	"github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/transaction"
	compression "github.com/DataDog/datadog-agent/comp/serializer/metricscompression/def"
	"github.com/DataDog/datadog-agent/pkg/metrics"
	"github.com/DataDog/datadog-agent/pkg/serializer/internal/stream"
	"github.com/DataDog/datadog-agent/pkg/serializer/marshaler"
)

var seriesV1JSONConfig = jsoniter.Config{
	EscapeHTML:                    false,
	ObjectFieldMustBeSimpleString: true,
}.Froze()

// seriesPayloadBuilderV1 writes series as v1 JSON payloads. Series marked
// NoIndex are skipped: the v1 format has no way to carry the flag.
type seriesPayloadBuilderV1 struct {
	bufferContext *marshaler.BufferContext
	strategy      compression.Component
	compressor    *stream.Compressor
	jsonStream    *jsoniter.Stream
	header        []byte
	footer        []byte

	maxPayloadSize      int
	maxUncompressedSize int

	pointsThisPayload int
	seriesThisPayload int

	pipelineConfig  PipelineConfig
	pipelineContext *PipelineContext
}

func newSeriesPayloadBuilderV1(
	config config.Component,
	strategy compression.Component,
	pipelineConfig PipelineConfig,
	pipelineContext *PipelineContext,
) *seriesPayloadBuilderV1 {
	var header, footer bytes.Buffer
	jsonStream := jsoniter.NewStream(seriesV1JSONConfig, &header, 64)
	_ = writeHeader(jsonStream)
	jsonStream.Reset(&footer)
	_ = writeFooter(jsonStream)
	jsonStream.Reset(nil)

	return &seriesPayloadBuilderV1{
		bufferContext:       marshaler.NewBufferContext(),
		strategy:            strategy,
		jsonStream:          jsonStream,
		header:              header.Bytes(),
		footer:              footer.Bytes(),
		maxPayloadSize:      config.GetInt("serializer_max_payload_size"),
		maxUncompressedSize: config.GetInt("serializer_max_uncompressed_payload_size"),
		pipelineConfig:      pipelineConfig,
		pipelineContext:     pipelineContext,
	}
}

func (pb *seriesPayloadBuilderV1) startPayload() error {
	pb.pointsThisPayload = 0
	pb.seriesThisPayload = 0
	pb.bufferContext.CompressorInput.Reset()
	pb.bufferContext.CompressorOutput.Reset()

	compressor, err := stream.NewCompressor(
		pb.bufferContext.CompressorInput, pb.bufferContext.CompressorOutput,
		pb.maxPayloadSize, pb.maxUncompressedSize,
		pb.header, pb.footer, []byte(","), pb.strategy)
	if err != nil {
		return err
	}
	pb.compressor = compressor
	return nil
}

func (pb *seriesPayloadBuilderV1) writeSerie(serie *metrics.Serie) error {
	if serie.NoIndex || !pb.pipelineConfig.Filter.Filter(serie) {
		return nil
	}

	pb.jsonStream.Reset(nil)
	if err := writeItem(pb.jsonStream, serie); err != nil {
		return err
	}
	item := pb.jsonStream.Buffer()

	err := pb.addItem(item, serie)
	if errors.Is(err, stream.ErrPayloadFull) {
		expvarsPayloadFull.Add(1)
		tlmPayloadFull.Inc()
		if err = pb.finishPayload(); err != nil {
			return err
		}
		if err = pb.startPayload(); err != nil {
			return err
		}
		err = pb.addItem(item, serie)
		if errors.Is(err, stream.ErrPayloadFull) {
			// Doesn't fit even in an empty payload.
			err = stream.ErrItemTooBig
		}
	}

	switch {
	case err == nil:
		return nil
	case errors.Is(err, stream.ErrItemTooBig):
		expvarsItemTooBig.Add(1)
		tlmItemTooBig.Inc()
		return nil
	default:
		expvarsUnexpectedItemDrops.Add(1)
		tlmUnexpectedItemDrops.Inc()
		return err
	}
}

func (pb *seriesPayloadBuilderV1) addItem(item []byte, serie *metrics.Serie) error {
	if err := pb.compressor.AddItem(item); err != nil {
		return err
	}
	pb.pointsThisPayload += len(serie.Points)
	pb.seriesThisPayload++
	return nil
}

func (pb *seriesPayloadBuilderV1) finishPayload() error {
	payload, err := pb.compressor.Close()
	if err != nil {
		return err
	}
	if pb.seriesThisPayload > 0 {
		pb.pipelineContext.addPayload(transaction.NewBytesPayload(payload, pb.pointsThisPayload))
	}
	return nil
}
