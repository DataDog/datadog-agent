// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package processor

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	hostnameinterface "github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/def"
	"github.com/DataDog/datadog-agent/comp/logs-library/diagnostic"
	"github.com/DataDog/datadog-agent/comp/logs-library/metrics"
	"github.com/DataDog/datadog-agent/comp/logs-library/quota"
	"github.com/DataDog/datadog-agent/comp/logs-library/tagfilter"
	"github.com/DataDog/datadog-agent/comp/logs/agent/config"
	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/logs/message"
	"github.com/DataDog/datadog-agent/pkg/logs/sources"
	statusutils "github.com/DataDog/datadog-agent/pkg/logs/status/utils"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const (
	// UnstructuredProcessingMetricName collects how many rules are used on unstructured
	// content for tailers capable of processing both unstructured and structured content.
	UnstructuredProcessingMetricName = "datadog.logs_agent.tailer.unstructured_processing"

	// MRF logs settings
	configMRFFailoverLogs     = "multi_region_failover.failover_logs"
	configMRFServiceAllowlist = "multi_region_failover.logs_service_allowlist"
)

type failoverConfig struct {
	isFailoverActive         bool
	failoverServiceAllowlist map[string]struct{}
}

// A Processor updates messages from an inputChan and pushes
// in an outputChan.
type Processor struct {
	inputChan                 chan *message.Message
	outputChan                chan *message.Message // strategy input
	processingRules           []*config.ProcessingRule
	tagFilters                *tagfilter.Filters
	encoder                   Encoder
	done                      chan struct{}
	diagnosticMessageReceiver diagnostic.MessageReceiver
	mu                        sync.Mutex
	hostname                  hostnameinterface.Component
	config                    pkgconfigmodel.Reader
	configChan                chan failoverConfig
	configChanMu              sync.Mutex // serializes the failover config updates sent on configChan
	failoverConfig            failoverConfig
	quotaEnforcer             *quota.Enforcer

	// Telemetry
	pipelineMonitor  metrics.PipelineMonitor
	utilization      metrics.UtilizationMonitor
	instanceID       string
	terminalLoss     func(*message.Message)
	encodeLoss       func(*message.Message)
	disableMRF       bool
	selectForRouting func(*message.Message) bool
}

// New returns an initialized Processor with config support for failover notifications.
func New(config pkgconfigmodel.Reader, inputChan, outputChan chan *message.Message, processingRules []*config.ProcessingRule,
	tagFilters *tagfilter.Filters, encoder Encoder, diagnosticMessageReceiver diagnostic.MessageReceiver, hostname hostnameinterface.Component,
	pipelineMonitor metrics.PipelineMonitor, instanceID string) *Processor {
	return newProcessor(config, inputChan, outputChan, processingRules, tagFilters, encoder, diagnosticMessageReceiver, hostname, pipelineMonitor, instanceID, nil, true)
}

func newProcessor(config pkgconfigmodel.Reader, inputChan, outputChan chan *message.Message, processingRules []*config.ProcessingRule,
	tagFilters *tagfilter.Filters, encoder Encoder, diagnosticMessageReceiver diagnostic.MessageReceiver, hostname hostnameinterface.Component,
	pipelineMonitor metrics.PipelineMonitor, instanceID string, terminalLoss func(*message.Message), enableMRF bool) *Processor {

	p := &Processor{
		config:                    config,
		inputChan:                 inputChan,
		outputChan:                outputChan, // strategy input
		processingRules:           processingRules,
		tagFilters:                tagFilters,
		encoder:                   encoder,
		configChan:                make(chan failoverConfig, 1),
		done:                      make(chan struct{}),
		diagnosticMessageReceiver: diagnosticMessageReceiver,
		hostname:                  hostname,
		pipelineMonitor:           pipelineMonitor,
		utilization:               pipelineMonitor.MakeUtilizationMonitor(metrics.ProcessorTlmName, instanceID),
		instanceID:                instanceID,
		terminalLoss:              terminalLoss,
		disableMRF:                !enableMRF,
	}

	if enableMRF {
		// Initialize cached failover config and register for updates only for
		// the existing default path. Injected endpoint selection is injected.
		p.updateFailoverConfig()
		if config != nil {
			config.OnUpdate(p.onLogsFailoverSettingChanged)
		}
	}

	return p
}

