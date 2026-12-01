// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package ec2

import (
	"errors"
	"fmt"
	stdos "os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/agentparams"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/os"
	"github.com/DataDog/datadog-agent/test/e2e-framework/resources/aws"
)

// hostOverride holds the run-time choices for the host OS, read from the stack configuration:
//   - descriptor (ddinfra:osDescriptor) and imageID (ddinfra:osImageID) pick the whole OS, but only
//     for suites that don't set one in code;
//   - arch changes only the architecture of a Linux host. From ddinfra:osArch, it also applies to a suite
//     that pins its OS. Derived from the ddagent:localPackage package (archFromPackage), it only applies
//     to suites that set no OS: CI passes a local package to every e2e job, and a suite that pins an
//     architecture must keep it.
type hostOverride struct {
	descriptor      string
	imageID         string
	arch            os.Architecture
	archSource      string
	archFromPackage bool
}

func (o hostOverride) isEmpty() bool {
	return o.descriptor == "" && o.imageID == "" && o.arch == ""
}

// hostOverrideFromEnvironment reads the host override from the stack configuration. installsLocalPackage
// tells whether the Agent will be installed from ddagent:localPackage, the only case where the package's
// architecture is used.
func hostOverrideFromEnvironment(e aws.Environment, installsLocalPackage bool) (hostOverride, error) {
	o := hostOverride{
		descriptor: e.InfraOSDescriptor(),
		imageID:    e.InfraOSImageID(),
	}
	if archStr := e.InfraOSArch(); archStr != "" {
		arch, err := parseArch(archStr)
		if err != nil {
			return o, fmt.Errorf("invalid ddinfra:osArch: %w", err)
		}
		o.arch, o.archSource = arch, "ddinfra:osArch"
	} else if pkg := e.AgentLocalPackage(); pkg != "" && installsLocalPackage {
		arch, file, err := archFromLocalPackage(pkg)
		if err != nil {
			return o, err
		}
		if arch != "" {
			o.arch, o.archSource, o.archFromPackage = arch, "local package "+file, true
		}
	}
	return o, nil
}

// resolveHostOverride returns the VM options to use: the suite's options (code) with the override applied.
// It also returns one human-readable line per decision, to be logged.
//
// Rules:
//   - an explicit AMI in code (WithAMI) is never changed;
//   - the descriptor/image ID is prepended, so it only applies when the code sets no OS;
//   - the architecture is appended, so it wins, but only for Linux hosts, and it changes nothing but
//     the architecture (and an explicit instance type, mapped to the same size in the other architecture);
//   - an architecture derived from the local package is ignored when the suite pins its OS.
func resolveHostOverride(code []VMOption, o hostOverride) ([]VMOption, []string, error) {
	if o.isEmpty() {
		return code, nil, nil
	}

	args, err := buildArgs(code...)
	if err != nil {
		return nil, nil, err
	}

	if args.ami != "" {
		return code, []string{fmt.Sprintf("host OS override ignored: the suite pins AMI %s", args.ami)}, nil
	}

	var logs []string
	var envOpts []VMOption
	envAMI := false
	var base os.Descriptor

	if args.osInfo != nil {
		base = *args.osInfo
		if o.descriptor != "" || o.imageID != "" {
			logs = append(logs, fmt.Sprintf("ignoring %s: the suite pins host OS %s", describeEnvOS(o), base))
		}
	} else {
		base = os.UbuntuDefault
		if o.descriptor != "" {
			base, err = parseDescriptor(o.descriptor)
			if err != nil {
				return nil, nil, fmt.Errorf("invalid ddinfra:osDescriptor: %w", err)
			}
		}
		switch {
		case o.imageID != "":
			envOpts = append(envOpts, WithAMI(o.imageID, base, base.Architecture))
			envAMI = true
			logs = append(logs, fmt.Sprintf("host OS from %s: AMI %s (%s)", describeEnvOS(o), o.imageID, base))
		case o.descriptor != "":
			envOpts = append(envOpts, WithOS(base))
			logs = append(logs, fmt.Sprintf("host OS from ddinfra:osDescriptor: %s", base))
		}
	}

	pinned := args.osInfo != nil
	if o.descriptor != "" && !pinned && !envAMI {
		if err := checkAMIAvailable(base, false); err != nil {
			return nil, nil, fmt.Errorf("cannot use ddinfra:osDescriptor=%s: %w", o.descriptor, err)
		}
	}

	opts := append(envOpts, code...)
	final := base
	overridden := len(envOpts) > 0

	if o.arch != "" && o.arch != base.Architecture {
		switch {
		case o.archFromPackage && pinned:
			logs = append(logs, fmt.Sprintf("host architecture of the %s (%s) not used: the suite pins host OS %s", o.archSource, o.arch, base))
		case base.Family() != os.LinuxFamily:
			logs = append(logs, fmt.Sprintf("host architecture override to %s (from %s) skipped: %s is not a Linux host", o.arch, o.archSource, base))
		case envAMI:
			logs = append(logs, fmt.Sprintf("host architecture override to %s (from %s) skipped: ddinfra:osImageID sets an AMI", o.arch, o.archSource))
		default:
			final = base.WithArch(o.arch)
			if err := checkAMIAvailable(final, pinned); err != nil {
				return nil, nil, fmt.Errorf("cannot run the host on %s (from %s): %w", o.arch, o.archSource, err)
			}
			opts = append(opts, WithOS(final))
			overridden = true
			logs = append(logs, fmt.Sprintf("host OS: %s (architecture from %s)", final, o.archSource))
		}
	}

	// An explicit instance type must run the architecture the override picked, whether it came from
	// ddinfra:osArch, the local package, or a descriptor or image ID that names the architecture.
	if overridden && args.instanceType != "" {
		instanceType, err := instanceTypeForArch(args.instanceType, final.Architecture)
		if err != nil {
			return nil, nil, fmt.Errorf("cannot run the host on %s: %w", final, err)
		}
		if instanceType != args.instanceType {
			opts = append(opts, WithInstanceType(instanceType))
			logs = append(logs, fmt.Sprintf("host instance type %s replaced by %s for %s", args.instanceType, instanceType, final.Architecture))
		}
	}
	return opts, logs, nil
}

