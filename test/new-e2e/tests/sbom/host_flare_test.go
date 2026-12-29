// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package sbom

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/DataDog/agent-payload/v5/cyclonedx_v1_4"
	"github.com/DataDog/agent-payload/v5/sbom"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/utils/e2e/client/agentclient"
	fakeintakeclient "github.com/DataDog/datadog-agent/test/fakeintake/client"
	fakeflare "github.com/DataDog/datadog-agent/test/fakeintake/client/flare"
)

// flareBOM holds what the tests read of the host-sbom.json of a flare, whose
// oneofs encoding/json renders but cannot read back into a cyclonedx_v1_4.Bom.
type flareBOM struct {
	Components []struct {
		Name       string `json:"name"`
		Properties []struct {
			Name  string `json:"name"`
			Value string `json:"value"`
		} `json:"properties"`
	} `json:"components"`
}

// lastSeenRunning returns the LastSeenRunning of the component named name, and
// whether the component carries one.
func (bom flareBOM) lastSeenRunning(name string) (int64, bool) {
	for _, comp := range bom.Components {
		if comp.Name != name {
			continue
		}
		var props []*cyclonedx_v1_4.Property
		for _, p := range comp.Properties {
			props = append(props, &cyclonedx_v1_4.Property{Name: p.Name, Value: &p.Value})
		}
		return lastSeenRunning(&cyclonedx_v1_4.Component{Properties: props})
	}
	return 0, false
}

// sentHostSBOM is a host SBOM with a body in fake intake: when its scan ran,
// and its BOM as encoding/json renders it.
type sentHostSBOM struct {
	generated time.Time
	rendering string
}

// sentHostSBOMs returns the host SBOMs with a body in fake intake whose scan
// ran at since or later, in the order of their scans.
func sentHostSBOMs(c require.TestingT, intake *fakeintakeclient.Client, since time.Time) []sentHostSBOM {
	agg := fetchSBOMs(c, intake)
	var sent []sentHostSBOM
	for _, id := range agg.GetNames() {
		for _, p := range agg.GetPayloadsByName(id) {
			generated := p.GetGeneratedAt().AsTime()
			if p.GetType() != sbom.SBOMSourceType_HOST_FILE_SYSTEM || p.GetCyclonedx() == nil || generated.Before(since) {
				continue
			}
			data, err := json.MarshalIndent(p.GetCyclonedx(), "", "  ")
			require.NoError(c, err)
			sent = append(sent, sentHostSBOM{generated: generated, rendering: string(data)})
		}
	}
	slices.SortFunc(sent, func(a, b sentHostSBOM) int { return a.generated.Compare(b.generated) })
	return sent
}

// newestSentHostSBOM returns when the scan of the newest host SBOM with a body
// in fake intake ran, or the zero time.
func (s *hostInstallUsageSuite) newestSentHostSBOM() time.Time {
	sent := sentHostSBOMs(s.T(), s.Fakeintake, time.Time{})
	if len(sent) == 0 {
		return time.Time{}
	}
	return sent[len(sent)-1].generated
}

// requestFlare has the running Agent send a flare under an email of its own,
// and returns it from fake intake, whose payloads it leaves for the suite.
func (s *hostInstallUsageSuite) requestFlare() fakeflare.Flare {
	s.T().Helper()
	if !s.EventuallyWithTf(func(c *assert.CollectT) {
		assert.NoError(c, s.Fakeintake.GetServerHealth())
	}, 5*time.Minute, 20*time.Second, "fake intake never became healthy") {
		s.T().FailNow()
	}

	email := fmt.Sprintf("sbom-flare-%d@test.com", time.Now().UnixNano())
	var out string
	var err error
	for attempt := 1; attempt <= 3; attempt++ {
		out, err = s.Env().Agent.Client.FlareWithError(agentclient.WithArgs([]string{"--email", email, "--send"}))
		if err == nil {
			break
		}
		s.T().Logf("flare attempt %d failed: %v", attempt, err)
	}
	s.T().Logf("flare command output:\n%s", out)
	s.Require().NoError(err, "the flare command failed three times")

	var flare fakeflare.Flare
	if !s.EventuallyWithTf(func(c *assert.CollectT) {
		payloads, err := s.Fakeintake.GetRawPayloads("/support/flare")
		require.NoError(c, err)
		for _, payload := range slices.Backward(payloads) {
			f, err := fakeflare.ParseRawFlare(payload)
			require.NoError(c, err)
			if f.GetEmail() == email {
				flare = f
				return
			}
		}
		assert.Failf(c, "no flare", "fake intake holds no flare sent as %s yet", email)
	}, 2*time.Minute, 5*time.Second, "fake intake never showed the flare sent as %s", email) {
		s.T().FailNow()
	}
	_, err = flare.GetFile("local")
	s.Require().Error(err, "the command built the flare itself, without the host SBOM of the Agent")
	return flare
}

// keepFlareOnFailure writes, once the test failed, the files of flare and the
// host SBOMs sent since newest under the session output directory.
func (s *hostInstallUsageSuite) keepFlareOnFailure(flare fakeflare.Flare, newest time.Time) {
	if !s.T().Failed() {
		return
	}
	dir := filepath.Join(s.SessionOutputDir(), strings.ReplaceAll(s.T().Name(), "/", "_"))
	if !s.NoError(os.MkdirAll(dir, 0o755)) {
		return
	}
	for _, name := range []string{"host-sbom.json", "flare_creation.log"} {
		if content, err := flare.GetFileContent(name); err == nil {
			s.NoError(os.WriteFile(filepath.Join(dir, "flare-"+name), []byte(content), 0o644))
		}
	}
	for i, sent := range sentHostSBOMs(s.T(), s.Fakeintake, newest) {
		name := fmt.Sprintf("sent-host-sbom-%d-%d.json", i, sent.generated.Unix())
		s.NoError(os.WriteFile(filepath.Join(dir, name), []byte(sent.rendering), 0o644))
	}
	s.T().Logf("the files of the flare and the host SBOMs sent since %s are under %s", newest, dir)
}

