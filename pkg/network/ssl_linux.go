// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

//go:build linux && bpf

package network

import (
	"encoding/hex"
	"time"

	netebpf "github.com/DataDog/datadog-agent/pkg/network/ebpf"
)

// FromCertItem converts the ebpf CertItem struct into go CertInfo
func (ci *CertInfo) FromCertItem(certItem *netebpf.CertItem) {
	ci.SerialNumber = hex.EncodeToString(certItem.Serial.Data[:min(int(certItem.Serial.Len), len(certItem.Serial.Data))])
	ci.Domain = string(certItem.Domain.Data[:min(int(certItem.Domain.Len), len(certItem.Domain.Data))])

	ci.Validity.FromCertValidity(&certItem.Validity)
	ci.Algorithms = fromCertAlgs(&certItem.Algs)

	ci.IssuerAKI = keyIDHex(&certItem.Aki)
	ci.ChainTopAKI = keyIDHex(&certItem.Top_aki)
	ci.ChainDepth = certItem.Chain_depth
	for i := 0; i < min(int(certItem.Chain_depth), len(ci.Chain), len(certItem.Ca_algs)); i++ {
		ci.Chain[i] = fromCertAlgs(&certItem.Ca_algs[i])
	}
}

func keyIDHex(keyID *netebpf.CertKeyID) string {
	return hex.EncodeToString(keyID.Data[:min(int(keyID.Len), len(keyID.Data))])
}

func oidBytes(oid *netebpf.CertOID) []byte {
	return oid.Data[:min(int(oid.Len), len(oid.Data))]
}

func fromCertAlgs(algs *netebpf.CertAlgs) CertAlgorithms {
	return certAlgorithmsFromOIDs(oidBytes(&algs.Key_algorithm), oidBytes(&algs.Key_params), oidBytes(&algs.Signature_algorithm), oidBytes(&algs.Signature_hash), algs.Key_bits)
}

// certDateFormat is how the parser stores UTCTime and GeneralizedTime dates: YYYYMMDDhhmmss
const certDateFormat = "20060102150405"

// FromCertValidity converts the ebpf CertValidity struct into go CertValidity. A date the parser
// couldn't read is empty and stays the zero time.
func (cv *CertValidity) FromCertValidity(validity *netebpf.CertValidity) {
	cv.NotBefore, _ = time.Parse(certDateFormat, string(validity.Before[:]))
	cv.NotAfter, _ = time.Parse(certDateFormat, string(validity.After[:]))
}
