// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && functionaltests

// Package tests holds tests related files
package tests

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/bits"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/cenkalti/backoff/v7"
	"github.com/creack/pty"

	"github.com/DataDog/datadog-agent/pkg/config/env"
	"github.com/DataDog/datadog-agent/pkg/security/ebpf/kernel"
	sprobe "github.com/DataDog/datadog-agent/pkg/security/probe"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/process"
	"github.com/DataDog/datadog-agent/pkg/security/utils"

	"github.com/oliveagle/jsonpath"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/gocapability/capability"

	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model/sharedconsts"
	"github.com/DataDog/datadog-agent/pkg/security/secl/rules"
)

func TestProcess(t *testing.T) {
	SkipIfNotAvailable(t)

	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	ruleDef := &rules.RuleDefinition{
		ID: "test_rule",
	}

	if ebpfLessEnabled {
		ruleDef.Expression = fmt.Sprintf(`process.file.name == "%s" && open.file.path == "{{.Root}}/test-process"`, path.Base(executable))
	} else {
		ruleDef.Expression = fmt.Sprintf(`process.user != "" && process.file.name == "%s" && open.file.path == "{{.Root}}/test-process"`, path.Base(executable))
	}

	test, err := newTestModule(t, nil, []*rules.RuleDefinition{ruleDef})
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	test.WaitSignalFromRule(t, func() error {
		testFile, _, err := test.Create("test-process")
		if err != nil {
			return err
		}
		return os.Remove(testFile)
	}, func(_ *model.Event, rule *rules.Rule) {
		assertTriggeredRule(t, rule, "test_rule")
	}, "test_rule")
}

func TestProcessEBPFLess(t *testing.T) {
	SkipIfNotAvailable(t)

	if !ebpfLessEnabled {
		t.Skip("ebpfless specific")
	}

	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	test, err := newTestModule(t, nil, []*rules.RuleDefinition{})
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	p, ok := test.probe.PlatformProbe.(*sprobe.EBPFLessProbe)
	if !ok {
		t.Skip("not supported")
	}

	t.Run("proc-scan", func(t *testing.T) {
		err := retry(t, func() error {
			var found bool
			p.Resolvers.ProcessResolver.Walk(func(entry *model.ProcessCacheEntry) {
				if entry.FileEvent.BasenameStr == path.Base(executable) && slices.Contains(entry.ArgsEntry.Values, "-trace") {
					found = true
				}
			})

			if !found {
				return errors.New("not found")
			}
			return nil
		}, backoff.WithBackOff(backoff.NewConstantBackOff(200*time.Millisecond)), backoff.WithMaxTries(10))
		assert.NoError(t, err)
	})
}

// clearForTouch removes testFile so that the touch which follows really creates it.
// RunMultiMode runs its docker and std legs against the same path, and uutils
// coreutils -- the default touch since Ubuntu 25.10 -- skips the O_CREAT open that
// GNU touch always issues when the file is already there, leaving the open rules
// below with no event to match.
func clearForTouch(testFile string) {
	_ = os.Remove(testFile)
}

