// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package serializer

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/DataDog/datadog-agent/comp/core/config"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	telemetryimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl"
	"github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/transaction"
	"github.com/DataDog/datadog-agent/pkg/serializer/marshaler"
	"github.com/DataDog/datadog-agent/pkg/serializer/sizeguard"
	"github.com/DataDog/datadog-agent/pkg/serializer/split"
)

// metadataMaxChunks is the largest number of chunks a metadata payload is split into. It is the
// cap the intake uses for its own split, which bounds the memory a split amplifies.
const metadataMaxChunks = 32

// compressedTargetPercent is the share of the uncompressed size, scaled by the compression ratio,
// that a payload over the compressed limit is shaped to: parts compress less well than the whole
// payload, so the target leaves them some room.
//
// The ratio is the whole payload's, so it is a known limitation that a part which compresses much
// worse than the rest can still be over the compressed limit: the payload is then dropped, without
// trying to shape it again to a smaller target.
const compressedTargetPercent = 90

var errOverCompressedLimit = errors.New("part over the compressed limit")

// metadataGuard applies the limits advertised by the intake to typed metadata payloads.
type metadataGuard struct {
	guard      *sizeguard.Guard
	limits     *sizeguard.Store
	refreshers *sizeguard.Refreshers
	metrics    *metadataGuardMetrics
}

// metadataSizeGuardModeSetting is the setting that chooses what the Agent does with a metadata
// payload over the limit of a destination that enforces it.
const metadataSizeGuardModeSetting = "metadata_size_guard.mode"

// metadataSizeGuardMode returns the mode set by metadataSizeGuardModeSetting. An unknown value
// falls back to sizeguard.ModeReport, which never changes or drops a payload.
func metadataSizeGuardMode(cfg config.Reader, logger log.Component) sizeguard.Mode {
	value := cfg.GetString(metadataSizeGuardModeSetting)
	mode, ok := sizeguard.ParseMode(value)
	if !ok {
		logger.Warnf("Unknown %s %q: metadata payloads over the advertised limit are only reported. Valid values: %s, %s, %s",
			metadataSizeGuardModeSetting, value, sizeguard.ModeReport, sizeguard.ModeDropOnly, sizeguard.ModeReshape)
	}
	return mode
}

// newMetadataGuard returns the guard of an Agent whose metadata_size_guard.mode setting is mode.
// An unknown mode only reports, like ModeReport.
func newMetadataGuard(mode sizeguard.Mode) *metadataGuard {
	g := &metadataGuard{
		guard:      sizeguard.New(),
		limits:     sizeguard.NewStore(mode),
		refreshers: sizeguard.DefaultRefreshers,
		metrics:    defaultMetadataGuardMetrics,
	}
	// The serializer's own compressed limit is in effect until a destination advertises a lower
	// one, even if no payload ever goes through the guard.
	g.metrics.recordLimits(sizeguard.Effective{}, split.MaxPayloadSizeCompressed())
	return g
}