// installsLocalPackage tells whether Run will install the Agent from ddagent:localPackage.
func installsLocalPackage(e aws.Environment, params *Params) bool {
	if e.AgentLocalPackage() == "" || params.agentOptions == nil || params.installUpdater {
		return false
	}
	agentParams, err := agentparams.NewParams(&e, params.agentOptions...)
	return err == nil && agentParams.Version.LocalPath != ""
}

func describeEnvOS(o hostOverride) string {
	parts := []string{}
	if o.descriptor != "" {
		parts = append(parts, "ddinfra:osDescriptor="+o.descriptor)
	}
	if o.imageID != "" {
		parts = append(parts, "ddinfra:osImageID="+o.imageID)
	}
	return strings.Join(parts, ", ")
}

// checkAMIAvailable checks that platforms.json has an AMI for d. A descriptor without a version is left to
// resolveOS, which picks the flavor's default version or the latest AMI (ddinfra:osImageIDUseLatest).
// pinned tells whether the suite sets the OS itself, in which case ddinfra:osDescriptor can't change it.
func checkAMIAvailable(d os.Descriptor, pinned bool) error {
	if d.Version == "" {
		return nil
	}
	if _, err := aws.GetAMI(&d); err != nil {
		available := aws.AvailableVersions(d.Flavor, d.Architecture)
		if len(available) == 0 {
			return fmt.Errorf("no %s AMI for %s in platforms.json", d.Architecture, d.Flavor)
		}
		hint := fmt.Sprintf("pick one with -c ddinfra:osDescriptor=%s:<version>:%s", d.Flavor, d.Architecture)
		if pinned {
			hint = "the suite pins this version: change it in the suite's WithOS/WithOSArch, or drop the architecture override"
		}
		return fmt.Errorf("no AMI for %s in platforms.json; %s versions with an %s AMI: %s (%s)",
			d, d.Flavor, d.Architecture, strings.Join(available, ", "), hint)
	}
	return nil
}

// x86ToGraviton maps x86 EC2 instance families to the Graviton (arm64) family used for the same size.
var x86ToGraviton = map[string]string{
	"t2":  "t4g",
	"t3":  "t4g",
	"t3a": "t4g",
	"m5":  "m6g",
	"m5a": "m6g",
	"m6i": "m6g",
	"m6a": "m6g",
	"m7i": "m7g",
	"m7a": "m7g",
	"c5":  "c6g",
	"c5a": "c6g",
	"c6i": "c6g",
	"c6a": "c6g",
	"c7i": "c7g",
	"c7a": "c7g",
	"r5":  "r6g",
	"r5a": "r6g",
	"r6i": "r6g",
	"r6a": "r6g",
	"r7i": "r7g",
}

// gravitonToX86 maps Graviton (arm64) EC2 instance families to the x86 family used for the same size.
var gravitonToX86 = map[string]string{
	"t4g": "t3",
	"m6g": "m5",
	"m7g": "m7i",
	"m8g": "m7i",
	"c6g": "c5",
	"c7g": "c7i",
	"c8g": "c7i",
	"r6g": "r5",
	"r7g": "r7i",
	"r8g": "r7i",
}