func TestProcessContext(t *testing.T) {
	SkipIfNotAvailable(t)

	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	ruleDefs := []*rules.RuleDefinition{
		{
			ID:         "test_rule_inode",
			Expression: `open.file.path == "{{.Root}}/test-process-context" && open.flags & O_CREAT != 0`,
		},
		{
			ID:         "test_exec_time_1",
			Expression: `open.file.path == "{{.Root}}/test-exec-time-1" && process.created_at == 0`,
		},
		{
			ID:         "test_exec_time_2",
			Expression: `open.file.path == "{{.Root}}/test-exec-time-2" && process.created_at > 1s`,
		},
		{
			ID:         "test_rule_ancestors",
			Expression: `open.file.path == "{{.Root}}/test-process-ancestors" && open.flags & O_CREAT != 0 && process.ancestors[A].file.name in ["sh", "dash", "bash"]`,
		},
		{
			ID:         "test_rule_parent",
			Expression: `open.file.path == "{{.Root}}/test-process-parent" && process.parent.file.name in ["sh", "dash", "bash"]`,
		},
		{
			ID:         "test_rule_pid1",
			Expression: `open.file.path == "{{.Root}}/test-process-pid1" && open.flags & O_CREAT != 0 && process.ancestors[A].pid == 1`,
		},
		{
			ID:         "test_rule_args_envs",
			Expression: `exec.file.name == "ls" && exec.args in [~"*-al*"] && exec.envs in [~"LD_*"]`,
		},
		{
			ID:         "test_rule_argv",
			Expression: `exec.argv in ["-ll"]`,
		},
		{
			ID:         "test_rule_args_flags",
			Expression: `exec.args_flags == "l" && exec.args_flags == "s" && exec.args_flags == "escape"`,
		},
		{
			ID:         "test_rule_args_options",
			Expression: `exec.args_options in ["block-size=123"]`,
		},
		{
			ID:         "test_rule_tty",
			Expression: `open.file.path == "{{.Root}}/test-process-tty" && open.flags & O_CREAT == 0`,
		},
		{
			ID:         "test_rule_ancestors_args",
			Expression: `open.file.path == "{{.Root}}/test-ancestors-args" && process.ancestors.args_flags == "c" && process.ancestors.args_flags == "x"`,
		},
		{
			ID:         "test_rule_envp",
			Expression: `exec.file.name == "ls" && exec.envp in ["ENVP=test"] && exec.args =~ "*example.com"`,
		},
		{
			ID:         "test_rule_args_envs_dedup",
			Expression: `exec.file.name == "ls" && exec.argv == "test123456"`,
		},
		{
			ID:         "test_rule_ancestors_glob",
			Expression: `exec.file.name == "ls" && exec.argv == "glob" && process.ancestors.file.path in [~"/tmp/**"]`,
		},
		{
			ID:         "test_self_exec",
			Expression: `exec.file.name in ["syscall_tester", "exe"] && exec.argv0 == "selfexec123"`,
		},
		{
			ID:         "test_rule_ctx_1",
			Expression: fmt.Sprintf(`open.file.path == "{{.Root}}/test-process-ctx-1" && process.file.name == "%s"`, path.Base(executable)),
		},
		{
			ID:         "test_rule_ctx_2",
			Expression: `open.file.path == "{{.Root}}/test-process-ctx-2" && process.file.name != ""`,
		},
		{
			ID:         "test_rule_ctx_3",
			Expression: fmt.Sprintf(`open.file.path == "{{.Root}}/test-process-ctx-3" && process.file.path == "%s"`, executable),
		},
		{
			ID:         "test_rule_ctx_4",
			Expression: `open.file.path == "{{.Root}}/test-process-ctx-4" && process.file.path != ""`,
		},
		{
			ID:         "test_rule_container",
			Expression: `exec.file.name == "touch" && exec.argv == "{{.Root}}/test-container"`,
		},
		{
			ID:         "test_event_service",
			Expression: `open.file.path == "{{.Root}}/test-event-service" && open.flags & O_CREAT != 0 && event.service == "myservice"`,
		},
	}

	test, err := newTestModule(t, nil, ruleDefs)
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	syscallTester, err := loadSyscallTester(t, test, "syscall_tester")
	if err != nil {
		t.Fatal(err)
	}

	t.Run("exec-time", func(t *testing.T) {
		testFile, _, err := test.Path("test-exec-time-1")
		if err != nil {
			t.Fatal(err)
		}

		err = test.GetSignal(t, func() error {
			f, err := os.Create(testFile)
			if err != nil {
				return err
			}
			f.Close()
			os.Remove(testFile)

			return nil
		}, func(event *model.Event, _ *rules.Rule) {
			t.Errorf("shouldn't get an event: got event: %s", test.debugEvent(event))
		})
		if err == nil {
			t.Fatal("shouldn't get an event")
		}

		test.WaitSignalFromRule(t, func() error {
			testFile, _, err := test.Path("test-exec-time-2")
			if err != nil {
				t.Fatal(err)
			}

			f, err := os.Create(testFile)
			if err != nil {
				return err
			}
			f.Close()
			os.Remove(testFile)

			return nil
		}, func(_ *model.Event, rule *rules.Rule) {
			assertTriggeredRule(t, rule, "test_exec_time_2")
		}, "test_exec_time_2")
	})

	t.Run("inode", func(t *testing.T) {
		SkipIfNotAvailable(t)

		testFile, _, err := test.Path("test-process-context")
		if err != nil {
			t.Fatal(err)
		}

		executable, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}

		test.WaitSignalFromRule(t, func() error {
			f, err := os.Create(testFile)
			if err != nil {
				return err
			}

			return f.Close()
		}, func(event *model.Event, _ *rules.Rule) {
			assertFieldEqual(t, event, "process.file.path", executable)

			assert.Equal(t, getInode(t, executable), event.ProcessContext.FileEvent.Inode, "wrong inode")
		}, "test_rule_inode")
	})

	test.RunMultiMode(t, "args-envs", func(t *testing.T, kind wrapperType, cmdFunc func(cmd string, args []string, envs []string) *exec.Cmd) {
		args := []string{"--password", "secret", "-al", "--custom", "secret", "gh-1234567890", "-H", "DD-API-KEY: headersecret"}
		envs := []string{"LD_LIBRARY_PATH=/tmp/lib", "DD_API_KEY=dd-api-key"}
		test.WaitSignalFromRule(t, func() error {
			cmd := cmdFunc("ls", args, envs)
			// we need to ignore the error because "--password" is not a valid option for ls
			_ = cmd.Run()
			return nil
		}, test.validateExecEvent(t, kind, func(event *model.Event, _ *rules.Rule) {
			argv0, err := event.GetFieldValue("exec.argv0")
			if err != nil {
				t.Errorf("not able to get argv0")
			}
			assert.Equal(t, "ls", argv0, "incorrect argv0: %s", argv0)

			// args
			args, err := event.GetFieldValue("exec.args")
			if err != nil || len(args.(string)) == 0 {
				t.Error("not able to get args")
			}

			contains := func(s string) bool {
				for _, arg := range strings.Split(args.(string), " ") {
					if s == arg {
						return true
					}
				}
				return false
			}

			if !contains("-al") || !contains("--password") || !contains("--custom") {
				t.Error("arg not found")
			}

			// envs
			envs, err := event.GetFieldValue("exec.envs")
			if err != nil || len(envs.([]string)) == 0 {
				t.Error("not able to get envs")
			}

			contains = func(s string) bool {
				for _, env := range envs.([]string) {
					if strings.Contains(env, s) {
						return true
					}
				}
				return false
			}

			if !contains("LD_LIBRARY_PATH") {
				t.Errorf("env not found: %v", event)
			}

			// trigger serialization to test scrubber
			str, err := test.marshalEvent(event)
			if err != nil {
				t.Error(err)
			}

			if !strings.Contains(str, "password") || !strings.Contains(str, "custom") {
				t.Error("args not serialized")
			}

			if strings.Contains(str, "secret") || strings.Contains(str, "dd-api-key") {
				t.Error("secret or env values exposed")
			}

			if strings.Contains(str, "gh-1234567890") {
				t.Error("gh-1234567890 exposed")
			}
		}), "test_rule_args_envs")
	})

	test.RunMultiMode(t, "envp", func(t *testing.T, kind wrapperType, cmdFunc func(cmd string, args []string, envs []string) *exec.Cmd) {
		args := []string{"-al", "http://example.com"}
		envs := []string{"ENVP=test"}

		test.WaitSignalFromRule(t, func() error {
			cmd := cmdFunc("ls", args, envs)
			_ = cmd.Run()
			return nil
		}, test.validateExecEvent(t, kind, func(_ *model.Event, rule *rules.Rule) {
			assert.Equal(t, "test_rule_envp", rule.ID, "wrong rule triggered")
		}), "test_rule_envp")
	})

	t.Run("argv", func(t *testing.T) {
		lsExecutable := which(t, "ls")

		test.WaitSignalFromRule(t, func() error {
			cmd := exec.Command(lsExecutable, "-ll")
			return cmd.Run()
		}, test.validateExecEvent(t, noWrapperType, func(_ *model.Event, rule *rules.Rule) {
			assertTriggeredRule(t, rule, "test_rule_argv")
		}), "test_rule_argv")
	})

	t.Run("args-flags", func(t *testing.T) {
		lsExecutable := which(t, "ls")

		test.WaitSignalFromRule(t, func() error {
			cmd := exec.Command(lsExecutable, "-ls", "--escape")
			return cmd.Run()
		}, test.validateExecEvent(t, noWrapperType, func(_ *model.Event, rule *rules.Rule) {
			assertTriggeredRule(t, rule, "test_rule_args_flags")
		}), "test_rule_args_flags")
	})

	t.Run("args-options", func(t *testing.T) {
		test.WaitSignalFromRule(t, func() error {
			return runSyscallTesterFunc(context.Background(), t, syscallTester, "check", "--block-size=123")
		}, test.validateExecEvent(t, noWrapperType, func(_ *model.Event, rule *rules.Rule) {
			assertTriggeredRule(t, rule, "test_rule_args_options")
		}), "test_rule_args_options")
	})

	t.Run("args-options-2", func(t *testing.T) {
		test.WaitSignalFromRule(t, func() error {
			return runSyscallTesterFunc(context.Background(), t, syscallTester, "check", "--block-size", "123")
		}, test.validateExecEvent(t, noWrapperType, func(_ *model.Event, rule *rules.Rule) {
			assertTriggeredRule(t, rule, "test_rule_args_options")
		}), "test_rule_args_options")
	})

	test.RunMultiMode(t, "args-overflow-single", func(t *testing.T, kind wrapperType, cmdFunc func(cmd string, args []string, envs []string) *exec.Cmd) {
		args := []string{"-al"}
		envs := []string{"LD_LIBRARY_PATH=/tmp/lib"}

		// size overflow
		long := strings.Repeat("a", 1024)
		args = append(args, long)

		test.WaitSignalFromRule(t, func() error {
			cmd := cmdFunc("ls", args, envs)
			// we need to ignore the error because the string of "a" generates a "File name too long" error
			_ = cmd.Run()
			return nil
		}, test.validateExecEvent(t, kind, func(event *model.Event, _ *rules.Rule) {
			args, err := event.GetFieldValue("exec.args")
			if err != nil {
				t.Errorf("not able to get args")
			}

			argv := strings.Split(args.(string), " ")
			assert.Equal(t, 2, len(argv), "incorrect number of args: %s", argv)
			assert.Equal(t, sharedconsts.MaxArgEnvSize-1, len(argv[1]), "wrong arg length")
			assert.Equal(t, true, strings.HasSuffix(argv[1], "..."), "args not truncated")

			// truncated is reported if a single argument is truncated or if the list is truncated
			truncated, err := event.GetFieldValue("exec.args_truncated")
			if err != nil {
				t.Errorf("not able to get args truncated")
			}
			if !truncated.(bool) {
				t.Errorf("arg not truncated: %s", args.(string))
			}

			argv0, err := event.GetFieldValue("exec.argv0")
			if err != nil {
				t.Errorf("not able to get argv0")
			}
			assert.Equal(t, "ls", argv0, "incorrect argv0: %s", argv0)
		}), "test_rule_args_envs")
	})

	test.RunMultiMode(t, "args-overflow-list-50", func(t *testing.T, _ wrapperType, cmdFunc func(cmd string, args []string, envs []string) *exec.Cmd) {
		envs := []string{"LD_LIBRARY_PATH=/tmp/lib"}

		// number of args overflow
		nArgs, args := 1024, []string{"-al"}
		for i := 0; i != nArgs; i++ {
			args = append(args, utils.RandString(50))
		}

		err := test.GetSignal(t, func() error {
			cmd := cmdFunc("ls", args, envs)
			// we need to ignore the error because the string of "a" generates a "File name too long" error
			_ = cmd.Run()
			return nil
		}, func(event *model.Event, _ *rules.Rule) {
			execArgs, err := event.GetFieldValue("exec.args")
			if err != nil {
				t.Errorf("not able to get args")
			}

			argv := strings.Split(execArgs.(string), " ")
			if ebpfLessEnabled {
				assert.Equal(t, sharedconsts.MaxArgsEnvsSize-1, len(argv), "incorrect number of args: %s", argv)
				for i := 0; i != sharedconsts.MaxArgsEnvsSize-1; i++ {
					assert.Equal(t, args[i], argv[i], "expected arg not found")
				}
			} else {
				assert.Equal(t, 420, len(argv), "incorrect number of args: %s", argv)
				for i := 0; i != 420; i++ {
					assert.Equal(t, args[i], argv[i], "expected arg not found")
				}
			}

			// truncated is reported if a single argument is truncated or if the list is truncated
			truncated, err := event.GetFieldValue("exec.args_truncated")
			if err != nil {
				t.Errorf("not able to get args truncated")
			}
			if !truncated.(bool) {
				t.Errorf("arg not truncated: %s", execArgs.(string))
			}
		})
		if err != nil {
			t.Error(err)
		}
	})

	test.RunMultiMode(t, "args-overflow-list-500", func(t *testing.T, _ wrapperType, cmdFunc func(cmd string, args []string, envs []string) *exec.Cmd) {
		envs := []string{"LD_LIBRARY_PATH=/tmp/lib"}

		// number of args overflow
		nArgs, args := 1024, []string{"-al"}
		for i := 0; i != nArgs; i++ {
			args = append(args, utils.RandString(500))
		}

		err := test.GetSignal(t, func() error {
			cmd := cmdFunc("ls", args, envs)
			// we need to ignore the error because the string of "a" generates a "File name too long" error
			_ = cmd.Run()
			return nil
		}, func(event *model.Event, _ *rules.Rule) {
			execArgs, err := event.GetFieldValue("exec.args")
			if err != nil {
				t.Errorf("not able to get args")
			}

			argv := strings.Split(execArgs.(string), " ")
			if ebpfLessEnabled {
				assert.Equal(t, sharedconsts.MaxArgsEnvsSize-1, len(argv), "incorrect number of args: %s", argv)
				for i := 0; i != sharedconsts.MaxArgsEnvsSize-1; i++ {
					expected := args[i]
					if len(expected) > sharedconsts.MaxArgEnvSize {
						expected = args[i][:sharedconsts.MaxArgEnvSize-4] + "..." // 4 is the size number of the string
					}
					assert.Equal(t, expected, argv[i], "expected arg not found")
				}
			} else {
				assert.Equal(t, 440, len(argv), "incorrect number of args: %s", argv)
				for i := 0; i != 440; i++ {
					expected := args[i]
					if len(expected) > sharedconsts.MaxArgEnvSize {
						expected = args[i][:sharedconsts.MaxArgEnvSize-4] + "..." // 4 is the size number of the string
					}
					assert.Equal(t, expected, argv[i], "expected arg not found")
				}
			}

			// truncated is reported if a single argument is truncated or if the list is truncated
			truncated, err := event.GetFieldValue("exec.args_truncated")
			if err != nil {
				t.Errorf("not able to get args truncated")
			}
			if !truncated.(bool) {
				t.Errorf("arg not truncated: %s", execArgs.(string))
			}
		})
		if err != nil {
			t.Error(err)
		}
	})

	test.RunMultiMode(t, "envs-overflow-single", func(t *testing.T, kind wrapperType, cmdFunc func(cmd string, args []string, envs []string) *exec.Cmd) {
		args := []string{"-al"}
		envs := []string{"LD_LIBRARY_PATH=/tmp/lib"}

		// size overflow
		long := strings.Repeat("a", 1024) + "="
		envs = append(envs, long)

		if kind == dockerWrapperType {
			args = []string{"-u", "PATH", "-u", "HOSTNAME", "-u", "HOME", "ls", "-al"}
		}

		test.WaitSignalFromRule(t, func() error {
			bin := "ls"
			if kind == dockerWrapperType {
				bin = "env"
			}
			cmd := cmdFunc(bin, args, envs)
			return cmd.Run()
		}, test.validateExecEvent(t, kind, func(event *model.Event, _ *rules.Rule) {
			execEnvp, err := event.GetFieldValue("exec.envp")
			if err != nil {
				t.Errorf("not able to get exec.envp")
			}

			envp := (execEnvp.([]string))
			assert.Equal(t, 2, len(envp), "incorrect number of envs: %s", envp)
			assert.Equal(t, sharedconsts.MaxArgEnvSize-1, len(envp[1]), "wrong env length")
			assert.Equal(t, true, strings.HasSuffix(envp[1], "..."), "envs not truncated")

			// truncated is reported if a single environment variable is truncated or if the list is truncated
			truncated, err := event.GetFieldValue("exec.envs_truncated")
			if err != nil {
				t.Errorf("not able to get envs truncated")
			}
			if !truncated.(bool) {
				t.Errorf("envs not truncated: %s", execEnvp.([]string))
			}

			assert.Equal(t, envs[0], envp[0], "expected first env variable")
		}), "test_rule_args_envs")
	})

	test.RunMultiMode(t, "envs-overflow-list-50", func(t *testing.T, kind wrapperType, cmdFunc func(cmd string, args []string, envs []string) *exec.Cmd) {
		args := []string{"-al"}

		// number of envs overflow
		nEnvs, envs := 1024, []string{"LD_LIBRARY_PATH=/tmp/lib"}
		var buf bytes.Buffer
		buf.Grow(50)
		for i := 0; i != nEnvs; i++ {
			buf.Reset()
			fmt.Fprintf(&buf, "%s=%s", utils.RandString(19), utils.RandString(30))
			envs = append(envs, buf.String())
		}

		if kind == dockerWrapperType {
			args = []string{"-u", "PATH", "-u", "HOSTNAME", "-u", "HOME", "ls", "-al"}
		}

		err := test.GetSignal(t, func() error {
			bin := "ls"
			if kind == dockerWrapperType {
				bin = "env"
			}
			cmd := cmdFunc(bin, args, envs)
			return cmd.Run()
		}, func(event *model.Event, _ *rules.Rule) {
			execEnvp, err := event.GetFieldValue("exec.envp")
			if err != nil {
				t.Errorf("not able to get exec.envp")
			}

			envp := (execEnvp.([]string))
			if ebpfLessEnabled {
				assert.Equal(t, sharedconsts.MaxArgsEnvsSize, len(envp), "incorrect number of envs: %s", envp)
				for i := 0; i != sharedconsts.MaxArgsEnvsSize; i++ {
					assert.Equal(t, envs[i], envp[i], "expected env not found")
				}
			} else {
				assert.Equal(t, 672, len(envp), "incorrect number of envs: %s", envp)
				for i := 0; i != 672; i++ {
					assert.Equal(t, envs[i], envp[i], "expected env not found")
				}
			}

			// truncated is reported if a single environment variable is truncated or if the list is truncated
			truncated, err := event.GetFieldValue("exec.envs_truncated")
			if err != nil {
				t.Errorf("not able to get envs truncated")
			}
			if !truncated.(bool) {
				t.Errorf("envs not truncated: %s", execEnvp.([]string))
			}
		})
		if err != nil {
			t.Error(err)
		}
	})

	test.RunMultiMode(t, "envs-overflow-list-500", func(t *testing.T, kind wrapperType, cmdFunc func(cmd string, args []string, envs []string) *exec.Cmd) {
		args := []string{"-al"}

		// number of envs overflow
		nEnvs, envs := 1024, []string{"LD_LIBRARY_PATH=/tmp/lib"}
		var buf bytes.Buffer
		buf.Grow(500)
		for i := 0; i != nEnvs; i++ {
			buf.Reset()
			fmt.Fprintf(&buf, "%s=%s", utils.RandString(199), utils.RandString(300))
			envs = append(envs, buf.String())
		}

		if kind == dockerWrapperType {
			args = []string{"-u", "PATH", "-u", "HOSTNAME", "-u", "HOME", "ls", "-al"}
		}

		err := test.GetSignal(t, func() error {
			bin := "ls"
			if kind == dockerWrapperType {
				bin = "env"
			}
			cmd := cmdFunc(bin, args, envs)
			return cmd.Run()
		}, func(event *model.Event, rule *rules.Rule) {
			assertTriggeredRule(t, rule, "test_rule_args_envs")

			execEnvp, err := event.GetFieldValue("exec.envp")
			if err != nil {
				t.Errorf("not able to get exec.envp")
			}

			envp := (execEnvp.([]string))
			if ebpfLessEnabled {
				assert.Equal(t, sharedconsts.MaxArgsEnvsSize, len(envp), "incorrect number of envs: %s", envp)
				for i := 0; i != sharedconsts.MaxArgsEnvsSize; i++ {
					expected := envs[i]
					if len(expected) > sharedconsts.MaxArgEnvSize {
						expected = envs[i][:sharedconsts.MaxArgEnvSize-4] + "..." // 4 is the size number of the string
					}
					assert.Equal(t, expected, envp[i], "expected env not found")
				}
			} else {
				assert.Equal(t, 831, len(envp), "incorrect number of envs: %s", envp)
				for i := 0; i != 831; i++ {
					expected := envs[i]
					if len(expected) > sharedconsts.MaxArgEnvSize {
						expected = envs[i][:sharedconsts.MaxArgEnvSize-4] + "..." // 4 is the size number of the string
					}
					assert.Equal(t, expected, envp[i], "expected env not found")
				}
			}

			// truncated is reported if a single environment variable is truncated or if the list is truncated
			truncated, err := event.GetFieldValue("exec.envs_truncated")
			if err != nil {
				t.Errorf("not able to get envs truncated")
			}
			if !truncated.(bool) {
				t.Errorf("envs not truncated: %s", execEnvp.([]string))
			}
		})
		if err != nil {
			t.Error(err)
		}
	})

	t.Run("args-envs-empty-strings", func(t *testing.T) {
		test.WaitSignalFromRule(t, func() error {
			args := []string{"-al", ""}
			envs := []string{"LD_LIBRARY_PATH=/tmp/lib"}
			cmd := exec.Command("ls", args...)
			cmd.Env = envs
			_ = cmd.Run()
			return nil
		}, test.validateExecEvent(t, noWrapperType, func(event *model.Event, rule *rules.Rule) {
			assertTriggeredRule(t, rule, "test_rule_args_envs")

			args, err := event.GetFieldValue("exec.args")
			if err != nil || len(args.(string)) == 0 {
				t.Error("not able to get args")
			}
			assert.Contains(t, args.(string), "-al", "arg not found")

			// envs
			envs, err := event.GetFieldValue("exec.envs")
			if err != nil || len(envs.([]string)) == 0 {
				t.Error("not able to get envs")
			}

			contains := func(s string) bool {
				for _, env := range envs.([]string) {
					if strings.Contains(env, s) {
						return true
					}
				}
				return false
			}
			assert.True(t, contains("LD_LIBRARY_PATH"), "env not found")

			assert.False(t, event.Exec.ArgsTruncated, "args should not be truncated")
			assert.False(t, event.Exec.EnvsTruncated, "envs should not be truncated")
		}), "test_rule_args_envs")
	})

	t.Run("tty", func(t *testing.T) {
		testFile, _, err := test.Path("test-process-tty")
		if err != nil {
			t.Fatal(err)
		}

		f, err := os.Create(testFile)
		if err != nil {
			t.Fatal(err)
		}

		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		defer os.Remove(testFile)

		var cmd *exec.Cmd
		var ptmx *os.File
		defer func() {
			if ptmx != nil {
				_ = ptmx.Close()
			}
			if cmd != nil && cmd.Process != nil {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			}
		}()

		test.WaitSignalFromRule(t, func() error {
			// Use pty.Start to allocate a pseudo-terminal for the command
			cmd = exec.Command(syscallTester, "slow-cat", "4", testFile)
			var err error
			ptmx, err = pty.Start(cmd)
			if err != nil {
				return err
			}
			return nil
		}, func(event *model.Event, rule *rules.Rule) {
			assertTriggeredRule(t, rule, "test_rule_tty")
			assertFieldEqual(t, event, "process.file.path", syscallTester)

			if name, _ := event.GetFieldValue("process.tty_name"); !strings.HasPrefix(name.(string), "pts") {
				t.Errorf("not able to get a tty name: %s\n", name)
			}

			assertInode(t, event.ProcessContext.FileEvent.Inode, getInode(t, syscallTester))

			str, err := test.marshalEvent(event)
			if err != nil {
				t.Error(err)
			}

			if !strings.Contains(str, "pts") {
				t.Error("tty not serialized")
			}
		}, "test_rule_tty")
	})

	test.RunMultiMode(t, "ancestors", func(t *testing.T, _ wrapperType, cmdFunc func(cmd string, args []string, envs []string) *exec.Cmd) {
		testFile, _, err := test.Path("test-process-ancestors")
		if err != nil {
			t.Fatal(err)
		}

		executable := "touch"

		// Bash attempts to optimize away forks in the last command in a function body
		// under appropriate circumstances (source: bash changelog)
		args := []string{"-c", "$(" + executable + " " + testFile + ")"}

		clearForTouch(testFile)

		test.WaitSignalFromRule(t, func() error {
			cmd := cmdFunc("sh", args, nil)
			if out, err := cmd.CombinedOutput(); err != nil {
				return fmt.Errorf("%s: %w", out, err)
			}
			return nil
		}, func(event *model.Event, rule *rules.Rule) {
			assertTriggeredRule(t, rule, "test_rule_ancestors")
			if !ebpfLessEnabled {
				assert.Equal(t, "sh", event.ProcessContext.Ancestor.Comm)
			}
		}, "test_rule_ancestors")
	})

	test.RunMultiMode(t, "parent", func(t *testing.T, _ wrapperType, cmdFunc func(cmd string, args []string, envs []string) *exec.Cmd) {
		testFile, _, err := test.Path("test-process-parent")
		if err != nil {
			t.Fatal(err)
		}

		executable := "touch"

		// Bash attempts to optimize away forks in the last command in a function body
		// under appropriate circumstances (source: bash changelog)
		args := []string{"-c", "$(" + executable + " " + testFile + ")"}

		clearForTouch(testFile)

		test.WaitSignalFromRule(t, func() error {
			cmd := cmdFunc("sh", args, nil)
			if out, err := cmd.CombinedOutput(); err != nil {
				return fmt.Errorf("%s: %w", out, err)
			}
			return nil
		}, func(event *model.Event, rule *rules.Rule) {
			assertTriggeredRule(t, rule, "test_rule_parent")
			if !ebpfLessEnabled {
				assert.Equal(t, "sh", event.ProcessContext.Parent.Comm)
				assert.Equal(t, "sh", event.ProcessContext.Ancestor.Comm)
			}
		}, "test_rule_parent")
	})

	test.RunMultiMode(t, "pid1", func(t *testing.T, _ wrapperType, cmdFunc func(cmd string, args []string, envs []string) *exec.Cmd) {
		SkipIfNotAvailable(t)

		testFile, _, err := test.Path("test-process-pid1")
		if err != nil {
			t.Fatal(err)
		}

		shell, executable := "sh", "touch"

		// Bash attempts to optimize away forks in the last command in a function body
		// under appropriate circumstances (source: bash changelog)
		args := []string{"-c", "$(" + executable + " " + testFile + ")"}

		clearForTouch(testFile)

		test.WaitSignalFromRule(t, func() error {
			cmd := cmdFunc(shell, args, nil)
			if out, err := cmd.CombinedOutput(); err != nil {
				return fmt.Errorf("%s: %w", out, err)
			}
			return nil
		}, func(_ *model.Event, rule *rules.Rule) {
			assert.Equal(t, "test_rule_pid1", rule.ID, "wrong rule triggered")
		}, "test_rule_pid1")
	})

	test.RunMultiMode(t, "service-tag", func(t *testing.T, _ wrapperType, cmdFunc func(cmd string, args []string, envs []string) *exec.Cmd) {
		testFile, _, err := test.Path("test-event-service")
		if err != nil {
			t.Fatal(err)
		}

		shell, executable := "sh", "touch"

		// Bash attempts to optimize away forks in the last command in a function body
		// under appropriate circumstances (source: bash changelog)
		args := []string{"-c", "$(" + executable + " " + testFile + ")"}
		envs := []string{"DD_SERVICE=myservice"}

		clearForTouch(testFile)

		test.WaitSignalFromRule(t, func() error {
			cmd := cmdFunc(shell, args, envs)
			if out, err := cmd.CombinedOutput(); err != nil {
				return fmt.Errorf("%s: %w", out, err)
			}
			return nil
		}, func(event *model.Event, rule *rules.Rule) {
			assert.Equal(t, "test_event_service", rule.ID, "wrong rule triggered")

			service := event.GetEventService()
			assert.Equal(t, service, "myservice")
		}, "test_event_service")
	})

	test.RunMultiMode(t, "ancestors-args", func(t *testing.T, _ wrapperType, cmdFunc func(cmd string, args []string, envs []string) *exec.Cmd) {
		testFile, _, err := test.Path("test-ancestors-args")
		if err != nil {
			t.Fatal(err)
		}

		shell, executable := "sh", "touch"
		args := []string{"-x", "-c", "$(" + executable + " " + testFile + ")"}

		clearForTouch(testFile)

		test.WaitSignalFromRule(t, func() error {
			cmd := cmdFunc(shell, args, nil)
			if out, err := cmd.CombinedOutput(); err != nil {
				return fmt.Errorf("%s: %w", out, err)
			}
			return nil
		}, func(_ *model.Event, rule *rules.Rule) {
			assert.Equal(t, "test_rule_ancestors_args", rule.ID, "wrong rule triggered")
		}, "test_rule_ancestors_args")
	})

	test.RunMultiMode(t, "args-envs-dedup", func(t *testing.T, kind wrapperType, cmdFunc func(cmd string, args []string, envs []string) *exec.Cmd) {
		shell, args, envs := "sh", []string{"-x", "-c", "ls -al test123456; echo"}, []string{"DEDUP=dedup123"}

		test.WaitSignalFromRule(t, func() error {
			cmd := cmdFunc(shell, args, envs)
			_ = cmd.Run()
			return nil
		}, test.validateExecEvent(t, kind, func(event *model.Event, rule *rules.Rule) {
			assert.Equal(t, "test_rule_args_envs_dedup", rule.ID, "wrong rule triggered")

			var data interface{}
			serialized, err := test.marshalEvent(event)
			if err != nil {
				t.Error(err)
			}

			if err := json.Unmarshal([]byte(serialized), &data); err != nil {
				t.Error(err)
			}

			if json, err := jsonpath.JsonPathLookup(data, "$.process.ancestors[0].args"); err == nil {
				t.Errorf("shouldn't have args, got %+v %s", json, serialized)
			}

			if json, err := jsonpath.JsonPathLookup(data, "$.process.ancestors[0].envs"); err == nil {
				t.Errorf("shouldn't have envs, got %+v : %s", json, serialized)
			}

			if json, err := jsonpath.JsonPathLookup(data, "$.process.ancestors[1].args"); err != nil {
				t.Errorf("should have args, got %+v %s", json, serialized)
			}

			if json, err := jsonpath.JsonPathLookup(data, "$.process.ancestors[1].envs"); err != nil {
				t.Errorf("should have envs, got %+v %s", json, serialized)
			}
		}), "test_rule_args_envs_dedup")
	})

	t.Run("ancestors-glob", func(t *testing.T) {
		lsExecutable := which(t, "ls")

		test.WaitSignalFromRule(t, func() error {
			args := []string{"exec-in-pthread", lsExecutable, "glob"}
			cmd := exec.Command(syscallTester, args...)
			_ = cmd.Run()
			return nil
		}, test.validateExecEvent(t, noWrapperType, func(_ *model.Event, rule *rules.Rule) {
			assertTriggeredRule(t, rule, "test_rule_ancestors_glob")
		}), "test_rule_ancestors_glob")
	})

	test.RunMultiMode(t, "self-exec", func(t *testing.T, kind wrapperType, cmdFunc func(cmd string, args []string, envs []string) *exec.Cmd) {
		args := []string{"self-exec", "selfexec123", "abc"}
		envs := []string{}

		test.WaitSignalFromRule(t, func() error {
			cmd := cmdFunc(syscallTester, args, envs)
			_, _ = cmd.CombinedOutput()

			return nil
		}, test.validateExecEvent(t, kind, func(event *model.Event, rule *rules.Rule) {
			assertTriggeredRule(t, rule, "test_self_exec")
			if !ebpfLessEnabled {
				assert.Equal(t, "exe", event.ProcessContext.Comm)
			}
		}), "test_self_exec")
	})

	test.RunMultiMode(t, "container-id", func(t *testing.T, kind wrapperType, cmdFunc func(cmd string, args []string, envs []string) *exec.Cmd) {
		testFile, _, err := test.Path("test-container")
		if err != nil {
			t.Fatal(err)
		}

		// Bash attempts to optimize away forks in the last command in a function body
		// under appropriate circumstances (source: bash changelog)
		args := []string{"-c", "$(touch " + testFile + ")"}

		test.WaitSignalFromRule(t, func() error {
			cmd := cmdFunc("sh", args, nil)
			if out, err := cmd.CombinedOutput(); err != nil {
				return fmt.Errorf("%s: %w", out, err)
			}
			return nil
		}, test.validateExecEvent(t, kind, func(event *model.Event, rule *rules.Rule) {
			assert.Equal(t, "test_rule_container", rule.ID, "wrong rule triggered")

			if kind == dockerWrapperType {
				assert.Equal(t, event.Exec.Process.ContainerContext.ContainerID, event.ProcessContext.Process.ContainerContext.ContainerID)
				assert.Equal(t, event.Exec.Process.ContainerContext.ContainerID, event.ProcessContext.Ancestor.ContainerContext.ContainerID)
				assert.Equal(t, event.Exec.Process.ContainerContext.ContainerID, event.ProcessContext.Parent.ContainerContext.ContainerID)
			}
		}), "test_rule_container")
	})

	testProcessContextRule := func(t *testing.T, ruleID, filename string) {
		t.Run(ruleID, func(t *testing.T) {
			testFile, _, err := test.Path(filename)
			if err != nil {
				t.Fatal(err)
			}

			test.WaitSignalFromRule(t, func() error {
				f, err := os.Create(testFile)
				if err != nil {
					return err
				}
				f.Close()
				return os.Remove(testFile)
			}, func(_ *model.Event, rule *rules.Rule) {
				assert.Equal(t, ruleID, rule.ID, "wrong rule triggered")
			}, ruleID)
		})
	}

	testProcessContextRule(t, "test_rule_ctx_1", "test-process-ctx-1")
	testProcessContextRule(t, "test_rule_ctx_2", "test-process-ctx-2")
	testProcessContextRule(t, "test_rule_ctx_3", "test-process-ctx-3")
	testProcessContextRule(t, "test_rule_ctx_4", "test-process-ctx-4")
}

