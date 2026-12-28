// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build windows

package flare

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"

	flaretypes "github.com/DataDog/datadog-agent/comp/core/flare/types"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/winutil"
)

var (
	modWinEvtAPI     = windows.NewLazySystemDLL("wevtapi.dll")
	procEvtExportLog = modWinEvtAPI.NewProc("EvtExportLog")

	eventLogChannelsToExport = map[string]string{
		"System":      "Event/System/Provider[@Name=\"Service Control Manager\"]",
		"Application": "Event/System/Provider[@Name=\"datadog-trace-agent\" or @Name=\"DatadogAgent\" or @Name=\".NET Runtime\" or @Name=\"Application Error\"]",
		"Microsoft-Windows-WMI-Activity/Operational": "*",
	}
	execTimeout = 30 * time.Second
	// eventLogConfigChannels are the channels getEventLogConfig queries, one execTimeout-bounded wevtutil call each.
	eventLogConfigChannels = []string{"Application", "System", "Security"}
)

// flareProviderTimeoutBuffer pads a collector's provider budget above the external-command execTimeout(s) it runs, so a command can use its full per-command timeout before the provider deadline cuts it off.
const flareProviderTimeoutBuffer = 5 * time.Second

// commandContextForFlare returns a context for a subprocess bounded by both the provider ctx and perCommandTimeout.
func commandContextForFlare(parent context.Context, perCommandTimeout time.Duration) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	return context.WithTimeout(parent, perCommandTimeout)
}

const (
	evtExportLogChannelPath uint32 = 0x1
)

// getCounterStrings ignores its context because it reads the Windows
// performance counter registry directly via RegQueryValueEx (a Win32 API call),
// which cannot be canceled through a Go context. The context parameter keeps it
// a named FlareCallback so it appears by name in the flare log.
func getCounterStrings(_ context.Context, fb flaretypes.FlareBuilder) error {
	return fb.AddFileFromFunc("counter_strings.txt",
		func() ([]byte, error) {
			bufferIncrement := uint32(1024)
			bufferSize := bufferIncrement
			var counterlist []uint16
			for {
				var regtype uint32
				counterlist = make([]uint16, bufferSize)
				sz := bufferSize
				regerr := windows.RegQueryValueEx(windows.HKEY_PERFORMANCE_DATA,
					windows.StringToUTF16Ptr("Counter 009"),
					nil, // reserved
					&regtype,
					(*byte)(unsafe.Pointer(&counterlist[0])),
					&sz)
				if regerr == error(windows.ERROR_MORE_DATA) {
					// buffer's not big enough
					bufferSize += bufferIncrement
					continue
				}
				// must set the length of the slice to the actual amount of data
				// sz is in bytes, but it's a slice of uint16s, so divide the returned
				// buffer size by two.
				counterlist = counterlist[:(sz / 2)]
				break
			}
			clist := winutil.ConvertWindowsStringList(counterlist)

			f := &bytes.Buffer{}
			for i := 0; i < len(clist); i++ {
				f.Write([]byte(clist[i])) //nolint:errcheck
				f.Write([]byte("\r\n"))   //nolint:errcheck
			}
			return f.Bytes(), nil
		},
	)
}

func getTypeperfData(ctx context.Context, fb flaretypes.FlareBuilder) error {
	cancelctx, cancelfunc := commandContextForFlare(ctx, execTimeout)
	defer cancelfunc()

	cmd := exec.CommandContext(cancelctx, "typeperf", "-qx")

	var out bytes.Buffer
	cmd.Stdout = &out
	err := cmd.Run()
	if err != nil {
		log.Errorf("Could not write typeperf data: %s", err)
	}

	return fb.AddFile("typeperf.txt", out.Bytes())
}

func getLodctrOutput(ctx context.Context, fb flaretypes.FlareBuilder) error {
	cancelctx, cancelfunc := commandContextForFlare(ctx, execTimeout)
	defer cancelfunc()

	cmd := exec.CommandContext(cancelctx, "lodctr.exe", "/q")

	var out bytes.Buffer
	cmd.Stdout = &out
	err := cmd.Run()
	if err != nil {
		log.Warnf("Error running lodctr command %v", err)
		// for some reason the lodctr command returns error 259 even when
		// it succeeds.  Log the error in case it's some other error,
		// but continue on.
	}

	return fb.AddFile("lodctr.txt", out.Bytes())
}

// getWindowsEventLogs exports Windows event logs. It ignores its context because
// it uses the EvtExportLog Win32 API directly, which cannot be canceled through a
// Go context. The context parameter keeps it a named FlareCallback so it appears
// by name in the flare log.
func getWindowsEventLogs(_ context.Context, fb flaretypes.FlareBuilder) error {
	var err error

	for eventLogChannel := range eventLogChannelsToExport {
		eventLogFileName := eventLogChannel + ".evtx"
		eventLogQuery := eventLogChannelsToExport[eventLogChannel]

		// Export one event log file to the temporary location.
		errExport := exportWindowsEventLog(
			fb,
			eventLogChannel,
			eventLogQuery,
			eventLogFileName)

		if errExport != nil {
			log.Warnf("could not export event log %v, error: %v", eventLogChannel, errExport)
			err = errExport
		}
	}
	if err != nil {
		return log.Errorf("Could not export Windows event logs: %v", err)
	}
	return nil
}

