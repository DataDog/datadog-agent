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

// hostSelection holds the host choices read from the stack configuration, for suites that set no host OS
// in their code (see applyHostSelection):
//   - descriptor (ddinfra:osDescriptor) or imageID (ddinfra:osImageID) picks the OS;
//   - arch (ddinfra:osArch, or else the architecture of the ddagent:localPackage package the Agent is
//     installed from) picks the architecture of a Linux host. An explicit ddinfra:osArch (explicitArch)
//     also applies to suites that set their own OS.
type hostSelection struct {
	descriptor   string
	imageID      string
	arch         os.Architecture
	archSource   string
	explicitArch bool
}

func (o hostSelection) isEmpty() bool {
	return o.descriptor == "" && o.imageID == "" && o.arch == ""
}

// hostSelectionFromEnvironment reads the host selection from the stack configuration. localPackage is the
// package Run will install the Agent from (see localPackageToInstall), empty if none: its architecture is
// used when ddinfra:osArch is not set.
func hostSelectionFromEnvironment(e aws.Environment, localPackage string) (hostSelection, error) {
	o := hostSelection{
		descriptor: e.InfraOSDescriptor(),
		imageID:    e.InfraOSImageID(),
	}
	var err error
	o.arch, o.archSource, err = selectArch(e.InfraOSArch(), localPackage)
	o.explicitArch = e.InfraOSArch() != ""
	return o, err
}

// selectArch returns the host architecture from ddinfra:osArch, or else from the local package the Agent
// is installed from, with where it came from. Both empty: no architecture is selected.
func selectArch(osArch, localPackage string) (os.Architecture, string, error) {
	if osArch != "" {
		arch, err := parseArch(osArch)
		if err != nil {
			return "", "", fmt.Errorf("invalid ddinfra:osArch: %w", err)
		}
		return arch, "ddinfra:osArch", nil
	}
	if localPackage == "" {
		return "", "", nil
	}
	arch, file, err := archFromLocalPackage(localPackage)
	if err != nil || arch == "" {
		return "", "", err
	}
	return arch, "local package " + file, nil
}

// applyHostSelection returns the VM options to use: the suite's options (code) with the host selection from
// the stack config applied. It also returns one human-readable line per decision, to be logged.
//
// Resolution order, first match wins:
//  1. macOS and Windows hosts set by the suite are never changed;
//  2. a suite that sets its own AMI (WithAMI) is not changed;
//  3. a suite that sets its own OS or architecture (WithOS, WithOSArch) keeps it, except that an explicit
//     ddinfra:osArch still sets the architecture of its Linux host: running a suite locally against a
//     package of another architecture must not need a code change. ddinfra:osDescriptor, osImageID and
//     the local package's architecture don't change it (CI passes a local package to every e2e job);
//  4. any other suite uses ddinfra:osDescriptor / ddinfra:osImageID for the OS (defaultHostOS otherwise),
//     and ddinfra:osArch or the local package's architecture for a Linux host.
//
// When the architecture changes, an explicit instance type is mapped to the same size in it.
//
// macOS and Windows suites always set their OS, so rule 3 covers rule 1 for them. A suite that sets no OS
// can still get a Windows or macOS host from ddinfra:osDescriptor (dda inv aws.create-vm relies on it); its
// architecture is then left alone.
func applyHostSelection(code []VMOption, o hostSelection) ([]VMOption, []string, error) {
	if o.isEmpty() {
		return code, nil, nil
	}

	args, err := buildArgs(code...)
	if err != nil {
		return nil, nil, err
	}

	if args.ami != "" {
		return code, []string{fmt.Sprintf("host selection from the stack config ignored: the suite sets AMI %s", args.ami)}, nil
	}
	if args.osInfo != nil {
		return applyArchToSuiteOS(code, args, o)
	}

	var logs []string
	var opts []VMOption
	selected := defaultHostOS
	if o.descriptor != "" {
		selected, err = parseDescriptor(o.descriptor)
		if err != nil {
			return nil, nil, fmt.Errorf("invalid ddinfra:osDescriptor: %w", err)
		}
	}

	if o.descriptor == "" && o.imageID == "" && o.arch == selected.Architecture {
		// The selection is the default host (e.g. the amd64 packages of an x64 CI job), which NewVM picks
		// anyway: only an explicit instance type of the other architecture needs replacing.
		instanceOpts, instanceLogs, err := instanceTypeOptions(args, selected)
		if err != nil || len(instanceOpts) == 0 {
			return code, nil, err
		}
		return append(code[:len(code):len(code)], instanceOpts...), instanceLogs, nil
	}
	if o.arch != "" && o.arch != selected.Architecture {
		switch {
		case selected.Family() != os.LinuxFamily:
			logs = append(logs, fmt.Sprintf("host architecture %s (from %s) not used: %s is not a Linux host", o.arch, o.archSource, selected))
		case o.imageID != "":
			logs = append(logs, fmt.Sprintf("host architecture %s (from %s) not used: ddinfra:osImageID sets an AMI", o.arch, o.archSource))
		default:
			selected = selected.WithArch(o.arch)
		}
	}

	if o.imageID != "" {
		opts = append(opts, WithAMI(o.imageID, selected, selected.Architecture))
		logs = append(logs, fmt.Sprintf("host OS from %s: AMI %s (%s)", describeEnvOS(o), o.imageID, selected))
	} else {
		if err := checkAMIAvailable(selected, false); err != nil {
			return nil, nil, fmt.Errorf("cannot run the host on %s (%s): %w", selected, describeSelection(o), err)
		}
		opts = append(opts, WithOS(selected))
		logs = append(logs, fmt.Sprintf("host OS: %s (%s)", selected, describeSelection(o)))
	}

	// The OS goes before the suite's options, which set none; the instance type goes after, to replace the
	// suite's own.
	opts = append(opts, code...)

	instanceOpts, instanceLogs, err := instanceTypeOptions(args, selected)
	if err != nil {
		return nil, nil, err
	}
	return append(opts, instanceOpts...), append(logs, instanceLogs...), nil
}

