// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package procutil

import (
	"flag"
	"fmt"
	"math/rand/v2"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func setupDataScrubber(t *testing.T) *DataScrubber {
	customSensitiveWords := []string{
		"consul_token",
		"dd_password",
		"blocked_from_yaml",
		"config",
		"pid",
	}

	scrubber := NewDefaultDataScrubber()
	scrubber.AddCustomSensitiveWords(customSensitiveWords)

	assert.Equal(t, true, scrubber.Enabled)
	assert.Equal(t, len(defaultSensitiveWords)+len(customSensitiveWords), len(scrubber.SensitivePatterns))

	return scrubber
}

func setupDataScrubberWildCard(t *testing.T) *DataScrubber {
	wildcards := []string{
		"*befpass",
		"afterpass*",
		"*both*",
		"mi*le",
		"*pass*d*",
		"*path*",
	}

	scrubber := NewDefaultDataScrubber()
	scrubber.AddCustomSensitiveWords(wildcards)

	assert.Equal(t, true, scrubber.Enabled)
	assert.Equal(t, len(defaultSensitiveWords)+len(wildcards), len(scrubber.SensitivePatterns))

	return scrubber
}

type testCase struct {
	cmdline       []string
	parsedCmdline []string
}

type testProcess struct {
	Process
	parsedCmdline []string
}

func setupSensitiveCmdlines() []testCase {
	return []testCase{
		{[]string{"process --password=\"Data Source another_password=12345\""}, []string{"process", "--password=********"}},
		{[]string{"process --password=\"Data Source\""}, []string{"process", "--password=********"}},
		{[]string{"process --password:'Data Source another_pass=12345'"}, []string{"process", "--password:********"}},
		{[]string{"agent", "password", "-token", "1234"}, []string{"agent", "password", "********", "1234"}},
		{[]string{"agent", "-password", "1234"}, []string{"agent", "-password", "********"}},
		{[]string{"agent --password > /password/secret; agent --password echo >> /etc"}, []string{"agent", "--password", "********", "/password/secret;", "agent", "--password", "********", ">>", "/etc"}},
		{[]string{"agent --password > /password/secret; ls"}, []string{"agent", "--password", "********", "/password/secret;", "ls"}},
		{[]string{"agent", "-password=========123"}, []string{"agent", "-password=********"}},
		{[]string{"agent", "-password:123"}, []string{"agent", "-password:********"}},
		{[]string{"agent", "password/test:123"}, []string{"agent", "password/test:********"}},
		{[]string{"agent", "-password////:123"}, []string{"agent", "-password////:********"}},
		{[]string{"agent", "-password", "-password"}, []string{"agent", "-password", "********"}},
		{[]string{"agent", "--password", "1234"}, []string{"agent", "--password", "********"}},
		{[]string{"agent", "-password=1234"}, []string{"agent", "-password=********"}},
		{[]string{"agent", "--password=1234"}, []string{"agent", "--password=********"}},
		{[]string{"fitz", "-consul_token=1234567890"}, []string{"fitz", "-consul_token=********"}},
		{[]string{"fitz", "--consul_token=1234567890"}, []string{"fitz", "--consul_token=********"}},
		{[]string{"fitz", "-consul_token", "1234567890"}, []string{"fitz", "-consul_token", "********"}},
		{[]string{"fitz", "--consul_token", "1234567890"}, []string{"fitz", "--consul_token", "********"}},
		{[]string{"fitz", "-dd_password", "1234567890"}, []string{"fitz", "-dd_password", "********"}},
		{[]string{"fitz", "dd_password", "1234567890"}, []string{"fitz", "dd_password", "********"}},
		{[]string{"python ~/test/run.py --password=1234 -password 1234 -open_pword=admin -consul_token 2345 -blocked_from_yaml=1234 &"},
			[]string{"python", "~/test/run.py", "--password=********", "-password", "********", "-open_pword=admin", "-consul_token", "********", "-blocked_from_yaml=********", "&"}},
		{[]string{"agent", "-PASSWORD", "1234"}, []string{"agent", "-PASSWORD", "********"}},
		{[]string{"agent", "--PASSword", "1234"}, []string{"agent", "--PASSword", "********"}},
		{[]string{"agent", "--PaSsWoRd=1234"}, []string{"agent", "--PaSsWoRd=********"}},
		{[]string{"java -password      1234"}, []string{"java", "-password", "", "", "", "", "", "********"}},
		{[]string{"process-agent --config=datadog.yaml --pid=process-agent.pid"}, []string{"process-agent", "--config=********", "--pid=********"}},
		{[]string{"1-password --config=12345"}, []string{"1-password", "--config=********"}},
		{[]string{"java kafka password 1234"}, []string{"java", "kafka", "password", "********"}},
		{[]string{"agent", "password:1234"}, []string{"agent", "password:********"}},
		{[]string{"agent password:1234"}, []string{"agent", "password:********"}},
		{[]string{"p1", "--openpassword=admin"}, []string{"p1", "--openpassword=********"}},
		{[]string{"p1", "-openpassword", "admin"}, []string{"p1", "-openpassword", "********"}},
		{[]string{"java -openpassword 1234"}, []string{"java", "-openpassword", "********"}},
		{[]string{"java -open_password 1234"}, []string{"java", "-open_password", "********"}},
		{[]string{"java -passwordOpen 1234"}, []string{"java", "-passwordOpen", "********"}},
		{[]string{"java -password_open 1234"}, []string{"java", "-password_open", "********"}},
		{[]string{"java -password1 1234"}, []string{"java", "-password1", "********"}},
		{[]string{"java -password_1 1234"}, []string{"java", "-password_1", "********"}},
		{[]string{"java -1password 1234"}, []string{"java", "-1password", "********"}},
		{[]string{"java -1_password 1234"}, []string{"java", "-1_password", "********"}},
		{[]string{"agent", "1_password:1234"}, []string{"agent", "1_password:********"}},
		{[]string{"agent 1_password:1234"}, []string{"agent", "1_password:********"}},
		{[]string{"kubelet", "--manifest-url=https://example.com/pods?sig=1234", "--manifest-url-header=X-Auth-Token:1234"}, []string{"kubelet", "--manifest-url=********", "--manifest-url-header=********"}},
		{[]string{"kubelet", "--manifest-url", "https://user:1234@example.com/pods"}, []string{"kubelet", "--manifest-url", "********"}},
	}
}

func setupInsensitiveCmdlines() []testCase {
	return []testCase{
		{[]string{"agent", "-password/123"}, []string{"agent", "-password/123"}},
		{[]string{"kubelet", "--pod-manifest-path=/etc/kubernetes/manifests"}, []string{"kubelet", "--pod-manifest-path=/etc/kubernetes/manifests"}},
		{[]string{"app", "--web-manifest-url=https://example.com/manifest.json"}, []string{"app", "--web-manifest-url=https://example.com/manifest.json"}},
		{[]string{"cargo", "build", "--manifest-path=/src/Cargo.toml"}, []string{"cargo", "build", "--manifest-path=/src/Cargo.toml"}},
		{[]string{"/usr/local/bin/bash -c cat /etc/vaultd/secrets/haproxy-crt.pem > /etc/vaultd/secrets/haproxy.pem; echo >> /etc/vaultd/secrets/haproxy.pem; cat /etc/vaultd/secrets/haproxy-key.pem >> /etc/vaultd/secrets/haproxy.pem"},
			[]string{"/usr/local/bin/bash -c cat /etc/vaultd/secrets/haproxy-crt.pem > /etc/vaultd/secrets/haproxy.pem; echo >> /etc/vaultd/secrets/haproxy.pem; cat /etc/vaultd/secrets/haproxy-key.pem >> /etc/vaultd/secrets/haproxy.pem"}},
		{[]string{":usr:local:bin:bash -c cat :etc:vaultd:secrets:haproxy-crt.pem > :etc:vaultd:secrets:haproxy.pem; echo >> :etc:vaultd:secrets:haproxy.pem; cat :etc:vaultd:secrets:haproxy-key.pem >> :etc:vaultd:secrets:haproxy.pem"},
			[]string{":usr:local:bin:bash -c cat :etc:vaultd:secrets:haproxy-crt.pem > :etc:vaultd:secrets:haproxy.pem; echo >> :etc:vaultd:secrets:haproxy.pem; cat :etc:vaultd:secrets:haproxy-key.pem >> :etc:vaultd:secrets:haproxy.pem"}},
		{[]string{"spidly", "--debug_port=2043"}, []string{"spidly", "--debug_port=2043"}},
		{[]string{"agent", "start", "-p", "config.cfg"}, []string{"agent", "start", "-p", "config.cfg"}},
		{[]string{"p1", "-user=admin"}, []string{"p1", "-user=admin"}},
		{[]string{"p1", "-user", "admin"}, []string{"p1", "-user", "admin"}},
		{[]string{"java -xMg 1234"}, []string{"java -xMg 1234"}},
		{[]string{"java -open_pword 1234"}, []string{"java -open_pword 1234"}},
		{[]string{"java -pwordOpen 1234"}, []string{"java -pwordOpen 1234"}},
		{[]string{"java -pword_open 1234"}, []string{"java -pword_open 1234"}},
		{[]string{"java -pword1 1234"}, []string{"java -pword1 1234"}},
		{[]string{"java -pword_1 1234"}, []string{"java -pword_1 1234"}},
		{[]string{"java -1pword 1234"}, []string{"java -1pword 1234"}},
		{[]string{"java -1_pword 1234"}, []string{"java -1_pword 1234"}},
		{[]string{"agent", "1_pword:1234"}, []string{"agent", "1_pword:1234"}},
		{[]string{"agent 1_pword:1234"}, []string{"agent 1_pword:1234"}},
	}
}

func setupCmdlinesWithWildCards() []testCase {
	return []testCase{
		{[]string{"spidly", "--befpass=2043", "onebefpass", "1234", "--befpassCustom=1234"},
			[]string{"spidly", "--befpass=********", "onebefpass", "********", "--befpassCustom=1234"}},
		{[]string{"spidly --befpass=2043 onebefpass 1234 --befpassCustom=1234"},
			[]string{"spidly", "--befpass=********", "onebefpass", "********", "--befpassCustom=1234"}},
		{[]string{"spidly   --befpass=2043   onebefpass   1234   --befpassCustom=1234"},
			[]string{"spidly", "", "", "--befpass=********", "", "", "onebefpass", "", "", "********", "", "", "--befpassCustom=1234"}},

		{[]string{"spidly", "--afterpass=2043", "afterpass_1", "1234", "--befafterpass_1=1234"},
			[]string{"spidly", "--afterpass=********", "afterpass_1", "********", "--befafterpass_1=1234"}},
		{[]string{"spidly --afterpass=2043 afterpass_1 1234 --befafterpass_1=1234"},
			[]string{"spidly", "--afterpass=********", "afterpass_1", "********", "--befafterpass_1=1234"}},
		{[]string{"spidly   --afterpass=2043   afterpass_1   1234   --befafterpass_1=1234"},
			[]string{"spidly", "", "", "--afterpass=********", "", "", "afterpass_1", "", "", "********", "", "", "--befafterpass_1=1234"}},

		{[]string{"spidly", "both", "1234", "-dd_both", "1234", "bothafter", "1234", "--dd_bothafter=1234"},
			[]string{"spidly", "both", "********", "-dd_both", "********", "bothafter", "********", "--dd_bothafter=********"}},
		{[]string{"spidly both 1234 -dd_both 1234 bothafter 1234 --dd_bothafter=1234"},
			[]string{"spidly", "both", "********", "-dd_both", "********", "bothafter", "********", "--dd_bothafter=********"}},
		{[]string{"spidly   both   1234   -dd_both   1234   bothafter   1234   --dd_bothafter=1234"},
			[]string{"spidly", "", "", "both", "", "", "********", "", "", "-dd_both", "", "", "********", "", "", "bothafter", "", "", "********", "", "", "--dd_bothafter=********"}},

		{[]string{"spidly", "middle", "1234", "-mile", "1234", "--mill=1234"},
			[]string{"spidly", "middle", "********", "-mile", "********", "--mill=1234"}},
		{[]string{"spidly middle 1234 -mile 1234 --mill=1234"},
			[]string{"spidly", "middle", "********", "-mile", "********", "--mill=1234"}},
		{[]string{"spidly   middle   1234   -mile   1234   --mill=1234"},
			[]string{"spidly", "", "", "middle", "", "", "********", "", "", "-mile", "", "", "********", "", "", "--mill=1234"}},

		{[]string{"spidly", "--passwd=1234", "password", "1234", "-mypassword", "1234", "--passwords=12345,123456", "--mypasswords=1234,123456"},
			[]string{"spidly", "--passwd=********", "password", "********", "-mypassword", "********", "--passwords=********", "--mypasswords=********"}},
		{[]string{"spidly --passwd=1234 password 1234 -mypassword 1234 --passwords=12345,123456 --mypasswords=1234,123456"},
			[]string{"spidly", "--passwd=********", "password", "********", "-mypassword", "********", "--passwords=********", "--mypasswords=********"}},
		{[]string{"spidly   --passwd=1234   password   1234   -mypassword   1234   --passwords=12345,123456   --mypasswords=1234,123456"},
			[]string{"spidly", "", "", "--passwd=********", "", "", "password", "", "", "********", "", "", "-mypassword", "", "", "********",
				"", "", "--passwords=********", "", "", "--mypasswords=********"}},

		{[]string{"run-middle password 12345"}, []string{"run-middle", "password", "********"}},
		{[]string{"generate-password -password 12345"}, []string{"generate-password", "-password", "********"}},
		{[]string{"generate-password --password=12345"}, []string{"generate-password", "--password=********"}},

		{[]string{"java /var/lib/datastax-agent/conf/address.yaml -Dopscenter.ssl.keyStorePassword=opscenter -Dagent-pidfile=/var/run/datastax-agent/datastax-agent.pid --anotherpassword=1234"},
			[]string{"java", "/var/lib/datastax-agent/conf/address.yaml", "-Dopscenter.ssl.keyStorePassword=********", "-Dagent-pidfile=/var/run/datastax-agent/datastax-agent.pid", "--anotherpassword=********"}},

		{[]string{"/usr/bin/java -Des.path.home=/usr/local/elasticsearch-1.7.6 -cp $ES_CLASSPATH:$ES_HOME/lib/*:$ES_HOME/lib/sigar/*:/usr/local/elasticsearch-1.7.6" +
			"/lib/elasticsearch-1.7.6.jar:/usr/local/elasticsearch-1.7.6/lib/*:/usr/local/elasticsearch-1.7.6/lib" +
			"/sigar/* org.elasticsearch.bootstrap.Elasticsearch"},
			[]string{"/usr/bin/java", "-Des.path.home=********", "-cp", "$ES_CLASSPATH:$ES_HOME/lib/*:$ES_HOME/lib/sigar/*:/usr/local/elasticsearch-1.7.6" +
				"/lib/elasticsearch-1.7.6.jar:/usr/local/elasticsearch-1.7.6/lib/*:/usr/local/elasticsearch-1.7.6/lib/sigar/*",
				"org.elasticsearch.bootstrap.Elasticsearch"}},

		{[]string{"process ‑XXpath:/secret/"}, []string{"process", "‑XXpath:********"}},
		{[]string{"process", "‑XXpath:/secret/"}, []string{"process", "‑XXpath:********"}},
	}
}

func setupTestProcesses() (fps []testProcess, sensible int) {
	cases := setupSensitiveCmdlines()
	sensible = len(cases)
	cases = append(cases, setupInsensitiveCmdlines()...)

	fps = make([]testProcess, 0, len(cases))
	for i, c := range cases {
		fps = append(fps, testProcess{
			Process{
				Pid: int32(i),
				Stats: &Stats{
					CreateTime: time.Now().Unix(),
				},
				Cmdline: c.cmdline,
			},
			c.parsedCmdline,
		})
	}

	return fps, sensible
}

func setupTestProcessesForBench() []testProcess {
	cases := setupSensitiveCmdlines()
	cases = append(cases, setupInsensitiveCmdlines()...)

	nbProcesses := 1200
	fps := make([]testProcess, 0, len(cases))
	for i := 0; i < nbProcesses; i++ {
		fps = append(fps, testProcess{
			Process{
				Pid: int32(i),
				Stats: &Stats{
					CreateTime: time.Now().Unix(),
				},
				Cmdline: cases[i%len(cases)].cmdline,
			},
			cases[i%len(cases)].parsedCmdline,
		})
	}

	return fps
}

func TestUncompilableWord(t *testing.T) {
	customSensitiveWords := []string{
		"consul_token",
		"dd_password",
		"(an_error",
		")a*",
		"[forbidden]",
		"]a*",
		"blocked_from_yaml",
		"*bef",
		"**bef",
		"after*",
		"after**",
		"*both*",
		"**both**",
		"mi*le",
		"mi**le",
		"*",
		"**",
		"*pass*d*",
	}

	validCustomSenstiveWords := []string{
		"consul_token",
		"dd_password",
		"blocked_from_yaml",
	}

	validWildCards := []string{
		"*bef",
		"after*",
		"*both*",
		"mi*le",
		"*pass*d*",
	}

	scrubber := NewDefaultDataScrubber()
	scrubber.AddCustomSensitiveWords(customSensitiveWords)

	assert.Equal(t, true, scrubber.Enabled)
	assert.Equal(t, len(defaultSensitiveWords)+len(validCustomSenstiveWords)+len(validWildCards), len(scrubber.SensitivePatterns))

	cases := []struct {
		cmdline       []string
		parsedCmdline []string
	}{
		{[]string{"process --consul_token=1234"}, []string{"process", "--consul_token=********"}},
		{[]string{"process --dd_password=1234"}, []string{"process", "--dd_password=********"}},
		{[]string{"process --blocked_from_yaml=1234"}, []string{"process", "--blocked_from_yaml=********"}},

		{[]string{"process --onebef=1234"}, []string{"process", "--onebef=********"}},
		{[]string{"process --afterone=1234"}, []string{"process", "--afterone=********"}},
		{[]string{"process --oneboth1=1234"}, []string{"process", "--oneboth1=********"}},
		{[]string{"process --middle=1234"}, []string{"process", "--middle=********"}},
		{[]string{"process --twopasswords=1234,5678"}, []string{"process", "--twopasswords=********"}},
	}

	for i := range cases {
		cases[i].cmdline, _ = scrubber.ScrubCommand(cases[i].cmdline)
		assert.Equal(t, cases[i].parsedCmdline, cases[i].cmdline)
	}
}

func TestDisallowListedArgs(t *testing.T) {
	cases := setupSensitiveCmdlines()
	scrubber := setupDataScrubber(t)

	for i := range cases {
		cases[i].cmdline, _ = scrubber.ScrubCommand(cases[i].cmdline)
		assert.Equal(t, cases[i].parsedCmdline, cases[i].cmdline)
	}
}

// TestScrubCommandFlagValue checks that a flag that names a secret, hidden as
// the value of the key before it, still hides its own value.
func TestScrubCommandFlagValue(t *testing.T) {
	scrubber := NewDefaultDataScrubber()
	longFlag := "--" + strings.Repeat("x", maxFlagLen-len("--api_key")) + "api_key"
	for _, tt := range []struct{ cmdline, want []string }{
		{[]string{"mysql --password --api_key KEY"}, []string{"mysql", "--password", "********", "********"}},
		{[]string{"app", "--password", "--secret", "--api_key", "KEY"}, []string{"app", "--password", "********", "********", "********"}},
		{[]string{"app --password --api_key 'a b' next"}, []string{"app", "--password", "********", "********", "next"}},
		{[]string{"app --password --api_key password hunter2"}, []string{"app", "--password", "********", "********", "********"}},
		{[]string{"app", "--password", "--secret", "apikey", "KEY"}, []string{"app", "--password", "********", "********", "********"}},
		{[]string{"agent", "--api_key", "my_api_key_prod", "--port", "8080"}, []string{"agent", "--api_key", "********", "--port", "8080"}},
		{[]string{"mysql --password --api_key \"my key\""}, []string{"mysql", "--password", "********", "********"}},
		{[]string{"mysql --password --api_key  KEY"}, []string{"mysql", "--password", "********", "", "********"}},
		{[]string{"mysql --password --api_key\n    KEY"}, []string{"mysql", "--password", "********\n", "", "", "", "********"}},
		{[]string{"app --password=--api_key input.txt"}, []string{"app", "--password=********", "input.txt"}},
		{[]string{"app --secret --api_key:x next"}, []string{"app", "--secret", "********", "next"}},
		{[]string{"mysql --password \"--api_key\" KEY"}, []string{"mysql", "--password", "********", "********"}},
		{[]string{"\"app.exe\"", "\"--password\"", "\"--api_key\"", "\"KEY\""}, []string{"\"app.exe\"", "\"--password\"", "********", "********"}},
		{[]string{"mysql --password \"-x password\" next"}, []string{"mysql", "--password", "********", "next"}},
		{[]string{"mysql --password --api_key\tabc=def ghi"}, []string{"mysql", "--password", "********\t********", "ghi"}},
		{[]string{"app --password:--api_key input.txt"}, []string{"app", "--password:********", "input.txt"}},
		{[]string{"mysql --password --api_key\tKEY next"}, []string{"mysql", "--password", "********\t********", "next"}},
		{[]string{"mysql --password --api_key KEY\tnext"}, []string{"mysql", "--password", "********", "********\tnext"}},
		{[]string{"mysql --password \"--api_key\":KEY next"}, []string{"mysql", "--password", "********:********", "next"}},
		{[]string{"mysql --password \"--api_key\"=KEY next"}, []string{"mysql", "--password", "********=********", "next"}},
		{[]string{"mysql --password \"--api_key\"\"\" KEY next"}, []string{"mysql", "--password", "********\"\"", "********", "next"}},
		{[]string{"mysql --password '--api_key' KEY"}, []string{"mysql", "--password", "********", "********"}},
		{[]string{"mysql --password '\"--api_key KEY"}, []string{"mysql", "--password", "********", "********"}},
		{[]string{"mysql --password \"--stripetoken\" KEY"}, []string{"mysql", "--password", "********", "********"}},
		{[]string{`app.exe --password \"--api_key\" KEY`}, []string{"app.exe", "--password", "********", "********"}},
		{[]string{"powershell -Command mysql --password `\"--api_key`\" KEY"}, []string{"powershell", "-Command", "mysql", "--password", "********", "********"}},
		{[]string{"app --password " + longFlag + " KEY"}, []string{"app", "--password", "********", "********"}},
	} {
		got, changed := scrubber.ScrubCommand(tt.cmdline)
		assert.Equal(t, tt.want, got, "ScrubCommand(%q)", tt.cmdline)
		assert.True(t, changed, "ScrubCommand(%q) changed", tt.cmdline)
	}
}

// TestScrubCommandReportsStars checks that a value that already reads ********
// counts as found.
func TestScrubCommandReportsStars(t *testing.T) {
	cmdline := []string{"app", "--password", "********"}
	got, changed := NewDefaultDataScrubber().ScrubCommand(cmdline)
	assert.Equal(t, cmdline, got)
	assert.True(t, changed)
}

// TestScrubCommandKeepsLoop checks that ScrubCommand hides each marker that
// scrubCommandLoop hides, and scrubs as it does unless a value it hides is a
// flag that names a secret.
func TestScrubCommandKeepsLoop(t *testing.T) {
	scrubber := NewDefaultDataScrubber()
	// secretFlag reports whether a pattern reads f, v with its quotes trimmed,
	// as a key at the start of " f x", for a v that holds no = or :.
	secretFlag := func(v string) bool {
		f := strings.Trim(v, quotes)
		if !strings.HasPrefix(f, "-") && !strings.HasPrefix(f, "/") || strings.ContainsAny(v, "=:") {
			return false
		}
		for _, p := range scrubber.SensitivePatterns {
			if m := p.Re.FindStringIndex(" " + f + " x"); m != nil && m[0] == 0 {
				return true
			}
		}
		return false
	}
	r := rand.New(rand.NewPCG(1, 2))
	for n := 0; n < 5000; n++ {
		cmdline, markers := randomCmdline(r)
		want, values, wantChanged := scrubCommandLoop(scrubber, cmdline)
		got, gotChanged := scrubber.ScrubCommand(cmdline)
		if gotChanged != wantChanged {
			t.Fatalf("ScrubCommand(%q) changed = %v, want %v", cmdline, gotChanged, wantChanged)
		}
		assertHidesMarkers(t, "ScrubCommand", cmdline, got, want, markers)
		if !slices.ContainsFunc(values, secretFlag) && !slices.Equal(got, want) {
			t.Fatalf("ScrubCommand(%q) = %q, want %q", cmdline, got, want)
		}
	}
}

// scrubCommandLoop scrubs cmdline with one ReplaceAllString call per pattern,
// each reading the line the calls before it left. It returns the values the
// calls replaced too.
func scrubCommandLoop(ds *DataScrubber, cmdline []string) (scrubbed, values []string, changed bool) {
	raw := strings.Join(cmdline, " ")
	lower := strings.ToLower(raw)
	for _, pattern := range ds.SensitivePatterns {
		if !strings.Contains(lower, pattern.FastCheck) {
			continue
		}
		value := pattern.Re.SubexpIndex("value")
		for _, m := range pattern.Re.FindAllStringSubmatch(raw, -1) {
			values = append(values, m[value])
			changed = true
		}
		raw = pattern.Re.ReplaceAllString(raw, "${key}${delimiter}********")
	}
	if !changed {
		return cmdline, nil, false
	}
	return strings.Split(raw, " "), values, true
}

// randomCmdline returns a command line made by r of keys, quotes, delimiters,
// blanks, and markers M0Z, M1Z, and so on, that the patterns read as values.
func randomCmdline(r *rand.Rand) (cmdline, markers []string) {
	words := []string{"--password", "password=", "password", "--api_key", "apikey", "-secret", "--\u017fecret", "--credentials", "--stripetoken", "/p", "-c", "sh", "x", "'", "\"", "\\", "`", "=", ":", " ", "\t", "\n"}
	cmdline = make([]string, 1+r.IntN(5))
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
	return cmdline, markers
}

// assertHidesMarkers checks that got, which name returned for cmdline, shows
// only markers that want shows, and each of them whole.
func assertHidesMarkers(t *testing.T, name string, cmdline, got, want, markers []string) {
	t.Helper()
	joinedWant, joinedGot := strings.Join(want, " "), strings.Join(got, " ")
	shown := 0
	for _, m := range markers {
		if !strings.Contains(joinedGot, m) {
			continue
		}
		if !strings.Contains(joinedWant, m) {
			t.Fatalf("%s(%q) = %q shows %s, which %q hides", name, cmdline, got, m, want)
		}
		shown += len(m)
	}
	// Only markers hold M, Z and digits, so any more of them in the output
	// belong to a marker shown in part.
	kept := strings.Map(func(r rune) rune {
		if r == 'M' || r == 'Z' || '0' <= r && r <= '9' {
			return r
		}
		return -1
	}, joinedGot)
	if len(kept) != shown {
		t.Fatalf("%s(%q) = %q shows part of a marker", name, cmdline, got)
	}
}

func TestDisallowListedArgsWhenDisabled(t *testing.T) {
	cases := []struct {
		cmdline       []string
		parsedCmdline []string
	}{
		{[]string{"agent", "-password", "1234"}, []string{"agent", "-password", "1234"}},
		{[]string{"agent", "--password", "1234"}, []string{"agent", "--password", "1234"}},
		{[]string{"agent", "-password=1234"}, []string{"agent", "-password=1234"}},
		{[]string{"agent", "--password=1234"}, []string{"agent", "--password=1234"}},
		{[]string{"fitz", "-consul_token=1234567890"}, []string{"fitz", "-consul_token=1234567890"}},
		{[]string{"fitz", "--consul_token=1234567890"}, []string{"fitz", "--consul_token=1234567890"}},
		{[]string{"fitz", "-consul_token", "1234567890"}, []string{"fitz", "-consul_token", "1234567890"}},
		{[]string{"fitz", "--consul_token", "1234567890"}, []string{"fitz", "--consul_token", "1234567890"}},
		{[]string{"python ~/test/run.py --password=1234 -password 1234 -open_pword=admin -consul_token 2345 -blocked_from_yaml=1234 &"},
			[]string{"python ~/test/run.py --password=1234 -password 1234 -open_pword=admin -consul_token 2345 -blocked_from_yaml=1234 &"}},
		{[]string{"agent", "-PASSWORD", "1234"}, []string{"agent", "-PASSWORD", "1234"}},
		{[]string{"agent", "--PASSword", "1234"}, []string{"agent", "--PASSword", "1234"}},
		{[]string{"agent", "--PaSsWoRd=1234"}, []string{"agent", "--PaSsWoRd=1234"}},
		{[]string{"java -password      1234"}, []string{"java -password      1234"}},
		{[]string{"agent", "password:1234"}, []string{"agent", "password:1234"}},
		{[]string{"agent password:1234"}, []string{"agent password:1234"}},
	}

	scrubber := setupDataScrubber(t)
	scrubber.Enabled = false

	for i := range cases {
		fp := &Process{Cmdline: cases[i].cmdline}
		cases[i].cmdline = scrubber.ScrubProcessCommand(fp)
		assert.Equal(t, cases[i].parsedCmdline, cases[i].cmdline)
	}
}

func TestScrubberStrippingAllArgument(t *testing.T) {
	cases := []struct {
		cmdline       []string
		parsedCmdline []string
	}{
		{[]string{"agent", "-password", "1234"}, []string{"agent"}},
		{[]string{"agent", "--password", "1234"}, []string{"agent"}},
		{[]string{"agent", "-password=1234"}, []string{"agent"}},
		{[]string{"agent", "--password=1234"}, []string{"agent"}},
		{[]string{"fitz", "-consul_token=1234567890"}, []string{"fitz"}},
		{[]string{"fitz", "--consul_token=1234567890"}, []string{"fitz"}},
		{[]string{"fitz", "-consul_token", "1234567890"}, []string{"fitz"}},
		{[]string{"fitz", "--consul_token", "1234567890"}, []string{"fitz"}},
		{
			[]string{"python ~/test/run.py --password=1234 -password 1234 -open_password=admin -consul_token 2345 -blocked_from_yaml=1234 &"},
			[]string{"python"},
		},
		{[]string{"agent", "-PASSWORD", "1234"}, []string{"agent"}},
		{[]string{"agent", "--PASSword", "1234"}, []string{"agent"}},
		{[]string{"agent", "--PaSsWoRd=1234"}, []string{"agent"}},
		{[]string{"java -password      1234"}, []string{"java"}},
		{[]string{"agent", "password:1234"}, []string{"agent"}},
		{[]string{"agent password:1234"}, []string{"agent"}},
	}

	scrubber := setupDataScrubber(t)
	scrubber.StripAllArguments = true

	for i := range cases {
		fp := &Process{Cmdline: cases[i].cmdline}
		cases[i].cmdline = scrubber.ScrubProcessCommand(fp)
		assert.Equal(t, cases[i].parsedCmdline, cases[i].cmdline)
	}
}

func TestNoDisallowListedArgs(t *testing.T) {
	cases := setupInsensitiveCmdlines()
	scrubber := setupDataScrubber(t)

	for i := range cases {
		cases[i].cmdline, _ = scrubber.ScrubCommand(cases[i].cmdline)
		assert.Equal(t, cases[i].parsedCmdline, cases[i].cmdline)
	}
}

func TestMatchWildCards(t *testing.T) {
	cases := setupCmdlinesWithWildCards()
	scrubber := setupDataScrubberWildCard(t)

	for i := range cases {
		cases[i].cmdline, _ = scrubber.ScrubCommand(cases[i].cmdline)
		assert.Equal(t, cases[i].parsedCmdline, cases[i].cmdline)
	}
}

func TestScrubWithCache(t *testing.T) {
	testProcs, sensible := setupTestProcesses()
	scrubber := setupDataScrubber(t)

	// During the cache lifespan, all the processes scrubbed cmdline must live in the cache
	for i := 0; i < int(scrubber.cacheMaxCycles); i++ {
		for _, p := range testProcs {
			scrubbed := scrubber.ScrubProcessCommand(&p.Process)
			assert.Equal(t, p.parsedCmdline, scrubbed)
		}
		assert.Equal(t, len(testProcs), len(scrubber.seenProcess))
		assert.Equal(t, sensible, len(scrubber.scrubbedCmdlines))
		scrubber.IncrementCacheAge()
	}

	// When we reach the cache ttl, it should be empty
	assert.Equal(t, 0, len(scrubber.seenProcess))
	assert.Equal(t, 0, len(scrubber.scrubbedCmdlines))

	// Scrubbing the same processes should put them again on cache
	for _, p := range testProcs {
		scrubbed := scrubber.ScrubProcessCommand(&p.Process)
		assert.Equal(t, p.parsedCmdline, scrubbed)
	}
	assert.Equal(t, len(testProcs), len(scrubber.seenProcess))
	assert.Equal(t, sensible, len(scrubber.scrubbedCmdlines))
}

// TestScrubProcessCommandRescrub checks that a process whose command line
// changes under the same pid and create time, as after an exec, is scrubbed
// again.
func TestScrubProcessCommandRescrub(t *testing.T) {
	scrubber := NewDefaultDataScrubber()
	p := &Process{Pid: 1, Stats: &Stats{CreateTime: 1}}
	for _, tt := range []struct{ cmdline, want []string }{
		{[]string{"sh", "wrapper.sh"}, []string{"sh", "wrapper.sh"}},
		{[]string{"mysqld", "--user=mysql"}, []string{"mysqld", "--user=mysql"}},
		{[]string{"mysqld", "--password=hunter2"}, []string{"mysqld", "--password=********"}},
		{[]string{"mysqld", "--user=mysql"}, []string{"mysqld", "--user=mysql"}},
		{[]string{"echo", "--pass", "word=hunter2"}, []string{"echo", "--pass", "word=hunter2"}},
		{[]string{"echo", "--password=hunter2"}, []string{"echo", "--password=********"}},
		{longCmdline("--port=1"), longCmdline("--port=1")},
		{longCmdline("--password=hunter2"), longCmdline("--password=********")},
	} {
		p.Cmdline = tt.cmdline
		assert.Equal(t, tt.want, scrubber.ScrubProcessCommand(p), "ScrubProcessCommand(%q)", tt.cmdline)
	}
}

// TestScrubProcessCommandCacheHit checks that a known command line comes
// from the cache: only the cache can hide its secret once the patterns go.
func TestScrubProcessCommandCacheHit(t *testing.T) {
	scrubber := NewDefaultDataScrubber()
	p := &Process{Pid: 1, Stats: &Stats{CreateTime: 1}, Cmdline: []string{"mysqld", "--user=mysql"}}
	assert.Equal(t, []string{"mysqld", "--user=mysql"}, scrubber.ScrubProcessCommand(p))
	p.Cmdline = []string{"mysqld", "--password=hunter2"}
	want := []string{"mysqld", "--password=********"}
	assert.Equal(t, want, scrubber.ScrubProcessCommand(p))
	scrubber.SensitivePatterns = nil
	assert.Equal(t, want, scrubber.ScrubProcessCommand(p))
}

// longCmdline returns a command line of 101 arguments that ends with last.
func longCmdline(last string) []string {
	cmdline := []string{"app"}
	for i := 1; i < 100; i++ {
		cmdline = append(cmdline, fmt.Sprintf("--opt%d", i))
	}
	return append(cmdline, last)
}

// TestCmdlineSum checks that the sum tells arguments apart where their bytes
// run together.
func TestCmdlineSum(t *testing.T) {
	assert.NotEqual(t, cmdlineSum([]string{"ab", "c"}), cmdlineSum([]string{"a", "bc"}))
	assert.NotEqual(t, cmdlineSum([]string{"a b"}), cmdlineSum([]string{"a", "b"}))
	assert.Equal(t, cmdlineSum([]string{"a", "bc"}), cmdlineSum([]string{"a", "bc"}))
}

func TestWordToFastChecker(t *testing.T) {
	testEntries := []struct{ in, out string }{
		{
			in:  "",
			out: "",
		},
		{
			in:  "*aa*bbbb*",
			out: "bbbb",
		},
		{
			in:  "*",
			out: "",
		},
		{
			in:  "***",
			out: "",
		},
		{
			in:  "*aa**bbbb*",
			out: "bbbb",
		},
		{
			in:  "*a",
			out: "a",
		},
		{
			in:  "a*",
			out: "a",
		},
		{
			in:  "a",
			out: "a",
		},
		{
			in:  "*aa**bbbb*cc",
			out: "bbbb",
		},
	}

	for _, entry := range testEntries {
		assert.Equal(t, wordToFastChecker(entry.in), entry.out)
	}
}

func BenchmarkRegexMatching1(b *testing.B)    { benchmarkRegexMatching(1, b) }
func BenchmarkRegexMatching10(b *testing.B)   { benchmarkRegexMatching(10, b) }
func BenchmarkRegexMatching100(b *testing.B)  { benchmarkRegexMatching(100, b) }
func BenchmarkRegexMatching1000(b *testing.B) { benchmarkRegexMatching(1000, b) }

var avoidOptimization []string

func benchmarkRegexMatching(nbProcesses int, b *testing.B) {
	runningProcesses := make([][]string, nbProcesses)
	foolCmdline := []string{"python ~/test/run.py --dd_password=1234 -password 1234 -password=admin -secret 2345 -credentials=1234 -api_key 2808 &"}

	customSensitiveWords := []string{
		"*consul_token",
		"*dd_password",
		"*blocked_from_yaml",
	}
	scrubber := NewDefaultDataScrubber()
	scrubber.AddCustomSensitiveWords(customSensitiveWords)

	for i := 0; i < nbProcesses; i++ {
		runningProcesses[i] = foolCmdline
	}

	var r []string
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		for _, p := range runningProcesses {
			r, _ = scrubber.ScrubCommand(p)
		}
	}

	avoidOptimization = r
}

