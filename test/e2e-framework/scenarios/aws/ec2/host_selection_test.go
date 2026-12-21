// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package ec2

import (
	stdos "os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/test/e2e-framework/components/os"
)

func TestApplyHostSelection(t *testing.T) {
	arm := func(source string) hostSelection {
		return hostSelection{arch: os.ARM64Arch, archSource: source, explicitArch: source == "ddinfra:osArch"}
	}

	tests := []struct {
		name         string
		code         []VMOption
		selection    hostSelection
		wantOS       *os.Descriptor // nil: the OS is left to NewVM's default
		wantAMI      string
		wantInstance string
		wantErr      string
		wantLog      string
		wantNoop     bool // the suite's options are returned as is, without log
	}{
		{
			name:   "no selection keeps the suite options",
			code:   []VMOption{WithOS(os.RedHat9)},
			wantOS: &os.RedHat9,
		},
		// Rule 1: macOS and Windows hosts are never changed.
		{
			name:      "Windows suite ignores the selection",
			code:      []VMOption{WithOS(os.WindowsServerDefault)},
			selection: hostSelection{descriptor: "debian:12", arch: os.ARM64Arch, archSource: "ddinfra:osArch", explicitArch: true},
			wantOS:    &os.WindowsServerDefault,
			wantLog:   "windows-server:2025:x86_64 is not a Linux host",
		},
		{
			name:      "macOS suite ignores the selection",
			code:      []VMOption{WithOS(os.MacOSDefault)}, // x86_64
			selection: arm("ddinfra:osArch"),
			wantOS:    &os.MacOSDefault,
			wantLog:   "macos:sonoma:x86_64 is not a Linux host",
		},
		{
			name:      "arch doesn't change a Windows host picked by descriptor",
			selection: hostSelection{descriptor: "windows-server:2022", arch: os.ARM64Arch, archSource: "ddinfra:osArch"},
			wantOS:    &os.WindowsServer2022,
			wantLog:   "is not a Linux host",
		},
		// Rule 2: a suite that sets its own AMI is not changed.
		{
			name:      "suite AMI ignores the selection",
			code:      []VMOption{WithAMI("ami-suite", os.AmazonLinux2, os.AMD64Arch)},
			selection: hostSelection{descriptor: "debian:12", arch: os.ARM64Arch, archSource: "ddinfra:osArch"},
			wantOS:    ptr(os.AmazonLinux2.WithArch(os.AMD64Arch)),
			wantAMI:   "ami-suite",
			wantLog:   "ignored: the suite sets AMI ami-suite",
		},
		// Rule 3: a suite that sets its own OS or architecture keeps it, except for an explicit ddinfra:osArch.
		{
			name:      "suite OS ignores the descriptor",
			code:      []VMOption{WithOS(os.Debian12)},
			selection: hostSelection{descriptor: "ubuntu:24-04"},
			wantOS:    &os.Debian12,
			wantLog:   "ignored: the suite sets host OS debian:12:x86_64",
		},
		{
			name:      "explicit osArch changes the architecture of a suite's Linux OS",
			code:      []VMOption{WithOS(os.Debian12)},
			selection: arm("ddinfra:osArch"),
			wantOS:    ptr(os.Debian12.WithArch(os.ARM64Arch)),
			wantLog:   "host OS: debian:12:arm64 (OS from the suite, architecture from ddinfra:osArch)",
		},
		{
			name:      "explicit osArch applies to a suite's OS, the descriptor doesn't",
			code:      []VMOption{WithOS(os.Debian12)},
			selection: hostSelection{descriptor: "ubuntu:24-04", arch: os.ARM64Arch, archSource: "ddinfra:osArch", explicitArch: true},
			wantOS:    ptr(os.Debian12.WithArch(os.ARM64Arch)),
			wantLog:   "ignoring ddinfra:osDescriptor=ubuntu:24-04: the suite sets host OS debian:12:x86_64",
		},
		{
			name:         "explicit osArch maps a suite's instance type",
			code:         []VMOption{WithOS(os.Debian12), WithInstanceType("t3.xlarge")},
			selection:    arm("ddinfra:osArch"),
			wantOS:       ptr(os.Debian12.WithArch(os.ARM64Arch)),
			wantInstance: "t4g.xlarge",
			wantLog:      "t3.xlarge replaced by t4g.xlarge",
		},
		{
			name:      "explicit osArch equal to the suite's is a no-op",
			code:      []VMOption{WithOS(os.Debian12)},
			selection: hostSelection{arch: os.AMD64Arch, archSource: "ddinfra:osArch", explicitArch: true},
			wantOS:    &os.Debian12,
		},
		{
			name:      "suite architecture ignores the local package's",
			code:      []VMOption{WithOSArch(os.DebianDefault, os.ARM64Arch)},
			selection: hostSelection{arch: os.AMD64Arch, archSource: "local package x_amd64.deb"},
			wantOS:    ptr(os.DebianDefault.WithArch(os.ARM64Arch)),
		},
		{
			name:         "suite OS keeps its instance type",
			code:         []VMOption{WithOS(os.Debian12), WithInstanceType("t3.xlarge")},
			selection:    hostSelection{descriptor: "debian:12:arm64"},
			wantOS:       &os.Debian12,
			wantInstance: "t3.xlarge",
		},
		{
			name:      "explicit osArch on a suite OS without that AMI points at the suite",
			code:      []VMOption{WithOS(os.Ubuntu2204)},
			selection: arm("ddinfra:osArch"),
			wantErr:   "(the suite sets this version: change it in the suite's WithOS/WithOSArch, or drop ddinfra:osArch)",
		},
		{
			name:      "explicit osArch on a suite flavor without arm64 AMI is an error",
			code:      []VMOption{WithOS(os.RedHat10)},
			selection: arm("ddinfra:osArch"),
			wantErr:   "no arm64 AMI for redhat",
		},
		// Rule 4: any other suite uses the selection.
		{
			name:      "descriptor picks the OS",
			selection: hostSelection{descriptor: "debian:12:arm64"},
			wantOS:    ptr(os.Debian12.WithArch(os.ARM64Arch)),
			wantLog:   "host OS: debian:12:arm64 (OS from ddinfra:osDescriptor)",
		},
		{
			name:      "image ID picks the AMI",
			selection: hostSelection{descriptor: "debian:12", imageID: "ami-123"},
			wantOS:    &os.Debian12,
			wantAMI:   "ami-123",
		},
		{
			name:      "invalid descriptor is an error",
			selection: hostSelection{descriptor: "debian"},
			wantErr:   "invalid ddinfra:osDescriptor",
		},
		{
			name:      "arch from the local package combines with the descriptor",
			selection: hostSelection{descriptor: "debian:12", arch: os.ARM64Arch, archSource: "local package x_arm64.deb"},
			wantOS:    ptr(os.Debian12.WithArch(os.ARM64Arch)),
			wantLog:   "host OS: debian:12:arm64 (OS from ddinfra:osDescriptor, architecture from local package x_arm64.deb)",
		},
		{
			name:      "selection equal to the default host leaves the suite options alone",
			code:      []VMOption{WithInstanceType("t3.xlarge")},
			selection: hostSelection{arch: os.AMD64Arch, archSource: "local package x_amd64.deb"},
			wantNoop:  true,
		},
		{
			name:         "selection equal to the default host still maps an arm64 instance type",
			code:         []VMOption{WithInstanceType("t4g.xlarge")},
			selection:    hostSelection{arch: os.AMD64Arch, archSource: "local package x_amd64.deb"},
			wantInstance: "t3.xlarge",
			wantLog:      "t4g.xlarge replaced by t3.xlarge",
		},
		{
			name:      "arch alone applies to the default OS",
			selection: hostSelection{arch: os.ARM64Arch, archSource: "ddinfra:osArch", explicitArch: true},
			wantErr:   "cannot run the host on ubuntu:22-04:arm64 (default OS, architecture from ddinfra:osArch)",
		},
		{
			name:      "descriptor can pick a Windows host for a suite that sets no OS",
			selection: hostSelection{descriptor: "windows-server:2022"},
			wantOS:    &os.WindowsServer2022,
		},
		{
			name:      "arch on the default OS fails when there is no AMI",
			selection: arm("local package x_arm64.deb"),
			wantErr:   "no AMI for ubuntu:22-04:arm64 in platforms.json; ubuntu versions with an arm64 AMI: 18-04, 20-04, 24-04 (pick one with -c ddinfra:osDescriptor=ubuntu:<version>:arm64)",
		},
		{
			name:      "descriptor without AMI is an error suggesting another version",
			selection: hostSelection{descriptor: "debian:11:arm64"},
			wantErr:   "no AMI for debian:11:arm64 in platforms.json; debian versions with an arm64 AMI: 10, 12 (pick one with -c ddinfra:osDescriptor=debian:<version>:arm64)",
		},
		{
			name:      "descriptor flavor without arm64 AMI is an error",
			selection: hostSelection{descriptor: "redhat:10", arch: os.ARM64Arch, archSource: "ddinfra:osArch"},
			wantErr:   "no arm64 AMI for redhat",
		},
		{
			name:      "arch is not applied on top of an image ID",
			selection: hostSelection{descriptor: "debian:12", imageID: "ami-123", arch: os.ARM64Arch, archSource: "ddinfra:osArch"},
			wantOS:    &os.Debian12,
			wantAMI:   "ami-123",
			wantLog:   "ddinfra:osImageID sets an AMI",
		},
		{
			name:         "arch maps an explicit x86 instance type",
			code:         []VMOption{WithInstanceType("t3.xlarge")},
			selection:    hostSelection{descriptor: "debian:12", arch: os.ARM64Arch, archSource: "ddinfra:osArch"},
			wantOS:       ptr(os.Debian12.WithArch(os.ARM64Arch)),
			wantInstance: "t4g.xlarge",
			wantLog:      "t3.xlarge replaced by t4g.xlarge",
		},
		{
			name:         "descriptor naming arm64 maps an explicit x86 instance type",
			code:         []VMOption{WithInstanceType("t3.xlarge")},
			selection:    hostSelection{descriptor: "debian:12:arm64"},
			wantOS:       ptr(os.Debian12.WithArch(os.ARM64Arch)),
			wantInstance: "t4g.xlarge",
		},
		{
			name:         "image ID naming arm64 maps an explicit x86 instance type",
			code:         []VMOption{WithInstanceType("t3.medium")},
			selection:    hostSelection{descriptor: "debian:12:arm64", imageID: "ami-123"},
			wantOS:       ptr(os.Debian12.WithArch(os.ARM64Arch)),
			wantAMI:      "ami-123",
			wantInstance: "t4g.medium",
		},
		{
			name:      "arch fails on an instance type without arm64 equivalent",
			code:      []VMOption{WithInstanceType("g4dn.xlarge")},
			selection: hostSelection{descriptor: "debian:12", arch: os.ARM64Arch, archSource: "ddinfra:osArch"},
			wantErr:   "g4dn.xlarge set by the suite has no known arm64 equivalent",
		},
		{
			name:      "mapped instance size that doesn't exist is an error",
			code:      []VMOption{WithInstanceType("m5.24xlarge")},
			selection: hostSelection{descriptor: "debian:12", arch: os.ARM64Arch, archSource: "ddinfra:osArch"},
			wantErr:   "maps to m6g.24xlarge for arm64, which doesn't exist",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts, logs, err := applyHostSelection(tt.code, tt.selection)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			if tt.wantNoop {
				assert.Len(t, opts, len(tt.code))
				assert.Empty(t, logs)
				args, err := buildArgs(opts...)
				require.NoError(t, err)
				assert.Nil(t, args.osInfo, "no OS added")
				suiteArgs, err := buildArgs(tt.code...)
				require.NoError(t, err)
				assert.Equal(t, suiteArgs.instanceType, args.instanceType)
				return
			}

			args, err := buildArgs(opts...)
			require.NoError(t, err)
			if tt.wantOS == nil {
				assert.Nil(t, args.osInfo)
			} else {
				require.NotNil(t, args.osInfo)
				assert.Equal(t, tt.wantOS.String(), args.osInfo.String())
			}
			assert.Equal(t, tt.wantAMI, args.ami)
			if tt.wantInstance != "" {
				assert.Equal(t, tt.wantInstance, args.instanceType)
			}
			if tt.wantLog != "" {
				assert.True(t, slices.ContainsFunc(logs, func(line string) bool { return strings.Contains(line, tt.wantLog) }),
					"no log line contains %q, got %q", tt.wantLog, logs)
			}
		})
	}
}

