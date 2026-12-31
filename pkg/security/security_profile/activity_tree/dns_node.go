// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package activitytree holds activitytree related files
package activitytree

import (
	"bytes"
	"net"
	"slices"
	"time"
	"unsafe"

	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
)

const (
	// maxDNSResponseIPs is the maximum number of resolved IPs kept per DNS question. Domains behind a
	// round-robin CDN return a different answer set on every response, and DNS is the only sampled event
	// type without kernel-side deduplication, so this set would otherwise grow without bound.
	maxDNSResponseIPs = 32
	// maxDNSResponseCNames is the maximum number of CNAME targets kept per DNS question.
	maxDNSResponseCNames = 8
)

// DNSNode groups the requests of a domain name. It has no base node of its own: its requests hold the seen and
// last anomaly sent, and the DNS node exists as long as it holds a request.
type DNSNode struct {
	MatchedRules   []*model.MatchedRule
	GenerationType NodeGenerationType
	Requests       []*DNSRequestNode
}

// DNSRequestNode is one question observed for a domain, together with everything that came back
// for it. A DNSNode holds at most one of these per question type: the question type is its key.
type DNSRequestNode struct {
	NodeBase
	Question model.DNSQuestion
	Response *DNSResponseAggregate
}

// DNSResponseAggregate is what a single DNS question resolved to, unioned across every response
// observed for it. It is deliberately not a copy of one response, and deliberately not the event
// type model.DNSResponse: only what is persisted belongs here.
type DNSResponseAggregate struct {
	IPs    []net.IPNet
	CNames []string
}

// size approximates this node's heap footprint
func (dn *DNSNode) size() int64 {
	s := int64(unsafe.Sizeof(*dn))
	s += sliceBackingBytes(cap(dn.Requests), unsafe.Sizeof((*DNSRequestNode)(nil)))
	s += sliceBackingBytes(cap(dn.MatchedRules), unsafe.Sizeof((*model.MatchedRule)(nil)))
	for _, req := range dn.Requests {
		s += req.size()
	}
	return s
}

// size approximates the heap footprint of a DNS request
func (req *DNSRequestNode) size() int64 {
	s := int64(unsafe.Sizeof(*req))
	s += seenBytes(req.NodeBase)
	s += int64(len(req.Question.Name))
	s += req.Response.size()
	return s
}

// size approximates the heap footprint of an aggregated DNS response
func (ra *DNSResponseAggregate) size() int64 {
	if ra == nil {
		return 0
	}
	s := int64(unsafe.Sizeof(*ra))
	s += sliceBackingBytes(cap(ra.IPs), unsafe.Sizeof(net.IPNet{}))
	for _, ip := range ra.IPs {
		s += int64(len(ip.IP) + len(ip.Mask))
	}
	s += sliceBackingBytes(cap(ra.CNames), unsafe.Sizeof(""))
	for _, cname := range ra.CNames {
		s += int64(len(cname))
	}
	return s
}

// newDNSResponseAggregate seeds an aggregate from the first response observed for a question.
// Events are pooled and reused by the probe, so every value is copied rather than referenced.
func newDNSResponseAggregate(resp *model.DNSResponse) *DNSResponseAggregate {
	if resp == nil {
		return nil
	}
	ra := &DNSResponseAggregate{}
	ra.merge(resp)
	return ra
}

// merge unions the IPs and CNAMEs of a newly observed response into the aggregate, up to the caps
func (ra *DNSResponseAggregate) merge(resp *model.DNSResponse) {
	for _, ip := range resp.IPs {
		if len(ra.IPs) >= maxDNSResponseIPs {
			break
		}
		if !containsIPNet(ra.IPs, ip) {
			ra.IPs = append(ra.IPs, copyIPNet(ip))
		}
	}

	for _, cname := range resp.CNames {
		if len(ra.CNames) >= maxDNSResponseCNames {
			break
		}
		if !slices.Contains(ra.CNames, cname) {
			ra.CNames = append(ra.CNames, cname)
		}
	}
}

