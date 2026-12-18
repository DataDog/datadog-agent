// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build trivy || windows

package sbom

import (
	"maps"
	"slices"
	"time"

	"github.com/hashicorp/golang-lru/v2/simplelru"

	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/sbom"
	"github.com/DataDog/datadog-agent/pkg/sbom/usage"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// maxPendingFileUsage bounds the reports that wait for the image of their
// workload, and the containers gone whose image the check remembers.
const maxPendingFileUsage = 1024

// maxTruncatedImages bounds the images whose usage reads truncated.
const maxTruncatedImages = 4 * maxPendingFileUsage

// maxFileUsageKeys bounds the keys of the reports the check keeps, as
// maxUsageKeys bounds those of the usage stream.
var maxFileUsageKeys = 1 << 19

// fileUsageChanged returns the channel that receives a value when a report of
// the files that ran arrives, nil without a stream.
func (p *processor) fileUsageChanged() <-chan struct{} {
	if p.usageStream == nil {
		return nil
	}
	return p.usageStream.Changed()
}

// processFileUsage takes the reports of the files that ran that arrived since
// the last call. The report of the host goes into the host scans. The report
// of a workload of an image goes into the SBOM of the image, which goes out
// again, or out of its wait. A report whose image is unknown yet waits for it.
func (p *processor) processFileUsage() {
	if p.usageStream == nil {
		return
	}
	for _, key := range p.usageStream.TakeChanged() {
		report := p.usageStream.Report(key)
		switch {
		case report == nil:
			delete(p.pendingFileUsage, key)
		case key.Kind == usage.KeyHost:
			p.processHostFileUsage(report)
		default:
			p.addPendingFileUsage(key, report)
		}
	}
	if resolved := p.resolvePendingFileUsage(); len(resolved) > 0 {
		p.sendImages(resolved, runningImages(p.workloadmetaStore), nil)
	}
}

// addPendingFileUsage keeps report, of the workload key, until its image is
// known. At the bound, one of the reports already waiting goes.
func (p *processor) addPendingFileUsage(key sbom.UsageKey, report *usage.Report) {
	if _, waiting := p.pendingFileUsage[key]; !waiting && len(p.pendingFileUsage) >= maxPendingFileUsage {
		for dropped := range p.pendingFileUsage {
			log.Debugf("Dropping the usage report of %v, waiting for its image", dropped)
			delete(p.pendingFileUsage, dropped)
			break
		}
	}
	p.pendingFileUsage[key] = report
}

// processHostFileUsage records report, the report of the files that ran on the
// host, for the host scans to carry, as processHostUsage does for a report of
// packages.
func (p *processor) processHostFileUsage(report *usage.Report) {
	log.Debugf("processing host file usage report of %d keys", len(report.Keys))

	p.hostFileUsage = report
	p.hostCache = ""

	if held := p.hostHeld; held != nil {
		p.hostHeld = nil
		p.sendHostScanResult(*held)
		return
	}

	if p.hostSentWithoutUsage {
		p.hostSentWithoutUsage = false
		p.triggerHostScan()
	}
}

// resolvePendingFileUsage hands each waiting report whose image is known to
// that image, and returns the images that took one. The report of a container
// that went away joins the usage its image keeps of its containers gone.
func (p *processor) resolvePendingFileUsage() map[string]struct{} {
	var resolved map[string]struct{}
	for key, report := range p.pendingFileUsage {
		imgID := p.fileUsageImage(report)
		if imgID == "" {
			continue
		}
		delete(p.pendingFileUsage, key)
		if key.Kind == usage.KeyContainer && p.goneImage(key.ID) != "" {
			p.goneFileUsage[imgID] = usage.Merge(p.goneFileUsage[imgID], report)
			if p.usageStream != nil {
				p.usageStream.Forget(key)
			}
		} else {
			p.attachFileUsage(imgID, key, report)
		}
		if resolved == nil {
			resolved = make(map[string]struct{})
		}
		resolved[imgID] = struct{}{}
	}
	p.boundFileUsage()
	return resolved
}

// boundFileUsage drops usage until the image and container reports hold at
// most maxFileUsageKeys keys, or only the live reports of running images.
func (p *processor) boundFileUsage() {
	total := 0
	for _, reports := range p.imageFileUsage {
		for _, report := range reports {
			total += len(report.Keys)
		}
	}
	for _, report := range p.goneFileUsage {
		total += len(report.Keys)
	}
	for _, report := range p.pendingFileUsage {
		total += len(report.Keys)
	}
	if total <= maxFileUsageKeys {
		return
	}

	images := make(map[string]struct{}, len(p.imageFileUsage)+len(p.goneFileUsage))
	for imgID := range p.imageFileUsage {
		images[imgID] = struct{}{}
	}
	for imgID := range p.goneFileUsage {
		images[imgID] = struct{}{}
	}
	for imgID := range images {
		if total <= maxFileUsageKeys {
			return
		}
		if !p.imageKnown(imgID) {
			total -= p.dropImageFileUsage(imgID)
		}
	}
	for key, report := range p.pendingFileUsage {
		if total <= maxFileUsageKeys {
			return
		}
		delete(p.pendingFileUsage, key)
		total -= len(report.Keys)
	}
	running := runningImages(p.workloadmetaStore)
	for imgID := range images {
		if total <= maxFileUsageKeys {
			return
		}
		if img, err := p.workloadmetaStore.GetImage(imgID); err != nil || !imageInUse(img, running) {
			total -= p.dropImageFileUsage(imgID)
		}
	}
	for imgID, gone := range p.goneFileUsage {
		if total <= maxFileUsageKeys {
			return
		}
		total -= len(gone.Keys)
		p.dropGoneFileUsage(imgID)
	}
}

// dropGoneFileUsage drops the usage that the image imgID keeps of its
// containers gone, and marks its usage truncated.
func (p *processor) dropGoneFileUsage(imgID string) {
	delete(p.goneFileUsage, imgID)
	p.markTruncated(imgID)
}

// markTruncated marks the usage of the image imgID truncated, as the reports
// it lost may have named what the reports it keeps or gets later miss.
func (p *processor) markTruncated(imgID string) {
	if p.truncatedImages == nil {
		p.truncatedImages, _ = simplelru.NewLRU[string, struct{}](maxTruncatedImages, nil)
	}
	p.truncatedImages.Add(imgID, struct{}{})
}

// dropImageFileUsage drops the usage of the image imgID, in the stream too,
// marks it truncated, and returns the keys it held.
func (p *processor) dropImageFileUsage(imgID string) int {
	dropped := 0
	for key, report := range p.imageFileUsage[imgID] {
		dropped += len(report.Keys)
		delete(p.fileUsageImages, key)
		if p.usageStream != nil {
			p.usageStream.Forget(key)
		}
	}
	_, live := p.imageFileUsage[imgID]
	delete(p.imageFileUsage, imgID)
	if gone := p.goneFileUsage[imgID]; gone != nil {
		dropped += len(gone.Keys)
		p.dropGoneFileUsage(imgID)
	} else if live {
		p.markTruncated(imgID)
	}
	return dropped
}

// fileUsageImage returns the ID of the image that report covers, "" while
// unknown: the image report names, else the image of one of its containers,
// running or gone. Either can name the image by a repo digest.
func (p *processor) fileUsageImage(report *usage.Report) string {
	if report.ImageID != "" {
		if imgID := p.resolveImageID(report.ImageID); p.imageKnown(imgID) {
			return imgID
		}
	}
	for _, id := range report.ContainerIDs {
		image := p.goneImage(id)
		if ctr, err := p.workloadmetaStore.GetContainer(id); err == nil {
			image = ctr.Image.ID
		}
		if image == "" {
			continue
		}
		if imgID := p.resolveImageID(image); p.imageKnown(imgID) {
			return imgID
		}
	}
	return ""
}

// goneImage returns the image of the container id, which went away, "" when
// unknown.
func (p *processor) goneImage(id string) string {
	if p.goneContainers == nil {
		return ""
	}
	image, _ := p.goneContainers.Peek(id)
	return image
}

// imageKnown reports whether workloadmeta holds the image imgID.
func (p *processor) imageKnown(imgID string) bool {
	_, err := p.workloadmetaStore.GetImage(imgID)
	return err == nil
}

// attachFileUsage records report, the latest report of the workload key, as
// usage of the image imgID.
func (p *processor) attachFileUsage(imgID string, key sbom.UsageKey, report *usage.Report) {
	if old, ok := p.fileUsageImages[key]; ok && old != imgID {
		delete(p.imageFileUsage[old], key)
	}
	reports := p.imageFileUsage[imgID]
	if reports == nil {
		reports = make(map[sbom.UsageKey]*usage.Report)
		p.imageFileUsage[imgID] = reports
	}
	reports[key] = report
	p.fileUsageImages[key] = imgID
}

// imageFileUsageOf returns the usage of the image imgID, the reports of its
// workloads merged, those of its containers gone included, nil without any. It
// reads truncated once boundFileUsage dropped some of its usage.
func (p *processor) imageFileUsageOf(imgID string) *usage.Report {
	reports := slices.Collect(maps.Values(p.imageFileUsage[imgID]))
	if gone := p.goneFileUsage[imgID]; gone != nil {
		reports = append(reports, gone)
	}
	merged := usage.Merge(reports...)
	if merged == nil || p.truncatedImages == nil {
		return merged
	}
	if _, truncated := p.truncatedImages.Get(imgID); !truncated {
		return merged
	}
	truncated := *merged
	truncated.Truncated = true
	return &truncated
}

// sendImages sends the SBOM of each image of imgIDs that sent leaves out, as
// running gives the images in use, and adds the image to sent.
func (p *processor) sendImages(imgIDs map[string]struct{}, running map[string]struct{}, sent map[string]struct{}) {
	for imgID := range imgIDs {
		if _, done := sent[imgID]; done {
			continue
		}
		img, err := p.workloadmetaStore.GetImage(imgID)
		if err != nil {
			continue
		}
		p.processImageSBOM(img, running)
		if sent != nil {
			sent[imgID] = struct{}{}
		}
	}
}

// forgetContainerFileUsage moves the report of the container ctr, which went
// away, into the usage its image keeps of its containers gone, until the image
// goes. The image of ctr stays known to a report of ctr that waits or arrives
// later, as system-probe sends the last report of a container once it ended.
// A waiting report of a container of unknown image goes.
func (p *processor) forgetContainerFileUsage(ctr *workloadmeta.Container) {
	key := sbom.UsageKey{Kind: usage.KeyContainer, ID: ctr.ID}
	if ctr.Image.ID != "" {
		if p.goneContainers == nil {
			p.goneContainers, _ = simplelru.NewLRU[string, string](maxPendingFileUsage, nil)
		}
		p.goneContainers.Add(ctr.ID, ctr.Image.ID)
	} else {
		delete(p.pendingFileUsage, key)
	}
	if imgID, ok := p.fileUsageImages[key]; ok {
		delete(p.fileUsageImages, key)
		if report := p.imageFileUsage[imgID][key]; report != nil {
			delete(p.imageFileUsage[imgID], key)
			p.goneFileUsage[imgID] = usage.Merge(p.goneFileUsage[imgID], report)
		}
	}
	if p.usageStream != nil {
		// The last report of the container can be in the stream, not taken
		// yet, and it goes to the image as a report that arrives later does.
		if latest := p.usageStream.Report(key); latest != nil && ctr.Image.ID != "" {
			p.pendingFileUsage[key] = latest
		}
		p.usageStream.Forget(key)
	}
}

// fileUsageWindowOpen reports whether, at now, report was recorded for less
// than window, as UsageWindowOpen does for the SBOM that carries it.
func fileUsageWindowOpen(report *usage.Report, now time.Time, window time.Duration) bool {
	return report.ObservedSince != 0 && now.Sub(time.Unix(report.ObservedSince, 0)) < window
}