// SetEncodeLoss sets fn to receive every message the processor drops because it
// cannot render or encode it. Call it before Start. Unset, those drops are only
// logged.
func (p *Processor) SetEncodeLoss(fn func(*message.Message)) {
	p.encodeLoss = fn
}

// NewForRouting keeps processing and encoding shared while leaving MRF
// activation and allowlist classification out of injected endpoint routing.
// selectForRouting runs once after common processing and metadata preparation,
// before rendering destroys access to structured attributes. It must be local
// and bounded. If it returns false, it owns the progress outcome.
func NewForRouting(config pkgconfigmodel.Reader, inputChan, outputChan chan *message.Message, processingRules []*config.ProcessingRule,
	tagFilters *tagfilter.Filters, encoder Encoder, diagnosticMessageReceiver diagnostic.MessageReceiver, hostname hostnameinterface.Component,
	pipelineMonitor metrics.PipelineMonitor, instanceID string, terminalLoss func(*message.Message), selectForRouting func(*message.Message) bool) *Processor {
	p := newProcessor(config, inputChan, outputChan, processingRules, tagFilters, encoder, diagnosticMessageReceiver, hostname, pipelineMonitor, instanceID, terminalLoss, false)
	p.selectForRouting = selectForRouting
	return p
}

// SetQuotaEnforcer makes the processor drop messages matching active quota rules.
// Must be called before Start.
func (p *Processor) SetQuotaEnforcer(e *quota.Enforcer) {
	p.quotaEnforcer = e
}

// onLogsFailoverSettingChanged is called when any config value changes
func (p *Processor) onLogsFailoverSettingChanged(setting string, _ pkgconfigmodel.Source, _, _ any, _ uint64, _ pkgconfigmodel.Source) {
	// Only update if the changed setting affects failover configuration
	var MRFConfigFields = []string{configMRFFailoverLogs, configMRFServiceAllowlist}
	if slices.Contains(MRFConfigFields, setting) {
		p.updateFailoverConfig()
	}
}

// updateFailoverConfig sends the updated config to the processor to update.
//
// Config notifications run synchronously in the goroutine that changed the setting (such as the
// remote config client), and keep reaching processors stopped by a pipeline restart, so this must
// never block: an update the run loop has not consumed yet is replaced by the latest one.
func (p *Processor) updateFailoverConfig() {
	if p.config == nil {
		return
	}

	// Read the config under the lock so that the last update sent is built from the latest config.
	p.configChanMu.Lock()
	defer p.configChanMu.Unlock()

	conf := failoverConfig{
		isFailoverActive: p.config.GetBool(configMRFFailoverLogs),
	}

	var serviceAllowlist map[string]struct{}
	if conf.isFailoverActive && p.config.IsConfigured(configMRFServiceAllowlist) {
		rawList := p.config.GetStringSlice(configMRFServiceAllowlist)
		serviceAllowlist = make(map[string]struct{}, len(rawList))
		for _, allowed := range rawList {
			serviceAllowlist[allowed] = struct{}{}
		}

		conf.failoverServiceAllowlist = serviceAllowlist
	}

	// Only this function sends on configChan, under the lock: once a pending update is dropped,
	// the send cannot block.
	select {
	case <-p.configChan:
	default:
	}
	p.configChan <- conf
}

// Start starts the Processor.
func (p *Processor) Start() {
	go p.run()
}

// InputChan returns the processor's input for provider owned dispatch.
func (p *Processor) InputChan() chan *message.Message { return p.inputChan }

// Stop stops the Processor,
// this call blocks until inputChan is flushed
func (p *Processor) Stop() {
	close(p.inputChan)
	<-p.done
}

// Flush processes synchronously the messages that this processor has to process.
// Mainly (only?) used by the Serverless Agent.
func (p *Processor) Flush(ctx context.Context) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for {
		select {
		case <-ctx.Done():
			return
		default:
			if len(p.inputChan) == 0 {
				return
			}
			msg := <-p.inputChan
			p.processMessage(msg)
		}
	}
}

// run starts the processing of the inputChan
func (p *Processor) run() {
	defer func() {
		p.done <- struct{}{}
	}()

	for {
		select {
		case msg, ok := <-p.inputChan:
			if !ok {
				return
			}
			p.processMessage(msg)
			p.mu.Lock() // block here if we're trying to flush synchronously
			//nolint:staticcheck
			p.mu.Unlock()
		case conf := <-p.configChan:
			p.failoverConfig = conf
		}
	}
}