var _ = declare(TestProcessEnvsWithValue, testOpts{envsWithValue: []string{"LD_PRELOAD"}})

func TestProcessEnvsWithValue(t *testing.T) {
	SkipIfNotAvailable(t)

	lsExec := which(t, "ls")
	ruleDefs := []*rules.RuleDefinition{
		{
			ID:         "test_ldpreload_from_tmp_with_envs",
			Expression: fmt.Sprintf(`exec.file.path == "%s" && exec.envs in [~"LD_PRELOAD=*/tmp/*"]`, lsExec),
		},
	}

	test, err := newTestModule(t, nil, ruleDefs)
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	t.Run("ldpreload", func(t *testing.T) {
		test.WaitSignalFromRule(t, func() error {
			args := []string{}
			envp := []string{"LD_PRELOAD=/tmp/dyn.so"}

			cmd := exec.Command(lsExec, args...)
			cmd.Env = envp
			_ = cmd.Run()
			return nil
		}, test.validateExecEvent(t, noWrapperType, func(event *model.Event, rule *rules.Rule) {
			assertTriggeredRule(t, rule, "test_ldpreload_from_tmp_with_envs")
			assertFieldEqual(t, event, "exec.file.path", lsExec)
			assertFieldStringArrayIndexedOneOf(t, event, "exec.envs", 0, []string{"LD_PRELOAD=/tmp/dyn.so"})
		}), "test_ldpreload_from_tmp_with_envs")
	})
}

func TestProcessExecCTime(t *testing.T) {
	SkipIfNotAvailable(t)

	executable := which(t, "touch")

	ruleDef := &rules.RuleDefinition{
		ID:         "test_exec_ctime",
		Expression: "exec.file.change_time < 30s",
	}

	test, err := newTestModule(t, nil, []*rules.RuleDefinition{ruleDef})
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	test.WaitSignalFromRule(t, func() error {
		testFile, _, err := test.Path("touch")
		if err != nil {
			return err
		}
		copyFile(executable, testFile, 0755)

		cmd := exec.Command(testFile, "/tmp/test")
		return cmd.Run()
	}, test.validateExecEvent(t, noWrapperType, func(_ *model.Event, rule *rules.Rule) {
		assert.Equal(t, "test_exec_ctime", rule.ID, "wrong rule triggered")
	}), "test_exec_ctime")
}

func TestProcessPIDVariable(t *testing.T) {
	SkipIfNotAvailable(t)
	procRoot := "/proc"
	processPid := strconv.Itoa(os.Getpid())
	if env.IsContainerized() {
		procRoot = "/host/proc"
		processPid = "self"
	}
	openPath := fmt.Sprintf("%s/%s/maps", procRoot, processPid)

	ruleDef := &rules.RuleDefinition{
		ID:         "test_rule_var",
		Expression: fmt.Sprintf(`open.file.path == "%s/${process.pid}/maps"`, procRoot),
	}

	test, err := newTestModule(t, nil, []*rules.RuleDefinition{ruleDef})
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	test.WaitSignalFromRule(t, func() error {
		_, err := os.Open(openPath)
		return err
	}, func(_ *model.Event, rule *rules.Rule) {
		assert.Equal(t, "test_rule_var", rule.ID, "wrong rule triggered")
	}, "test_rule_var")
}