// applyArchToSuiteOS applies rule 3 of applyHostSelection to a suite that sets its own OS: only an explicit
// ddinfra:osArch changes it, and only the architecture of a Linux host.
func applyArchToSuiteOS(code []VMOption, args *vmArgs, o hostSelection) ([]VMOption, []string, error) {
	suiteOS := *args.osInfo
	ignored := fmt.Sprintf("host selection from the stack config ignored: the suite sets host OS %s", suiteOS)
	if !o.explicitArch || o.arch == suiteOS.Architecture {
		return code, []string{ignored}, nil
	}
	if suiteOS.Family() != os.LinuxFamily {
		return code, []string{fmt.Sprintf("host architecture %s (from %s) not used: %s is not a Linux host", o.arch, o.archSource, suiteOS)}, nil
	}

	selected := suiteOS.WithArch(o.arch)
	if err := checkAMIAvailable(selected, true); err != nil {
		return nil, nil, fmt.Errorf("cannot run the host on %s (architecture from %s): %w", selected, o.archSource, err)
	}
	opts := append(code[:len(code):len(code)], WithOS(selected))
	logs := []string{fmt.Sprintf("host OS: %s (OS from the suite, architecture from %s)", selected, o.archSource)}
	if o.descriptor != "" || o.imageID != "" {
		logs = append(logs, fmt.Sprintf("ignoring %s: the suite sets host OS %s", describeEnvOS(o), suiteOS))
	}
	instanceOpts, instanceLogs, err := instanceTypeOptions(args, selected)
	if err != nil {
		return nil, nil, err
	}
	return append(opts, instanceOpts...), append(logs, instanceLogs...), nil
}

// instanceTypeOptions maps an explicit instance type to the same size in the architecture of selected. They
// go after the suite's options, to replace its own instance type.
func instanceTypeOptions(args *vmArgs, selected os.Descriptor) ([]VMOption, []string, error) {
	if args.instanceType == "" {
		return nil, nil, nil
	}
	instanceType, err := instanceTypeForArch(args.instanceType, selected.Architecture)
	if err != nil {
		return nil, nil, fmt.Errorf("cannot run the host on %s: %w", selected, err)
	}
	if instanceType == args.instanceType {
		return nil, nil, nil
	}
	return []VMOption{WithInstanceType(instanceType)},
		[]string{fmt.Sprintf("host instance type %s replaced by %s for %s", args.instanceType, instanceType, selected.Architecture)}, nil
}

// localPackageToInstall returns the local package Run will install the Agent from: the path the suite's
// Agent options resolve to, which may differ from ddagent:localPackage (agentparams.WithLocalPackage).
// It returns "" when the Agent isn't installed from a local package.
func localPackageToInstall(e aws.Environment, params *Params) (string, error) {
	if params.agentOptions == nil || params.installUpdater {
		return "", nil
	}
	agentParams, err := agentparams.NewParams(&e, params.agentOptions...)
	if err != nil {
		return "", fmt.Errorf("resolving the Agent options: %w", err)
	}
	return agentParams.Version.LocalPath, nil
}

// describeSelection says where the selected OS and architecture come from, for the log line.
func describeSelection(o hostSelection) string {
	parts := []string{}
	if o.descriptor != "" {
		parts = append(parts, "OS from ddinfra:osDescriptor")
	} else {
		parts = append(parts, "default OS")
	}
	if o.arch != "" {
		parts = append(parts, "architecture from "+o.archSource)
	}
	return strings.Join(parts, ", ")
}

func describeEnvOS(o hostSelection) string {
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
// suiteOS tells whether the suite sets the OS itself, in which case ddinfra:osDescriptor can't change it.
func checkAMIAvailable(d os.Descriptor, suiteOS bool) error {
	if d.Version == "" {
		return nil
	}
	if _, err := aws.GetAMI(&d); err != nil {
		available := aws.AvailableVersions(d.Flavor, d.Architecture)
		if len(available) == 0 {
			return fmt.Errorf("no %s AMI for %s in platforms.json", d.Architecture, d.Flavor)
		}
		hint := fmt.Sprintf("pick one with -c ddinfra:osDescriptor=%s:<version>:%s", d.Flavor, d.Architecture)
		if suiteOS {
			hint = "the suite sets this version: change it in the suite's WithOS/WithOSArch, or drop ddinfra:osArch"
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
		return "", fmt.Errorf("instance type %s set by the suite has no known %s equivalent; set one in the suite or drop ddinfra:osArch", instanceType, arch)
	}
	if !slices.Contains(instanceSizes[mapped], size) {
		return "", fmt.Errorf("instance type %s set by the suite maps to %s.%s for %s, which doesn't exist; set an %s instance type in the suite or drop ddinfra:osArch", instanceType, mapped, size, arch, arch)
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
	return os.DescriptorFromString(s, defaultHostOS), nil
}