func (p *Processor) reportEncodeLoss(msg *message.Message) {
	if p.encodeLoss != nil {
		p.encodeLoss(msg)
	}
}

func (p *Processor) processMessage(msg *message.Message) {
	if msg.RoutingBarrier() != nil {
		p.outputChan <- msg
		return
	}
	forwarded := false
	defer func() {
		if !forwarded && p.terminalLoss != nil {
			p.terminalLoss(msg)
		}
	}()
	p.utilization.Start()
	defer p.utilization.Stop()
	defer p.pipelineMonitor.ReportComponentEgress(msg, metrics.ProcessorTlmName, p.instanceID)
	metrics.LogsDecoded.Add(1)
	metrics.TlmLogsDecoded.Inc()
	// Record truncation metrics if the message is truncated
	if msg.ParsingExtra.IsTruncated {
		if msg.Origin != nil {
			metrics.TlmTruncatedCount.Inc(msg.Origin.Service(), msg.Origin.Source())
		} else {
			metrics.TlmTruncatedCount.Inc("", "")
		}
	}

	// Quotas run after the processing rules, so they see the source remap_source sends and only count logs
	// the rules would have sent.
	toSend := p.applyRedactingRules(msg)
	var rendered []byte
	if toSend {
		p.resolveTagFilter(msg)
		var dropped bool
		dropped, rendered = p.dropByQuota(msg)
		toSend = !dropped
	}
	if toSend {
		metrics.LogsProcessed.Add(1)
		metrics.TlmLogsProcessed.Inc()

		if p.selectForRouting != nil {
			if !p.selectForRouting(msg) {
				forwarded = true // The callback owns exclusion or unresolved selection.
				return
			}
		}

		if rendered == nil {
			var err error
			if rendered, err = msg.Render(); err != nil {
				log.Error("can't render the msg", err)
				p.reportEncodeLoss(msg)
				return
			}
		}
		msg.SetRendered(rendered)

		// report this message to diagnostic receivers (e.g. `stream-logs` command)
		p.diagnosticMessageReceiver.HandleMessage(msg, rendered, "")

		if p.failoverConfig.isFailoverActive && !p.disableMRF {
			p.filterMRFMessages(msg)
		} else if p.disableMRF {
			msg.IsMRFAllow = false
		}

		// encode the message to its final format, it is done in-place
		if err := p.encoder.Encode(msg, p.GetHostname(msg)); err != nil {
			log.Error("unable to encode msg ", err)
			p.reportEncodeLoss(msg)
			return
		}

		p.utilization.Stop() // Explicitly call stop here to avoid counting writing on the output channel as processing time
		p.outputChan <- msg
		forwarded = true
		p.pipelineMonitor.ReportComponentIngress(msg, metrics.StrategyTlmName, p.instanceID)
	}
}

// ResolveSourceTagFilter compiles and caches a source's effective filter. It is
// idempotent and safe for concurrent calls.
func ResolveSourceTagFilter(global *tagfilter.Filters, src *sources.LogSource) {
	// LogSources.SubscribeAll replays every source it holds, including ones AddSource
	// appended before rejecting for a nil Config.
	if src == nil || src.Config == nil {
		return
	}
	if _, resolved := src.TagFilter(); resolved {
		return
	}

	var sourceFilters *tagfilter.Filters
	var report tagfilter.Report
	if !src.Config.TagFilters.IsEmpty() {
		sourceFilters, report = src.Config.TagFilters.Compile()
	}

	// Avoid storing a non-nil interface containing a nil *Scoped.
	var resolved sources.TagFilter
	if scoped := tagfilter.NewScoped(global, sourceFilters); scoped != nil {
		resolved = scoped
	}

	if !src.SetTagFilterIfUnset(resolved) {
		return
	}

	// A malformed pattern degrades to filtering less, never blocks the source
	// from tailing; record it so it's visible on the source's status block.
	for _, rejected := range report.Rejected {
		src.Messages.AddMessage("tag_filters:rejected:"+rejected.Pattern, rejected.Reason)
	}
	for _, warning := range report.Warnings {
		log.Warnf("tag_filters for source %q: %s", src.Name, warning)
		src.Messages.AddMessage("tag_filters:warning:"+warning, warning)
	}

	globalPatterns := global.Patterns()
	sourcePatterns := sourceFilters.Patterns()
	if !globalPatterns.IsEmpty() || !sourcePatterns.IsEmpty() {
		src.RegisterInfo(statusutils.NewTagFilterInfo(
			globalPatterns.Include, globalPatterns.Exclude,
			sourcePatterns.Include, sourcePatterns.Exclude))
	}

}