func TestProcessScopedVariable(t *testing.T) {
	SkipIfNotAvailable(t)

	ruleDefs := []*rules.RuleDefinition{{
		ID:         "test_rule_set_mutable_vars",
		Expression: `open.file.path == "{{.Root}}/test-open"`,
		Actions: []*rules.ActionDefinition{{
			Set: &rules.SetDefinition{
				Name:  "var1",
				Value: true,
				Scope: "process",
			},
		}, {
			Set: &rules.SetDefinition{
				Name:  "var2",
				Value: "disabled",
				Scope: "process",
			},
		}, {
			Set: &rules.SetDefinition{
				Name:  "var3",
				Value: []string{"aaa"},
				Scope: "process",
			},
		}, {
			Set: &rules.SetDefinition{
				Name:  "var3",
				Value: []string{"aaa"},
				Scope: "process",
			},
		}, {
			Set: &rules.SetDefinition{
				Name:  "var4",
				Field: "process.file.name",
			},
		}, {
			Set: &rules.SetDefinition{
				Name:  "var5",
				Field: "open.file.path",
			},
		}},
	}, {
		ID:         "test_rule_modify_mutable_vars",
		Expression: `open.file.path == "{{.Root}}/test-open-2"`,
		Actions: []*rules.ActionDefinition{{
			Set: &rules.SetDefinition{
				Name:  "var2",
				Value: "enabled",
				Scope: "process",
			},
		}, {
			Set: &rules.SetDefinition{
				Name:   "var3",
				Value:  []string{"bbb"},
				Scope:  "process",
				Append: true,
			},
		}},
	}, {
		ID: "test_rule_test_mutable_vars",
		Expression: `open.file.path == "{{.Root}}/test-open-3"` +
			`&& ${process.var1} == true` +
			`&& ${process.var2} == "enabled"` +
			`&& "aaa" in ${process.var3}` +
			`&& "bbb" in ${process.var3}` +
			`&& process.file.name == "${var4}"` +
			`&& open.file.path == "${var5}-3"`,
	}}

	test, err := newTestModule(t, nil, ruleDefs)
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	var filename1, filename2, filename3 string

	test.WaitSignalFromRule(t, func() error {
		filename1, _, err = test.Create("test-open")
		return err
	}, func(_ *model.Event, rule *rules.Rule) {
		assert.Equal(t, "test_rule_set_mutable_vars", rule.ID, "wrong rule triggered")
	}, "test_rule_set_mutable_vars")
	if err != nil {
		t.Error(err)
	}
	defer os.Remove(filename1)

	test.WaitSignalFromRule(t, func() error {
		filename2, _, err = test.Create("test-open-2")
		return err
	}, func(_ *model.Event, rule *rules.Rule) {
		assert.Equal(t, "test_rule_modify_mutable_vars", rule.ID, "wrong rule triggered")
	}, "test_rule_modify_mutable_vars")
	if err != nil {
		t.Error(err)
	}
	defer os.Remove(filename2)

	test.WaitSignalFromRule(t, func() error {
		filename3, _, err = test.Create("test-open-3")
		return err
	}, func(_ *model.Event, rule *rules.Rule) {
		assert.Equal(t, "test_rule_test_mutable_vars", rule.ID, "wrong rule triggered")
	}, "test_rule_test_mutable_vars")
	if err != nil {
		t.Error(err)
	}
	defer os.Remove(filename3)
}

func TestTimestampVariable(t *testing.T) {
	SkipIfNotAvailable(t)

	ruleDefs := []*rules.RuleDefinition{{
		ID:         "test_rule_set_timestamp_var",
		Expression: `open.file.path == "{{.Root}}/test-open"`,
		Actions: []*rules.ActionDefinition{{
			Set: &rules.SetDefinition{
				Name:  "timestamp1",
				Field: "event.timestamp",
				Scope: "process",
			},
		}},
	}, {
		ID:         "test_rule_test_timestamp_var",
		Expression: `open.file.path == "{{.Root}}/test-open-2" && ${process.timestamp1} > 0s && ${process.timestamp1} < 3s`,
	}}

	test, err := newTestModule(t, nil, ruleDefs)
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	var filename1, filename2 string

	test.WaitSignalFromRule(t, func() error {
		filename1, _, err = test.Create("test-open")
		return err
	}, func(_ *model.Event, rule *rules.Rule) {
		assert.Equal(t, "test_rule_set_timestamp_var", rule.ID, "wrong rule triggered")
	}, "test_rule_set_timestamp_var")
	if err != nil {
		t.Error(err)
	}
	defer os.Remove(filename1)

	test.WaitSignalFromRule(t, func() error {
		filename2, _, err = test.Create("test-open-2")
		return err
	}, func(_ *model.Event, rule *rules.Rule) {
		assert.Equal(t, "test_rule_test_timestamp_var", rule.ID, "wrong rule triggered")
	}, "test_rule_test_timestamp_var")
	if err != nil {
		t.Error(err)
	}
	defer os.Remove(filename2)
}

func TestProcessExec(t *testing.T) {
	SkipIfNotAvailable(t)

	executable := which(t, "touch")

	ruleDef := &rules.RuleDefinition{
		ID:         "test_rule",
		Expression: fmt.Sprintf(`exec.file.path == "%s" && exec.args == "/dev/null"`, executable),
	}

	test, err := newTestModule(t, nil, []*rules.RuleDefinition{ruleDef})
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	syscallTester, err := loadSyscallTester(t, test, "syscall_tester")
	if err != nil {
		t.Fatal(err)
	}

	t.Run("exec", func(t *testing.T) {
		test.WaitSignalFromRule(t, func() error {
			cmd := exec.Command("sh", "-c", executable+" /dev/null")
			return cmd.Run()
		}, test.validateExecEvent(t, noWrapperType, func(event *model.Event, _ *rules.Rule) {
			assertFieldEqual(t, event, "exec.file.path", executable)
			assertFieldIsOneOf(t, event, "process.parent.file.name", []string{"sh", "bash", "dash"}, "wrong process parent file name")
			assertFieldStringArrayIndexedOneOf(t, event, "process.ancestors.file.name", 0, []string{"sh", "bash", "dash"})

			validateSyscallContext(t, event, "$.syscall.exec.path")
		}), "test_rule")
	})

	t.Run("exec-in-pthread", func(t *testing.T) {
		test.WaitSignalFromRule(t, func() error {
			return runSyscallTesterFunc(context.Background(), t, syscallTester, "exec-in-pthread", executable, "/dev/null")
		}, test.validateExecEvent(t, noWrapperType, func(event *model.Event, _ *rules.Rule) {
			assertFieldEqual(t, event, "exec.file.path", executable)
			assertFieldEqual(t, event, "process.parent.file.name", "syscall_tester", "wrong process parent file name")
		}), "test_rule")
	})
}

