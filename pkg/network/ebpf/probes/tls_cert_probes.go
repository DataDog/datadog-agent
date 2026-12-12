// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

//go:build linux && bpf

package probes

const (
	// state machine probes -- within these functions, the TLS handshake can occur

	// SSLDoHandshakeProbe traces SSL_do_handshake
	SSLDoHandshakeProbe ProbeFuncName = "uprobe__SSL_do_handshake"
	// SSLDoHandshakeRetprobe traces the return of SSL_do_handshake
	SSLDoHandshakeRetprobe ProbeFuncName = "uretprobe__SSL_do_handshake"
	// SSLReadProbe traces SSL_read
	SSLReadProbe ProbeFuncName = "uprobe__SSL_read"
	// SSLReadRetprobe traces the return of SSL_read
	SSLReadRetprobe ProbeFuncName = "uretprobe__SSL_read"
	// SSLReadExProbe traces SSL_read_ex
	SSLReadExProbe ProbeFuncName = "uprobe__SSL_read_ex"
	// SSLReadExRetprobe traces the return of SSL_read_ex
	SSLReadExRetprobe ProbeFuncName = "uretprobe__SSL_read_ex"
	// SSLWriteProbe traces SSL_write
	SSLWriteProbe ProbeFuncName = "uprobe__SSL_write"
	// SSLWriteRetprobe traces the return of SSL_write
	SSLWriteRetprobe ProbeFuncName = "uretprobe__SSL_write"
	// SSLWriteExProbe traces SSL_write_ex
	SSLWriteExProbe ProbeFuncName = "uprobe__SSL_write_ex"
	// SSLWriteExRetprobe traces the return of SSL_write_ex
	SSLWriteExRetprobe ProbeFuncName = "uretprobe__SSL_write_ex"

	// cert serialization probes -- these catch the actual certificate data

	// I2DX509Probe traces i2d_X509
	I2DX509Probe ProbeFuncName = "uprobe__i2d_X509"
	// I2DX509Retprobe traces the return of i2d_X509
	I2DX509Retprobe ProbeFuncName = "uretprobe__i2d_X509"
	// D2IX509Probe traces d2i_X509, which decodes the certificates received from the peer
	D2IX509Probe ProbeFuncName = "uprobe__d2i_X509"

	// functions that decode certificates which are not the peer's, inside which d2i_X509 is ignored

	// X509VerifyCertProbe traces X509_verify_cert, which can load trust store certificates
	X509VerifyCertProbe ProbeFuncName = "uprobe__X509_verify_cert"
	// X509VerifyCertRetprobe traces the return of X509_verify_cert
	X509VerifyCertRetprobe ProbeFuncName = "uretprobe__X509_verify_cert"
	// PEMASN1ReadBioProbe traces PEM_ASN1_read_bio, which PEM certificate file loads go through
	PEMASN1ReadBioProbe ProbeFuncName = "uprobe__PEM_ASN1_read_bio"
	// PEMASN1ReadBioRetprobe traces the return of PEM_ASN1_read_bio
	PEMASN1ReadBioRetprobe ProbeFuncName = "uretprobe__PEM_ASN1_read_bio"
	// PEMReadBioX509Probe traces PEM_read_bio_X509
	PEMReadBioX509Probe ProbeFuncName = "uprobe__PEM_read_bio_X509"
	// PEMReadBioX509Retprobe traces the return of PEM_read_bio_X509
	PEMReadBioX509Retprobe ProbeFuncName = "uretprobe__PEM_read_bio_X509"
	// PEMReadBioX509AuxProbe traces PEM_read_bio_X509_AUX, used by certificate chain and trust store loads
	PEMReadBioX509AuxProbe ProbeFuncName = "uprobe__PEM_read_bio_X509_AUX"
	// PEMReadBioX509AuxRetprobe traces the return of PEM_read_bio_X509_AUX
	PEMReadBioX509AuxRetprobe ProbeFuncName = "uretprobe__PEM_read_bio_X509_AUX"
	// PEMX509InfoReadBioProbe traces PEM_X509_INFO_read_bio, used by CA file loads
	PEMX509InfoReadBioProbe ProbeFuncName = "uprobe__PEM_X509_INFO_read_bio"
	// PEMX509InfoReadBioRetprobe traces the return of PEM_X509_INFO_read_bio
	PEMX509InfoReadBioRetprobe ProbeFuncName = "uretprobe__PEM_X509_INFO_read_bio"
	// PEMX509InfoReadBioExProbe traces PEM_X509_INFO_read_bio_ex (OpenSSL 3.0+)
	PEMX509InfoReadBioExProbe ProbeFuncName = "uprobe__PEM_X509_INFO_read_bio_ex"
	// PEMX509InfoReadBioExRetprobe traces the return of PEM_X509_INFO_read_bio_ex
	PEMX509InfoReadBioExRetprobe ProbeFuncName = "uretprobe__PEM_X509_INFO_read_bio_ex"
	// SSLUseCertificateASN1Probe traces SSL_use_certificate_ASN1, which loads a DER certificate
	SSLUseCertificateASN1Probe ProbeFuncName = "uprobe__SSL_use_certificate_ASN1"
	// SSLUseCertificateASN1Retprobe traces the return of SSL_use_certificate_ASN1
	SSLUseCertificateASN1Retprobe ProbeFuncName = "uretprobe__SSL_use_certificate_ASN1"
	// SSLCTXUseCertificateASN1Probe traces SSL_CTX_use_certificate_ASN1, which loads a DER certificate
	SSLCTXUseCertificateASN1Probe ProbeFuncName = "uprobe__SSL_CTX_use_certificate_ASN1"
	// SSLCTXUseCertificateASN1Retprobe traces the return of SSL_CTX_use_certificate_ASN1
	SSLCTXUseCertificateASN1Retprobe ProbeFuncName = "uretprobe__SSL_CTX_use_certificate_ASN1"
	// SSLFreeProbe traces SSL_free, which drops the flights a handshake left unreported
	SSLFreeProbe ProbeFuncName = "uprobe__SSL_free"

	// cleanup probes

	// RawTracepointSchedProcessExit traces process exit to clean up old pids from maps
	RawTracepointSchedProcessExit ProbeFuncName = "raw_tracepoint__sched_process_exit_ssl_cert"
)

