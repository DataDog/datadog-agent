// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

//go:build linux && bpf

package ssluprobes

import (
	"slices"

	manager "github.com/DataDog/ebpf-manager"

	"github.com/DataDog/datadog-agent/pkg/network/config"
	"github.com/DataDog/datadog-agent/pkg/network/ebpf/probes"
)

// OpenSSLUProbes is the list of uprobes installed by the ssluprobes attacher
var OpenSSLUProbes = append([]probes.ProbeFuncName{
	probes.SSLDoHandshakeProbe,
	probes.SSLDoHandshakeRetprobe,
	probes.SSLReadProbe,
	probes.SSLReadRetprobe,
	probes.SSLReadExProbe,
	probes.SSLReadExRetprobe,
	probes.SSLWriteProbe,
	probes.SSLWriteRetprobe,
	probes.SSLWriteExProbe,
	probes.SSLWriteExRetprobe,
	probes.I2DX509Probe,
	probes.I2DX509Retprobe,
}, peerCertUProbes...)

// notPeerCertLoaderUProbes trace the libcrypto functions that decode certificates which are not the
// peer's, as uprobe and uretprobe pairs. X509_verify_cert comes first: it is attached with d2i_X509.
var notPeerCertLoaderUProbes = [][2]probes.ProbeFuncName{
	{probes.X509VerifyCertProbe, probes.X509VerifyCertRetprobe},
	{probes.PEMASN1ReadBioProbe, probes.PEMASN1ReadBioRetprobe},
	{probes.PEMReadBioX509Probe, probes.PEMReadBioX509Retprobe},
	{probes.PEMReadBioX509AuxProbe, probes.PEMReadBioX509AuxRetprobe},
	{probes.PEMX509InfoReadBioProbe, probes.PEMX509InfoReadBioRetprobe},
	{probes.PEMX509InfoReadBioExProbe, probes.PEMX509InfoReadBioExRetprobe},
}

// sslNotPeerCertLoaderUProbes are notPeerCertLoaderUProbes in libssl
var sslNotPeerCertLoaderUProbes = [][2]probes.ProbeFuncName{
	{probes.SSLUseCertificateASN1Probe, probes.SSLUseCertificateASN1Retprobe},
	{probes.SSLCTXUseCertificateASN1Probe, probes.SSLCTXUseCertificateASN1Retprobe},
}

// peerCertUProbes are the probes that collect the certificates received from the peer
var peerCertUProbes = func() []probes.ProbeFuncName {
	funcs := []probes.ProbeFuncName{probes.D2IX509Probe, probes.SSLFreeProbe}
	for _, pair := range append(slices.Clone(notPeerCertLoaderUProbes), sslNotPeerCertLoaderUProbes...) {
		funcs = append(funcs, pair[0], pair[1])
	}
	return funcs
}()

// IsProbeUsed reports whether the cert collection configuration loads the given OpenSSLUProbes probe
func IsProbeUsed(cfg *config.Config, funcName probes.ProbeFuncName) bool {
	if !cfg.EnableCertCollection || !slices.Contains(OpenSSLUProbes, funcName) {
		return false
	}
	return cfg.EnablePeerCertCollection || !slices.Contains(peerCertUProbes, funcName)
}

// GetSchedExitProbeSSL gets the tracepoint probe used to clean up dead PIDs
func GetSchedExitProbeSSL() *manager.Probe {
	return &manager.Probe{
		ProbeIdentificationPair: IDPairFromFuncName(probes.RawTracepointSchedProcessExit),
		TracepointName:          "sched_process_exit",
	}
}

// CNMModuleName is the name of the CNM module, which is used for attaching uprobes
const CNMModuleName = "cnm"

// CNMTLSAttacherName is the name of the CNM TLS uprobe attacher
const CNMTLSAttacherName = "cnm-ssl"

const probeUID = "ssl-certs"

// IDPairFromFuncName creates an ebpf manager ProbeIdentificationPair for the given function
func IDPairFromFuncName(funcName probes.ProbeFuncName) manager.ProbeIdentificationPair {
	return manager.ProbeIdentificationPair{
		UID:          probeUID,
		EBPFFuncName: funcName,
	}
}
