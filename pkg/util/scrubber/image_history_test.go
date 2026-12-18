// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package scrubber

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestImageHistoryCreatedByScrubbing(t *testing.T) {
	s := NewWithDefaults()

	tests := []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "ENV NPM_AUTH_TOKEN",
			input: "- createdBy: ENV NPM_AUTH_TOKEN=npm_FAKE1234567890abcdefghijklmnop",
			want:  "- createdBy: ENV NPM_AUTH_TOKEN=********",
		},
		{
			name:  "ARG TURBO_TOKEN",
			input: "- createdBy: ARG TURBO_TOKEN=turbo_FAKE1234567890abcdefghijkl",
			want:  "- createdBy: ARG TURBO_TOKEN=********",
		},
		{
			name:  "ENV MOTHERSHIP_DJANGO_SECRET",
			input: "- createdBy: ENV MOTHERSHIP_DJANGO_SECRET=django-insecure-FAKE1234567890abcdef",
			want:  "- createdBy: ENV MOTHERSHIP_DJANGO_SECRET=********",
		},
		{
			name:  "ENV GIPHY API keys",
			input: "- createdBy: ENV GIPHY_API_KEY=GiphyProdFakeKey1234567890ABCDEF",
			want:  "- createdBy: ENV GIPHY_API_KEY=********",
		},
		{
			name:  "ARG GIPHY_DEV_API_KEY",
			input: "- createdBy: ARG GIPHY_DEV_API_KEY=GiphyDevFakeKey1234567890ABCDEFG",
			want:  "- createdBy: ARG GIPHY_DEV_API_KEY=********",
		},
		{
			name:  "ARG GIPHY_FE_WEB_API_KEY",
			input: "- createdBy: ARG GIPHY_FE_WEB_API_KEY=GiphyFeWebFakeKey1234567890ABCDE",
			want:  "- createdBy: ARG GIPHY_FE_WEB_API_KEY=********",
		},
		{
			name:  "BuildKit RUN with multiple build args including safe vars",
			input: "- createdBy: RUN |6 APP_VERSION=1.0 NPM_AUTH_TOKEN=npm_secret TURBO_TOKEN=turbo_secret MOTHERSHIP_DJANGO_SECRET=dj_secret GIPHY_API_KEY=giphy_key MAX_TOKENS=100 /bin/sh -c npm run build # buildkit",
			want:  "- createdBy: RUN |6 APP_VERSION=1.0 NPM_AUTH_TOKEN=******** TURBO_TOKEN=******** MOTHERSHIP_DJANGO_SECRET=******** GIPHY_API_KEY=******** MAX_TOKENS=100 /bin/sh -c npm run build # buildkit",
		},
		{
			name:  "classic builder #(nop) ENV",
			input: "- createdBy: /bin/sh -c #(nop)  ENV EMARSYS_SECRET_KEY=secretval12345",
			want:  "- createdBy: /bin/sh -c #(nop)  ENV EMARSYS_SECRET_KEY=********",
		},
		{
			name:  "inline shell command secret",
			input: "- createdBy: RUN |1 APP_VERSION=1.0 /bin/sh -c ARTYLAB_API_TOKEN=tok123 make build # buildkit",
			want:  "- createdBy: RUN |1 APP_VERSION=1.0 /bin/sh -c ARTYLAB_API_TOKEN=******** make build # buildkit",
		},
		{
			name:  "safe env vars preserved",
			input: "- createdBy: ENV APP_VERSION=2.12 MAX_TOKENS=100 DD_AUTH_TOKEN_FILE_PATH=/etc/dd/auth",
			want:  "- createdBy: ENV APP_VERSION=2.12 MAX_TOKENS=100 DD_AUTH_TOKEN_FILE_PATH=/etc/dd/auth",
		},
		{
			name:  "AWS access key ID keeps prefix and last 4 alongside other secrets",
			input: "- createdBy: RUN |3 AWS_ACCESS_KEY_ID=AKIAIOSFODNN7EXAMPLE AWS_SECRET_ACCESS_KEY=wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY NPM_AUTH_TOKEN=npm_secret /bin/sh -c build # buildkit",
			want:  "- createdBy: RUN |3 AWS_ACCESS_KEY_ID=AKIA************MPLE AWS_SECRET_ACCESS_KEY=******** NPM_AUTH_TOKEN=******** /bin/sh -c build # buildkit",
		},
		{
			name:  "non-createdBy line is unaffected by imageHistoryCreatedByReplacer",
			input: "NPM_AUTH_TOKEN=npm_FAKE1234567890abcdefghijklmnop",
			want:  "NPM_AUTH_TOKEN=npm_FAKE1234567890abcdefghijklmnop",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := s.ScrubBytes([]byte(tc.input))
			require.NoError(t, err)
			assert.Equal(t, tc.want, string(got))
		})
	}
}

func TestScrubImageHistoryCreatedByDirect(t *testing.T) {
	got := ScrubImageHistoryCreatedBy("ENV SSH_KEY=-----BEGIN PRIVATE KEY-----\nMIIE\n-----END PRIVATE KEY-----")
	assert.Equal(t, "ENV SSH_KEY=********", got)
}