// copyIPNet returns a deep copy of an IPNet, detaching it from the event-owned backing arrays
func copyIPNet(ipNet net.IPNet) net.IPNet {
	return net.IPNet{
		IP:   append(net.IP(nil), ipNet.IP...),
		Mask: append(net.IPMask(nil), ipNet.Mask...),
	}
}

// mergeDNSResponse folds a newly observed response into the request entry at the given index.
//
// This never reports whether anything was added: newly resolved IPs are enrichment, not profile
// drift. Answers rotate on every TTL expiry for CDN and cloud endpoints, so treating them as new
// tree data would turn ordinary DNS churn into a stream of anomaly detections.
func (dn *DNSNode) mergeDNSResponse(idx int, resp *model.DNSResponse) {
	if resp == nil {
		return
	}

	if dn.Requests[idx].Response == nil {
		dn.Requests[idx].Response = newDNSResponseAggregate(resp)
		return
	}
	dn.Requests[idx].Response.merge(resp)
}

// containsIPNet returns whether the given IPNet is already present in the list
func containsIPNet(list []net.IPNet, target net.IPNet) bool {
	for _, ipNet := range list {
		if ipNet.IP.Equal(target.IP) && bytes.Equal(ipNet.Mask, target.Mask) {
			return true
		}
	}
	return false
}

// newDNSRequestEntry builds the node-owned entry for a DNS event. Events are pooled and reused by
// the probe, so nothing may be retained by reference.
func newDNSRequestEntry(event *model.DNSEvent, imageTagID uint64, timestamp time.Time) *DNSRequestNode {
	req := &DNSRequestNode{
		NodeBase: NewNodeBase(),
		Question: event.Question,
		Response: newDNSResponseAggregate(event.Response),
	}
	req.AppendImageTagID(imageTagID, timestamp)
	return req
}

// NewDNSNode returns a new DNSNode instance
func NewDNSNode(event *model.DNSEvent, evt *model.Event, rules []*model.MatchedRule, generationType NodeGenerationType, imageTagID uint64) *DNSNode {
	node := &DNSNode{
		MatchedRules:   rules,
		GenerationType: generationType,
		Requests:       []*DNSRequestNode{newDNSRequestEntry(event, imageTagID, evt.ResolveEventTime())},
	}
	return node
}

// dnsSuffixKey indexes DNS requests within a ProcessNode by their trailing suffix and question type.
type dnsSuffixKey struct {
	suffix string
	qtype  uint16
}

// dnsSuffixTagRep pairs an imageTagID with its representative DNSRequestNode for a (suffix, qtype)
// key. When any matching request for an image tag was learned without emitting an anomaly
// (lastAnomalySent == 0), that request is kept as representative so future subdomains sharing the
// suffix remain silent baseline. Otherwise, the representative tracks the most recent anomalous
// request for that image tag so cooldown re-emission continues to fire across distinct subdomains
// and survives eviction of earlier subdomains.
type dnsSuffixTagRep struct {
	tagID uint64
	rep   *DNSRequestNode
}

// dnsSuffixIndex stores a small per-(suffix, qtype) slice of tag representatives (typically 1-5
// entries, bounded by max_image_tags) to avoid per-suffix nested map allocations.
type dnsSuffixIndex struct {
	depth   int
	entries map[dnsSuffixKey][]dnsSuffixTagRep
}

func (idx *dnsSuffixIndex) indexRequest(suffix string, req *DNSRequestNode) {
	key := dnsSuffixKey{suffix: suffix, qtype: req.Question.Type}
	reps, exists := idx.entries[key]
	if !exists {
		idx.entries[key] = nil
	}
	for _, se := range req.seen {
		found := false
		for i := range reps {
			if reps[i].tagID != se.id {
				continue
			}
			found = true
			curSent, curOK := reps[i].rep.GetLastAnomalySentForImageTag(se.id)
			if !curOK {
				// Baseline (never anomalous) takes precedence over anomalous entries.
				break
			}
			reqSent, reqOK := req.GetLastAnomalySentForImageTag(se.id)
			if !reqOK || reqSent.After(curSent) {
				reps[i].rep = req
			}
			break
		}
		if !found {
			reps = append(slices.Clip(reps), dnsSuffixTagRep{tagID: se.id, rep: req})
		}
	}
	idx.entries[key] = reps
}

