// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build !linux

// Package profile holds profile related files
package profile

// Profile is defined for unsupported platforms
type Profile struct{}

// GetImageNameTag returns the image name and tag of this security profile
func (p *Profile) GetImageNameTag() (string, string) {
	return "", ""
}