// sendGuardedMetadata sends a typed metadata payload, whose marshalled and compressed bodies are
// body and compressed, after applying the limit the intake advertises. exceeded tells which of the
// serializer's own limits compressed exceeds.
func (s *Serializer) sendGuardedMetadata(p marshaler.TypedJSONMarshaler, body, compressed []byte, exceeded split.SizeLimit,
	headers http.Header, submit func(payload transaction.BytesPayloads, extra http.Header) error) error {
	g := s.metadataGuard
	payloadType := string(p.PayloadType())
	eff := g.limits.Effective()
	// The Agent enforces the advertised limits, by dropping or by shaping payloads, only when a
	// destination enforces its limit and the Agent's mode isn't ModeReport.
	enforce := eff.Advertised && eff.Mode != sizeguard.ModeReport
	reshape := enforce && eff.Mode == sizeguard.ModeReshape
	g.metrics.recordInput(payloadType, len(body))
	g.metrics.recordLimits(eff, split.MaxPayloadSizeCompressed())

	compressedLimit := split.MaxPayloadSizeCompressed()
	if enforce && eff.Compressed > 0 && eff.Compressed < compressedLimit {
		compressedLimit = eff.Compressed
	}
	target := eff.Target
	shapedTarget, shapedCompressed := 0, 0
	if reshape {
		shapedTarget, shapedCompressed = eff.Target, eff.Compressed
		if len(compressed) > compressedLimit {
			// The payload is over the compressed limit, whatever its uncompressed size: shape it to
			// an uncompressed target scaled by its compression ratio. Each part is checked against
			// the compressed limit once compressed.
			target = min(target, int(int64(len(body))*int64(compressedLimit)/int64(len(compressed))*compressedTargetPercent/100))
		}
	}
	handler := g.responseHandler(p.PayloadType(), eff, shapedTarget, shapedCompressed)

	// Fast path: a payload that fits, or no limit advertised yet, is sent as today.
	if !eff.Advertised || len(body) <= target {
		decision := sizeguard.DecisionNoop
		if eff.Advertised && !enforce && eff.Compressed > 0 && len(compressed) > eff.Compressed {
			// The payload fits the uncompressed target but not the advertised compressed limit: it
			// is sent unchanged, and reported over the limit.
			decision = sizeguard.DecisionOverLimit
		}
		return s.sendWhole(p, body, compressed, exceeded, compressedLimit, eff, decision, headers, handler, submit)
	}

	start := time.Now()
	plan, err := g.guard.Evaluate(p, body, sizeguard.Policy{Target: target, Mode: eff.Mode, MaxChunks: metadataMaxChunks})
	g.metrics.duration.Observe(time.Since(start).Seconds(), payloadType, "evaluate")
	if err != nil {
		s.logger.Warnf("Metadata size guard: %s payload of %d bytes dropped: %s", payloadType, len(body), err)
	}
	switch plan.Decision {
	case sizeguard.DecisionOverLimit:
		return s.sendWhole(p, body, compressed, exceeded, compressedLimit, eff, plan.Decision, headers, handler, submit)
	case sizeguard.DecisionDrop:
		reason := plan.Reason
		if reason == sizeguard.ReasonOverTarget && len(body) <= eff.Target {
			// The payload fits the uncompressed limit: only the target derived from the compressed
			// limit made it over.
			reason = sizeguard.ReasonOverCompressedLimit
		}
		g.metrics.recordDecision(payloadType, plan.Decision, reason, eff.Mode)
		return fmt.Errorf("metadata payload %s of %d bytes dropped by the size guard (limit %d bytes): %s",
			payloadType, len(body), target, reason)
	}
	if plan.Mismatches > 0 {
		s.logger.Debugf("Metadata size guard: %d trim steps of the %s payload reported a wrong saving", plan.Mismatches, payloadType)
	}

	// Every part is compressed before any is submitted, so that a split payload is submitted whole or
	// not at all. Past that point, the forwarder queues each part as its own transaction: under queue
	// pressure, it can drop one part and deliver the others, as it can drop any payload. The intake
	// can tell the group is incomplete from the parts' _chunk markers.
	start = time.Now()
	payloads := make(transaction.BytesPayloads, 0, plan.Len())
	// The parts are recorded as output once they are all submitted.
	type output struct {
		size    int
		trimmed []sizeguard.TrimRecord
	}
	outputs := make([]output, 0, plan.Len())
	err = plan.Emit(func(part sizeguard.Part) error {
		c, err := s.Strategy.Compress(part.Body)
		if err != nil {
			return err
		}
		if len(c) > compressedLimit {
			return errOverCompressedLimit
		}
		bp := transaction.NewBytesPayloadWithoutMetaData(c)
		bp.ResponseHandler = handler
		payloads = append(payloads, bp)
		outputs = append(outputs, output{len(part.Body), part.Trimmed})
		return nil
	})
	g.metrics.duration.Observe(time.Since(start).Seconds(), payloadType, "emit")
	if err != nil {
		reason := sizeguard.ReasonPolicyError
		if errors.Is(err, errOverCompressedLimit) {
			reason = sizeguard.ReasonOverCompressedLimit
		}
		g.metrics.recordDecision(payloadType, sizeguard.DecisionDrop, reason, eff.Mode)
		return fmt.Errorf("metadata payload %s of %d bytes dropped by the size guard: %s: %w", payloadType, len(body), reason, err)
	}

	// The decision is the guard's, as for a whole payload: it is recorded whatever the submission.
	g.metrics.recordDecision(payloadType, plan.Decision, sizeguard.ReasonNone, eff.Mode)
	if plan.Len() > 1 {
		g.metrics.chunks.Observe(float64(plan.Len()), payloadType)
	}
	if err := submit(payloads, headers); err != nil {
		return err
	}
	for _, o := range outputs {
		g.metrics.recordOutput(payloadType, o.size, o.trimmed)
	}
	s.logger.Debugf("Metadata size guard: %s payload of %d bytes sent as %d parts (%s)", payloadType, len(body), plan.Len(), plan.Decision)
	return nil
}

