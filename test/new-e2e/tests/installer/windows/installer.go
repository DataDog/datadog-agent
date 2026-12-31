// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package installer

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/components"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/fleet/framework/packages"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/installer/windows/consts"

	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/utils/e2e/client"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/utils/optional"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/fleet/framework/daemon"
	windowsCommon "github.com/DataDog/datadog-agent/test/new-e2e/tests/windows/common"
)

// DatadogInstallerRunner represents an interface for the Datadog Installer
type DatadogInstallerRunner interface {
	// type  helpers
	SetBinaryPath(path string)
	BinaryPath() string

	// subcommands
	Version() (string, error)
	InstallPackage(pkg packages.Package, opts ...Option) (string, error)
	InstallExperiment(pkg packages.Package) (string, error)
	RemovePackage(packageName string) (string, error)
	Status() (string, error)
	Purge() (string, error)
	GarbageCollect() (string, error)

	// MSI commands
	// TODO: we should separate installation from the command line interface
	Install(opts ...MsiOption) error
	Uninstall(opts ...MsiOption) error
}

// DatadogInstaller represents an interface to the Datadog Installer on the remote host.
type DatadogInstaller struct {
	binaryPath          string
	env                 *environments.WindowsHost
	defaultInstallerURL string
	outputDir           string
}

// NewDatadogInstaller instantiates a new instance of the Datadog Installer running
// on a remote Windows host.
func NewDatadogInstaller(env *environments.WindowsHost, msiURL, outputDir string) *DatadogInstaller {
	if outputDir == "" {
		outputDir = os.TempDir()
	}

	return &DatadogInstaller{
		binaryPath:          path.Join(consts.Path, consts.BinaryName),
		env:                 env,
		outputDir:           outputDir,
		defaultInstallerURL: msiURL,
	}
}

// SetBinaryPath sets the path to the Datadog Installer binary.
func (d *DatadogInstaller) SetBinaryPath(path string) {
	d.binaryPath = path
}

// BinaryPath returns the path to the Datadog Installer binary.
func (d *DatadogInstaller) BinaryPath() string {
	return d.binaryPath
}

// execute runs an installer subcommand with the API key and site, plus any variables set with WithExtraEnvVars.
func (d *DatadogInstaller) execute(cmd string, opts ...Option) (string, error) {
	var params Params
	if err := optional.ApplyOptions(&params, opts); err != nil {
		return "", err
	}
	envVars := packages.Env()
	maps.Copy(envVars, params.extraEnvVars)

	output, err := d.env.RemoteHost.Execute(fmt.Sprintf("& \"%s\" %s", d.binaryPath, cmd), client.WithEnvVariables(envVars))
	if err != nil {
		return output, err
	}
	return strings.TrimSpace(output), nil
}

// executeFromCopy executes a command using a copy of the Datadog Installer binary that is created
// outside of the install directory. This is useful for commands that may remove the installer binary
func (d *DatadogInstaller) executeFromCopy(cmd string, options ...client.ExecuteOption) (string, error) {
	// Create temp file
	tempFile, err := windowsCommon.GetTemporaryFile(d.env.RemoteHost)
	if err != nil {
		return "", err
	}
	defer d.env.RemoteHost.Remove(tempFile) //nolint:errcheck
	// ensure it has a .exe extension
	exeTempFile := tempFile + ".exe"
	defer d.env.RemoteHost.Remove(exeTempFile) //nolint:errcheck
	// must pass -Force b/c the temporary file is already created
	copyCmd := fmt.Sprintf(`Copy-Item -Force -Path "%s" -Destination "%s"`, d.binaryPath, exeTempFile)
	_, err = d.env.RemoteHost.Execute(copyCmd)
	if err != nil {
		return "", err
	}
	// Execute the command with the copied binary
	output, err := d.env.RemoteHost.Execute(fmt.Sprintf("& \"%s\" %s", exeTempFile, cmd), options...)
	if err != nil {
		return output, err
	}
	return strings.TrimSpace(output), nil
}

// Version returns the version of the Datadog Installer on the host.
func (d *DatadogInstaller) Version() (string, error) {
	return d.execute("version")
}

// InstallPackage will attempt to use the Datadog Installer to install the package given in parameter.
//
// Note: This command is a direct call to the installer and does not use the daemon.
// Use WithExtraEnvVars to pass extra variables, e.g. DD_APM_INSTRUMENTATION_ENABLED.
func (d *DatadogInstaller) InstallPackage(pkg packages.Package, opts ...Option) (string, error) {
	return d.execute("install "+pkg.URL(), opts...)
}

// InstallExperiment will attempt to use the Datadog Installer to start an experiment for the package given in parameter.
func (d *DatadogInstaller) InstallExperiment(pkg packages.Package) (string, error) {
	return d.execute("install-experiment " + pkg.URL())
}

// RemovePackage requests that the Datadog Installer removes a package on the remote host.
func (d *DatadogInstaller) RemovePackage(packageName string) (string, error) {
	return d.execute("remove " + packageName)
}

// Status returns the status provided by the running daemon
func (d *DatadogInstaller) Status() (string, error) {
	return d.execute("status")
}

// Purge runs the purge command, removing all packages.
func (d *DatadogInstaller) Purge() (string, error) {
	// executeFromCopy is used here because the installer will remove itself
	// if purge is run from the install directory it may cause an uninstall failure due
	// to the file being in use.
	return d.executeFromCopy("purge")
}

