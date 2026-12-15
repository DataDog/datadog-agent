// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux

package procutil

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestScrubArgs(t *testing.T) {
	scrubber := NewDefaultDataScrubber()
	scrubber.AddCustomSensitiveWords([]string{"consul_token", "config", "authorization"})
	for _, tt := range []struct {
		cmdline, want []string
	}{
		{[]string{"agent", "--password=my pass phrase", "--next"}, []string{"agent", "--password=********", "--next"}},
		{[]string{"agent", "--password", "secret pass phrase", "--next"}, []string{"agent", "--password", "********", "--next"}},
		{[]string{"agent", "--password my pass phrase", "--next"}, []string{"agent", "--password ********", "--next"}},
		{[]string{"agent", "--password", "--api_key", "1234"}, []string{"agent", "--password", "********", "********"}},
		{[]string{"agent", "--api_key", "my_api_key_prod", "--port", "8080"}, []string{"agent", "--api_key", "********", "--port", "8080"}},
		{[]string{"agent", "--password", " ", "\t", "input.txt"}, []string{"agent", "--password", "********", "\t", "input.txt"}},
		{[]string{"agent", "--password ", "1234"}, []string{"agent", "--password ", "********"}},
		{[]string{"agent", "--password=", "--verbose"}, []string{"agent", "--password=********", "--verbose"}},
		{[]string{"agent", "password:", "--verbose"}, []string{"agent", "password:********", "--verbose"}},
		{[]string{"fitz", "-consul_token\t1234"}, []string{"fitz", "-consul_token\t********"}},
		{[]string{"app", " --password", "hunter2"}, []string{"app", " --password", "********"}},
		{[]string{"app", "--verbose --password", "hunter2"}, []string{"app", "--verbose --password", "********"}},
		{[]string{"prog", "-o", "x --password", "hunter2"}, []string{"prog", "-o", "x --password", "********"}},
		{[]string{"curl", "-H", "Authorization:Bearer TOKEN", "https://example.com"}, []string{"curl", "-H", "Authorization:********", "https://example.com"}},
		{[]string{"java", "-Dx.password=\"my", "pass\"", "-jar", "app.jar"}, []string{"java", "-Dx.password=********", "********", "-jar", "app.jar"}},
		{[]string{"app", "--password", "'correct", "horse", "battery'", "--next"}, []string{"app", "--password", "********", "********", "********", "--next"}},
		{[]string{"app", "--password", "'a", "password'", "--next"}, []string{"app", "--password", "********", "********", "--next"}},
		{[]string{"app", "--password", " \"my", "pass\""}, []string{"app", "--password", "********", "********"}},
		{[]string{"app", "--password='a b'", "--port", "8080"}, []string{"app", "--password=********", "--port", "8080"}},
		{[]string{"java", "-Dapp.password='x9", "-jar", "app.jar"}, []string{"java", "-Dapp.password=********", "-jar", "app.jar"}},
		{[]string{"sh", "-c", "mysql -u root --password secret"}, []string{"sh", "-c", "mysql -u root --password ********"}},
		{[]string{"sh", "-c", "/usr/bin/mysql --password=secret && echo done"}, []string{"sh", "-c", "/usr/bin/mysql --password=******** && echo done"}},
		{[]string{"sh", "-c", "PGPASSWORD=hunter2 pg_dump -h db prod"}, []string{"sh", "-c", "PGPASSWORD=******** pg_dump -h db prod"}},
		{[]string{"bash", "-ec", "PGPASSWORD=hunter2 pg_dump -h db prod"}, []string{"bash", "-ec", "PGPASSWORD=******** pg_dump -h db prod"}},
		{[]string{"wget", "-c", "--password=correct horse", "https://example.com/f"}, []string{"wget", "-c", "--password=********", "https://example.com/f"}},
		{[]string{"app", "-c", "--password ", "hunter2"}, []string{"app", "-c", "--password ", "********"}},
		{[]string{"pg_dump", "host=db user=app password=hunter2 dbname=prod"}, []string{"pg_dump", "host=db user=app password=******** dbname=prod"}},
		{[]string{"passwd", "alice"}, []string{"passwd", "alice"}},
		{[]string{"secret-agent", "password", "hunter2"}, []string{"secret-agent", "password", "********"}},
		{[]string{"1-password", "--config=12345"}, []string{"1-password", "--config=********"}},
		{[]string{"generate-password", "-password", "12345"}, []string{"generate-password", "-password", "********"}},
		{[]string{"node --password hunter2", "app.js"}, []string{"node --password ********", "app.js"}},
		{[]string{"node --password", "hunter2"}, []string{"node --password", "********"}},
		{[]string{"agent", "--password", "", "1234"}, []string{"agent", "--password", "********", "********"}},
		{[]string{"app", "\t--password", "hunter2"}, []string{"app", "\t--password", "********"}},
		{[]string{"app", "x\t--password", "hunter2"}, []string{"app", "x\t--password", "********"}},
		{[]string{"agent", "--password \t", "1234"}, []string{"agent", "--password \t", "********"}},
		{[]string{"app", " --password='my", "pass'"}, []string{"app", " --password=********", "********"}},
		{[]string{"app", "--password", "\t'my", "pass'"}, []string{"app", "--password", "********", "********"}},
		{[]string{"app", "--password='a b'", "--name", "it's"}, []string{"app", "--password=********", "--name", "it's"}},
		{[]string{"app", "--password", "'my", "pass'x", "--next"}, []string{"app", "--password", "********", "********", "--next"}},
		{[]string{"app", "--api_key", "--password='my", "pass'"}, []string{"app", "--api_key", "********", "********"}},
		{[]string{"app", "--api_key", "'--password=x", "y'"}, []string{"app", "--api_key", "********", "********"}},
		{[]string{"app", "'--password=x", "y'"}, []string{"app", "'--password=********", "y'"}},
		{[]string{"app", "'--password=x", "'--api_key", "KEY"}, []string{"app", "'--password=********", "'--api_key", "********"}},
		{[]string{"app", "--api_key", "'--password", "KEY"}, []string{"app", "--api_key", "********", "********"}},
		{[]string{"app", "--secret", "'--password=x", "'--api_key", "KEY"}, []string{"app", "--secret", "********", "********", "********"}},
		{[]string{"app", "--secret \"--api_key", "KEY"}, []string{"app", "--secret ********", "********"}},
		{[]string{"app", "--secret '--api_key", "KEY"}, []string{"app", "--secret ********", "********"}},
		{[]string{"app", "--secret", "'\"--api_key", "KEY"}, []string{"app", "--secret", "********", "********"}},
		{[]string{"app", "--api_key", "\"--password", "KEY"}, []string{"app", "--api_key", "********", "********"}},
		{[]string{"app", "-c", "'--password=my pass'"}, []string{"app", "-c", "'--password=********"}},
		{[]string{"app", "-c", "\"--password\" 'a", "b'"}, []string{"app", "-c", "\"--password\" ********", "********"}},
		{[]string{"app", "--secret", "\"'--api_key", "KEY"}, []string{"app", "--secret", "********", "********"}},
		{[]string{"sh", "-AZazc", "PGPASSWORD=hunter2 pg_dump"}, []string{"sh", "-AZazc", "PGPASSWORD=******** pg_dump"}},
		{[]string{"mysql", "-u", "root", "--password"}, []string{"mysql", "-u", "root", "--password"}},
		{[]string{"app", "--secret", "--password=x --api_key", "KEY"}, []string{"app", "--secret", "********", "********"}},
		{[]string{"app", "--file", "/run/secrets/db_password", "--verbose"}, []string{"app", "--file", "/run/secrets/db_password", "--verbose"}},
		{[]string{"sh", "-c", "aws-secretsmanager-cli get prod-db"}, []string{"sh", "-c", "aws-secretsmanager-cli ******** prod-db"}},
		{[]string{"app", "--password", "'a", "--api_key=\"c", "b'", "d\""}, []string{"app", "--password", "********", "********", "********", "d\""}},
		{[]string{"app", "--name", "'a", "'--password=x", "--port", "80", "it's"}, []string{"app", "--name", "'a", "'--password=********", "--port", "80", "it's"}},
		{[]string{"app", "--password", "\n'my", "pass'"}, []string{"app", "--password", "********", "********"}},
		{[]string{"app", "--password", "\r'my", "pass'"}, []string{"app", "--password", "********", "********"}},
		{[]string{"app", "--secret", "\"secret: my", "pass phrase\""}, []string{"app", "--secret", "********", "********"}},
		{[]string{"app", "--password", "'a", "y -secret", "\"q", "z\"", "b'", "tail\""}, []string{"app", "--password", "********", "********", "********", "********", "********", "tail\""}},
		{[]string{"app", "--password", "'a", "y -secret", "--password=\"q", "z\"", "b'", "tail\""}, []string{"app", "--password", "********", "********", "********", "********", "********", "tail\""}},
		{[]string{"echo", "secret pass phrase"}, []string{"echo", "secret ********"}},
		{[]string{"app", "--check", "secret pass phrase"}, []string{"app", "--check", "secret ********"}},
		{[]string{"gzip", "-9c", "password my secret"}, []string{"gzip", "-9c", "password ********"}},
		{[]string{"app", "-e", "password my secret"}, []string{"app", "-e", "password ********"}},
		{[]string{"tar", "-C", "password my secret"}, []string{"tar", "-C", "password ********"}},
		{[]string{"ssh", "db", "PGPASSWORD=hunter2 pg_dump -h db prod"}, []string{"ssh", "db", "PGPASSWORD=********"}},
		{[]string{"sh", "-ce", "PGPASSWORD=hunter2 pg_dump -h db prod"}, []string{"sh", "-ce", "PGPASSWORD=******** pg_dump -h db prod"}},
		{[]string{"bash", "-Ec", "PGPASSWORD=hunter2 pg_dump -h db prod"}, []string{"bash", "-Ec", "PGPASSWORD=******** pg_dump -h db prod"}},
		{[]string{"app", "-source", "PGPASSWORD=hunter2 pg_dump"}, []string{"app", "-source", "PGPASSWORD=******** pg_dump"}},
		{[]string{"sh", "-c", "PGPASSWORD=hunter2 pg_dump"}, []string{"sh", "-c", "PGPASSWORD=******** pg_dump"}},
		{[]string{"sh", "-c", "set -e\nPGPASSWORD=hunter2 pg_dump", "sh"}, []string{"sh", "-c", "set -e\nPGPASSWORD=******** pg_dump", "sh"}},
		{[]string{"sh", "-c", "set -e\r\nPGPASSWORD=hunter2 pg_dump"}, []string{"sh", "-c", "set -e\r\nPGPASSWORD=******** pg_dump"}},
		{[]string{"sh", "-c", "echo hi\tPGPASSWORD=hunter2 pg_dump"}, []string{"sh", "-c", "echo hi\tPGPASSWORD=******** pg_dump"}},
		{[]string{"sh", "-c", "mysql\n--password \"my pass\" -e x"}, []string{"sh", "-c", "mysql\n--password ******** -e x"}},
		{[]string{"sh", "-c", "set -e\rPGPASSWORD=hunter2 pg_dump"}, []string{"sh", "-c", "set -e\rPGPASSWORD=******** pg_dump"}},
		{[]string{"sh", "-c", "PGPASSWORD=hunter2\npg_dump"}, []string{"sh", "-c", "PGPASSWORD=********\npg_dump"}},
		{[]string{"sh", "-c", "mysql --password=a && mysql --password=b"}, []string{"sh", "-c", "mysql --password=******** && mysql --password=********"}},
		{[]string{"sh", "-c", "cd /srv/caf\xe9 && mysql --password=hunter2"}, []string{"sh", "-c", "cd /srv/caf\xe9 && mysql --password=********"}},
		{[]string{"app", "--data", "\xff password=hunter2 --verbose"}, []string{"app", "--data", "\xff password=******** --verbose"}},
		{[]string{"app", "--password\nhunter2"}, []string{"app", "--password\n********"}},
		{[]string{"app", "\n--password", "hunter2"}, []string{"app", "\n--password", "********"}},
		{[]string{"app", "--password\rhunter2"}, []string{"app", "--password\r********"}},
		{[]string{"app", "x\r--password", "hunter2"}, []string{"app", "x\r--password", "********"}},
		{[]string{"agent", "--password \t\r\n ", "1234"}, []string{"agent", "--password \t\r\n ", "********"}},
		{[]string{"agent", "--password", "\r\n", "input.txt"}, []string{"agent", "--password", "********", "input.txt"}},
		{[]string{"agent", "--password \v", "input.txt"}, []string{"agent", "--password ********", "input.txt"}},
		{[]string{"agent", "--password", "\v", "input.txt"}, []string{"agent", "--password", "********", "input.txt"}},
		{[]string{"sh", "-c", "PGPASSWORD=hunter2\fpg_dump"}, []string{"sh", "-c", "PGPASSWORD=********"}},
		{[]string{"app", "=x password=y", "next"}, []string{"app", "=x password=********", "next"}},
		{[]string{"app", "--api_key", "'q", "--password", " ", "'", "word", "x'"}, []string{"app", "--api_key", "********", "********", "********", "********", "********", "********"}},
		{[]string{"app", "\r--password", "hunter2"}, []string{"app", "\r--password", "********"}},
		{[]string{"app", "--data", "user=x\npassword=y"}, []string{"app", "--data", "user=x\npassword=********"}},
		{[]string{"app", "-c", "password", "hunter2"}, []string{"app", "-c", "password", "********"}},
		{[]string{"app", "-c", "password ", "hunter2"}, []string{"app", "-c", "password ", "********"}},
		{[]string{"app", "-c", " --password my pass"}, []string{"app", "-c", " --password ********"}},
		{[]string{"app", "-c", "x --password", "hunter2"}, []string{"app", "-c", "x --password", "********"}},
		{[]string{"sh", "-c", "mysql -u root --password secret", "sh"}, []string{"sh", "-c", "mysql -u root --password ********", "sh"}},
		{[]string{"app", "-v -q --password", "hunter2"}, []string{"app", "-v -q --password", "********"}},
		{[]string{"app", "x --password secret", "next"}, []string{"app", "x --password ********", "next"}},
		{[]string{"app", "x password=foo secret", "next"}, []string{"app", "x password=******** secret", "********"}},
		{[]string{"app", "x password:hunter2", "next"}, []string{"app", "x password:********", "next"}},
		{[]string{"agent", "--password=my secret", "--next"}, []string{"agent", "--password=********", "********"}},
		{[]string{"app", "--password=x --api_key", "KEY"}, []string{"app", "--password=********", "********"}},
		{[]string{"app", "--password=x -api_key", "KEY"}, []string{"app", "--password=********", "********"}},
		{[]string{"app", "--password foo --api_key", "KEY"}, []string{"app", "--password ********", "********"}},
		{[]string{"app", "--password", "foo --api_key", "KEY"}, []string{"app", "--password", "********", "********"}},
		{[]string{"prog", "--api_key", " --password", "hunter2"}, []string{"prog", "--api_key", "********", "********"}},
		{[]string{"agent", "--password", "-api_key", "1234"}, []string{"agent", "--password", "********", "********"}},
		{[]string{"app", "--secret", "password", "input.txt"}, []string{"app", "--secret", "********", "********"}},
		{[]string{"app", "x password supersecret apikey", "KEY"}, []string{"app", "x password ******** apikey", "********"}},
		{[]string{"app", "x password supersecret apikey ", "KEY"}, []string{"app", "x password ******** apikey ********", "********"}},
		{[]string{"app", "x --password 'secret b'apikey", "KEY"}, []string{"app", "x --password ********apikey", "********"}},
		{[]string{"app", "x --password 'secret 'apikey", "KEY"}, []string{"app", "x --password ********apikey", "********"}},
		{[]string{"sh", "-c", "password supersecret apikey", "KEY"}, []string{"sh", "-c", "password ******** apikey", "********"}},
		{[]string{"node password supersecret apikey", "KEY"}, []string{"node password ******** apikey", "********"}},
		{[]string{"app", "-secret", "password='V x", "'W"}, []string{"app", "-secret", "********", "********"}},
		{[]string{"psql", "host=db user=app password=hunter2", "-l"}, []string{"psql", "host=db user=app password=********", "-l"}},
		{[]string{"git", "commit", "-m", "fix the build", "--amend"}, []string{"git", "commit", "-m", "fix the build", "--amend"}},
		{[]string{"app", "x --password --api_key", "KEY"}, []string{"app", "x --password ********", "********"}},
		{[]string{"app", "--secret", "x --password --api_key", "KEY"}, []string{"app", "--secret", "********", "********"}},
		{[]string{"app", "-no_cache", "password my secret"}, []string{"app", "-no_cache", "password ********"}},
		{[]string{" password supersecret apikey", "KEY"}, []string{" password ******** apikey", "********"}},
		{[]string{"app", "x password='a apikey'", "input.txt"}, []string{"app", "x password=********", "input.txt"}},
		{[]string{"app", "x --password=y", "next"}, []string{"app", "x --password=********", "next"}},
		{[]string{"app", "--password=''", "--name", "it's"}, []string{"app", "--password=********", "--name", "it's"}},
		{[]string{"kubelet", "--manifest-url-header=Authorization:Bearer TOKEN"}, []string{"kubelet", "--manifest-url-header=********"}},
		{[]string{"app", "--password=secret", "--ſecret=hunter2"}, []string{"app", "--password=********", "--ſecret=********"}},
		{[]string{"app", "-secret", "password='V x", "' tail"}, []string{"app", "-secret", "********", "********"}},
		{[]string{"app", "--api_key", "--password='my", "pass' tail"}, []string{"app", "--api_key", "********", "********"}},
		{[]string{"app", "x apikey ", "my key"}, []string{"app", "x apikey ********", "********"}},
		{[]string{"sh", "-c", "password supersecret apikey", "my key"}, []string{"sh", "-c", "password ******** apikey", "********"}},
		{[]string{"app", "--password='a apikey'", "next"}, []string{"app", "--password=********", "next"}},
		{[]string{"app", "x apikey", "my key"}, []string{"app", "x apikey", "********"}},
		{[]string{"app", "--password='my", "pass'x"}, []string{"app", "--password=********", "********"}},
		{[]string{"app", "x --api_key --password="}, []string{"app", "x --api_key ********"}},
		{[]string{"sh", "-c", "password\thunter2 x"}, []string{"sh", "-c", "password\t******** ********"}},
		{[]string{"app", "x --password= y"}, []string{"app", "x --password=******** y"}},
		{[]string{"app", "--password", "\t\"my", "pass\""}, []string{"app", "--password", "********", "********"}},
		{[]string{"app", "--secret \"--api_key", "my key"}, []string{"app", "--secret ********", "********"}},
		{[]string{"prog", "--api_key", " --password", "my pass"}, []string{"prog", "--api_key", "********", "********"}},
		{[]string{"app", "x --api_key 'a --password 'b' c'"}, []string{"app", "x --api_key ********"}},
		{[]string{"app", "x --credentials 'a b --ſecret=x'"}, []string{"app", "x --credentials ********"}},
		{[]string{"secret-agent", "--ſecret", "x apikey", "my key"}, []string{"secret-agent", "--ſecret", "******** apikey", "********"}},
		{[]string{"-tcsh", "password secret pass"}, []string{"-tcsh", "password ********"}},
	} {
		changed := !slices.Equal(tt.cmdline, tt.want)
		got, gotChanged := scrubber.scrubArgs(tt.cmdline)
		assert.Equal(t, tt.want, got, "scrubArgs(%q)", tt.cmdline)
		assert.Equal(t, changed, gotChanged, "scrubArgs(%q) changed", tt.cmdline)
	}
}