// sendWhole sends the payload as marshalled and compressed by the caller.
func (s *Serializer) sendWhole(p marshaler.TypedJSONMarshaler, body, compressed []byte, exceeded split.SizeLimit, compressedLimit int,
	eff sizeguard.Effective, decision sizeguard.Decision, headers http.Header, handler transaction.HTTPResponseHandler,
	submit func(payload transaction.BytesPayloads, extra http.Header) error) error {
	payloadType := string(p.PayloadType())
	if exceeded != split.WithinLimits {
		s.metadataDropMetrics.record(exceeded, payloadType, len(compressed), len(body))
		if compressedLimit < split.MaxPayloadSizeCompressed() && len(compressed) > compressedLimit {
			// The payload is also over the lower compressed limit the Agent enforces: the guard
			// drops it too, whichever check runs first.
			s.metadataGuard.metrics.recordDecision(payloadType, sizeguard.DecisionDrop, sizeguard.ReasonOverCompressedLimit, eff.Mode)
		}
		return fmt.Errorf("metadata payload was too big to send (%d bytes compressed, %d bytes uncompressed), metadata payloads cannot be split", len(compressed), len(body))
	}
	if len(compressed) > compressedLimit {
		// Only possible when the Agent enforces an advertised compressed limit below the serializer's.
		s.metadataGuard.metrics.recordDecision(payloadType, sizeguard.DecisionDrop, sizeguard.ReasonOverCompressedLimit, eff.Mode)
		return fmt.Errorf("metadata payload %s dropped: %d bytes compressed, over the advertised limit of %d bytes", payloadType, len(compressed), compressedLimit)
	}
	if eff.Advertised {
		s.metadataGuard.metrics.recordDecision(payloadType, decision, sizeguard.ReasonNone, eff.Mode)
	}
	bp := transaction.NewBytesPayloadWithoutMetaData(compressed)
	bp.ResponseHandler = handler
	if err := submit(transaction.BytesPayloads{bp}, headers); err != nil {
		return err
	}
	s.metadataGuard.metrics.recordOutput(payloadType, len(body), nil)
	s.logger.Debugf("Sent metadata payload, size (raw/compressed): %d/%d bytes.", len(body), len(compressed))
	return nil
}

// responseHandler returns the handler of the responses to a metadata payload. It records the
// limits each destination advertises and, when the payload is rejected with HTTP 413, asks its
// producer to send it again if a limit dropped below the one it was shaped to.
func (g *metadataGuard) responseHandler(payloadType marshaler.MetadataPayloadType, eff sizeguard.Effective, shapedTarget, shapedCompressed int) transaction.HTTPResponseHandler {
	return func(t *transaction.HTTPTransaction, statusCode int, header http.Header) {
		g.limits.Observe(t.Domain+"|"+strconv.FormatUint(uint64(t.APIKeyIndex), 10), header)
		if statusCode != http.StatusRequestEntityTooLarge {
			return
		}
		if eff.Advertised {
			g.metrics.rejected.Inc(string(payloadType), string(eff.Mode))
		}
		if g.limits.ShouldResend(shapedTarget, shapedCompressed) {
			g.refreshers.Request(payloadType)
		}
	}
}

// metadataGuardMetrics is the telemetry of the metadata size guard. Every metric is part of the
// cross-org agent telemetry, see the "logs-and-metrics" profile in
// comp/core/agenttelemetry/impl/defaultProfiles.yaml. Tags are bounded sets: payload types,
// decisions, reasons, modes and the trim step names declared by payload owners.
type metadataGuardMetrics struct {
	decisions    telemetry.Counter
	sizes        telemetry.Histogram
	chunks       telemetry.Histogram
	trimmed      telemetry.Counter
	trimmedBytes telemetry.Histogram
	limit        telemetry.Gauge
	duration     telemetry.Histogram
	rejected     telemetry.Counter
}

