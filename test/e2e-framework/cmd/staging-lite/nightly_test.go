// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package main

import (
	"strings"
	"testing"
)

func TestPinnedNightlyTag(t *testing.T) {
	for _, tc := range []struct {
		name, list, want string
		wantErr          bool
	}{
		{
			name: "the tag naming the commit of the latest nightly",
			list: `{"tags":["nightly-main-py3","nightly-main-1a2b3c4d-py3","nightly-main-0f0f0f0f-py3"],"manifest":{
				"sha256:old":{"tag":["nightly-main-0f0f0f0f-py3"]},
				"sha256:new":{"tag":["nightly-main-py3","nightly-main-1a2b3c4d-py3","nightly-main-1a2b3c4d-py3-jmx"]}}}`,
			want: "nightly-main-1a2b3c4d-py3",
		},
		{
			// The nodes may have an older image under the floating tag, which they wouldn't pull again.
			name:    "no tag names the commit",
			list:    `{"tags":["nightly-main-py3"],"manifest":{"sha256:new":{"tag":["nightly-main-py3"]}}}`,
			wantErr: true,
		},
		{name: "the registry doesn't list manifests", list: `{"tags":["nightly-main-py3"]}`, wantErr: true},
		{name: "no nightly", list: `{"tags":["7.86.0"]}`, wantErr: true},
		{name: "not a tag list", list: `<html>`, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := pinnedNightlyTag(strings.NewReader(tc.list))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected an error, got %q", got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}
