// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package redact

import "encoding/json"

// ScrubKubeletConfig returns raw, a kubelet's /configz document, re-encoded
// with ******** for staticPodURL and each staticPodURLHeader value, if present.
func ScrubKubeletConfig(raw []byte) []byte {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		return raw
	}
	var config map[string]json.RawMessage
	if err := json.Unmarshal(doc["kubeletconfig"], &config); err != nil {
		return raw
	}
	_, hasURL := config["staticPodURL"]
	header, hasHeader := config["staticPodURLHeader"]
	if !hasURL && !hasHeader {
		return raw
	}
	secret := json.RawMessage(`"` + redactedSecret + `"`)
	if hasURL {
		config["staticPodURL"] = secret
	}
	if hasHeader {
		var headers map[string][]string
		if err := json.Unmarshal(header, &headers); err != nil {
			config["staticPodURLHeader"] = secret
		} else {
			for k := range headers {
				headers[k] = []string{redactedSecret}
			}
			b, err := json.Marshal(headers)
			if err != nil {
				b = secret
			}
			config["staticPodURLHeader"] = b
		}
	}
	var err error
	if doc["kubeletconfig"], err = json.Marshal(config); err != nil {
		return nil
	}
	b, err := json.Marshal(doc)
	if err != nil {
		return nil
	}
	return b
}