var sizeBuckets = []float64{256 << 10, 512 << 10, 1 << 20, 2 << 20, 3 << 20, 4 << 20, 6 << 20, 8 << 20, 10 << 20, 16 << 20, 32 << 20, 64 << 20}

func newMetadataGuardMetrics(tel telemetry.Component) *metadataGuardMetrics {
	return &metadataGuardMetrics{
		decisions: tel.NewCounter("serializer", "metadata_size_decision",
			[]string{"payload_type", "decision", "reason", "mode"},
			"Decisions of the metadata size guard, once the intake advertises a limit"),
		sizes: tel.NewHistogram("serializer", "metadata_size_bytes",
			[]string{"payload_type", "stage"},
			"Uncompressed size, in bytes, of metadata payloads before (input) and after (output) the size guard",
			sizeBuckets),
		chunks: tel.NewHistogram("serializer", "metadata_split_chunks",
			[]string{"payload_type"},
			"Number of chunks a metadata payload is split into by the size guard",
			[]float64{2, 3, 4, 6, 8, 12, 16, 24, 32}),
		trimmed: tel.NewCounter("serializer", "metadata_trimmed",
			[]string{"payload_type", "step", "action"},
			"Trim steps applied by the metadata size guard"),
		trimmedBytes: tel.NewHistogram("serializer", "metadata_trimmed_bytes",
			[]string{"payload_type", "step"},
			"Bytes removed by each trim step of the metadata size guard",
			sizeBuckets),
		limit: tel.NewGauge("serializer", "metadata_limit_bytes",
			[]string{"kind"},
			"Metadata payload limit in effect, in bytes: the lowest advertised by the destinations, and for the compressed limit the serializer's own when it is lower or none is advertised"),
		duration: tel.NewHistogram("serializer", "metadata_size_guard_duration",
			[]string{"payload_type", "stage"},
			"Time spent by the metadata size guard on oversized payloads, in seconds",
			[]float64{0.001, 0.005, 0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5}),
		rejected: tel.NewCounter("serializer", "metadata_rejected_at_limit",
			[]string{"payload_type", "mode"},
			"Metadata payloads rejected by the intake with HTTP 413 after being measured against the advertised limit"),
	}
}

var defaultMetadataGuardMetrics = newMetadataGuardMetrics(telemetryimpl.GetCompatComponent())

func (m *metadataGuardMetrics) recordInput(payloadType string, size int) {
	m.sizes.Observe(float64(size), payloadType, "input")
}

func (m *metadataGuardMetrics) recordOutput(payloadType string, size int, trimmed []sizeguard.TrimRecord) {
	m.sizes.Observe(float64(size), payloadType, "output")
	for _, r := range trimmed {
		m.trimmed.Inc(payloadType, r.Step, string(r.Action))
		m.trimmedBytes.Observe(float64(r.Bytes), payloadType, r.Step)
	}
}

func (m *metadataGuardMetrics) recordDecision(payloadType string, d sizeguard.Decision, r sizeguard.Reason, mode sizeguard.Mode) {
	m.decisions.Inc(payloadType, string(d), string(r), string(mode))
}

// recordLimits records the limits in effect. The uncompressed one is recorded once a destination
// advertises it. The compressed one is the lowest advertised, or the serializer's own,
// serializerCompressed, when it is lower or when no destination advertises one, including before
// any limit is advertised and when a destination withdraws its limit. It is never 0, so the agent
// telemetry profile, which leaves out zero values, always exports it.
func (m *metadataGuardMetrics) recordLimits(eff sizeguard.Effective, serializerCompressed int) {
	if eff.Advertised {
		m.limit.Set(float64(eff.Target), "uncompressed")
	}
	compressed := serializerCompressed
	if eff.Compressed > 0 {
		compressed = min(compressed, eff.Compressed)
	}
	m.limit.Set(float64(compressed), "compressed")
}
