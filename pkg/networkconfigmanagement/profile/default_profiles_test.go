// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

//go:build test

package profile

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
)

func Test_DefaultProfiles_Running(t *testing.T) {
	tests := []struct {
		name                      string
		profile                   *NCMProfile
		fixture                   Fixture
		expectedExtractedMetadata *ExtractedMetadata
		expectedErrMsg            string
	}{

		{
			name:                      "Cisco ASA",
			profile:                   DefaultProfile(t, ProfileCiscoASA),
			fixture:                   loadFixture(ProfileCiscoASA, "running"),
			expectedExtractedMetadata: &ExtractedMetadata{},
		},
		{
			name:    "Cisco IOS",
			profile: DefaultProfile(t, ProfileCiscoIOS),
			fixture: loadFixture(ProfileCiscoIOS, "running"),
			expectedExtractedMetadata: &ExtractedMetadata{
				Timestamp:  1760099696,
				ConfigSize: 3781,
			},
		},
		{
			name:    "JunOS",
			profile: DefaultProfile(t, ProfileJunos),
			fixture: loadFixture(ProfileJunos, "running"),
			expectedExtractedMetadata: &ExtractedMetadata{
				ConfigSize: 0,
				Timestamp:  1730646727,
				Author:     "netops",
			},
		},
		{
			name:                      "PAN-OS",
			profile:                   DefaultProfile(t, ProfilePanOS),
			fixture:                   loadFixture(ProfilePanOS, "running"),
			expectedExtractedMetadata: &ExtractedMetadata{},
		},
		{
			name:                      "AOSW",
			profile:                   DefaultProfile(t, ProfileAOSW),
			fixture:                   loadFixture(ProfileAOSW, "running"),
			expectedExtractedMetadata: &ExtractedMetadata{},
		},
		{
			name:    "NXOS",
			profile: DefaultProfile(t, ProfileNXOS),
			fixture: loadFixture(ProfileNXOS, "running"),
			expectedExtractedMetadata: &ExtractedMetadata{
				Timestamp: 1767709263,
			},
		},
		{
			name:                      "TMOS",
			profile:                   DefaultProfile(t, ProfileTMOS),
			fixture:                   loadFixture(ProfileTMOS, "running"),
			expectedExtractedMetadata: &ExtractedMetadata{},
		},
		{
			name:                      "AOSCX",
			profile:                   DefaultProfile(t, ProfileAOSCX),
			fixture:                   loadFixture(ProfileAOSCX, "running"),
			expectedExtractedMetadata: &ExtractedMetadata{},
		},
		{
			name:                      "EOS",
			profile:                   DefaultProfile(t, ProfileEOS),
			fixture:                   loadFixture(ProfileEOS, "running"),
			expectedExtractedMetadata: &ExtractedMetadata{},
		},
		{
			name:                      "fortios",
			profile:                   DefaultProfile(t, ProfileFortiOS),
			fixture:                   loadFixture(ProfileFortiOS, "running"),
			expectedExtractedMetadata: &ExtractedMetadata{},
		},
		{
			name:    "DellOS10",
			profile: DefaultProfile(t, ProfileDellOS10),
			fixture: loadFixture(ProfileDellOS10, "running"),
			expectedExtractedMetadata: &ExtractedMetadata{
				Timestamp: 1491873902,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := tt.profile.ProcessConfig(tt.fixture.Initial)
			if tt.expectedErrMsg != "" {
				assert.EqualError(t, err, tt.expectedErrMsg)
			}

			// use cmp.Diff for a nicer output if the strings don't match, but still assert that they are equal
			assert.Empty(t, cmp.Diff(string(tt.fixture.Expected), string(result.Redacted)))
			assert.Equal(t, tt.expectedExtractedMetadata, result.Metadata)
		})
	}
}

func Test_TMOSGetRunningValidator(t *testing.T) {
	v := DefaultProfile(t, ProfileTMOS).Commands.GetRunning.Validator
	assert.NoError(t, v.Validate("#TMSH-VERSION: 17.1.3\n"))
	assert.NoError(t, v.Validate("sys global-settings {\n"))
	assert.NoError(t, v.Validate("ltm virtual /Common/x {\n"))
	assert.NoError(t, v.Validate("ltm pool /Common/pool_1 {\n"))
	assert.NoError(t, v.Validate("ltm node /Common/node_1 {\n"))
	assert.Error(t, v.Validate("not a tmos config header\n"))
}

func Test_PanOSGetRunningValidator(t *testing.T) {
	v := DefaultProfile(t, ProfilePanOS).Commands.GetRunning.Validator
	assert.NoError(t, v.Validate("<config version=\"11.1.0\">\n  <mgt-config/>\n</config>\n"))
	assert.NoError(t, v.Validate("config {\n  mgt-config {\n  }\n}\n"))
	// What PAN-OS returns to a non-interactive exec request.
	assert.Error(t, v.Validate("\n\n\nNumber of failed attempts since last successful login: 0\n\n\n\n"))
	assert.Error(t, v.Validate("Invalid syntax.\n"))
	assert.Error(t, v.Validate(""))
}

func Test_PanOSCommandsAreInteractive(t *testing.T) {
	cmds := DefaultProfile(t, ProfilePanOS).Commands
	for name, cmd := range map[string]*PlainCommand{"verify": cmds.Verify, "get_running": cmds.GetRunning, "get_version": cmds.GetVersion} {
		assert.True(t, cmd.Interactive, name)
	}
}