func TestInstanceTypeForArch(t *testing.T) {
	tests := []struct {
		in      string
		arch    os.Architecture
		want    string
		wantErr bool
	}{
		{in: "t3.medium", arch: os.ARM64Arch, want: "t4g.medium"},
		{in: "m5.2xlarge", arch: os.ARM64Arch, want: "m6g.2xlarge"},
		{in: "t4g.large", arch: os.ARM64Arch, want: "t4g.large"},
		{in: "t4g.large", arch: os.AMD64Arch, want: "t3.large"},
		{in: "c5.xlarge", arch: os.AMD64Arch, want: "c5.xlarge"},
		{in: "g4dn.xlarge", arch: os.AMD64Arch, want: "g4dn.xlarge"},
		{in: "m6gd.large", arch: os.ARM64Arch, want: "m6gd.large"},
		{in: "m6gd.large", arch: os.AMD64Arch, wantErr: true},
		{in: "a1.large", arch: os.AMD64Arch, wantErr: true},
		{in: "g5g.xlarge", arch: os.ARM64Arch, want: "g5g.xlarge"},
		{in: "m5.24xlarge", arch: os.ARM64Arch, wantErr: true},
		{in: "m6g.medium", arch: os.AMD64Arch, wantErr: true},
		{in: "c5.9xlarge", arch: os.ARM64Arch, wantErr: true},
		{in: "m6g.16xlarge", arch: os.AMD64Arch, want: "m5.16xlarge"},
		{in: "mac2.metal", arch: os.ARM64Arch, wantErr: true},
		{in: "weird", arch: os.ARM64Arch, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.in+"-"+string(tt.arch), func(t *testing.T) {
			got, err := instanceTypeForArch(tt.in, tt.arch)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestArchFromLocalPackage(t *testing.T) {
	layout := func(t *testing.T, files ...string) string {
		dir := t.TempDir()
		for _, f := range files {
			path := filepath.Join(dir, f)
			require.NoError(t, stdos.MkdirAll(filepath.Dir(path), 0o755))
			require.NoError(t, stdos.WriteFile(path, nil, 0o644))
		}
		return dir
	}

	tests := []struct {
		name     string
		files    []string
		want     os.Architecture
		wantFile string
	}{
		{name: "arm64 deb", files: []string{"pkg/datadog-agent_7.87.0-1_arm64.deb"}, want: os.ARM64Arch, wantFile: "datadog-agent_7.87.0-1_arm64.deb"},
		{name: "amd64 deb", files: []string{"pkg/datadog-agent_7.87.0-1_amd64.deb"}, want: os.AMD64Arch},
		{name: "aarch64 rpm", files: []string{"pkg/datadog-agent-7.87.0-1.aarch64.rpm"}, want: os.ARM64Arch},
		{name: "x86_64 suse rpm", files: []string{"suse/pkg/datadog-agent-7.87.0-1.x86_64.rpm"}, want: os.AMD64Arch},
		{name: "dbg package ignored", files: []string{"pkg/datadog-agent-dbg_7.87.0-1_amd64.deb", "pkg/datadog-agent_7.87.0-1_arm64.deb"}, want: os.ARM64Arch},
		{name: "both architectures", files: []string{"pkg/datadog-agent_7.87.0-1_amd64.deb", "pkg/datadog-agent_7.87.0-1_arm64.deb"}},
		{name: "msi only", files: []string{"pkg/datadog-agent-7.87.0-x86_64.msi"}},
		{name: "empty", files: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			arch, file, err := archFromLocalPackage(layout(t, tt.files...))
			require.NoError(t, err)
			assert.Equal(t, tt.want, arch)
			if tt.wantFile != "" {
				assert.Equal(t, tt.wantFile, file)
			}
		})
	}

	t.Run("single file", func(t *testing.T) {
		dir := layout(t, "datadog-agent_7.87.0-1_arm64.deb")
		arch, _, err := archFromLocalPackage(filepath.Join(dir, "datadog-agent_7.87.0-1_arm64.deb"))
		require.NoError(t, err)
		assert.Equal(t, os.ARM64Arch, arch)
	})

	t.Run("missing path", func(t *testing.T) {
		_, _, err := archFromLocalPackage(filepath.Join(t.TempDir(), "nope"))
		assert.Error(t, err)
	})
}

func TestSelectArch(t *testing.T) {
	armDir := t.TempDir()
	require.NoError(t, stdos.MkdirAll(filepath.Join(armDir, "pkg"), 0o755))
	require.NoError(t, stdos.WriteFile(filepath.Join(armDir, "pkg", "datadog-agent_7.87.0-1_arm64.deb"), nil, 0o644))

	t.Run("ddinfra:osArch wins over the local package", func(t *testing.T) {
		arch, source, err := selectArch("x86_64", armDir)
		require.NoError(t, err)
		assert.Equal(t, os.AMD64Arch, arch)
		assert.Equal(t, "ddinfra:osArch", source)
	})
	t.Run("architecture of the package the Agent is installed from", func(t *testing.T) {
		arch, source, err := selectArch("", armDir)
		require.NoError(t, err)
		assert.Equal(t, os.ARM64Arch, arch)
		assert.Equal(t, "local package datadog-agent_7.87.0-1_arm64.deb", source)
	})
	t.Run("nothing selected without osArch or local package", func(t *testing.T) {
		arch, source, err := selectArch("", "")
		require.NoError(t, err)
		assert.Empty(t, arch)
		assert.Empty(t, source)
	})
	t.Run("invalid osArch", func(t *testing.T) {
		_, _, err := selectArch("sparc", "")
		assert.ErrorContains(t, err, "invalid ddinfra:osArch")
	})
}

func TestParseArch(t *testing.T) {
	arch, err := parseArch("aarch64")
	require.NoError(t, err)
	assert.Equal(t, os.ARM64Arch, arch)

	_, err = parseArch("sparc")
	assert.Error(t, err)

	_, err = parseArch("")
	assert.Error(t, err)
}

func ptr[T any](v T) *T { return &v }