func TestProcessMetadata(t *testing.T) {
	SkipIfNotAvailable(t)

	ruleDefs := []*rules.RuleDefinition{
		{
			ID:         "test_executable",
			Expression: `exec.file.path == "{{.Root}}/test-exec" && exec.file.uid == 98 && exec.file.gid == 99`,
		},
		{
			ID:         "test_metadata",
			Expression: `exec.file.path == "{{.Root}}/test-exec" && process.uid == 1001 && process.gid == 2001`,
		},
	}

	test, err := newTestModule(t, nil, ruleDefs)
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	fileMode := uint16(0o777)
	testFile, _, err := test.CreateWithOptions("test-exec", 98, 99, int(fileMode))
	if err != nil {
		t.Fatal(err)
	}

	if err = os.Chmod(testFile, os.FileMode(fileMode)); err != nil {
		t.Fatal(err)
	}

	f, err := os.OpenFile(testFile, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("#!/bin/bash\n")
	f.Close()

	t.Run("executable", func(t *testing.T) {
		test.WaitSignalFromRule(t, func() error {
			cmd := exec.Command(testFile)
			return cmd.Run()
		}, test.validateExecEvent(t, noWrapperType, func(event *model.Event, _ *rules.Rule) {
			assert.Equal(t, "exec", event.GetType(), "wrong event type")
			assertRights(t, event.Exec.FileEvent.Mode, fileMode)
			if !ebpfLessEnabled {
				assertNearTime(t, event.Exec.FileEvent.MTime)
				assertNearTime(t, event.Exec.FileEvent.CTime)
			}
		}), "test_executable")
	})

	t.Run("credentials", func(t *testing.T) {
		test.WaitSignalFromRule(t, func() error {
			attr := &syscall.SysProcAttr{
				Credential: &syscall.Credential{
					Uid: 1001,
					Gid: 2001,
				},
			}

			cmd := exec.Command(testFile)
			cmd.SysProcAttr = attr
			return cmd.Run()
		}, test.validateExecEvent(t, noWrapperType, func(event *model.Event, _ *rules.Rule) {
			assert.Equal(t, "exec", event.GetType(), "wrong event type")
			assert.Equal(t, 1001, int(event.Exec.Credentials.UID), "wrong uid")
			assert.Equal(t, 2001, int(event.Exec.Credentials.GID), "wrong gid")
			if !ebpfLessEnabled {
				assert.Equal(t, 1001, int(event.Exec.Credentials.EUID), "wrong euid")
				assert.Equal(t, 1001, int(event.Exec.Credentials.FSUID), "wrong fsuid")
				assert.Equal(t, 2001, int(event.Exec.Credentials.EGID), "wrong egid")
				assert.Equal(t, 2001, int(event.Exec.Credentials.FSGID), "wrong fsgid")
			}
		}), "test_metadata")
	})
}

func TestProcessExecExit(t *testing.T) {
	SkipIfNotAvailable(t)

	executable := which(t, "touch")

	rule := &rules.RuleDefinition{
		ID:         "test_rule",
		Expression: fmt.Sprintf(`exec.file.path == "%s" && exec.args in [~"*01010101*"]`, executable),
	}

	test, err := newTestModule(t, nil, []*rules.RuleDefinition{rule})
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	var execPid uint32
	var nsID uint64

	err = test.GetProbeEvent(func() error {
		cmd := exec.Command(executable, "-t", "01010101", "/dev/null")
		return cmd.Run()
	}, func(event *model.Event) bool {
		switch event.GetEventType() {
		case model.ExecEventType:
			if basename, err := event.GetFieldValue("exec.file.name"); err != nil || basename.(string) != "touch" {
				return false
			}
			if args, err := event.GetFieldValue("exec.args"); err != nil || !strings.Contains(args.(string), "01010101") {
				return false
			}

			validate := test.validateExecEvent(t, noWrapperType, func(event *model.Event, _ *rules.Rule) {
				validateProcessContextLineage(t, event)
				validateProcessContextSECL(t, event)

				assertFieldEqual(t, event, "exec.file.name", "touch")
				assertFieldContains(t, event, "exec.args", "01010101")
			})
			validate(event, nil)

			execPid = event.ProcessContext.Pid
			if ebpfLessEnabled {
				nsID = event.ProcessContext.NSID
			}

		case model.ExitEventType:
			// assert that exit time >= exec time
			assert.False(t, event.ProcessContext.ExitTime.Before(event.ProcessContext.ExecTime), "exit time < exec time")
			if execPid != 0 && event.ProcessContext.Pid == execPid {
				return true
			}
		}
		return false
	}, 3*time.Second, model.ExecEventType, model.ExitEventType)
	if err != nil {
		t.Error(err)
	}

	assert.NotEmpty(t, execPid, "exec pid not found")

	// make sure that the process cache entry of the process was properly deleted from the cache
	if !ebpfLessEnabled {
		p, ok := test.probe.PlatformProbe.(*sprobe.EBPFProbe)
		if !ok {
			t.Skip("not supported")
		}
		err = retry(t, func() error {
			entry := p.Resolvers.ProcessResolver.Get(execPid)
			if entry != nil {
				return errors.New("the process cache entry was not deleted from the user space cache")
			}
			return nil
		}, backoff.WithBackOff(backoff.NewConstantBackOff(200*time.Millisecond)), backoff.WithMaxTries(10))
	} else {
		p, ok := test.probe.PlatformProbe.(*sprobe.EBPFLessProbe)
		if !ok {
			t.Skip("not supported")
		}
		err = retry(t, func() error {
			entry := p.Resolvers.ProcessResolver.Resolve(process.CacheResolverKey{Pid: execPid, NSID: nsID})
			if entry != nil {
				return errors.New("the process cache entry was not deleted from the user space cache")
			}
			return nil
		}, backoff.WithBackOff(backoff.NewConstantBackOff(200*time.Millisecond)), backoff.WithMaxTries(10))
	}
	if err != nil {
		t.Error(err)
	}
}

func TestProcessCredentialsUpdate(t *testing.T) {
	SkipIfNotAvailable(t)

	ruleDefs := []*rules.RuleDefinition{
		{
			ID:         "test_setuid",
			Expression: `setuid.uid == 1001 && process.file.name == "syscall_tester"`,
		},
		{
			ID:         "test_setreuid",
			Expression: `setuid.uid == 1002 && setuid.euid == 1003 && process.file.name == "syscall_tester"`,
		},
		{
			ID:         "test_setfsuid",
			Expression: `setuid.fsuid == 1004 && process.file.name == "syscall_tester"`,
		},
		{
			ID:         "test_setgid",
			Expression: `setgid.gid == 1005 && process.file.name == "syscall_tester"`,
		},
		{
			ID:         "test_setregid",
			Expression: `setgid.gid == 1006 && setgid.egid == 1007 && process.file.name == "syscall_tester"`,
		},
		{
			ID:         "test_setfsgid",
			Expression: `setgid.fsgid == 1008 && process.file.name == "syscall_tester"`,
		},
		{
			ID:         "test_capset",
			Expression: `capset.cap_effective & CAP_WAKE_ALARM == 0 && capset.cap_permitted & CAP_SYS_BOOT == 0 && process.file.name == "syscall_go_tester"`,
		},
		{
			ID:         "test_auid",
			Expression: `exec.auid == 1234`,
		},
	}

	test, err := newTestModule(t, nil, ruleDefs)
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	syscallTester, err := loadSyscallTester(t, test, "syscall_tester")
	if err != nil {
		t.Fatal(err)
	}

	goSyscallTester, err := loadSyscallTester(t, test, "syscall_go_tester")
	if err != nil {
		t.Fatal(err)
	}

	t.Run("setuid", func(t *testing.T) {
		test.WaitSignalFromRule(t, func() error {
			return runSyscallTesterFunc(context.Background(), t, syscallTester, "process-credentials", "setuid", "1001", "0")
		}, func(event *model.Event, rule *rules.Rule) {
			assertTriggeredRule(t, rule, "test_setuid")
			assert.Equal(t, uint32(1001), event.SetUID.UID, "wrong uid")
		}, "test_setuid")
	})

	t.Run("setreuid", func(t *testing.T) {
		test.WaitSignalFromRule(t, func() error {
			return runSyscallTesterFunc(context.Background(), t, syscallTester, "process-credentials", "setreuid", "1002", "1003")
		}, func(event *model.Event, rule *rules.Rule) {
			assertTriggeredRule(t, rule, "test_setreuid")
			assert.Equal(t, uint32(1002), event.SetUID.UID, "wrong uid")
			assert.Equal(t, uint32(1003), event.SetUID.EUID, "wrong euid")
		}, "test_setreuid")
	})

	t.Run("setresuid", func(t *testing.T) {
		test.WaitSignalFromRule(t, func() error {
			return runSyscallTesterFunc(context.Background(), t, syscallTester, "process-credentials", "setresuid", "1002", "1003")
		}, func(event *model.Event, rule *rules.Rule) {
			assertTriggeredRule(t, rule, "test_setreuid")
			assert.Equal(t, uint32(1002), event.SetUID.UID, "wrong uid")
			assert.Equal(t, uint32(1003), event.SetUID.EUID, "wrong euid")
		}, "test_setreuid")
	})

	t.Run("setfsuid", func(t *testing.T) {
		test.WaitSignalFromRule(t, func() error {
			return runSyscallTesterFunc(context.Background(), t, syscallTester, "process-credentials", "setfsuid", "1004", "0")
		}, func(event *model.Event, rule *rules.Rule) {
			assertTriggeredRule(t, rule, "test_setfsuid")
			assert.Equal(t, uint32(1004), event.SetUID.FSUID, "wrong fsuid")
		}, "test_setfsuid")
	})

	t.Run("setgid", func(t *testing.T) {
		test.WaitSignalFromRule(t, func() error {
			return runSyscallTesterFunc(context.Background(), t, syscallTester, "process-credentials", "setgid", "1005", "0")
		}, func(event *model.Event, rule *rules.Rule) {
			assertTriggeredRule(t, rule, "test_setgid")
			assert.Equal(t, uint32(1005), event.SetGID.GID, "wrong gid")
		}, "test_setgid")
	})

	t.Run("setregid", func(t *testing.T) {
		test.WaitSignalFromRule(t, func() error {
			return runSyscallTesterFunc(context.Background(), t, syscallTester, "process-credentials", "setregid", "1006", "1007")
		}, func(event *model.Event, rule *rules.Rule) {
			assertTriggeredRule(t, rule, "test_setregid")
			assert.Equal(t, uint32(1006), event.SetGID.GID, "wrong gid")
			assert.Equal(t, uint32(1007), event.SetGID.EGID, "wrong egid")
		}, "test_setregid")
	})

	t.Run("setresgid", func(t *testing.T) {
		test.WaitSignalFromRule(t, func() error {
			return runSyscallTesterFunc(context.Background(), t, syscallTester, "process-credentials", "setresgid", "1006", "1007")
		}, func(event *model.Event, rule *rules.Rule) {
			assertTriggeredRule(t, rule, "test_setregid")
			assert.Equal(t, uint32(1006), event.SetGID.GID, "wrong gid")
			assert.Equal(t, uint32(1007), event.SetGID.EGID, "wrong egid")
		}, "test_setregid")
	})

	t.Run("setfsgid", func(t *testing.T) {
		test.WaitSignalFromRule(t, func() error {
			return runSyscallTesterFunc(context.Background(), t, syscallTester, "process-credentials", "setfsgid", "1008", "0")
		}, func(event *model.Event, rule *rules.Rule) {
			assertTriggeredRule(t, rule, "test_setfsgid")
			assert.Equal(t, uint32(1008), event.SetGID.FSGID, "wrong gid")
		}, "test_setfsgid")
	})

	t.Run("capset", func(t *testing.T) {
		// Parse kernel capabilities of the current thread
		threadCapabilities, err := capability.NewPid2(0)
		if err != nil {
			t.Fatal(err)
		}
		if err := threadCapabilities.Load(); err != nil {
			t.Fatal(err)
		}
		// remove capabilities that are removed by syscall_go_tester
		threadCapabilities.Unset(capability.PERMITTED|capability.EFFECTIVE, capability.CAP_SYS_BOOT)
		threadCapabilities.Unset(capability.EFFECTIVE, capability.CAP_WAKE_ALARM)

		test.WaitSignalFromRule(t, func() error {
			return runSyscallTesterFunc(context.Background(), t, goSyscallTester, "-process-credentials-capset")
		}, func(event *model.Event, rule *rules.Rule) {
			assertTriggeredRule(t, rule, "test_capset")

			// transform the collected kernel capabilities into a usable capability set
			newSet, err := capability.NewPid2(0)
			if err != nil {
				t.Error(err)
			}
			newSet.Clear(capability.PERMITTED | capability.EFFECTIVE)
			parseCapIntoSet(event.Capset.CapEffective, capability.EFFECTIVE, newSet)
			parseCapIntoSet(event.Capset.CapPermitted, capability.PERMITTED, newSet)

			for _, c := range capability.List() {
				if expectedValue := threadCapabilities.Get(capability.EFFECTIVE, c); expectedValue != newSet.Get(capability.EFFECTIVE, c) {
					t.Errorf("expected incorrect %s flag in cap_effective, expected %v", c, expectedValue)
				}
				if expectedValue := threadCapabilities.Get(capability.PERMITTED, c); expectedValue != newSet.Get(capability.PERMITTED, c) {
					t.Errorf("expected incorrect %s flag in cap_permitted, expected %v", c, expectedValue)
				}
			}
		}, "test_capset")
	})
}

func parseCapIntoSet(capabilities uint64, flag capability.CapType, c capability.Capabilities) {
	for _, v := range model.KernelCapabilityConstants {
		if v == 0 {
			continue
		}

		if capabilities&v == v {
			c.Set(flag, capability.Cap(bits.TrailingZeros64(v)))
		}
	}
}

func TestProcessIsThread(t *testing.T) {
	SkipIfNotAvailable(t)

	ruleDefs := []*rules.RuleDefinition{
		{
			ID:         "test_process_fork_is_thread",
			Expression: `open.file.path == "/dev/null" && process.file.name == "syscall_tester" && process.ancestors.file.name == "syscall_tester" && process.is_thread`,
		},
		{
			ID:         "test_process_exec_is_not_thread",
			Expression: `open.file.path == "/dev/null" && process.file.name in ["syscall_tester", "exe"] && process.ancestors.file.name == "syscall_tester" && !process.is_thread`,
		},
	}

	test, err := newTestModule(t, nil, ruleDefs)
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	syscallTester, err := loadSyscallTester(t, test, "syscall_tester")
	if err != nil {
		t.Fatal(err)
	}

	t.Run("fork-is-not-exec", func(t *testing.T) {
		test.WaitSignalFromRule(t, func() error {
			args := []string{"fork"}
			cmd := exec.Command(syscallTester, args...)
			_ = cmd.Run()
			return nil
		}, func(event *model.Event, rule *rules.Rule) {
			assertTriggeredRule(t, rule, "test_process_fork_is_thread")
			assert.Equal(t, "syscall_tester", event.ProcessContext.FileEvent.BasenameStr, "wrong process file basename")
			assert.Equal(t, "syscall_tester", event.ProcessContext.Ancestor.ProcessContext.FileEvent.BasenameStr, "wrong parent process file basename")
			assert.Equal(t, "syscall_tester", event.ProcessContext.Parent.FileEvent.BasenameStr, "wrong parent process file basename")
			assert.False(t, event.ProcessContext.IsExec, "process shouldn't be marked as being an exec")
		}, "test_process_fork_is_thread")
	})

	t.Run("exec-is-exec", func(t *testing.T) {
		test.WaitSignalFromRule(t, func() error {
			args := []string{"fork", "exec"}
			cmd := exec.Command(syscallTester, args...)
			_ = cmd.Run()
			return nil
		}, func(event *model.Event, rule *rules.Rule) {
			assertTriggeredRule(t, rule, "test_process_exec_is_not_thread")
			assert.Equal(t, "syscall_tester", event.ProcessContext.Ancestor.ProcessContext.FileEvent.BasenameStr, "wrong parent process file basename")
			assert.Equal(t, "syscall_tester", event.ProcessContext.Parent.FileEvent.BasenameStr, "wrong parent process file basename")
			assert.True(t, event.ProcessContext.IsExec, "process should be marked as being an exec")
		}, "test_process_exec_is_not_thread")
	})
}

func TestProcessExit(t *testing.T) {
	SkipIfNotAvailable(t)

	sleepExec := which(t, "sleep")
	timeoutExec := which(t, "timeout")

	const envpExitSleep = "TESTPROCESSEXITSLEEP=1"
	const envpExitSleepTime = "TESTPROCESSEXITSLEEPTIME=1"

	ruleDefs := []*rules.RuleDefinition{
		{
			ID:         "test_exit_ok",
			Expression: fmt.Sprintf(`exit.cause == EXITED && exit.code == 0 && process.file.path == "%s" && process.envp in ["%s"]`, sleepExec, envpExitSleep),
		},
		{
			ID:         "test_exit_error",
			Expression: fmt.Sprintf(`exit.cause == EXITED && exit.code == 1 && process.file.path == "%s" && process.envp in ["%s"]`, sleepExec, envpExitSleep),
		},
		{
			ID:         "test_exit_coredump",
			Expression: fmt.Sprintf(`exit.cause == COREDUMPED && exit.code == SIGQUIT && process.file.path == "%s" && process.envp in ["%s"]`, sleepExec, envpExitSleep),
		},
		{
			ID:         "test_exit_signal",
			Expression: fmt.Sprintf(`exit.cause == SIGNALED && exit.code == SIGTERM && process.file.path == "%s" && process.envp in ["%s"]`, sleepExec, envpExitSleep),
		},
		{
			ID:         "test_exit_time_1",
			Expression: fmt.Sprintf(`exit.cause == EXITED && exit.code == 0 && process.created_at < 4s && process.file.path == "%s" && process.envp in ["%s"]`, sleepExec, envpExitSleepTime),
		},
		{
			ID:         "test_exit_time_2",
			Expression: fmt.Sprintf(`exit.cause == EXITED && exit.code == 0 && process.created_at > 4s && process.file.path == "%s" && process.envp in ["%s"]`, sleepExec, envpExitSleepTime),
		},
		{
			ID:         "test_exit_coredump_thread",
			Expression: `exit.cause == COREDUMPED && exit.code == SIGQUIT && process.file.name == "syscall_tester"`,
		},
		{
			ID:         "test_exit_leader_exited",
			Expression: fmt.Sprintf(`exit.cause == EXITED && exit.code == 0 && process.file.name == "syscall_tester" && process.argv in ["leader-exit-pthread-exec"] && process.envp in ["%s"]`, envpExitSleep),
		},
	}

	test, err := newTestModule(t, nil, ruleDefs)
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	syscallTester, err := loadSyscallTester(t, test, "syscall_tester")
	if err != nil {
		t.Fatal(err)
	}

	t.Run("exit-ok", func(t *testing.T) {
		test.WaitSignalFromRule(t, func() error {
			args := []string{"0"}
			envp := []string{envpExitSleep}

			cmd := exec.Command(sleepExec, args...)
			cmd.Env = envp
			return cmd.Run()
		}, func(event *model.Event, rule *rules.Rule) {
			test.validateExitSchema(t, event)
			assertTriggeredRule(t, rule, "test_exit_ok")
			assertFieldEqual(t, event, "exit.file.path", sleepExec)
			assert.Equal(t, uint32(sharedconsts.ExitExited), event.Exit.Cause, "wrong exit cause")
			assert.Equal(t, uint32(0), event.Exit.Code, "wrong exit code")
			assert.False(t, event.ProcessContext.ExitTime.Before(event.ProcessContext.ExecTime), "exit time < exec time")
		}, "test_exit_ok")
	})

	t.Run("exit-error", func(t *testing.T) {
		test.WaitSignalFromRule(t, func() error {
			args := []string{} // sleep with no argument should exit with return code 1
			envp := []string{envpExitSleep}

			cmd := exec.Command(sleepExec, args...)
			cmd.Env = envp
			_ = cmd.Run()
			return nil
		}, func(event *model.Event, rule *rules.Rule) {
			test.validateExitSchema(t, event)
			assertTriggeredRule(t, rule, "test_exit_error")
			assertFieldEqual(t, event, "exit.file.path", sleepExec)
			assert.Equal(t, uint32(sharedconsts.ExitExited), event.Exit.Cause, "wrong exit cause")
			assert.Equal(t, uint32(1), event.Exit.Code, "wrong exit code")
			assert.False(t, event.ProcessContext.ExitTime.Before(event.ProcessContext.ExecTime), "exit time < exec time")
		}, "test_exit_error")
	})

	t.Run("exit-coredumped", func(t *testing.T) {
		test.WaitSignalFromRule(t, func() error {
			args := []string{"--preserve-status", "--signal=SIGQUIT", "2", sleepExec, "9"}
			envp := []string{envpExitSleep}

			cmd := exec.Command(timeoutExec, args...)
			cmd.Env = envp
			_ = cmd.Run()
			return nil
		}, func(event *model.Event, rule *rules.Rule) {
			test.validateExitSchema(t, event)
			assertTriggeredRule(t, rule, "test_exit_coredump")
			assertFieldEqual(t, event, "exit.file.path", sleepExec)
			assert.Equal(t, uint32(sharedconsts.ExitCoreDumped), event.Exit.Cause, "wrong exit cause")
			assert.Equal(t, uint32(syscall.SIGQUIT), event.Exit.Code, "wrong exit code")
			assert.False(t, event.ProcessContext.ExitTime.Before(event.ProcessContext.ExecTime), "exit time < exec time")
		}, "test_exit_coredump")
	})

	t.Run("exit-coredumped-by-thread", func(t *testing.T) {
		test.WaitSignalFromRule(t, func() error {
			cmd := exec.Command(syscallTester, "coredump-in-pthread")
			_ = cmd.Run()
			return nil
		}, func(event *model.Event, rule *rules.Rule) {
			test.validateExitSchema(t, event)
			assertTriggeredRule(t, rule, "test_exit_coredump_thread")
			assert.Equal(t, uint32(sharedconsts.ExitCoreDumped), event.Exit.Cause, "wrong exit cause")
			assert.Equal(t, uint32(syscall.SIGQUIT), event.Exit.Code, "wrong exit code")
		}, "test_exit_coredump_thread")
	})

	t.Run("exit-signaled", func(t *testing.T) {
		SkipIfNotAvailable(t)

		test.WaitSignalFromRule(t, func() error {
			args := []string{"--preserve-status", "--signal=SIGTERM", "2", sleepExec, "9"}
			envp := []string{envpExitSleep}

			cmd := exec.Command(timeoutExec, args...)
			cmd.Env = envp
			_ = cmd.Run()
			return nil
		}, func(event *model.Event, rule *rules.Rule) {
			test.validateExitSchema(t, event)
			assertTriggeredRule(t, rule, "test_exit_signal")
			assertFieldEqual(t, event, "exit.file.path", sleepExec)
			assert.Equal(t, uint32(sharedconsts.ExitSignaled), event.Exit.Cause, "wrong exit cause")
			assert.Equal(t, uint32(syscall.SIGTERM), event.Exit.Code, "wrong exit code")
			assert.False(t, event.ProcessContext.ExitTime.Before(event.ProcessContext.ExecTime), "exit time < exec time")
		}, "test_exit_signal")
	})

	t.Run("exit-time-1", func(t *testing.T) {
		test.WaitSignalFromRule(t, func() error {
			args := []string{"--preserve-status", "--signal=SIGTERM", "9", sleepExec, "2"}
			envp := []string{envpExitSleepTime}

			cmd := exec.Command(timeoutExec, args...)
			cmd.Env = envp
			return cmd.Run()
		}, func(event *model.Event, rule *rules.Rule) {
			test.validateExitSchema(t, event)
			assertTriggeredRule(t, rule, "test_exit_time_1")
			assertFieldEqual(t, event, "exit.file.path", sleepExec)
			assert.Equal(t, uint32(sharedconsts.ExitExited), event.Exit.Cause, "wrong exit cause")
			assert.Equal(t, uint32(0), event.Exit.Code, "wrong exit code")
			assert.False(t, event.ProcessContext.ExitTime.Before(event.ProcessContext.ExecTime), "exit time < exec time")
		}, "test_exit_time_1")
	})

	t.Run("exit-time-2", func(t *testing.T) {
		test.WaitSignalFromRule(t, func() error {
			args := []string{"--preserve-status", "--signal=SIGTERM", "9", sleepExec, "5"}
			envp := []string{envpExitSleepTime}

			cmd := exec.Command(timeoutExec, args...)
			cmd.Env = envp
			return cmd.Run()
		}, func(event *model.Event, rule *rules.Rule) {
			test.validateExitSchema(t, event)
			assertTriggeredRule(t, rule, "test_exit_time_2")
			assertFieldEqual(t, event, "exit.file.path", sleepExec)
			assert.Equal(t, uint32(sharedconsts.ExitExited), event.Exit.Cause, "wrong exit cause")
			assert.Equal(t, uint32(0), event.Exit.Code, "wrong exit code")
			assert.False(t, event.ProcessContext.ExitTime.Before(event.ProcessContext.ExecTime), "exit time < exec time")
		}, "test_exit_time_2")
	})

	t.Run("exit-after-leader-pthread-exit", func(t *testing.T) {
		if ebpfLessEnabled {
			t.Skip("Not applicable to ebpfless")
		}

		var stdinClosed atomic.Bool
		test.WaitSignalFromRule(t, func() error {
			cmd := exec.Command(syscallTester, "leader-exit-pthread-exec", "/nonexistent")
			cmd.Env = []string{envpExitSleep}
			stdinPipe, pipeErr := cmd.StdinPipe()
			if pipeErr != nil {
				return pipeErr
			}
			if err := cmd.Start(); err != nil {
				_ = stdinPipe.Close()
				return err
			}

			ebpfProbe := test.probe.PlatformProbe.(*sprobe.EBPFProbe)
			resolveProcessCacheEntry := func() *model.ProcessCacheEntry {
				if entry := ebpfProbe.Resolvers.ProcessResolver.Get(uint32(cmd.Process.Pid)); entry != nil {
					return entry
				}
				var matched *model.ProcessCacheEntry
				ebpfProbe.Resolvers.ProcessResolver.Walk(func(entry *model.ProcessCacheEntry) {
					if entry.ArgsEntry != nil && slices.Contains(entry.ArgsEntry.Values, "leader-exit-pthread-exec") {
						matched = entry
					}
				})
				return matched
			}
			statusPath := fmt.Sprintf("/proc/%d/status", cmd.Process.Pid)
			deadline := time.Now().Add(2 * time.Second)
			leaderZombie := false
			for time.Now().Before(deadline) {
				statusBytes, readErr := os.ReadFile(statusPath)
				if readErr == nil && strings.Contains(string(statusBytes), "State:\tZ") {
					leaderZombie = true
				}
				if leaderZombie && resolveProcessCacheEntry() != nil {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			require.True(t, leaderZombie, "leader thread did not reach zombie state")

			if err := test.GetProbeEvent(func() error {
				return exec.Command(syscallTester, "check", "sentinel-leader-exit").Run()
			}, func(event *model.Event) bool {
				return event.ProcessContext.ArgsEntry != nil && slices.Contains(event.ProcessContext.ArgsEntry.Values, "sentinel-leader-exit")
			}, 3*time.Second, model.ExitEventType); err != nil {
				_ = stdinPipe.Close()
				_ = cmd.Wait()
				return err
			}
			assert.NotNil(t, resolveProcessCacheEntry(), "process cache entry should remain alive while worker thread is running")

			stdinClosed.Store(true)
			_ = stdinPipe.Close()
			return cmd.Wait()
		}, func(event *model.Event, rule *rules.Rule) {
			test.validateExitSchema(t, event)
			assertTriggeredRule(t, rule, "test_exit_leader_exited")
			assert.True(t, stdinClosed.Load(), "exit event should only be emitted when the last thread exits")
			assert.Equal(t, uint32(sharedconsts.ExitExited), event.Exit.Cause, "wrong exit cause")
			assert.Equal(t, uint32(0), event.Exit.Code, "wrong exit code")
		}, "test_exit_leader_exited")
	})
}

func TestProcessBusyboxSymlink(t *testing.T) {
	SkipIfNotAvailable(t)

	if _, err := whichNonFatal("docker"); err != nil {
		t.Skip("Skip test where docker is unavailable")
	}

	checkKernelCompatibility(t, "broken containerd support on Suse 12", func(kv *kernel.Version) bool {
		return kv.IsSuse12Kernel()
	})

	ruleDefs := []*rules.RuleDefinition{
		{
			ID:         "test_busybox_1",
			Expression: `exec.file.path == "/usr/bin/whoami"`,
		},
		{
			ID:         "test_busybox_2",
			Expression: `exec.file.path == "/bin/sync"`,
		},
		{
			ID:         "test_busybox_3",
			Expression: `exec.file.name == "df"`,
		},
		{
			ID:         "test_busybox_4",
			Expression: `open.file.path == "/tmp/busybox-test" && process.file.name == "touch"`,
		},
	}

	test, err := newTestModule(t, nil, ruleDefs)
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	wrapper, err := newDockerCmdWrapper(t, test.Root(), test.Root(), "alpine", "")
	if err != nil {
		t.Fatalf("failed to start docker wrapper: %v", err)
	}

	wrapper.Run(t, "busybox-1", func(t *testing.T, _ wrapperType, cmdFunc func(cmd string, args []string, envs []string) *exec.Cmd) {
		test.WaitSignalFromRule(t, func() error {
			cmd := cmdFunc("/usr/bin/whoami", nil, nil)
			if out, err := cmd.CombinedOutput(); err != nil {
				return fmt.Errorf("%s: %w", out, err)
			}
			return nil
		}, func(_ *model.Event, rule *rules.Rule) {
			assert.Equal(t, "test_busybox_1", rule.ID, "wrong rule triggered")
		}, "test_busybox_1")
	})

	wrapper.Run(t, "busybox-2", func(t *testing.T, _ wrapperType, cmdFunc func(cmd string, args []string, envs []string) *exec.Cmd) {
		test.WaitSignalFromRule(t, func() error {
			cmd := cmdFunc("/bin/sync", nil, nil)
			if out, err := cmd.CombinedOutput(); err != nil {
				return fmt.Errorf("%s: %w", out, err)
			}
			return nil
		}, func(_ *model.Event, rule *rules.Rule) {
			assert.Equal(t, "test_busybox_2", rule.ID, "wrong rule triggered")
		}, "test_busybox_2")
	})

	wrapper.Run(t, "busybox-3", func(t *testing.T, _ wrapperType, cmdFunc func(cmd string, args []string, envs []string) *exec.Cmd) {
		test.WaitSignalFromRule(t, func() error {
			cmd := cmdFunc("/bin/df", nil, nil)
			if out, err := cmd.CombinedOutput(); err != nil {
				return fmt.Errorf("%s: %w", out, err)
			}
			return nil
		}, func(_ *model.Event, rule *rules.Rule) {
			assert.Equal(t, "test_busybox_3", rule.ID, "wrong rule triggered")
		}, "test_busybox_3")
	})

	wrapper.Run(t, "busybox-4", func(t *testing.T, _ wrapperType, cmdFunc func(cmd string, args []string, envs []string) *exec.Cmd) {
		test.WaitSignalFromRule(t, func() error {
			cmd := cmdFunc("/bin/touch", []string{"/tmp/busybox-test"}, nil)
			if out, err := cmd.CombinedOutput(); err != nil {
				return fmt.Errorf("%s: %w", out, err)
			}
			return nil
		}, func(_ *model.Event, rule *rules.Rule) {
			assert.Equal(t, "test_busybox_4", rule.ID, "wrong rule triggered")
		}, "test_busybox_4")
	})
}

func TestProcessBusyboxHardlink(t *testing.T) {
	SkipIfNotAvailable(t)

	if _, err := whichNonFatal("docker"); err != nil {
		t.Skip("Skip test where docker is unavailable")
	}

	checkKernelCompatibility(t, "Not supported on kernels < 5.12", func(kv *kernel.Version) bool {
		return kv.Code < kernel.Kernel5_12
	})

	ruleDefs := []*rules.RuleDefinition{
		{
			ID:         "test_busybox_hardlink_1",
			Expression: `exec.file.path == "/bin/free" && exec.argv in ["-m"]`,
		},
		{
			ID:         "test_busybox_hardlink_2",
			Expression: `exec.file.path == "/bin/date" && exec.argv in ["-R"]`,
		},
	}

	test, err := newTestModule(t, nil, ruleDefs)
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	// busybox uses hardlinks
	wrapper, err := newDockerCmdWrapper(t, test.Root(), test.Root(), "busybox", "")
	if err != nil {
		t.Fatalf("failed to create docker wrapper: %v", err)
	}

	wrapper.Run(t, "busybox-1", func(t *testing.T, _ wrapperType, cmdFunc func(cmd string, args []string, envs []string) *exec.Cmd) {
		test.WaitSignalFromRule(t, func() error {
			cmd := cmdFunc("/bin/free", []string{"-m"}, nil)
			if out, err := cmd.CombinedOutput(); err != nil {
				return fmt.Errorf("%s: %w", out, err)
			}
			return nil
		}, func(event *model.Event, rule *rules.Rule) {
			assert.Equal(t, "test_busybox_hardlink_1", rule.ID, "wrong rule triggered")
			assert.Greater(t, event.Exec.FileEvent.NLink, uint32(1), event.Exec.FileEvent.PathnameStr)
		}, "test_busybox_hardlink_1")

		// check that the cache is not used (having the same path_key)
		test.WaitSignalFromRule(t, func() error {
			cmd := cmdFunc("/bin/date", []string{"-R"}, nil)
			if out, err := cmd.CombinedOutput(); err != nil {
				return fmt.Errorf("%s: %w", out, err)
			}
			return nil
		}, func(event *model.Event, rule *rules.Rule) {
			assert.Equal(t, "test_busybox_hardlink_2", rule.ID, "wrong rule triggered")
			assert.Greater(t, event.Exec.FileEvent.NLink, uint32(1), event.Exec.FileEvent.PathnameStr)
		}, "test_busybox_hardlink_2")
	})
}

func TestProcessInterpreter(t *testing.T) {
	SkipIfNotAvailable(t)

	python, whichPythonErr := whichNonFatal("python")
	if whichPythonErr != nil {
		python = which(t, "python3")
	}

	tests := []struct {
		name            string
		rule            *rules.RuleDefinition
		scriptName      string
		executedScript  string
		innerScriptName string
		check           func(event *model.Event)
	}{
		{
			name: "regular exec",
			rule: &rules.RuleDefinition{
				ID:         "test_regular_exec",
				Expression: `exec.file.name == ~"*python*" && process.ancestors.interpreter.file.name == "bash" && process.ancestors.file.name == "testsuite"`, // RHEL python is platform-python3.6
			},
			scriptName: "regularExec.sh",
			executedScript: fmt.Sprintf(`#!/bin/bash

echo "Executing echo inside a bash script"

%s - << EOF
print('Executing print inside a python (%s) script inside a bash script')

EOF

echo "Back to bash"`, python, python),
			check: func(event *model.Event) {
				value, err := event.GetFieldValue("exec.interpreter.file.name")
				assert.NoError(t, err)
				assert.Empty(t, value, "exec event shouldn't have an interpreter")
				assertFieldEqual(t, event, "process.parent.file.name", "regularExec.sh", "wrong process parent file name")
				assertFieldStringArrayIndexedOneOf(t, event, "process.ancestors.file.name", 0, []string{"regularExec.sh"}, "ancestor file name not an option")
			},
		},
		{
			name: "regular exec without interpreter rule",
			rule: &rules.RuleDefinition{
				ID:         "test_regular_exec_without_interpreter_rule",
				Expression: `exec.file.name == ~"*python*" && exec.interpreter.file.name == ""`,
			},
			scriptName: "regularExecWithInterpreterRule.sh",
			executedScript: fmt.Sprintf(`#!/bin/bash

echo "Executing echo inside a bash script"

%s <<__HERE__
#!%s

print('Executing print inside a python (%s) script inside a bash script')
__HERE__

echo "Back to bash"`, python, python, python),
			check: func(event *model.Event) {
				value, err := event.GetFieldValue("exec.interpreter.file.name")
				assert.NoError(t, err)
				assert.Empty(t, value, "exec event shouldn't have an interpreter")
				assertFieldEqual(t, event, "process.parent.file.name", "regularExecWithInterpreterRule.sh", "wrong process parent file name")
				assertFieldStringArrayIndexedOneOf(t, event, "process.ancestors.file.name", 0, []string{"regularExecWithInterpreterRule.sh"}, "ancestor file name not an option")
			},
		},
		{
			name: "interpreted exec",
			rule: &rules.RuleDefinition{
				ID:         "test_interpreted_event",
				Expression: `exec.interpreter.file.name == ~"*python*" && exec.file.name == "pyscript.py"`,
			},
			scriptName:      "interpretedExec.sh",
			innerScriptName: "pyscript.py",
			executedScript: fmt.Sprintf(`#!/bin/bash

echo "Executing echo inside a bash script"

cat << EOF > pyscript.py
#!%s

print('Executing print inside a python (%s) script inside a bash script')

EOF

echo "Back to bash"

chmod 755 pyscript.py
./pyscript.py`, python, python),
			check: func(event *model.Event) {
				assertFieldEqual(t, event, "exec.interpreter.file.name", filepath.Base(python), "wrong interpreter file name")
				assertFieldEqual(t, event, "process.parent.file.name", "interpretedExec.sh", "wrong process parent file name")
				assertFieldStringArrayIndexedOneOf(t, event, "process.ancestors.file.name", 0, []string{"interpretedExec.sh"}, "ancestor file name not an option")
			},
		},
		// TODO: Test for snapshotted processes
		// TODO: Nested interpreted exec is unsupported for now
		//		{
		//			name: "nested interpreted exec",
		//			rule: &rules.RuleDefinition{
		//				ID:         "test_nested_interpreted_event",
		//				Expression: fmt.Sprintf(`exec.interpreter.file.name == ~"perl"`),
		//			},
		//			scriptName: "nestedInterpretedExec.sh",
		//			executedScript: `#!/bin/bash
		//
		//echo "Executing echo inside a bash script"
		//
		//cat << '__HERE__' > hello.pl
		//#!/usr/bin/perl
		//
		//my $foo = "Hello from Perl";
		//print "$foo\n";
		//
		//__HERE__
		//
		//chmod 755 hello.pl
		//
		//cat << EOF > pyscript.py
		//#!/usr/bin/python3
		//
		//import subprocess
		//
		//print('Executing print inside a python script')
		//
		//subprocess.run(["perl", "./hello.pl"])
		//
		//EOF
		//
		//echo "Back to bash"
		//
		//chmod 755 pyscript.py
		//./pyscript.py`,
		//		},
	}

	var ruleList []*rules.RuleDefinition
	for _, test := range tests {
		test.rule.Expression += "  && process.parent.file.name == \"" + test.scriptName + "\""
		ruleList = append(ruleList, test.rule)
	}

	testModule, err := newTestModule(t, nil, ruleList)
	if err != nil {
		t.Fatal(err)
	}
	defer testModule.CloseTest()

	for _, test := range tests {
		testModule.RunMultiMode(t, test.name, func(t *testing.T, _ wrapperType, _ func(cmd string, args []string, envs []string) *exec.Cmd) {
			scriptLocation := filepath.Join(os.TempDir(), test.scriptName)
			if scriptWriteErr := os.WriteFile(scriptLocation, []byte(test.executedScript), 0755); scriptWriteErr != nil {
				t.Fatalf("could not write %s: %s", scriptLocation, scriptWriteErr)
			}
			defer os.Remove(scriptLocation)
			defer os.Remove(test.innerScriptName) // script created by script is in working directory

			testModule.WaitSignalFromRule(t, func() error {
				cmd := exec.Command(scriptLocation)
				cmd.Dir = os.TempDir()
				output, scriptRunErr := cmd.CombinedOutput()
				if scriptRunErr != nil {
					t.Errorf("could not run %s: %s", scriptLocation, scriptRunErr)
				}
				t.Log(string(output))

				return nil
			}, testModule.validateExecEvent(t, noWrapperType, func(event *model.Event, rule *rules.Rule) {
				assertTriggeredRule(t, rule, test.rule.ID)
				test.check(event)
			}), test.rule.ID)
		})
	}
}

func TestProcessResolution(t *testing.T) {
	SkipIfNotAvailable(t)

	ruleDefs := []*rules.RuleDefinition{
		{
			ID:         "test_resolution",
			Expression: `open.file.path == "/tmp/test-process-resolution"`,
		},
	}

	test, err := newTestModule(t, nil, ruleDefs)
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	p, ok := test.probe.PlatformProbe.(*sprobe.EBPFProbe)
	if !ok {
		t.Skip("not supported")
	}

	syscallTester, err := loadSyscallTester(t, test, "syscall_tester")
	if err != nil {
		t.Fatal(err)
	}

	var cmd *exec.Cmd
	var stdin io.WriteCloser
	defer func() {
		if stdin != nil {
			stdin.Close()
		}

		if err := cmd.Wait(); err != nil {
			t.Fatal(err)
		}
	}()

	test.WaitSignalFromRule(t, func() error {
		var err error

		args := []string{"open", "/tmp/test-process-resolution", ";",
			"getchar", ";",
			"open", "/tmp/test-process-resolution-done"}

		cmd = exec.Command(syscallTester, args...)
		stdin, err = cmd.StdinPipe()
		if err != nil {
			return err
		}

		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}

		return err
	}, func(event *model.Event, rule *rules.Rule) {
		assert.Equal(t, "test_resolution", rule.ID, "wrong rule triggered")

		value, err := event.GetFieldValue("process.pid")
		if err != nil {
			t.Errorf("not able to get pid")
		}
		pid := uint32(value.(int))

		value, err = event.GetFieldValue("process.file.inode")
		if err != nil {
			t.Errorf("not able to get pid")
		}
		inode := uint64(value.(int))

		resolver := p.Resolvers.ProcessResolver

		// compare only few fields as the hierarchy fields(pointers, etc) are modified by the resolution function calls
		equals := func(t *testing.T, entry1, entry2 *model.ProcessCacheEntry, checkCookie bool) {
			t.Helper()

			assert.NotNil(t, entry1)
			assert.NotNil(t, entry2)
			assert.Equal(t, entry1.FileEvent.PathnameStr, entry2.FileEvent.PathnameStr)
			assert.Equal(t, entry1.Pid, entry2.Pid)
			assert.Equal(t, entry1.PPid, entry2.PPid)
			assert.Equal(t, entry1.ProcessContext.Process.ContainerContext.ContainerID, entry2.ProcessContext.Process.ContainerContext.ContainerID)
			if checkCookie {
				assert.Equal(t, entry1.Cookie, entry2.Cookie)
			}

			// may not be exactly equal because of clock drift between two boot time resolution, see time resolver
			assert.Greater(t, 2*time.Second, entry1.ExecTime.Sub(entry2.ExecTime).Abs())
			assert.Greater(t, 2*time.Second, entry1.ForkTime.Sub(entry2.ForkTime).Abs())
		}

		cacheEntry := resolver.ResolveFromCache(pid, pid, inode)
		if cacheEntry == nil {
			t.Errorf("not able to resolve the entry")
			return
		}

		mapsEntry := resolver.ResolveFromKernelMaps(pid, pid, cacheEntry.PPid, inode, nil)
		if mapsEntry == nil {
			t.Errorf("not able to resolve the entry")
		}

		equals(t, cacheEntry, mapsEntry, true)

		// This makes use of the cache and do not parse /proc
		// it still checks the ResolveFromProcfs returns the correct entry
		procEntry := resolver.ResolveFromProcfs(pid, 0, nil)
		if procEntry == nil {
			t.Errorf("not able to resolve the entry of pid %d", pid)
			return
		}

		equals(t, mapsEntry, procEntry, false)

		io.WriteString(stdin, "\n")
	}, "test_resolution")
}

func TestProcessFilelessExecution(t *testing.T) {
	SkipIfNotAvailable(t)

	filelessDetectionRule := &rules.RuleDefinition{
		ID:         "test_fileless",
		Expression: fmt.Sprintf(`exec.file.name == "%s" && exec.file.path == ""`, filelessExecutionFilenamePrefix),
	}

	filelessWithInterpreterDetectionRule := &rules.RuleDefinition{
		ID:         "test_fileless_with_interpreter",
		Expression: fmt.Sprintf(`exec.file.name == "%sscript" && exec.file.path == "" && exec.interpreter.file.name == "bash"`, filelessExecutionFilenamePrefix),
	}

	tests := []struct {
		name                             string
		rule                             *rules.RuleDefinition
		syscallTesterToRun               string
		syscallTesterScriptFilenameToRun string
		check                            func(event *model.Event, rule *rules.Rule)
	}{
		{
			name:                             "fileless",
			rule:                             filelessDetectionRule,
			syscallTesterToRun:               "fileless",
			syscallTesterScriptFilenameToRun: "",
			check: func(event *model.Event, _ *rules.Rule) {
				assertFieldEqual(
					t, event, "process.file.name", filelessExecutionFilenamePrefix, "process.file.name not matching",
				)
				assertFieldStringArrayIndexedOneOf(
					t, event, "process.ancestors.file.name", 0, []string{"syscall_tester"},
					"process.ancestors.file.name not matching",
				)
			},
		},
		{
			name:                             "fileless with script name",
			rule:                             filelessWithInterpreterDetectionRule,
			syscallTesterToRun:               "fileless",
			syscallTesterScriptFilenameToRun: "script",
			check: func(event *model.Event, _ *rules.Rule) {
				assertFieldEqual(t, event, "process.file.name", "memfd:script", "process.file.name not matching")
			},
		},
		{
			name:               "real file with fileless prefix",
			syscallTesterToRun: "none",
			rule:               filelessDetectionRule,
		},
	}

	var ruleList []*rules.RuleDefinition
	alreadyAddedRules := make(map[string]bool)
	for _, test := range tests {
		if _, ok := alreadyAddedRules[test.rule.ID]; !ok {
			alreadyAddedRules[test.rule.ID] = true
			ruleList = append(ruleList, test.rule)
		}
	}

	testModule, err := newTestModule(t, nil, ruleList)
	if err != nil {
		t.Fatal(err)
	}
	defer testModule.CloseTest()

	syscallTester, err := loadSyscallTester(t, testModule, "syscall_tester")
	if err != nil {
		t.Fatal(err)
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if test.syscallTesterToRun == "none" {
				err = testModule.GetSignal(t, func() error {
					fileMode := 0o477
					testFile, _, err := testModule.CreateWithOptions(filelessExecutionFilenamePrefix, 98, 99, fileMode)
					if err != nil {
						return err
					}
					defer os.Remove(testFile)

					f, err := os.OpenFile(testFile, os.O_WRONLY, 0)
					if err != nil {
						t.Fatal(err)
					}
					f.WriteString("#!/bin/bash")
					f.Close()

					cmd := exec.Command(testFile)
					return cmd.Run()
				}, func(event *model.Event, _ *rules.Rule) {
					t.Errorf("shouldn't get an event: got event: %s", testModule.debugEvent(event))
				})
				if err == nil {
					t.Fatal("shouldn't get an event")
				}
			} else {
				if ebpfLessEnabled && test.rule.ID == "test_fileless_with_interpreter" {
					t.Skip("interpreter detection unsupported")
				}

				testModule.WaitSignalFromRule(t, func() error {
					return runSyscallTesterFunc(context.Background(), t, syscallTester, test.syscallTesterToRun, test.syscallTesterScriptFilenameToRun)
				}, func(event *model.Event, rule *rules.Rule) {
					assertTriggeredRule(t, rule, test.rule.ID)
					test.check(event, rule)
				}, test.rule.ID)
			}
		})
	}
}