const (
	// SSLCertsStatemArgsMap is the map storing the SSL handle,
	// for functions that enter the SSL state machine
	SSLCertsStatemArgsMap BPFMapName = "ssl_certs_statem_args"

	// SSLCertsI2DX509ArgsMap stores the out parameter that i2d_X509 writes its result to
	SSLCertsI2DX509ArgsMap BPFMapName = "ssl_certs_i2d_X509_args"

	// SSLCertsNotPeerDepthMap counts, per thread, the nesting of functions that decode certificates
	// which are not the peer's
	SSLCertsNotPeerDepthMap BPFMapName = "ssl_certs_not_peer_depth"

	// SSLHandshakeStateMap associates an SSL handle with certificate data and a kernel socket.
	SSLHandshakeStateMap BPFMapName = "ssl_handshake_state"

	// SSLCertInfoMap associates cert IDs with certificate data
	SSLCertInfoMap BPFMapName = "ssl_cert_info"

	// SSLCertLastSeenMap holds when each cert ID was last published or seen by userspace
	SSLCertLastSeenMap BPFMapName = "ssl_cert_last_seen"

	// SSLPeerHandshakeStateMap is SSLHandshakeStateMap for the certificates received from the peer
	SSLPeerHandshakeStateMap BPFMapName = "ssl_peer_handshake_state"

	// SSLPeerCertInfoMap is SSLCertInfoMap for the certificates received from the peer
	SSLPeerCertInfoMap BPFMapName = "ssl_peer_cert_info"

	// SSLPeerCertLastSeenMap is SSLCertLastSeenMap for the certificates received from the peer
	SSLPeerCertLastSeenMap BPFMapName = "ssl_peer_cert_last_seen"

	// SSLCertScratchMap is per-CPU scratch space for parsing certificates
	SSLCertScratchMap BPFMapName = "ssl_cert_scratch"
)