// TestScrubArgsReportsStars checks that a value that already reads ********
// counts as found, so that ScrubProcessCommand caches the scrubbed command
// line and keeps it when the process later writes over its arguments.
func TestScrubArgsReportsStars(t *testing.T) {
	scrubber := NewDefaultDataScrubber()
	cmdline := []string{"app", "--password", "********"}
	got, changed := scrubber.scrubArgs(cmdline)
	assert.Equal(t, cmdline, got)
	assert.True(t, changed)

	p := &Process{Pid: 1, Cmdline: cmdline, Stats: &Stats{CreateTime: 1}}
	assert.Equal(t, cmdline, scrubber.ScrubProcessCommand(p))
	p.Cmdline = []string{"app", "--password", "hunter2"}
	assert.Equal(t, cmdline, scrubber.ScrubProcessCommand(p))
}

// TestScrubArgsKeepsScrubCommand checks that scrubArgs hides each marker that
// ScrubCommand hides in the same command line.
func TestScrubArgsKeepsScrubCommand(t *testing.T) {
	scrubber := NewDefaultDataScrubber()
	words := []string{"--password", "password=", "password", "--api_key", "apikey", "-secret", "--\u017fecret", "--credentials", "-c", "sh", "x", "'", "\"", "=", ":", " ", "\t", "\n"}
	r := rand.New(rand.NewPCG(1, 2))
	for n := 0; n < 5000; n++ {
		cmdline := make([]string, 1+r.IntN(5))
		var markers []string
		for i := range cmdline {
			var b strings.Builder
			for range 1 + r.IntN(5) {
				if r.IntN(3) == 0 {
					m := fmt.Sprintf("M%dZ", len(markers))
					markers = append(markers, m)
					b.WriteString(m)
				} else {
					b.WriteString(words[r.IntN(len(words))])
				}
				if r.IntN(2) == 0 {
					b.WriteByte(' ')
				}
			}
			cmdline[i] = b.String()
		}
		want, wantChanged := scrubber.ScrubCommand(cmdline)
		got, gotChanged := scrubber.scrubArgs(cmdline)
		if wantChanged && !gotChanged {
			t.Fatalf("scrubArgs(%q) reports no change, which ScrubCommand reports", cmdline)
		}
		joinedWant, joinedGot := strings.Join(want, " "), strings.Join(got, " ")
		shown := 0
		for _, m := range markers {
			if !strings.Contains(joinedGot, m) {
				continue
			}
			if !strings.Contains(joinedWant, m) {
				t.Fatalf("scrubArgs(%q) = %q shows %s, which ScrubCommand hides in %q", cmdline, got, m, want)
			}
			shown += len(m)
		}
		// Only markers hold M, Z and digits, so any more of them in the
		// output belong to a marker shown in part.
		kept := strings.Map(func(r rune) rune {
			if r == 'M' || r == 'Z' || '0' <= r && r <= '9' {
				return r
			}
			return -1
		}, joinedGot)
		if len(kept) != shown {
			t.Fatalf("scrubArgs(%q) = %q shows part of a marker", cmdline, got)
		}
	}
}
