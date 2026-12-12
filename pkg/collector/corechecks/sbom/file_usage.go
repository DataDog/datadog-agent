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

	"github.com/DataDog/datadog-agent/pkg/sbom"
	"github.com/DataDog/datadog-agent/pkg/sbom/usage"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// maxPendingFileUsage bounds the reports that wait for the image of their
// workload.
const maxPendingFileUsage = 1024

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
// that image, and returns the images that took one.
func (p *processor) resolvePendingFileUsage() map[string]struct{} {
	var resolved map[string]struct{}
	for key, report := range p.pendingFileUsage {
		imgID := p.fileUsageImage(report)
		if imgID == "" {
			continue
		}
		delete(p.pendingFileUsage, key)
		p.attachFileUsage(imgID, key, report)
		if resolved == nil {
			resolved = make(map[string]struct{})
		}
		resolved[imgID] = struct{}{}
	}
	return resolved
}

// fileUsageImage returns the ID of the image that report covers, "" while
// unknown: the image report names, else the image of one of its containers.
// Either can name the image by a repo digest.
func (p *processor) fileUsageImage(report *usage.Report) string {
	if report.ImageID != "" {
		if imgID := p.resolveImageID(report.ImageID); p.imageKnown(imgID) {
			return imgID
		}
	}
	for _, id := range report.ContainerIDs {
		ctr, err := p.workloadmetaStore.GetContainer(id)
		if err != nil || ctr.Image.ID == "" {
			continue
		}
		if imgID := p.resolveImageID(ctr.Image.ID); p.imageKnown(imgID) {
			return imgID
		}
	}
	return ""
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
// workloads merged, those of its containers gone included, nil without any.
func (p *processor) imageFileUsageOf(imgID string) *usage.Report {
	reports := slices.Collect(maps.Values(p.imageFileUsage[imgID]))
	if gone := p.goneFileUsage[imgID]; gone != nil {
		reports = append(reports, gone)
	}
	return usage.Merge(reports...)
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

// forgetContainerFileUsage drops the report of the container id, once it goes
// away. The report an image took stays in the usage of that image, as the
// report of an image stays until the image goes.
func (p *processor) forgetContainerFileUsage(id string) {
	key := sbom.UsageKey{Kind: usage.KeyContainer, ID: id}
	delete(p.pendingFileUsage, key)
	if imgID, ok := p.fileUsageImages[key]; ok {
		delete(p.fileUsageImages, key)
		if report := p.imageFileUsage[imgID][key]; report != nil {
			delete(p.imageFileUsage[imgID], key)
			p.goneFileUsage[imgID] = usage.Merge(p.goneFileUsage[imgID], report)
		}
	}
	if p.usageStream != nil {
		p.usageStream.Forget(key)
	}
}

// fileUsageWindowOpen reports whether, at now, report was recorded for less
// than window, as UsageWindowOpen does for the SBOM that carries it.
func fileUsageWindowOpen(report *usage.Report, now time.Time, window time.Duration) bool {
	return report.ObservedSince != 0 && now.Sub(time.Unix(report.ObservedSince, 0)) < window
}
