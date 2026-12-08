// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package size

import "testing"

func TestParseSizeInBytes(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want uint
	}{
		{"1024", 1024},
		{"512B", 512},
		{"512 b", 512},
		{"5B", 5},
		{"9b", 9},
		{"0B", 0},
		{"2kb", 2 << 10},
		{"3 KB", 3 << 10},
		{"12 mb", 12 << 20},
		{"1GB", 1 << 30},
		{"kb", 0},
		{"B", 0},
		{"", 0},
		{"-5MB", 0},
		{"abc", 0},
	} {
		t.Run(tc.in, func(t *testing.T) {
			if got := ParseSizeInBytes(tc.in); got != tc.want {
				t.Fatalf("ParseSizeInBytes(%q) = %d, want %d", tc.in, got, tc.want)
			}
		})
	}
}