// assertFlareHoldsLastSent checks that content, a flare's host-sbom.json, is a
// host SBOM fake intake got from a scan since newest, and that log dates it.
func (s *hostInstallUsageSuite) assertFlareHoldsLastSent(content, log string, newest time.Time) {
	var generated time.Time
	if !s.EventuallyWithTf(func(c *assert.CollectT) {
		for _, sent := range sentHostSBOMs(c, s.Fakeintake, newest) {
			if sent.rendering == content {
				generated = sent.generated
				return
			}
		}
		assert.Failf(c, "no host SBOM matches", "fake intake holds no host SBOM scanned since %s that matches the flare's", newest)
	}, 2*time.Minute, 10*time.Second, "the host SBOM of the flare is none that the Agent sent since %s", newest) {
		return
	}
	age := regexp.MustCompile(`(?m)^host-sbom\.json: scanned at (\S+?)(?:, last heartbeat at (\S+))?$`).FindStringSubmatch(log)
	if !s.NotNilf(age, "the flare log dates no host SBOM:\n%s", log) {
		return
	}
	scanned, err := time.Parse(time.RFC3339, age[1])
	s.Require().NoError(err)
	s.Truef(scanned.Equal(generated.Truncate(time.Second)), "the flare dates its host SBOM %s, scanned at %s", scanned, generated)
	if age[2] != "" {
		heartbeat, err := time.Parse(time.RFC3339, age[2])
		s.Require().NoError(err)
		s.Truef(heartbeat.After(scanned), "the last heartbeat at %s comes before the scan at %s", heartbeat, scanned)
	}
}

// TestHostFlare checks that a flare carries the host SBOM the Agent sent last,
// with the runtime usage of cron, once two of them went out.
func (s *hostInstallUsageSuite) TestHostFlare() {
	host := s.Env().RemoteHost
	started := time.Unix(s.hostInt(`date -d "$(systemctl show -p ExecMainStartTimestamp --value datadog-agent)" +%s`), 0)
	// 10m: run on its own, the test also waits out the Agent start and its
	// first host scans. sudo keeps the usage, and so the host SBOMs, coming.
	if !s.EventuallyWithTf(func(c *assert.CollectT) {
		_, err := host.Execute("sudo true")
		require.NoError(c, err, "sudo true")

		renderings := make(map[string]struct{})
		running := false
		for _, sent := range sentHostSBOMs(c, s.Fakeintake, started) {
			renderings[sent.rendering] = struct{}{}
			var bom flareBOM
			require.NoError(c, json.Unmarshal([]byte(sent.rendering), &bom))
			if ts, _ := bom.lastSeenRunning("cron"); ts > 0 {
				running = true
			}
		}
		assert.True(c, running, "no host SBOM since the Agent started shows cron running yet")
		assert.GreaterOrEqual(c, len(renderings), 2, "fewer than two distinct host SBOMs since the Agent started yet")
	}, 10*time.Minute, 15*time.Second, "two distinct host SBOMs, one with cron running, never went out since the Agent started at %s", started) {
		return
	}

	newest := s.newestSentHostSBOM()
	flare := s.requestFlare()
	defer s.keepFlareOnFailure(flare, newest)
	content, err := flare.GetFileContent("host-sbom.json")
	s.Require().NoError(err, "the flare carries no host SBOM")
	log, err := flare.GetFileContent("flare_creation.log")
	s.Require().NoError(err)
	var bom flareBOM
	s.Require().NoError(json.Unmarshal([]byte(content), &bom))
	if ts, _ := bom.lastSeenRunning("cron"); !s.Positivef(ts, "the host SBOM of the flare shows cron unused, as a scan before the runtime usage merges") {
		return
	}
	s.assertFlareHoldsLastSent(content, log, newest)
}

// assertFlareKeepsSBOMAfterFailure checks that a flare after a failed host scan
// of root keeps the host SBOM sent before the failed scan and notes its error.
func (s *hostInstallUsageSuite) assertFlareKeepsSBOMAfterFailure(root string) {
	newest := s.newestSentHostSBOM()
	flare := s.requestFlare()
	defer s.keepFlareOnFailure(flare, newest)
	log, err := flare.GetFileContent("flare_creation.log")
	s.Require().NoError(err)
	s.Regexp(`(?m)^host-sbom\.json: the host scan sent last failed: .*`+regexp.QuoteMeta(root), log)
	content, err := flare.GetFileContent("host-sbom.json")
	s.Require().NoError(err, "the flare dropped the host SBOM sent before the failed scan")
	s.assertFlareHoldsLastSent(content, log, newest)
}

// assertFlareBeforeFirstSBOM checks that a flare taken before the first host
// SBOM since stopped notes the wait and the failed scan of root in place of it.
func (s *hostInstallUsageSuite) assertFlareBeforeFirstSBOM(root string, stopped time.Time) {
	flare := s.requestFlare()
	defer s.keepFlareOnFailure(flare, stopped)
	_, err := flare.GetFile("host-sbom.json")
	s.Error(err, "the flare holds a host SBOM, though none went out since the restart")
	log, err := flare.GetFileContent("flare_creation.log")
	s.Require().NoError(err)
	s.Regexp(`(?m)^host-sbom\.json: the host scan sent last failed: .*`+regexp.QuoteMeta(root), log)
	s.Regexp(`(?m)^host-sbom\.json: the first host SBOM has yet to go out$`, log)
}
