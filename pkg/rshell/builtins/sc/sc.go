// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package sc provides a restricted local Windows service command.
package sc

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/DataDog/datadog-agent/pkg/rshell/builtins"
)

// Cmd and Exe are two names for the same restricted command.
var Cmd = builtins.Command{Name: "sc", Description: "inspect and manage local Windows services", MakeFlags: makeFlags}
var Exe = builtins.Command{Name: "sc.exe", Description: "inspect and manage local Windows services", MakeFlags: makeFlags}

func makeFlags(fs *builtins.FlagSet) builtins.HandlerFunc {
	fs.SetInterspersed(true) // native sc places options after the verb and service key
	help := fs.BoolP("help", "h", false, "print usage")
	noWait := fs.Bool("no-wait", false, "return after the service accepts the request")
	targetOnly := fs.Bool("target-only", false, "refuse lifecycle plans affecting any related service")
	timeout := fs.Duration("timeout", 30*time.Second, "maximum wait per service transition (up to 5m)")
	output := fs.String("output", "text", "inspection format: text, json or jsonl")
	return func(ctx context.Context, call *builtins.CallContext, args []string) builtins.Result {
		if *help {
			call.Out("Usage: sc query|qc|start|stop|restart|config SERVICE [start= MODE] [--no-wait] [--timeout DURATION] [--target-only] [--output text|json|jsonl]\n")
			call.Out("Inspect and manage local Windows services and drivers through the Service Control Manager.\n")
			call.Out("Modes: disabled, demand (or manual), auto, delayed-auto; drivers also accept boot and system. Only exact local service keys are accepted.\n")
			fs.SetOutput(call.Stdout)
			fs.PrintDefaults()
			return builtins.Result{}
		}
		fail := func(reason string, params ...any) builtins.Result {
			call.Errf("sc: "+reason+"\n", params...)
			return builtins.Result{Code: 1}
		}
		if len(args) < 2 {
			return fail("expected a verb and an exact service key")
		}
		verb, name := args[0], args[1]
		if !validName(name) {
			return fail("invalid local service key \"%s\"", safe(name))
		}
		if call.WindowsSCM == nil {
			return fail("Windows service capability unavailable")
		}
		var action builtins.WindowsServiceAction
		switch verb {
		case "query", "queryex", "qc":
			action = builtins.WindowsServiceRead
		case "start":
			action = builtins.WindowsServiceStart
		case "stop":
			action = builtins.WindowsServiceStop
		case "restart":
			action = builtins.WindowsServiceRestart
		case "config":
			action = builtins.WindowsServiceSetStartMode
		default:
			return fail("unsupported command \"%s\"", safe(verb))
		}
		if *timeout <= 0 || *timeout > 5*time.Minute {
			return fail("--timeout must be between 1ns and 5m")
		}
		if *noWait && fs.Changed("timeout") {
			return fail("--timeout cannot be used with --no-wait")
		}
		if *output != "text" && *output != "json" && *output != "jsonl" {
			return fail("unsupported output format \"%s\"", safe(*output))
		}
		if verb == "config" {
			if len(args) != 4 || args[2] != "start=" || *noWait || fs.Changed("target-only") || fs.Changed("timeout") {
				return fail("config requires exactly: SERVICE start= disabled|demand|manual|auto|delayed-auto|boot|system")
			}
		} else if len(args) != 2 || (action == builtins.WindowsServiceRead && (*noWait || fs.Changed("target-only") || fs.Changed("timeout"))) {
			return fail("invalid options or operands for %s", verb)
		}
		if action != builtins.WindowsServiceRead && *output != "text" {
			return fail("--output is supported only by query, queryex and qc")
		}
		if action != builtins.WindowsServiceRead && !call.RemediationMode {
			return fail("service \"%s\": remediation mode required", safe(name))
		}
		switch verb {
		case "query", "queryex":
			status, err := call.WindowsSCM.Status(ctx, name)
			if err != nil {
				return fail("service \"%s\": %s", safe(name), safe(err.Error()))
			}
			if !strings.EqualFold(status.Name, name) {
				return fail("service \"%s\": mismatched status response", safe(name))
			}
			if *output != "text" {
				return printJSON(call, status)
			}
			printStatus(call, name, status)
		case "qc":
			config, err := call.WindowsSCM.Config(ctx, name)
			if err != nil {
				return fail("service \"%s\": %s", safe(name), safe(err.Error()))
			}
			if !strings.EqualFold(config.Name, name) {
				return fail("service \"%s\": mismatched configuration response", safe(name))
			}
			if *output != "text" {
				return printJSON(call, config)
			}
			printConfig(call, name, config)
		case "config":
			var mode builtins.WindowsServiceStartMode
			switch args[3] {
			case "disabled":
				mode = builtins.WindowsServiceDisabled
			case "demand", "manual": // demand is the native sc.exe spelling
				mode = builtins.WindowsServiceManual
			case "auto":
				mode = builtins.WindowsServiceAutomatic
			case "delayed-auto":
				mode = builtins.WindowsServiceAutomaticDelayed
			case "boot":
				mode = builtins.WindowsServiceBoot
			case "system":
				mode = builtins.WindowsServiceSystem
			default:
				return fail("service \"%s\": unsupported start mode \"%s\"", safe(name), safe(args[3]))
			}
			if err := call.WindowsSCM.SetStartMode(ctx, name, mode); err != nil {
				return fail("service \"%s\": %s", safe(name), safe(err.Error()))
			}
			call.Out("[SC] ChangeServiceConfig SUCCESS\n")
		default:
			plan, err := call.WindowsSCM.Plan(ctx, name, action)
			if err != nil {
				return fail("service \"%s\": %s", safe(name), safe(err.Error()))
			}
			if !strings.EqualFold(plan.Service, name) || plan.Action != action || len(plan.Affected) == 0 || len(plan.Affected) > builtins.MaxWindowsServiceNames {
				return fail("service \"%s\": invalid lifecycle plan", safe(name))
			}
			if *targetOnly && (len(plan.Affected) != 1 || !strings.EqualFold(plan.Affected[0], name)) {
				return fail("service \"%s\": --target-only refuses prerequisite or dependent services", safe(name))
			}
			plan.TargetOnly = *targetOnly
			if err := call.WindowsSCM.Run(ctx, plan, *noWait, *timeout); err != nil {
				return fail("service \"%s\": %s", safe(name), safe(err.Error()))
			}
			// Like native sc.exe, report the service state after the request.
			// The change already happened, so a failed status read is a
			// warning, not a command failure.
			status, err := call.WindowsSCM.Status(ctx, name)
			if err != nil || !strings.EqualFold(status.Name, name) {
				reason := "mismatched status response"
				if err != nil {
					reason = err.Error()
				}
				call.Errf("sc: service \"%s\": %s completed, but its status could not be read: %s\n", safe(name), action, safe(reason))
				return builtins.Result{}
			}
			printStatus(call, name, status)
		}
		return builtins.Result{}
	}
}

func printJSON(call *builtins.CallContext, value any) builtins.Result {
	encoded, err := json.Marshal(value)
	if err != nil {
		call.Errf("sc: cannot encode service result: %v\n", err)
		return builtins.Result{Code: 1}
	}
	call.Outf("%s\n", encoded)
	return builtins.Result{}
}

func validName(name string) bool {
	if name == "" || len(name) > 256 || !utf8.ValidString(name) {
		return false
	}
	for _, ch := range name {
		if unicode.IsControl(ch) || ch == '/' || ch == '\\' || ch == '*' || ch == '?' || ch == ':' {
			return false
		}
	}
	return true
}

// safe prevents hostile service-controlled strings and errors from injecting
// terminal controls or forged output lines.
func safe(value string) string {
	var b strings.Builder
	for _, ch := range value {
		if !unicode.IsGraphic(ch) || !utf8.ValidRune(ch) {
			b.WriteString(fmt.Sprintf("\\u%04x", ch))
		} else {
			b.WriteRune(ch)
		}
	}
	return b.String()
}