var useCache = flag.Bool("cache", true, "enable/disable the use of cache on BenchmarkCache")

func BenchmarkCache(b *testing.B) {
	if *useCache {
		benchmarkWithCache(b)
	} else {
		benchmarkWithoutCache(b)
	}
}

func benchmarkWithCache(b *testing.B) {
	customSensitiveWords := []string{
		"*consul_token",
		"*dd_password",
		"*blocked_from_yaml",
	}
	scrubber := NewDefaultDataScrubber()
	scrubber.AddCustomSensitiveWords(customSensitiveWords)
	fps := setupTestProcessesForBench()

	var r []string
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		for i := 0; i < len(fps); i++ {
			r = scrubber.ScrubProcessCommand(&fps[i].Process)
		}
	}
	avoidOptimization = r
}

func benchmarkWithoutCache(b *testing.B) {
	customSensitiveWords := []string{
		"*consul_token",
		"*dd_password",
		"*blocked_from_yaml",
	}
	scrubber := NewDefaultDataScrubber()
	scrubber.AddCustomSensitiveWords(customSensitiveWords)
	fps := setupTestProcessesForBench()

	var r []string
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		for i := 0; i < len(fps); i++ {
			r, _ = scrubber.ScrubCommand(fps[i].Cmdline)
		}
	}
	avoidOptimization = r
}