func TestSymLinkResolution(t *testing.T) {
	SkipIfNotAvailable(t)
	ruleDefs := []*rules.RuleDefinition{
		{
			ID:         "symlink_true_exec",
			Expression: `exec.file.name == "echo"`,
		},
	}

	test, err := newTestModule(t, nil, ruleDefs)
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	t.Run("exec true via symlink", func(t *testing.T) {
		tmpLink := filepath.Join(t.TempDir(), "my_symlink")
		err := os.Symlink("/bin/echo", tmpLink)
		require.NoError(t, err)

		test.WaitSignalFromRule(t, func() error {
			cmd := exec.Command(tmpLink)
			cmd.Stdout = io.Discard
			cmd.Stderr = io.Discard
			_ = cmd.Run()
			return nil
		}, func(event *model.Event, rule *rules.Rule) {
			assertTriggeredRule(t, rule, "symlink_true_exec")
			assert.True(t, event.Exec.IsThroughSymLink, "event.Process.IsThroughSymLink not matching")
		}, "symlink_true_exec")
		assert.NoError(t, err)
	})
}

func TestProcessSubreaperReparenting(t *testing.T) {
	SkipIfNotAvailable(t)

	if ebpfLessEnabled {
		t.Skip("subreaper reparenting test not supported in ebpfless mode")
	}

	ruleDefs := []*rules.RuleDefinition{
		{
			ID:         "test_subreaper_open",
			Expression: `open.file.path == "{{.Root}}/test-subreaper" && process.parent.file.name == "syscall_tester"`,
		},
	}

	test, err := newTestModule(t, nil, ruleDefs)
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	syscallTester, err := loadSyscallTester(t, test, "syscall_tester")
	if err != nil {
		t.Fatal(err)
	}

	testFile, _, err := test.Path("test-subreaper")
	if err != nil {
		t.Fatal(err)
	}

	defer os.Remove(testFile)

	// The subreaper command:
	// 1. Calls prctl(PR_SET_CHILD_SUBREAPER, 1)
	// 2. Forks a child that forks a grandchild and exits immediately
	// 3. The grandchild is reparented to the subreaper (syscall_tester)
	// 4. The grandchild opens testFile
	//
	// Expected lineage after reparenting:
	//   syscall_tester (subreaper) -> grandchild (opens file)
	//
	// We verify that the parent PID matches the subreaper's PID (not the
	// intermediate child's PID) to ensure the process cache was properly
	// updated after reparenting.
	var subreaperPid int
	test.WaitSignalFromRule(t, func() error {
		cmd := exec.CommandContext(context.Background(), syscallTester, "subreaper", testFile)
		if err := cmd.Start(); err != nil {
			return err
		}
		subreaperPid = cmd.Process.Pid
		return cmd.Wait()
	}, func(event *model.Event, rule *rules.Rule) {
		assertTriggeredRule(t, rule, "test_subreaper_open")
		assertFieldEqual(t, event, "process.parent.file.name", "syscall_tester", "after subreaper reparenting, parent should be syscall_tester")
		if testEnvironment != DockerEnvironment {
			// In Docker mode, cmd.Process.Pid is the container-namespace PID
			// while process.parent.pid is the host PID from eBPF.
			assertFieldEqual(t, event, "process.parent.pid", subreaperPid, "after subreaper reparenting, parent PID should be the subreaper's PID, not the intermediate child's")
		}
	}, "test_subreaper_open")
}

