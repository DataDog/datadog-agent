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
			name:  "non-sensitive ARG is kept",
			input: "- createdBy: ARG APP_VERSION=1.0",
			want:  "- createdBy: ARG APP_VERSION=1.0",
		},
		{
			name:  "ARG without value is kept",
			input: "- createdBy: ARG AWS_SECRET_ACCESS_KEY",
			want:  "- createdBy: ARG AWS_SECRET_ACCESS_KEY",
		},
		{
			name:  "ARG with empty value is kept",
			input: "- createdBy: ARG NPM_AUTH_TOKEN=",
			want:  "- createdBy: ARG NPM_AUTH_TOKEN=",
		},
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
			name:  "ENV GIPHY_API_KEY",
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
			name:  "token ARG",
			input: "- createdBy: ARG GITHUB_TOKEN=ghp_FAKEFAKEFAKEFAKEFAKEFAKEFAKEFAKEFAKE",
			want:  "- createdBy: ARG GITHUB_TOKEN=********",
		},
		{
			name:  "token ARGs",
			input: "- createdBy: RUN |3 AWS_SESSION_TOKEN=a GH_TOKEN=b NPM_TOKEN=c /bin/sh -c npm ci",
			want:  "- createdBy: RUN |3 AWS_SESSION_TOKEN=******** GH_TOKEN=******** NPM_TOKEN=******** /bin/sh -c npm ci",
		},
		{
			name:  "private key ARGs",
			input: "- createdBy: RUN |2 SSH_PRIVATE_KEY=a GPG_PRIVATE_KEY=b /bin/sh -c make",
			want:  "- createdBy: RUN |2 SSH_PRIVATE_KEY=******** GPG_PRIVATE_KEY=******** /bin/sh -c make",
		},
		{
			name:  "quoted value with space",
			input: `- createdBy: ENV DB_PASSWORD="hunter 2"`,
			want:  `- createdBy: ENV DB_PASSWORD=********`,
		},
		{
			name:  "classic builder #(nop) ENV",
			input: "- createdBy: /bin/sh -c #(nop)  ENV EMARSYS_SECRET_KEY=secretval12345",
			want:  "- createdBy: /bin/sh -c #(nop)  ENV EMARSYS_SECRET_KEY=********",
		},
		{
			name:  "classic builder #(nop) space-separated ENV",
			input: "- createdBy: /bin/sh -c #(nop)  ENV NPM_AUTH_TOKEN npm_secret",
			want:  "- createdBy: /bin/sh -c #(nop)  ENV NPM_AUTH_TOKEN ********",
		},
		{
			name:  "classic builder #(nop) space-separated ENV with spaces in value",
			input: "- createdBy: /bin/sh -c #(nop)  ENV API_SECRET first second",
			want:  "- createdBy: /bin/sh -c #(nop)  ENV API_SECRET ********",
		},
		{
			name:  "classic builder #(nop) space-separated ENV with base64 value containing =",
			input: "- createdBy: /bin/sh -c #(nop)  ENV API_SECRET c2VjcmV0Cg==",
			want:  "- createdBy: /bin/sh -c #(nop)  ENV API_SECRET ********",
		},
		{
			name:  "classic builder #(nop) space-separated non-sensitive ENV is kept",
			input: "- createdBy: /bin/sh -c #(nop)  ENV APP_VERSION 1.0",
			want:  "- createdBy: /bin/sh -c #(nop)  ENV APP_VERSION 1.0",
		},
		{
			name:  "buildkit ENV value with spaces redacts the rest of the line",
			input: "- createdBy: ENV API_SECRET=env first second APP_MODE=web",
			want:  "- createdBy: ENV API_SECRET=********",
		},
		{
			name:  "password ARG with ambiguous suffix after earlier single-line mask",
			input: "- createdBy: ARG DB_PASSWORD=first foo=bar",
			want:  "- createdBy: ARG DB_PASSWORD=********",
		},
		{
			name:  "ARG value that looks like a pair",
			input: "- createdBy: ARG GITHUB_TOKEN=abc foo=bar",
			want:  "- createdBy: ARG GITHUB_TOKEN=********",
		},
		{
			name:  "ENV pairs before a sensitive value are kept",
			input: "- createdBy: ENV APP_MODE=web API_SECRET=abc foo=bar",
			want:  "- createdBy: ENV APP_MODE=web API_SECRET=********",
		},
		{
			name:  "RUN build arg value that looks like a pair",
			input: "- createdBy: RUN |2 GITHUB_TOKEN=abc foo=bar APP_VERSION=1.0 /bin/sh -c make # buildkit",
			want:  "- createdBy: RUN |2 GITHUB_TOKEN=******** /bin/sh -c make # buildkit",
		},
		{
			name:  "RUN build args after a sensitive one are kept when their number matches",
			input: "- createdBy: RUN |2 GITHUB_TOKEN=abc APP_VERSION=1.0 /bin/sh -c make # buildkit",
			want:  "- createdBy: RUN |2 GITHUB_TOKEN=******** APP_VERSION=1.0 /bin/sh -c make # buildkit",
		},
		{
			name:  "buildkit ARG value with spaces",
			input: "- createdBy: ARG DB_PASSWORD=arg first second",
			want:  "- createdBy: ARG DB_PASSWORD=********",
		},
		{
			name:  "buildkit RUN build args with spaces",
			input: "- createdBy: RUN |3 APP_VERSION=1.0 DB_PASSWORD=arg first second GITHUB_TOKEN=buildarg first second /bin/sh -c echo hi # buildkit",
			want:  "- createdBy: RUN |3 APP_VERSION=1.0 DB_PASSWORD=******** GITHUB_TOKEN=******** /bin/sh -c echo hi # buildkit",
		},
		{
			name:  "buildkit exec form RUN redacts up to the end when command start is unknown",
			input: "- createdBy: RUN |2 APP_VERSION=1.0 GITHUB_TOKEN=buildarg first second echo exec form # buildkit",
			want:  "- createdBy: RUN |2 APP_VERSION=1.0 GITHUB_TOKEN=********",
		},
		{
			name:  "classic builder RUN build args with spaces",
			input: "- createdBy: |1 GITHUB_TOKEN=first second /bin/sh -c make",
			want:  "- createdBy: |1 GITHUB_TOKEN=******** /bin/sh -c make",
		},
		{
			name:  "sensitive variable set in shell command",
			input: "- createdBy: RUN /bin/sh -c ARTYLAB_API_TOKEN=tok123 make build # buildkit",
			want:  "- createdBy: RUN /bin/sh -c ARTYLAB_API_TOKEN=******** make build # buildkit",
		},
		{
			name:  "command without key-value pairs is kept",
			input: "- createdBy: COPY app /app # buildkit",
			want:  "- createdBy: COPY app /app # buildkit",
		},
		{
			name:  "safe env vars preserved",
			input: "- createdBy: ENV APP_VERSION=2.12 MAX_TOKENS=100 DD_AUTH_TOKEN_FILE_PATH=/etc/dd/auth",
			want:  "- createdBy: ENV APP_VERSION=2.12 MAX_TOKENS=100 DD_AUTH_TOKEN_FILE_PATH=/etc/dd/auth",
		},
		{
			name:  "secret literally containing asterisks is still scrubbed",
			input: "- createdBy: ENV API_SECRET=foo****bar",
			want:  "- createdBy: ENV API_SECRET=********",
		},
		{
			name:  "ENV secret before masked AWS access key ID is still scrubbed",
			input: "- createdBy: ENV NPM_AUTH_TOKEN=npm_secret AWS_ACCESS_KEY_ID=AKIAIOSFODNN7EXAMPLE",
			want:  "- createdBy: ENV NPM_AUTH_TOKEN=********",
		},
		{
			name:  "AWS access key ID keeps prefix and last 4 alongside other secrets",
			input: "- createdBy: RUN |3 AWS_ACCESS_KEY_ID=AKIAIOSFODNN7EXAMPLE AWS_SECRET_ACCESS_KEY=wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY NPM_AUTH_TOKEN=npm_secret /bin/sh -c build # buildkit",
			want:  "- createdBy: RUN |3 AWS_ACCESS_KEY_ID=AKIA************MPLE AWS_SECRET_ACCESS_KEY=******** NPM_AUTH_TOKEN=******** /bin/sh -c build # buildkit",
		},
		{
			name:  "credentials in URL with non-sensitive name scrubbed by default scrubber",
			input: "- createdBy: ENV PIP_INDEX_URL=https://user:hunter2@pypi.example.com/simple",
			want:  "- createdBy: ENV PIP_INDEX_URL=https:********@pypi.example.com/simple",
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

func TestImageHistoryMultilinePEMBlocks(t *testing.T) {
	s := NewWithDefaults()

	tests := []struct {
		name  string
		input string
		want  string
	}{
		{
			name: "multiline private key ARG in workload-list.log",
			input: "History:\n" +
				"- createdAt: 2026-12-04 11:07:11\n" +
				"- createdBy: ARG SSH_PRIVATE_KEY=-----BEGIN PRIVATE KEY-----\n" +
				"MIIEvQIBADANBgkqhkiG9w0BAQEFAASC\n" +
				"QUJDRA==\n" +
				"-----END PRIVATE KEY-----\n" +
				"- comment: buildkit.dockerfile.v0\n" +
				"- emptyLayer: true",
			want: "History:\n" +
				"- createdAt: 2026-12-04 11:07:11\n" +
				"- createdBy: ARG SSH_PRIVATE_KEY=********\n" +
				"- comment: buildkit.dockerfile.v0\n" +
				"- emptyLayer: true",
		},
		{
			name: "multiline encrypted PEM key with blank line between headers and body",
			input: "History:\n" +
				"- createdBy: ARG DEPLOY_KEY=-----BEGIN RSA PRIVATE KEY-----\n" +
				"Proc-Type: 4,ENCRYPTED\n" +
				"DEK-Info: AES-128-CBC,0123456789ABCDEF\n" +
				"\n" +
				"b3BlbnNzaC1rZXktdjEAAAAA\n" +
				"-----END RSA PRIVATE KEY-----\n" +
				"- comment: buildkit.dockerfile.v0",
			want: "History:\n" +
				"- createdBy: ARG DEPLOY_KEY=********\n" +
				"- comment: buildkit.dockerfile.v0",
		},
		{
			name: "multiline PEM key with internal blank line",
			input: "History:\n" +
				"- createdBy: ARG DEPLOY_KEY=-----BEGIN PRIVATE KEY-----\n" +
				"\n" +
				"QUJDRA==\n" +
				"-----END PRIVATE KEY-----\n" +
				"- comment: buildkit.dockerfile.v0",
			want: "History:\n" +
				"- createdBy: ARG DEPLOY_KEY=********\n" +
				"- comment: buildkit.dockerfile.v0",
		},
		{
			name: "adjacent multiline PEM keys with END and next BEGIN on same line",
			input: "History:\n" +
				"- createdBy: RUN |2 KEY1=-----BEGIN PRIVATE KEY-----\n" +
				"QUJDRA==\n" +
				"-----END PRIVATE KEY----- KEY2=-----BEGIN PRIVATE KEY-----\n" +
				"\n" +
				"RUVGRw==\n" +
				"-----END PRIVATE KEY----- /bin/sh -c make\n" +
				"- comment: buildkit.dockerfile.v0",
			want: "History:\n" +
				"- createdBy: RUN |2 KEY1=******** KEY2=******** /bin/sh -c make\n" +
				"- comment: buildkit.dockerfile.v0",
		},
		{
			name: "multiline private key in RUN build arg keeps following args and command",
			input: "- createdBy: RUN |2 SSH_PRIVATE_KEY=-----BEGIN PRIVATE KEY-----\n" +
				"MIIEvQIBADANBgkqhkiG9w0BAQEFAASC\n" +
				"-----END PRIVATE KEY----- APP_VERSION=1.0 /bin/sh -c echo hi # buildkit\n" +
				"- comment: buildkit.dockerfile.v0",
			want: "- createdBy: RUN |2 SSH_PRIVATE_KEY=******** APP_VERSION=1.0 /bin/sh -c echo hi # buildkit\n" +
				"- comment: buildkit.dockerfile.v0",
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

func TestImageHistoryVersionGating(t *testing.T) {
	input := []byte("- createdBy: ENV NPM_AUTH_TOKEN=npm_FAKE1234567890abcdefghijklmnop")

	olderFlare := NewWithDefaults()
	olderFlare.SetShouldApply(func(r Replacer) bool {
		return r.LastUpdated.Minor > 86 || (r.LastUpdated.Minor == 86 && r.LastUpdated.Patch > 0)
	})
	got, err := olderFlare.ScrubBytes(input)
	require.NoError(t, err)
	assert.Equal(t, "- createdBy: ENV NPM_AUTH_TOKEN=********", string(got))

	newerFlare := NewWithDefaults()
	newerFlare.SetShouldApply(func(r Replacer) bool {
		return r.LastUpdated.Minor > 88
	})
	got, err = newerFlare.ScrubBytes(input)
	require.NoError(t, err)
	assert.Equal(t, string(input), string(got))
}