// GarbageCollect runs the garbage-collect command, removing unused packages.
func (d *DatadogInstaller) GarbageCollect() (string, error) {
	return d.execute("garbage-collect")
}

// Install will attempt to install the Datadog Agent on the remote host.
// By default, it will use the installer from the current pipeline.
func (d *DatadogInstaller) Install(opts ...MsiOption) error {
	params := MsiParams{
		msiLogFilename: "install.log",
		installerURL:   d.defaultInstallerURL,
	}
	err := optional.ApplyOptions(&params, opts)
	if err != nil {
		return err
	}

	// MSI can install from a URL or a local file
	remoteMSIPath := params.installerURL
	if after, ok := strings.CutPrefix(remoteMSIPath, "file://"); ok {
		// developer provided a local file, put it on the remote host
		localMSIPath := after
		remoteMSIPath, err = windowsCommon.GetTemporaryFile(d.env.RemoteHost)
		if err != nil {
			return err
		}
		d.env.RemoteHost.CopyFile(localMSIPath, remoteMSIPath)
	}
	if remoteMSIPath == "" {
		return errors.New("MSI URL/path is required but was not provided")
	}
	logPath := filepath.Join(d.outputDir, params.msiLogFilename)
	if _, err := os.Stat(logPath); err == nil {
		return fmt.Errorf("log file %s already exists", logPath)
	}
	msiArgList := params.msiArgs[:]
	if params.agentUser != "" {
		msiArgList = append(msiArgList, fmt.Sprintf(`DDAGENTUSER_NAME="%s"`, params.agentUser))
	}
	msiArgs := ""
	if msiArgList != nil {
		msiArgs = strings.Join(msiArgList, " ")
	}
	return windowsCommon.InstallMSI(d.env.RemoteHost, remoteMSIPath, msiArgs, logPath)
}

// Uninstall will attempt to uninstall the Datadog Agent on the remote host.
func (d *DatadogInstaller) Uninstall(opts ...MsiOption) error {
	params := MsiParams{
		msiLogFilename: "uninstall.log",
	}
	err := optional.ApplyOptions(&params, opts)
	if err != nil {
		return err
	}

	productCode, err := windowsCommon.GetProductCodeByName(d.env.RemoteHost, "Datadog Agent")
	if err != nil {
		return err
	}

	logPath := filepath.Join(d.outputDir, params.msiLogFilename)
	if _, err := os.Stat(logPath); err == nil {
		return fmt.Errorf("log file %s already exists", logPath)
	}
	msiArgs := ""
	if params.msiArgs != nil {
		msiArgs = strings.Join(params.msiArgs, " ")
	}
	return windowsCommon.MsiExec(d.env.RemoteHost, "/x", productCode, msiArgs, logPath)
}

// createFileRegistryFromLocalOCI uploads a local OCI package to the remote host and prepares it to
// be used as a `file://` package path for the daemon downloader.
//
// returns the path to the extracted package on the remote host.
//
// Currently, this requires extracting the OCI package to a directory.
func createFileRegistryFromLocalOCI(host *components.RemoteHost, localPackagePath string) (string, error) {
	// Upload OCI package to temporary path
	remotePath, err := windowsCommon.GetTemporaryFile(host)
	if err != nil {
		return "", err
	}
	host.CopyFile(localPackagePath, remotePath)
	// Extract OCI package
	outPath := remotePath + ".extracted"
	// tar is a built-in command on Windows 10+
	cmd := fmt.Sprintf("mkdir %s; tar -xf %s -C %s", outPath, remotePath, outPath)
	_, err = host.Execute(cmd)
	if err != nil {
		return "", err
	}
	// return path to extracted package
	return outPath, nil
}

// CreatePackageSourceIfLocal will create a package on the remote host if the URL is a local file.
// This is useful for development to test local packages.
func CreatePackageSourceIfLocal(host *components.RemoteHost, pkg packages.Package) (packages.Package, error) {
	url := pkg.URL()
	// If the URL is a file, upload it to the remote host
	if after, ok := strings.CutPrefix(url, "file://"); ok {
		localPath := after
		outPath, err := createFileRegistryFromLocalOCI(host, localPath)
		if err != nil {
			return pkg, err
		}
		// Must replace slashes so that daemon can parse it correctly
		outPath = strings.ReplaceAll(outPath, "\\", "/")
		pkg.LocalURL = "file://" + outPath
	}
	return pkg, nil
}

// ConfigExperiment represents a configuration experiment for the Datadog Installer.
type ConfigExperiment struct {
	ID    string                 `json:"id"`
	Files []ConfigExperimentFile `json:"files"`
}

// ConfigExperimentFile represents a configuration file in a config experiment.
type ConfigExperimentFile struct {
	Path          string          `json:"path"`
	Contents      json.RawMessage `json:"contents"`
	FileOperation string          `json:"file_op,omitempty"`
}

// operations returns the daemon payload that applies the config experiment, merge-patching the
// files that set no operation.
func (c ConfigExperiment) operations() daemon.ConfigOperations {
	operations := daemon.ConfigOperations{DeploymentID: c.ID, FileOperations: make([]daemon.FileOperation, len(c.Files))}
	for i, file := range c.Files {
		operations.FileOperations[i] = daemon.FileOperation{
			FileOperationType: daemon.FileOperationType(cmp.Or(file.FileOperation, string(daemon.FileOperationMergePatch))),
			FilePath:          file.Path,
			Patch:             file.Contents,
		}
	}
	return operations
}