func TestProcessSID(t *testing.T) {
	SkipIfNotAvailable(t)

	if ebpfLessEnabled {
		t.Skip("process.sid not supported in ebpfless mode")
	}

	shPath := which(t, "sh")
	truePath := which(t, "true")

	const sidTestEnv = "DD_CWS_SID_TEST"

	ruleDefs := []*rules.RuleDefinition{
		{
			ID:         "test_sid_after_setsid",
			Expression: fmt.Sprintf(`exec.file.path == "%s" && exec.envs in ["%s"] && process.sid != 0`, shPath, sidTestEnv),
		},
		{
			ID:         "test_sid_inherited",
			Expression: fmt.Sprintf(`exec.file.path == "%s" && exec.envs in ["%s"] && process.sid != 0`, truePath, sidTestEnv),
		},
	}

	test, err := newTestModule(t, nil, ruleDefs)
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	t.Run("sid-updated-after-setsid", func(t *testing.T) {
		test.WaitSignalFromRule(t, func() error {
			cmd := exec.Command(shPath, "-c", "true")
			cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
			cmd.Env = []string{sidTestEnv + "=1"}
			return cmd.Run()
		}, func(event *model.Event, rule *rules.Rule) {
			assertTriggeredRule(t, rule, "test_sid_after_setsid")
			assert.Equal(t, event.ProcessContext.Pid, event.ProcessContext.SID, "after setsid, SID should equal PID (process is session leader)")
			assert.NotZero(t, event.ProcessContext.SID, "SID should not be zero")
		}, "test_sid_after_setsid")
	})

	t.Run("sid-inherited-not-leader", func(t *testing.T) {
		test.WaitSignalFromRule(t, func() error {
			// "; :" forces sh to fork before exec'ing truePath, otherwise
			// sh would exec-optimize into true and become the session leader itself.
			cmd := exec.Command(shPath, "-c", truePath+"; :")
			cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
			cmd.Env = []string{sidTestEnv + "=1"}
			return cmd.Run()
		}, func(event *model.Event, rule *rules.Rule) {
			assertTriggeredRule(t, rule, "test_sid_inherited")
			assert.NotEqual(t, event.ProcessContext.Pid, event.ProcessContext.SID, "true should not be the session leader")
			assert.NotZero(t, event.ProcessContext.SID, "SID should not be zero")
			foundLeader := false
			for a := event.ProcessContext.Ancestor; a != nil; a = a.Ancestor {
				if a.Pid == event.ProcessContext.SID {
					foundLeader = true
					break
				}
			}
			assert.True(t, foundLeader, "SID should match an ancestor's PID (the session leader)")
		}, "test_sid_inherited")
	})
}