// instanceSizes lists the sizes of the families instanceTypeForArch maps to, so that a mapping never names
// an instance type AWS doesn't offer (e.g. m6g stops at 16xlarge, m5 starts at large).
var instanceSizes = func() map[string][]string {
	burstable := []string{"nano", "micro", "small", "medium", "large", "xlarge", "2xlarge"}
	graviton := []string{"medium", "large", "xlarge", "2xlarge", "4xlarge", "8xlarge", "12xlarge", "16xlarge", "metal"}
	x86Gen5 := []string{"large", "xlarge", "2xlarge", "4xlarge", "8xlarge", "12xlarge", "16xlarge", "24xlarge", "metal"}
	x86Gen7 := []string{"large", "xlarge", "2xlarge", "4xlarge", "8xlarge", "12xlarge", "16xlarge", "24xlarge", "48xlarge", "metal-24xl", "metal-48xl"}
	return map[string][]string{
		"t4g": burstable, "t3": burstable,
		"m6g": graviton, "m7g": graviton, "c6g": graviton, "c7g": graviton, "r6g": graviton, "r7g": graviton,
		"m5": x86Gen5, "r5": x86Gen5,
		"c5":  {"large", "xlarge", "2xlarge", "4xlarge", "9xlarge", "12xlarge", "18xlarge", "24xlarge", "metal"},
		"m7i": x86Gen7, "c7i": x86Gen7, "r7i": x86Gen7,
	}
}()

// gravitonFamily matches the EC2 instance families that run arm64: AWS names Graviton families
// <letters><generation>g<options> (t4g, m6gd, c7gn, x2gd, im4gn, g5g), plus the first-generation a1.
var gravitonFamily = regexp.MustCompile(`^(a1|[a-z]+[0-9]+g[a-z]*)$`)

func isGravitonFamily(family string) bool {
	return gravitonFamily.MatchString(family)
}

// instanceTypeForArch returns an instance type of the same size as instanceType that runs arch.
func instanceTypeForArch(instanceType string, arch os.Architecture) (string, error) {
	family, size, ok := strings.Cut(instanceType, ".")
	if !ok {
		return "", fmt.Errorf("unexpected instance type %q", instanceType)
	}
	from := gravitonToX86
	if arch == os.ARM64Arch {
		from = x86ToGraviton
	}
	mapped, ok := from[family]
	if !ok {
		// Not a family the tables convert: keep it if it already runs arch.
		if isGravitonFamily(family) == (arch == os.ARM64Arch) {
			return instanceType, nil
		}
		return "", fmt.Errorf("instance type %s set by the suite has no known %s equivalent; set one in the suite or drop the architecture override", instanceType, arch)
	}
	if !slices.Contains(instanceSizes[mapped], size) {
		return "", fmt.Errorf("instance type %s set by the suite maps to %s.%s for %s, which doesn't exist; set an %s instance type in the suite or drop the architecture override", instanceType, mapped, size, arch, arch)
	}
	return mapped + "." + size, nil
}

// archFromLocalPackage returns the architecture of the Linux Agent packages at path (a package file, or a
// directory laid out for ddagent:localPackage: <dir>/pkg and <dir>/suse/pkg), from their file names.
// It returns an empty architecture when there is no Linux package, or packages of both architectures.
func archFromLocalPackage(path string) (os.Architecture, string, error) {
	info, err := stdos.Stat(path)
	if err != nil {
		return "", "", fmt.Errorf("reading ddagent:localPackage: %w", err)
	}
	var files []string
	if info.IsDir() {
		for _, dir := range []string{filepath.Join(path, "pkg"), filepath.Join(path, "suse", "pkg")} {
			entries, err := stdos.ReadDir(dir)
			if errors.Is(err, stdos.ErrNotExist) {
				continue
			} else if err != nil {
				return "", "", fmt.Errorf("reading ddagent:localPackage: %w", err)
			}
			for _, entry := range entries {
				if !entry.IsDir() {
					files = append(files, entry.Name())
				}
			}
		}
	} else {
		files = []string{filepath.Base(path)}
	}

	var found os.Architecture
	var foundFile string
	for _, file := range files {
		if !strings.HasSuffix(file, ".deb") && !strings.HasSuffix(file, ".rpm") {
			continue
		}
		if strings.Contains(file, "-dbg_") || strings.Contains(file, "-dbg-") {
			continue
		}
		arch := archFromPackageName(file)
		if arch == "" {
			continue
		}
		if found != "" && arch != found {
			return "", "", nil
		}
		found, foundFile = arch, file
	}
	return found, foundFile, nil
}

func archFromPackageName(name string) os.Architecture {
	switch {
	case strings.Contains(name, "arm64"), strings.Contains(name, "aarch64"):
		return os.ARM64Arch
	case strings.Contains(name, "amd64"), strings.Contains(name, "x86_64"):
		return os.AMD64Arch
	}
	return ""
}

// parseArch is os.ArchitectureFromString without the panic, and without the empty-string default.
func parseArch(s string) (arch os.Architecture, err error) {
	if s == "" {
		return "", errors.New("empty architecture")
	}
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%v", r)
		}
	}()
	return os.ArchitectureFromString(s), nil
}

// parseDescriptor is os.DescriptorFromString without the panic.
func parseDescriptor(s string) (d os.Descriptor, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%v", r)
		}
	}()
	return os.DescriptorFromString(s, os.UbuntuDefault), nil
}