// resolveTagFilter resolves the filter if the eager subscriber has not already.
func (p *Processor) resolveTagFilter(msg *message.Message) {
	if msg.Origin == nil || msg.Origin.LogSource == nil {
		return
	}
	src := msg.Origin.LogSource

	if _, resolved := src.TagFilter(); resolved {
		return
	}
	ResolveSourceTagFilter(p.tagFilters, src)
}

// filterMRFMessages applies an MRF tag to messages that should be sent to MRF
// destinations
func (p *Processor) filterMRFMessages(msg *message.Message) {
	serviceAllowlist := p.failoverConfig.failoverServiceAllowlist

	// Tag the message for failover if:
	// 1. No allowlists are configured (i.e., failover everything).
	// 2. The message service is in the service allowlist.
	if len(serviceAllowlist) == 0 {
		msg.IsMRFAllow = true
		return
	}

	_, serviceMatch := serviceAllowlist[msg.Origin.Service()]
	if serviceMatch {
		msg.IsMRFAllow = true
		return
	}
}

// errOTTLUnavailable is returned if an OTTL rule reaches a build without the
// OTTL runtime. Validation rejects such rules first, so this is a safeguard.
var errOTTLUnavailable = errors.New("OTTL processing rules are not supported by this Agent build")

// applyRedactingRules returns given a message if we should process it or not,
// it applies the change directly on the Message content.
func (p *Processor) applyRedactingRules(msg *message.Message) bool {
	keep, _ := applyProcessingRules(msg, p.processingRules)
	return keep
}

// applyProcessingRules applies processingRules and the rules of the message source to msg, in place,
// and returns false when a rule filters the message out.
func applyProcessingRules(msg *message.Message, processingRules []*config.ProcessingRule) (bool, error) {
	var content = msg.GetContent()

	// Use the internal scrubbing implementation of the Agent
	// ---------------------------

	var extraRules []*config.ProcessingRule
	if msg.Origin != nil && msg.Origin.LogSource != nil {
		extraRules = msg.Origin.LogSource.Config.ProcessingRules
	}
	var ottlContext config.OTTLContext
	// Keep cleanup outside the rule loop so the compiler can keep the defer
	// on the stack instead of allocating one deferred call for every message.
	defer func() {
		if ottlEnabled && ottlContext != nil {
			ottlContext.Release()
		}
	}()
	// Two passes: pass 0 runs every non-OTTL rule, pass 1 every OTTL rule; within a pass the global
	// rules run before the source's rules, each in written order. Regex rules therefore see the
	// content as decoded, edited only by earlier regex rules, never JSON re-serialized by an OTTL
	// edit. If the passes are ever merged back into one loop, regex rules must first take pending
	// OTTL edits from the context (Content) and reset it after a mask; bring that back together
	// with a test of a regex rule after an OTTL edit.
	for pass := range 2 {
		for _, rules := range [2][]*config.ProcessingRule{processingRules, extraRules} {
			for _, rule := range rules {
				if (rule.OTTL != "") != (pass == 1) {
					continue
				}
				if rule.OTTL != "" {
					if !ottlEnabled {
						return false, errOTTLUnavailable
					}
					if rule.OTTLProgram == nil {
						err := fmt.Errorf("OTTL processing rule %q was not compiled during logs setup", rule.Name)
						if msg.Origin != nil && msg.Origin.LogSource != nil {
							msg.Origin.LogSource.Status().Error(err)
						}
						return false, err
					}
					if ottlContext == nil {
						ottlContext = rule.OTTLProgram.NewContext(content)
					}
					result, err := rule.OTTLProgram.Evaluate(ottlContext)
					switch rule.Type {
					case config.ExcludeAtMatch:
						// Keep the message on evaluation errors; subsequent rules still apply.
						if err != nil {
							recordOTTLFailure(msg, rule, err, ottlOutcomeSkipped)
						} else if result {
							msg.RecordProcessingRule(rule.Type, rule.Name)
							return false, nil
						}
					case config.IncludeAtMatch:
						if err != nil {
							recordOTTLFailure(msg, rule, err, ottlOutcomeSkipped)
							continue
						}
						if !result {
							return false, nil
						}
						msg.RecordProcessingRule(rule.Type, rule.Name)
					case config.MaskSequences:
						if err != nil {
							// Masking is fail-closed: never forward a message that failed to mask.
							recordOTTLFailure(msg, rule, err, ottlOutcomeDropped)
							return false, nil
						}
						if result {
							msg.RecordProcessingRule(rule.Type, rule.Name)
						}
					}
					continue
				}
				// Pass 0: no OTTL rule has run yet, so there is no OTTL context and
				// content is the only copy of the message.
				switch rule.Type {
				case config.ExcludeAtMatch:
					// if this message matches, we ignore it
					if rule.Regex.Match(content) {
						msg.RecordProcessingRule(rule.Type, rule.Name)
						return false, nil
					}
				case config.IncludeAtMatch:
					// if this message doesn't match, we ignore it
					if !rule.Regex.Match(content) {
						return false, nil
					}
					msg.RecordProcessingRule(rule.Type, rule.Name)
				case config.MaskSequences:
					var matched bool
					content, matched = config.ApplyMaskSequence(content, rule)
					if matched {
						msg.RecordProcessingRule(rule.Type, rule.Name)
					}
				case config.ExcludeTruncated:
					if msg.IsTruncated {
						msg.RecordProcessingRule(rule.Type, rule.Name)
						return false, nil
					}
				case config.RemapSource:
					for _, match := range rule.Matching {
						if val, ok := msg.GetStructuredAttribute(match.Attribute); ok && val == match.Value {
							if msg.Origin != nil {
								msg.Origin.SetMappedSource(match.NewSource)
							}
							msg.RecordProcessingRule(rule.Type, rule.Name)
							break
						}
					}
				}
			}
		}
	}
	if ottlEnabled && ottlContext != nil {
		content = ottlContext.Content()
	}
	msg.SetContent(content)
	return true, nil // we want to send this message
}