// TestProcessEnrichLongArgsOnMatch verifies that when an exec event with
// truncated argv/envp matches a rule, EnrichRuleEvent backfills the full
// command line and environment from /proc/<pid> before serialization.
func TestProcessEnrichLongArgsOnMatch(t *testing.T) {
	SkipIfNotAvailable(t)

	if ebpfLessEnabled {
		t.Skip("enrichment on rule match is only implemented for the eBPF probe")
	}

	bashExec, err := whichNonFatal("bash")
	if err != nil {
		t.Skipf("skipping: bash not available on this system (%v); enrichment requires an argv-preserving shell", err)
	}

	const argMarker = "DD_CWS_ENRICH_TEST_MARKER_v1"
	const envMarker = "DD_CWS_ENRICH_ENV_MARKER_v1"

	const oversizeArgLen = sharedconsts.MaxArgEnvSize * 3
	const overflowArgCount = sharedconsts.MaxArgsEnvsSize * 2

	longArg := strings.Repeat("A", oversizeArgLen)

	ruleDefs := []*rules.RuleDefinition{
		{
			ID:         "test_rule_enrich_args",
			Expression: fmt.Sprintf(`exec.file.name == "bash" && exec.argv in ["%s"]`, argMarker),
		},
	}

	test, err := newTestModule(t, nil, ruleDefs)
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	// make sure bash stays the live for /proc to be readable.
	const shScript = "sleep 30; :"

	runCase := func(name string, extraArgs []string, validate func(event *model.Event)) {
		t.Run(name, func(t *testing.T) {
			args := append([]string{"-c", shScript, argMarker}, extraArgs...)

			envp := []string{
				"PATH=" + os.Getenv("PATH"),
				envMarker + "=1",
			}
			for i := 0; i < sharedconsts.MaxArgsEnvsSize*2; i++ {
				envp = append(envp, fmt.Sprintf("DD_CWS_FILLER_%04d=%s", i, utils.RandString(64)))
			}

			var cmd *exec.Cmd
			err := test.GetEventSent(t, func() error {
				cmd = exec.Command(bashExec, args...)
				cmd.Env = envp
				if err := cmd.Start(); err != nil {
					return err
				}
				return nil
			}, func(rule *rules.Rule, event *model.Event) bool {
				assertTriggeredRule(t, rule, "test_rule_enrich_args")
				validate(event)
				return true
			}, getEventTimeout, "test_rule_enrich_args")
			if err != nil {
				t.Error(err)
			}

			if cmd != nil && cmd.Process != nil {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			}
		})
	}

	// single arg longer than MaxArgEnvSize: kernel would only ship the
	// first MaxArgEnvSize-4 chars + "..."; /proc has the full string.
	runCase("single-oversize-arg", []string{longArg}, func(event *model.Event) {
		argv, err := event.GetFieldValue("exec.argv")
		require.NoError(t, err)
		argvSlice, ok := argv.([]string)
		require.True(t, ok, "exec.argv should be []string, got %T", argv)

		require.GreaterOrEqual(t, len(argvSlice), 4, "argv too short: %v", argvSlice)
		assert.Equal(t, "-c", argvSlice[0])
		assert.Equal(t, shScript, argvSlice[1])
		assert.Equal(t, argMarker, argvSlice[2])
		assert.Equal(t, longArg, argvSlice[3], "long arg must be re-resolved from /proc in full (got len=%d, want=%d)", len(argvSlice[3]), oversizeArgLen)

		assert.False(t, event.Exec.ArgsTruncated)
	})

	// many args above MaxArgsEnvsSize: kernel stops after the cap; /proc
	// still has them all.
	runCase("many-args", func() []string {
		extras := make([]string, overflowArgCount)
		for i := range extras {
			extras[i] = fmt.Sprintf("filler-arg-%05d", i)
		}
		return extras
	}(), func(event *model.Event) {
		argv, err := event.GetFieldValue("exec.argv")
		require.NoError(t, err)
		argvSlice, ok := argv.([]string)
		require.True(t, ok, "exec.argv should be []string, got %T", argv)

		expectedLen := 3 + overflowArgCount
		assert.Equal(t, expectedLen, len(argvSlice))

		if len(argvSlice) == expectedLen {
			assert.Equal(t, fmt.Sprintf("filler-arg-%05d", overflowArgCount-1), argvSlice[expectedLen-1])
		}

		assert.False(t, event.Exec.ArgsTruncated)

		envp, err := event.GetFieldValue("exec.envp")
		require.NoError(t, err)
		envpSlice, ok := envp.([]string)
		require.True(t, ok, "exec.envp should be []string, got %T", envp)
		assert.Greater(t, len(envpSlice), sharedconsts.MaxArgsEnvsSize, "envp should exceed the kernel cap after enrichment (got %d)", len(envpSlice))

		foundMarker := slices.ContainsFunc(envpSlice, func(e string) bool {
			return strings.HasPrefix(e, envMarker+"=")
		})
		assert.True(t, foundMarker, "envMarker should be present in enriched envp")

		assert.False(t, event.Exec.EnvsTruncated)
	})
}

// TestProcessEnrichLongArgsOnKillRule verifies that argv enrichment runs
// before HandleActions, so that a rule whose kill action SIGKILLs the
// matched process still ships the full untruncated argv. With the previous
// ordering (HandleActions before EnrichRuleEvent) the matched PID's /proc
// entry was already gone by enrichment time and the alert kept the
// kernel-truncated argv.
func TestProcessEnrichLongArgsOnKillRule(t *testing.T) {
	SkipIfNotAvailable(t)

	if ebpfLessEnabled {
		t.Skip("enrichment on rule match is only implemented for the eBPF probe")
	}

	checkKernelCompatibility(t, "agent is running in container mode", func(_ *kernel.Version) bool {
		return env.IsContainerized()
	})

	bashExec, err := whichNonFatal("bash")
	if err != nil {
		t.Skipf("skipping: bash not available on this system (%v); enrichment requires an argv-preserving shell", err)
	}

	const argMarker = "DD_CWS_ENRICH_KILL_MARKER_v1"
	const oversizeArgLen = sharedconsts.MaxArgEnvSize * 3
	longArg := strings.Repeat("A", oversizeArgLen)

	ruleDefs := []*rules.RuleDefinition{{
		ID:         "test_rule_enrich_kill",
		Expression: fmt.Sprintf(`exec.file.name == "bash" && exec.argv in ["%s"]`, argMarker),
		Actions: []*rules.ActionDefinition{{
			Kill: &rules.KillDefinition{
				Signal: "SIGKILL",
			},
		}},
	}}

	test, err := newTestModule(t, nil, ruleDefs)
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	// long sleep so the process is alive long enough for the agent to
	// match, enrich and kill. If enrichment ran after HandleActions the
	// SIGKILL would race ahead and /proc/<pid> would be gone.
	const shScript = "sleep 30; :"
	var cmd *exec.Cmd

	err = test.GetEventSent(t, func() error {
		cmd = exec.Command(bashExec, "-c", shScript, argMarker, longArg)
		return cmd.Start()
	}, func(rule *rules.Rule, event *model.Event) bool {
		assertTriggeredRule(t, rule, "test_rule_enrich_kill")

		argv, err := event.GetFieldValue("exec.argv")
		require.NoError(t, err)
		argvSlice, ok := argv.([]string)
		require.True(t, ok, "exec.argv should be []string, got %T", argv)

		require.GreaterOrEqual(t, len(argvSlice), 4, "argv too short: %v", argvSlice)
		assert.Equal(t, "-c", argvSlice[0])
		assert.Equal(t, shScript, argvSlice[1])
		assert.Equal(t, argMarker, argvSlice[2])
		assert.Equal(t, longArg, argvSlice[3], "long arg must be re-resolved from /proc before kill (got len=%d, want=%d)", len(argvSlice[3]), oversizeArgLen)

		assert.False(t, event.Exec.ArgsTruncated)
		return true
	}, getEventTimeout, "test_rule_enrich_kill")
	if err != nil {
		t.Error(err)
	}

	// agent's SIGKILL should already have reaped the process; Wait
	// returns the exit status (or error if already gone) - either is
	// fine, we just need to avoid leaving a zombie.
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Wait()
	}
}
