// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build trivy

package host

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"

	"github.com/DataDog/agent-payload/v5/cyclonedx_v1_4"
	ftypes "github.com/aquasecurity/trivy/pkg/fanal/types"
	securejoin "github.com/cyphar/filepath-securejoin"

	"github.com/DataDog/datadog-agent/comp/core/config"
	"github.com/DataDog/datadog-agent/comp/core/workloadmeta/collectors/sbomutil"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/sbom"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/option"
	"github.com/DataDog/datadog-agent/pkg/util/trivy"
)

// ErrNothingFound is the error of a host scan that finds no OS package where a
// dpkg, rpm or apk database should list some.
var ErrNothingFound = fmt.Errorf("%w: found no OS package", sbom.ErrScanNotSupported)

// Collector defines a host collector
type Collector struct {
	trivyCollector *trivy.Collector
	resChan        chan sbom.ScanResult
	opts           sbom.ScanOptions

	closed bool

	// timedOut is set once an application scan of the host ran out of time.
	timedOut atomic.Bool
}

// Init initialize the host collector
func (c *Collector) Init(cfg config.Component, _ option.Option[workloadmeta.Component]) error {
	trivyCollector, err := trivy.GetGlobalCollector(cfg)
	if err != nil {
		return err
	}
	c.trivyCollector = trivyCollector
	c.opts = sbom.ScanOptionsFromConfigForHosts(cfg)
	c.opts.Products = true
	return nil
}

// Scan performs a scan
func (c *Collector) Scan(ctx context.Context, request sbom.ScanRequest) sbom.ScanResult {
	path := request.ID() // for host request, ID == path
	log.Infof("host scan request [%v]", path)

	opts := c.opts
	opts.AfterTimeout = c.timedOut.Load()
	report, err := c.trivyCollector.ScanFilesystem(ctx, path, opts, true)
	if err == nil {
		// The report stays with the error: the scanner reads a timeout in it.
		err = nothingFound(path, report.ToCycloneDX())
	}
	return sbom.ScanResult{
		Error:            err,
		Report:           report,
		GenerationMethod: "filesystem",
	}
}

// databaseFamilies lists the OS families that keep their packages in a dpkg,
// rpm or apk database. CoreOS is Container Linux: Fedora CoreOS reports fedora.
var databaseFamilies = []ftypes.OSType{
	ftypes.Alpine, ftypes.Chainguard, ftypes.MinimOS, ftypes.Wolfi,
	ftypes.Debian, ftypes.Echo, ftypes.Ubuntu,
	ftypes.Alma, ftypes.Amazon, ftypes.Azure, ftypes.CBLMariner, ftypes.CentOS,
	ftypes.CentOSStream, ftypes.Fedora, ftypes.OpenSUSE, ftypes.OpenSUSELeap,
	ftypes.OpenSUSETumbleweed, ftypes.Oracle, ftypes.Photon, ftypes.RedHat,
	ftypes.Rocky, ftypes.SLEMicro, ftypes.SLES,
}

// databaseIDs lists the os-release IDs of the same distributions, in ID or
// ID_LIKE. Trivy names Debian, Ubuntu and Amazon Linux from other files.
var databaseIDs = []string{
	"almalinux", "alpine", "amzn", "azurelinux", "centos", "chainguard", "debian",
	"fedora", "mariner", "ol", "opensuse", "photon", "rhel", "rocky", "sles",
	"suse", "ubuntu", "wolfi",
}

// nothingFound fails the scan of root whose SBOM, bom, lists no OS package,
// when root holds a databaseFamilies distribution or no readable os-release.
func nothingFound(root string, bom *cyclonedx_v1_4.Bom) error {
	if sbomutil.HasOSPackage(bom) {
		return nil
	}
	var family string
	for _, c := range bom.GetComponents() {
		if c.GetType() == cyclonedx_v1_4.Classification_CLASSIFICATION_OPERATING_SYSTEM {
			family = c.GetName()
		}
	}
	if family != "" {
		// Trivy names the OS "none" when it reads packages it cannot place.
		if slices.Contains(databaseFamilies, ftypes.OSType(family)) {
			return fmt.Errorf("%w of %s under %s", ErrNothingFound, family, root)
		}
		return nil
	}
	id, err := releaseID(root)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("%w under %s, which holds no os-release file", ErrNothingFound, root)
	case err != nil:
		return fmt.Errorf("%w under %s: %w", ErrNothingFound, root, err)
	case id != "":
		return fmt.Errorf("%w of %s under %s", ErrNothingFound, id, root)
	}
	return nil
}

// maxOSRelease bounds the read of an os-release file, a few hundred bytes on
// every distribution.
const maxOSRelease = 64 << 10

// releaseID returns the first word of ID and ID_LIKE in the os-release of root
// that databaseIDs lists, or "". It fails with fs.ErrNotExist when root has none.
func releaseID(root string) (string, error) {
	data, err := readOSRelease(root, "etc/os-release")
	if err != nil {
		lib, libErr := readOSRelease(root, "usr/lib/os-release")
		switch {
		case libErr == nil:
			data, err = lib, nil
		case errors.Is(err, fs.ErrNotExist):
			err = libErr
		}
	}
	if err != nil {
		return "", err
	}

	var id string
	var like []string
	for line := range strings.Lines(string(data)) {
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		value = strings.Trim(strings.TrimSpace(value), `"'`)
		switch strings.TrimSpace(key) {
		case "ID":
			id = value
		case "ID_LIKE":
			like = strings.Fields(value)
		}
	}
	for _, word := range append([]string{id}, like...) {
		if slices.Contains(databaseIDs, word) {
			return word, nil
		}
	}
	return "", nil
}

// readOSRelease reads name, a regular file of root, with its links resolved
// inside root as a chroot would, since NixOS links os-release absolutely.
func readOSRelease(root, name string) ([]byte, error) {
	path, err := securejoin.SecureJoin(root, name)
	if err != nil {
		return nil, err
	}
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return nil, err
	}
	r, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	// O_NONBLOCK keeps the open of a FIFO from waiting for a writer.
	f, err := r.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s: not a regular file", path)
	}
	return io.ReadAll(io.LimitReader(f, maxOSRelease))
}

// ScanOSOnly makes the later scans of the host read its OS packages alone,
// until the Agent restarts: its application scan ran out of time, and the
// next one would too.
func (c *Collector) ScanOSOnly() {
	if !c.timedOut.Swap(true) {
		log.Warnf("The application scan of the host ran out of time: the host SBOM lists its OS packages alone until the Agent restarts")
	}
}

// RecordResult keeps result, the result of a scan that the scanner's queue
// ran, for flares. The Windows collector reads the host from WMI fast enough
// for a flare to scan it.
func (c *Collector) RecordResult(result sbom.ScanResult) {
	if err := recordScan(result); err != nil {
		log.Debugf("unable to keep the host SBOM for flares: %v", err)
	}
}