// dropByQuota also returns msg's rendered bytes when it had to render them, so the caller does not render twice.
func (p *Processor) dropByQuota(msg *message.Message) (bool, []byte) {
	if p.quotaEnforcer == nil || !p.quotaEnforcer.Active() {
		return false, nil
	}
	var rendered []byte
	if _, raw := p.encoder.(*rawEncoder); raw {
		var err error
		if rendered, err = msg.Render(); err != nil {
			rendered = nil
		} else if isRFC5424Formatted(rendered) {
			// The raw encoder sends an RFC5424 line as is, without the tags, service or source a quota matches on.
			return false, rendered
		}
	}
	return p.quotaEnforcer.CheckAs(msg, msg.Hostname, func() int64 { return p.sentSize(msg, rendered) }), rendered
}

// sentSize returns the uncompressed size of msg's encoded record, excluding batch framing. Other encoders than
// JSON render and encode msg in place, so it must only be called on a message that is dropped. rendered is msg's
// rendered content, or nil to render it here.
func (p *Processor) sentSize(msg *message.Message, rendered []byte) int64 {
	if rendered == nil {
		var err error
		if rendered, err = msg.Render(); err != nil {
			return msg.Size()
		}
	}
	if j, ok := p.encoder.(*jsonEncoder); ok {
		return int64(j.encodedLen(msg, rendered, p.GetHostname(msg)))
	}
	msg.SetRendered(rendered)
	if err := p.encoder.Encode(msg, p.GetHostname(msg)); err != nil {
		return int64(len(rendered))
	}
	return int64(len(msg.GetContent()))
}

// GetHostname returns the hostname to applied the given log message
func (p *Processor) GetHostname(msg *message.Message) string {
	return hostnameFor(msg, p.hostname)
}

func hostnameFor(msg *message.Message, hostname hostnameinterface.Component) string {
	if msg.Hostname != "" {
		return msg.Hostname
	}

	if hostname == nil {
		return "unknown"
	}
	hname, err := hostname.Get(context.TODO())
	if err != nil {
		// this scenario is not likely to happen since
		// the agent cannot start without a hostname
		hname = "unknown"
	}
	return hname
}