func (idx *dnsSuffixIndex) lookup(suffix string, qtype uint16, imageTagID uint64) (inProfile bool, forImageTag bool, rep *DNSRequestNode) {
	reps, ok := idx.entries[dnsSuffixKey{suffix: suffix, qtype: qtype}]
	if !ok {
		return false, false, nil
	}
	if imageTagID == 0 {
		return true, false, nil
	}
	for _, r := range reps {
		if r.tagID == imageTagID {
			return true, true, r.rep
		}
	}
	return true, false, nil
}

func (idx *dnsSuffixIndex) record(suffix string, req *DNSRequestNode, imageTagID uint64, replaceRep bool) {
	key := dnsSuffixKey{suffix: suffix, qtype: req.Question.Type}
	reps, exists := idx.entries[key]
	if imageTagID == 0 {
		if !exists {
			idx.entries[key] = nil
		}
		return
	}
	for i := range reps {
		if reps[i].tagID == imageTagID {
			if replaceRep {
				reps[i].rep = req
			}
			return
		}
	}
	idx.entries[key] = append(slices.Clip(reps), dnsSuffixTagRep{tagID: imageTagID, rep: req})
}

// propagateSuffixAnomaly copies a non-zero lastAnomalySent timestamp from the suffix representative
// onto req so cooldown re-emission tracks the suffix rather than resetting to learned baseline.
// It returns true when req should become the new suffix representative.
func propagateSuffixAnomaly(req, rep *DNSRequestNode, imageTagID uint64) bool {
	if rep == nil || imageTagID == 0 {
		return false
	}
	if repSent, ok := rep.GetLastAnomalySentForImageTag(imageTagID); ok {
		req.RecordAnomalySentForImageTag(imageTagID, repSent)
		return true
	}
	return false
}

// dnsFilterSubdomains returns the last maxDepth dot-separated labels of name,
// or name unchanged when maxDepth <= 0 or name has at most maxDepth labels.
func dnsFilterSubdomains(name string, maxDepth int) string {
	if maxDepth <= 0 {
		return name
	}
	dots := 0
	for i := len(name) - 1; i >= 0; i-- {
		if name[i] == '.' {
			dots++
			if dots == maxDepth {
				return name[i+1:]
			}
		}
	}
	return name
}

// evictBefore runs the eviction tick on the requests of the DNS node: each one loses the image tags whose last seen
// is before the given timestamp, and is removed once it has none left. Returns whether the DNS node has to be
// removed, because it holds no request anymore, whether any request or image tag was removed, and the bytes freed by
// the requests it removed: when the node has to be removed, the caller adds the size it has left.
func (dn *DNSNode) evictBefore(before time.Time) (bool, bool, int64) {
	sizeBefore := dn.size()
	modified := false
	dn.Requests = slices.DeleteFunc(dn.Requests, func(req *DNSRequestNode) bool {
		if req.EvictBeforeTimestamp(before) > 0 {
			modified = true
		}
		if req.SeenIsEmpty() {
			modified = true
			return true
		}
		return false
	})
	return len(dn.Requests) == 0, modified, sizeBefore - dn.size()
}

// evictImageTag removes the image tag from the requests of the DNS node. Returns whether the DNS node has to be
// removed, because it holds no request anymore, whether any request held the tag, and the bytes freed by the requests
// it removed: when the node has to be removed, the caller adds the size it has left.
func (dn *DNSNode) evictImageTag(imageTagID uint64) (bool, bool, int64) {
	sizeBefore := dn.size()
	modified := false
	dn.Requests = slices.DeleteFunc(dn.Requests, func(req *DNSRequestNode) bool {
		if req.HasImageTag(imageTagID) {
			modified = true
		}
		return req.EvictImageTag(imageTagID)
	})
	return len(dn.Requests) == 0, modified, sizeBefore - dn.size()
}