// BenchmarkScrubArgs compares scrubArgs with ScrubCommand on the command
// lines of several arguments in setupTestProcessesForBench, the ones that
// ScrubProcessCommand passes to scrubArgs on Linux.
func BenchmarkScrubArgs(b *testing.B) {
	customSensitiveWords := []string{
		"*consul_token",
		"*dd_password",
		"*blocked_from_yaml",
	}
	scrubber := NewDefaultDataScrubber()
	scrubber.AddCustomSensitiveWords(customSensitiveWords)
	var cmdlines [][]string
	for _, p := range setupTestProcessesForBench() {
		if len(p.Cmdline) > 1 {
			cmdlines = append(cmdlines, p.Cmdline)
		}
	}
	for _, bm := range []struct {
		name  string
		scrub func([]string) ([]string, bool)
	}{
		{"ScrubCommand", scrubber.ScrubCommand},
		{"scrubArgs", scrubber.scrubArgs},
	} {
		b.Run(bm.name, func(b *testing.B) {
			var r []string
			for n := 0; n < b.N; n++ {
				for _, c := range cmdlines {
					r, _ = bm.scrub(c)
				}
			}
			avoidOptimization = r
		})
	}
}

func TestScrubProcessCommandArguments(t *testing.T) {
	for i, tt := range []struct{ cmdline, linux, joined []string }{
		{[]string{"agent --password my pass"}, []string{"agent", "--password", "********", "pass"}, []string{"agent", "--password", "********", "pass"}},
		{[]string{"agent", "--password=my pass"}, []string{"agent", "--password=********"}, []string{"agent", "--password=********", "pass"}},
		{[]string{"agent", "--password", "my pass"}, []string{"agent", "--password", "********"}, []string{"agent", "--password", "********", "pass"}},
	} {
		p := &Process{Pid: int32(i + 1), Cmdline: tt.cmdline, Stats: &Stats{CreateTime: 1}}
		want := tt.joined
		if runtime.GOOS == "linux" {
			want = tt.linux
		}
		assert.Equal(t, want, NewDefaultDataScrubber().ScrubProcessCommand(p), "ScrubProcessCommand(%q)", tt.cmdline)
		got, _ := NewDefaultDataScrubber().ScrubCommand(tt.cmdline)
		assert.Equal(t, tt.joined, got, "ScrubCommand(%q)", tt.cmdline)
	}
}