// exportWindowsEventLog exports one event log file to the temporary location.
// destFileName might contain a path.
func exportWindowsEventLog(fb flaretypes.FlareBuilder, eventLogChannel, eventLogQuery, destFileName string) error {
	// Put all event logs under "eventlog" folder
	destFullFileName, err := fb.PrepareFilePath(filepath.Join("eventlog", destFileName))
	if err != nil {
		log.Warnf("cannot create folder for %s: %v", destFullFileName, err)
		return err
	}

	eventLogChannelUtf16, _ := windows.UTF16PtrFromString(eventLogChannel)
	eventLogQueryUtf16, _ := windows.UTF16PtrFromString(eventLogQuery)
	destFullFileNameUtf16, _ := windows.UTF16PtrFromString(destFullFileName)

	ret, _, evtExportLogError := procEvtExportLog.Call(
		uintptr(unsafe.Pointer(nil)),                   // Machine name, NULL for local machine
		uintptr(unsafe.Pointer(eventLogChannelUtf16)),  // Channel name
		uintptr(unsafe.Pointer(eventLogQueryUtf16)),    // Query
		uintptr(unsafe.Pointer(destFullFileNameUtf16)), // Destination file name
		uintptr(evtExportLogChannelPath))               // DWORD. Specify that the second parameter is a channel name

	// ret is a DWORD, TRUE for success, FALSE for failure.
	if ret == 0 {
		log.Warnf(
			"could not export event log from channel %s to file %s, LastError: %v",
			eventLogChannel,
			destFullFileName,
			evtExportLogError)

		err = evtExportLogError
	} else {
		log.Infof("successfully exported event channel %v to %v", eventLogChannel, destFullFileName)
	}

	return err
}

// getServiceStatus ignores its context because it queries the Windows Service
// Control Manager via Win32 API calls, which cannot be canceled through a Go
// context. The context parameter keeps it a named FlareCallback so it appears by
// name in the flare log.
func getServiceStatus(_ context.Context, fb flaretypes.FlareBuilder) error {
	return fb.AddFileFromFunc(
		"servicestatus.json",
		func() ([]byte, error) {
			manager, err := winutil.OpenSCManager(scManagerAccess)
			if err != nil {
				log.Warnf("Error connecting to service control manager %v", err)
				return nil, err
			}
			defer manager.Disconnect()

			ddServices, err := getDDServices(manager)
			if err != nil {
				log.Warnf("Error getting service information %v", err)
				return nil, err
			}

			ddJSON, err := json.MarshalIndent(ddServices, "", "  ")
			if err != nil {
				log.Warnf("Error Marshaling to JSON %v", err)
				return nil, err
			}

			return ddJSON, err
		},
	)
}

// getDatadogRegistry function saves all Datadog registry keys and values from HKLM\Software\Datadog.
func getDatadogRegistry(ctx context.Context, fb flaretypes.FlareBuilder) error {
	return exportRegistryKey(ctx, fb, `HKLM\Software\Datadog`, "datadog.reg")
}

// getDatadogAPMRegistry saves HKLM\Software\Datadog-APM, where the ddinjector driver keeps the
// injection skip lists (custom and crash recovery). Hosts without APM injection have no such key.
func getDatadogAPMRegistry(ctx context.Context, fb flaretypes.FlareBuilder) error {
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, `Software\Datadog-APM`, registry.QUERY_VALUE)
	if errors.Is(err, registry.ErrNotExist) {
		return nil
	}
	if err == nil {
		key.Close()
	}
	return exportRegistryKey(ctx, fb, `HKLM\Software\Datadog-APM`, "datadog-apm.reg")
}

// exportRegistryKey saves all registry keys and values under key to fileName.
// The implementation is based on the invoking Windows built-in reg.exe command, which does all
// heavy lifting (instead of relying on explicit and recursive Registry API calls).
// More technical details can be found in the PR https://github.com/DataDog/datadog-agent/pull/11290
func exportRegistryKey(ctx context.Context, fb flaretypes.FlareBuilder, key string, fileName string) error {
	rawf, err := fb.PrepareFilePath(strings.TrimSuffix(fileName, ".reg") + "-raw.reg")
	if err != nil {
		return fmt.Errorf("Error in ensureParentDirsExist %v", err)
	}
	defer os.Remove(rawf)

	// reg.exe is built in Windows utility which will be always present
	// https://docs.microsoft.com/en-us/windows-server/administration/windows-commands/reg
	regCtx, regCancel := commandContextForFlare(ctx, execTimeout)
	defer regCancel()
	cmd := exec.CommandContext(regCtx, "reg", "export", key, rawf, "/y")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if stderr.Len() > 0 {
			return fmt.Errorf("Error getting %s registry exported via reg command. %v [%s]", key, stderr.String(), err)
		}
		return fmt.Errorf("Error getting %s registry exported via reg command. %v", key, err)
	}

	data, err := os.ReadFile(rawf)
	if err != nil {
		return err
	}

	return fb.AddFile(fileName, data)
}

