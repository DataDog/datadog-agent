// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

//go:build test

package profile

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
		{
			name:                      "UniFi",
			profile:                   DefaultProfile(t, ProfileUniFi),
			fixture:                   loadFixture(ProfileUniFi, "running"),
			expectedExtractedMetadata: &ExtractedMetadata{},
		},
		{
			name:                      "UniFi OS",
			profile:                   DefaultProfile(t, ProfileUniFiOS),
			fixture:                   loadFixture(ProfileUniFiOS, "running"),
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

const (
	sampleUniFiOSVerify = `Device information summary:
        Subsystem ID: ea15
              Family: UniFi Dream Machine (UDM)
               Model: UniFi Dream Machine Pro (UDM-Pro)
 Default MAC address: 00:11:22:33:44:55
Default IPv4 address: 127.0.0.1
            Firmware: 6.0.19 (6.0.19)
`
	sampleUniFiUSWVerify = `Model:       USW-24-PoE
Version:     7.6.11.17272
MAC Address: 00:11:22:33:44:56
IP Address:  192.168.1.76
Hostname:    USW-24-PoE
Uptime:      2103633 seconds
NTP:         Synchronized

Status:      Connected (http://192.168.1.1:8080/inform)
`
	sampleUniFiU7OutdoorVerify = `Model:       U7-Outdoor
Version:     8.8.16.20189
MAC Address: 00:11:22:33:44:57
IP Address:  192.168.1.77
Hostname:    U7-Outdoor
Uptime:      450120 seconds
NTP:         Synchronized

Status:      Connected (http://192.168.1.1:8080/inform)
`
	sampleUniFiU7ProXGVerify = `Model:       U7-Pro-XG
Version:     8.8.16.20189
MAC Address: 00:11:22:33:44:58
IP Address:  192.168.1.78
Hostname:    U7-Pro-XG
Uptime:      450120 seconds
NTP:         Synchronized

Status:      Connected (http://192.168.1.1:8080/inform)
`
)

func Test_UniFiOSValidators(t *testing.T) {
	p := DefaultProfile(t, ProfileUniFiOS)
	assert.Nil(t, p.Commands.GetStartup)
	assert.False(t, p.Commands.CanPush())

	t.Run("Verify", func(t *testing.T) {
		v := p.Commands.Verify.Validator
		assert.NoError(t, v.Validate(sampleUniFiOSVerify))
		assert.NoError(t, v.Validate("Device information summary:\n  Model: UniFi Cloud Gateway Ultra\n"))
		assert.Error(t, v.Validate(sampleUniFiOSVerify+"sh: ubnt-device-info: Permission denied\n"))
		assert.Error(t, v.Validate("sh: ubnt-device-info: not found\n"))
		assert.Error(t, v.Validate("ash: ubnt-device-info: not found\n"))
		assert.Error(t, v.Validate("Permission denied\n"))
		assert.Error(t, v.Validate("Device information summary:\n  Model: EdgeRouter Pro\n"))
		assert.Error(t, v.Validate(sampleUniFiUSWVerify))
		assert.Error(t, v.Validate(""))
	})

	t.Run("GetRunning", func(t *testing.T) {
		v := p.Commands.GetRunning.Validator
		fixture := loadFixture(ProfileUniFiOS, "running")
		assert.NoError(t, v.Validate(string(fixture.Initial)))
		// User-defined JSON string values containing shell-error phrases must pass.
		assert.NoError(t, v.Validate(`{"interfaces":[],"services":{"firewall":{"description":"Permission denied","name":"No such file or directory"}},"versionFormat":"2"}`+"\n"))
		assert.Error(t, v.Validate("cat: /data/udapi-config/ubios-udapi-server/ubios-udapi-server.state: No such file or directory\n"))
		assert.Error(t, v.Validate("cat: /data/udapi-config/ubios-udapi-server/ubios-udapi-server.state: Permission denied\n"))
		assert.Error(t, v.Validate("cat: can't open '/data/udapi-config/ubios-udapi-server/ubios-udapi-server.state': Permission denied\n"))
		// Shell/cat diagnostic mixed with otherwise valid stdout must still fail.
		assert.Error(t, v.Validate(string(fixture.Initial)+"cat: /data/udapi-config/ubios-udapi-server/ubios-udapi-server.state: Permission denied\n"))
		assert.Error(t, v.Validate("{}\n"))
		assert.Error(t, v.Validate(""))
	})
}

func Test_UniFiValidators(t *testing.T) {
	p := DefaultProfile(t, ProfileUniFi)
	assert.Nil(t, p.Commands.GetStartup)
	assert.False(t, p.Commands.CanPush())

	t.Run("Verify", func(t *testing.T) {
		v := p.Commands.Verify.Validator
		assert.NoError(t, v.Validate(sampleUniFiUSWVerify))
		assert.NoError(t, v.Validate(sampleUniFiU7OutdoorVerify))
		assert.NoError(t, v.Validate(sampleUniFiU7ProXGVerify))
		assert.NoError(t, v.Validate("Model: USW-24-PoE\nVersion: 7.6.11.17272\nMAC Address: 00:11:22:33:44:56\nHostname: Not-Found-SW1\nStatus: Connected (http://192.168.1.1:8080/inform)\n"))
		assert.Error(t, v.Validate(sampleUniFiUSWVerify+"sh: mca-cli-op: Permission denied\n"))
		assert.Error(t, v.Validate("sh: info: not found\n"))
		assert.Error(t, v.Validate("ash: info: not found\n"))
		assert.Error(t, v.Validate("sh: mca-cli-op: not found\n"))
		assert.Error(t, v.Validate("Permission denied\n"))
		assert.Error(t, v.Validate(sampleUniFiOSVerify))
		assert.Error(t, v.Validate(""))
	})

	t.Run("GetRunning", func(t *testing.T) {
		v := p.Commands.GetRunning.Validator
		fixture := loadFixture(ProfileUniFi, "running")
		assert.NoError(t, v.Validate(string(fixture.Initial)))
		// User-defined values containing shell-error phrases must pass.
		assert.NoError(t, v.Validate("unifi.version=7.6.11\naaa.1.ssid=Permission Denied\naaa.2.ssid=No such file or directory\n"))
		assert.Error(t, v.Validate("cat: /tmp/system.cfg: No such file or directory\n"))
		assert.Error(t, v.Validate("cat: can't open '/tmp/system.cfg': No such file or directory\n"))
		assert.Error(t, v.Validate("cat: /tmp/system.cfg: Permission denied\n"))
		// Shell/cat diagnostic mixed with otherwise valid stdout must still fail.
		assert.Error(t, v.Validate("unifi.version=7.6.11\ncat: /tmp/system.cfg: Permission denied\n"))
		assert.Error(t, v.Validate("not a system.cfg\n"))
		assert.Error(t, v.Validate(""))
	})
}

func Test_UniFiVerifyNoCrossProfileCollision(t *testing.T) {
	samples := map[ProfileName]string{
		ProfileAOSCX:    "AOS-CX Version : FL.10.10.0001\n",
		ProfileAOSW:     "ArubaOS (MODEL: 7210), Version 8.10.0.0\nAOS-W\n",
		ProfileCiscoASA: "Cisco Adaptive Security Appliance Software Version 9.16(3)\n",
		ProfileCiscoIOS: "Cisco IOS Software, C2960 Software, Version 15.2\n",
		ProfileDellOS10: "Dell EMC Networking OS10 Enterprise\n",
		ProfileEOS:      "Arista vEOS-lab\n",
		ProfileFortiOS:  "Version: FortiGate-91G v7.4.7,build2731\n",
		ProfileJunos:    "Hostname: router1\nModel: mx240\nJunos: 21.4R3.15\n",
		ProfileNXOS:     "Cisco Nexus Operating System (NX-OS) Software\n",
		ProfilePanOS:    "hostname: fw1\nmodel: PA-3420\n",
		ProfileTMOS:     "#TMSH-VERSION: 17.1.3\nsys global-settings {\n}\n",
		ProfileUniFi:    sampleUniFiUSWVerify,
		ProfileUniFiOS:  sampleUniFiOSVerify,
	}

	// Ensure every built-in profile is represented in samples.
	assert.Len(t, samples, len(DefaultProfiles))

	for owner, output := range samples {
		ownerProf := DefaultProfile(t, owner)
		assert.NoError(t, ownerProf.Commands.Verify.Validator.Validate(output), "profile %s should match its own sample", owner)

		for _, candidate := range []ProfileName{ProfileUniFi, ProfileUniFiOS} {
			if owner == candidate {
				continue
			}
			candProf := DefaultProfile(t, candidate)
			assert.Error(t, candProf.Commands.Verify.Validator.Validate(output), "profile %s Verify should not match %s output", candidate, owner)
		}

		if owner == ProfileUniFi || owner == ProfileUniFiOS {
			for otherName, otherProf := range DefaultProfiles {
				if otherName == owner {
					continue
				}
				assert.Error(t, otherProf.Commands.Verify.Validator.Validate(output), "profile %s Verify should not match %s output", otherName, owner)
			}
		}
	}
}

func Test_UniFiOSRedactionPreservesValidJSON(t *testing.T) {
	p := DefaultProfile(t, ProfileUniFiOS)
	fixture := loadFixture(ProfileUniFiOS, "running")

	result, err := p.ProcessConfig(fixture.Initial)
	require.NoError(t, err)
	assert.True(t, json.Valid(result.Redacted), "redacted UniFi OS state must remain valid JSON")

	// Verify sibling secret-key names, non-secret lookalikes, escaped quotes,
	// and the intentional nested escaped-JSON boundary.
	raw := []byte(`{"password":"my\"secret\\pass","passwd":"p1","secretKey":"s1","clientSecret":"s2","accessToken":"t1","refreshToken":"t2","wireguardPrivateKey":"w1","communityName":"c1","snmpCommunity":"c2","private_key":"k1","authKey":"a1","privKey":"pr1","publicKey":"pub123","keychain":"default","secret":"","note":"literal \"password\": \"not-a-nested-field\""}`)
	redacted, err := Redact(raw, p.Redactions)
	require.NoError(t, err)
	assert.True(t, json.Valid(redacted))
	assert.Equal(t, `{"password":"<secret hidden>","passwd":"<secret hidden>","secretKey":"<secret hidden>","clientSecret":"<secret hidden>","accessToken":"<secret hidden>","refreshToken":"<secret hidden>","wireguardPrivateKey":"<secret hidden>","communityName":"<secret hidden>","snmpCommunity":"<secret hidden>","private_key":"<secret hidden>","authKey":"<secret hidden>","privKey":"<secret hidden>","publicKey":"pub123","keychain":"default","secret":"","note":"literal \"password\": \"not-a-nested-field\""}`, string(redacted))

	// Verify multiline JSON formatting where a secret key and value span a newline.
	multilineRaw := []byte(`{
  "password":
    "sensitive-value",
  "token"
  :
    "multiline-token",
  "publicKey":
    "pub123",
  "secret":
    "",
  "note":
    "literal \"password\": \"not-a-nested-field\""
}`)
	multilineRedacted, err := Redact(multilineRaw, p.Redactions)
	require.NoError(t, err)
	assert.True(t, json.Valid(multilineRedacted), "multiline redacted UniFi OS JSON must remain valid JSON")
	assert.Equal(t, `{
  "password":
    "<secret hidden>",
  "token"
  :
    "<secret hidden>",
  "publicKey":
    "pub123",
  "secret":
    "",
  "note":
    "literal \"password\": \"not-a-nested-field\""
}`, string(multilineRedacted))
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