func Test_PanOSRedaction(t *testing.T) {
	rules := DefaultProfile(t, ProfilePanOS).Redactions
	tests := []struct{ in, want string }{
		{"<phash>$5$abc$secret</phash>\n", "<phash><secret hidden></phash>"},
		{"        phash $5$abc$secret;\n", "        phash <secret hidden>;"},
		{"        phash \"$5$abc secret\";\n", "        phash <secret hidden>;"},
		{"<snmp-community-string>s3cret</snmp-community-string>\n", "<snmp-community-string><secret hidden></snmp-community-string>"},
		{"      snmp-community-string s3cret;\n", "      snmp-community-string <secret hidden>;"},
		{"      snmp-community-string \"ops team secret\";\n", "      snmp-community-string <secret hidden>;"},
		{"          key -AQ==YWJjZGVm+/Zz0=;\n", "          key <secret hidden>;"},
		// SNMP trap server profile (v2c).
		{"<community>trap-secret</community>\n", "<community><secret hidden></community>"},
		{"                community trap-secret;\n", "                community <secret hidden>;"},
		{"                community \"trap secret\";\n", "                community <secret hidden>;"},
		// Quoted values with escaped quotes and whitespace.
		{"                community \"trap\\\" secret\";\n", "                community <secret hidden>;"},
		{"      snmp-community-string \"ops \\\"team\\\" secret\";\n", "      snmp-community-string <secret hidden>;"},
		{"        phash \"$5$a\\\" b\";\n", "        phash <secret hidden>;"},
		// Not secrets: the SNMP community key, and BGP community blocks.
		{"      snmp-community-string <secret hidden>;\n", "      snmp-community-string <secret hidden>;"},
		{"            community {\n", "            community {"},
		{"<key>-AQ==YWJjZGVm+/Zz0=</key>\n", "<key><secret hidden></key>"},
	}
	for _, tt := range tests {
		got, err := Redact([]byte(tt.in), rules)
		assert.NoError(t, err)
		assert.Equal(t, tt.want, string(got), "%q", tt.in)
	}
}

func Test_TMOSCommandReadsCommonAndPartitions(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not available")
	}
	cmd := DefaultProfile(t, ProfileTMOS).Commands.GetRunning.Command

	// run executes the command with /config pointed at a temp dir that holds bigip.conf.
	run := func(t *testing.T, setup func(root string)) (string, error) {
		root := t.TempDir()
		assert.NoError(t, os.WriteFile(filepath.Join(root, "bigip.conf"), []byte("common\n"), 0o644))
		assert.NoError(t, os.MkdirAll(filepath.Join(root, "partitions", "a"), 0o755))
		if setup != nil {
			setup(root)
		}
		out, err := exec.Command(sh, "-c", strings.ReplaceAll(cmd, "/config", `"$1"`), "sh", root).Output()
		return string(out), err
	}

	t.Run("no partition files", func(t *testing.T) {
		out, err := run(t, nil)
		assert.NoError(t, err)
		assert.Equal(t, "common\n", out)
	})
	t.Run("partition file", func(t *testing.T) {
		out, err := run(t, func(root string) {
			assert.NoError(t, os.WriteFile(filepath.Join(root, "partitions", "a", "bigip.conf"), []byte("a\n"), 0o644))
		})
		assert.NoError(t, err)
		assert.Equal(t, "common\na\n", out)
	})
	t.Run("partition file that can't be read", func(t *testing.T) {
		// A dangling symlink is listed by the glob but can't be cat'd.
		out, err := run(t, func(root string) {
			assert.NoError(t, os.Symlink(filepath.Join(root, "missing"), filepath.Join(root, "partitions", "a", "bigip.conf")))
		})
		assert.Error(t, err)
		assert.Equal(t, "common\n", out)
	})
}

func Test_DefaultProfiles_Startup(t *testing.T) {
	tests := []struct {
		name                      string
		profile                   *NCMProfile
		fixture                   Fixture
		expectedExtractedMetadata *ExtractedMetadata
		expectedErrMsg            string
	}{
		{
			name:    "Cisco IOS",
			profile: DefaultProfile(t, ProfileCiscoIOS),
			fixture: loadFixture(ProfileCiscoIOS, "startup"),
			expectedExtractedMetadata: &ExtractedMetadata{
				Timestamp:  1765307830,
				ConfigSize: 3163,
			},
		},
		{
			name:    "NXOS",
			profile: DefaultProfile(t, ProfileNXOS),
			fixture: loadFixture(ProfileNXOS, "startup"),
			expectedExtractedMetadata: &ExtractedMetadata{
				Timestamp: 1767899167,
			},
		},
		{
			name:                      "AOSCX",
			profile:                   DefaultProfile(t, ProfileAOSCX),
			fixture:                   loadFixture(ProfileAOSCX, "startup"),
			expectedExtractedMetadata: &ExtractedMetadata{},
		},
		{
			name:    "EOS",
			profile: DefaultProfile(t, ProfileEOS),
			fixture: loadFixture(ProfileEOS, "startup"),
			expectedExtractedMetadata: &ExtractedMetadata{
				Timestamp: 1392798871,
				Author:    "admin",
			},
		},
		{
			name:                      "dellos10",
			profile:                   DefaultProfile(t, ProfileDellOS10),
			fixture:                   loadFixture(ProfileDellOS10, "startup"),
			expectedExtractedMetadata: &ExtractedMetadata{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := tt.profile.ProcessConfig(tt.fixture.Initial)
			if tt.expectedErrMsg != "" {
				assert.EqualError(t, err, tt.expectedErrMsg)
			}

			// use cmp.Diff for a nicer output if the strings don't match, but still assert that they are equal
			assert.Empty(t, cmp.Diff(string(tt.fixture.Expected), string(result.Redacted)))
			assert.Equal(t, tt.expectedExtractedMetadata, result.Metadata)
		})
	}
}