func getEventLogConfig(ctx context.Context, fb flaretypes.FlareBuilder) error {
	var out bytes.Buffer
	// creating a buffer to append all cmd outputs
	fullOutput := &bytes.Buffer{}

	for _, channel := range eventLogConfigChannels {
		chCtx, chCancel := commandContextForFlare(ctx, execTimeout)
		cmd := exec.CommandContext(chCtx, "wevtutil", "gl", channel)
		cmd.Stdout = &out
		err := cmd.Run()
		if err != nil {
			chCancel()
			log.Warnf("Error getting config for %s: %v", channel, err)
			return err
		}
		_, err = fullOutput.Write(out.Bytes())
		chCancel()
		if err != nil {
			log.Warnf("Error writing file %v", err)
			return err
		}

		// adding a newline character to make the file easier to read
		_, err = fullOutput.Write([]byte("\n"))
		if err != nil {
			log.Warnf("Error writing file %v", err)
			return err
		}

		out.Reset()
	}

	return fb.AddFile("eventlogconfig.txt", fullOutput.Bytes())

}

// getIISData collects IIS web application information grouped by application pool.
// This helps diagnose IIS-related issues by showing the distribution of web applications
// across application pools.
func getIISData(ctx context.Context, fb flaretypes.FlareBuilder) error {
	cancelctx, cancelfunc := commandContextForFlare(ctx, execTimeout)
	defer cancelfunc()

	// PowerShell command to get web applications grouped by application pool
	psCommand := "Get-WebApplication | Group-Object ApplicationPool | Select-Object Name, Count | Format-Table -AutoSize"

	cmd := exec.CommandContext(cancelctx, "powershell", "-NoProfile", "-NonInteractive", "-Command", psCommand)

	var out bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &stderr

	err := cmd.Run()
	if err != nil {
		// IIS may not be installed, which is expected on many systems
		log.Debugf("Could not collect IIS data (IIS may not be installed): %s, stderr: %s", err, stderr.String())
		// Still add the file with error info so support knows we tried
		errorMsg := fmt.Sprintf("Could not collect IIS data: %s\nStderr: %s\nNote: This is expected if IIS is not installed.", err, stderr.String())
		return fb.AddFile("iis_application_pools.txt", []byte(errorMsg))
	}

	return fb.AddFile("iis_application_pools.txt", out.Bytes())
}

// singleCommandFlareTimeout budgets a collector that execs one external command bounded by execTimeout.
func singleCommandFlareTimeout(flaretypes.FlareBuilder) time.Duration {
	return execTimeout + flareProviderTimeoutBuffer
}

// eventLogConfigFlareTimeout budgets getEventLogConfig, which runs one execTimeout-bounded wevtutil call per channel in sequence, so its worst case scales with the channel count.
func eventLogConfigFlareTimeout(flaretypes.FlareBuilder) time.Duration {
	return time.Duration(len(eventLogConfigChannels))*execTimeout + flareProviderTimeoutBuffer
}

// windowsFlareProviders returns one flare provider per Windows collector. Registering them separately (instead of one provider running them in series) gives each its own timeout budget, so a slow collector can no longer starve the others — the root cause of the flaky missing datadog.reg.
//
// Collectors that exec a context-bounded external command get a budget sized to that command's execTimeout. The counter-strings, event-log and service-status collectors call uncancellable Win32 APIs, so a larger budget cannot help them finish earlier — only lengthen how long the flare waits on a stuck call — so they keep the default timeout.
func windowsFlareProviders() []*flaretypes.FlareFiller {
	return []*flaretypes.FlareFiller{
		{Callback: getTypeperfData, Timeout: singleCommandFlareTimeout},
		{Callback: getLodctrOutput, Timeout: singleCommandFlareTimeout},
		{Callback: getDatadogRegistry, Timeout: singleCommandFlareTimeout},
		{Callback: getDatadogAPMRegistry, Timeout: singleCommandFlareTimeout},
		{Callback: getIISData, Timeout: singleCommandFlareTimeout},
		{Callback: getEventLogConfig, Timeout: eventLogConfigFlareTimeout},
		flaretypes.NewFiller(getCounterStrings),
		flaretypes.NewFiller(getWindowsEventLogs),
		flaretypes.NewFiller(getServiceStatus),
	}
}

// getUlimitData is a no-op on Windows, which has no ulimit/rlimit concept.
func getUlimitData(_ context.Context, _ flaretypes.FlareBuilder) error {
	return nil
}
