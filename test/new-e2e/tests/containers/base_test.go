// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

package containers

import (
	"cmp"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
	"gopkg.in/zorkian/go-datadog-api.v2"

	"github.com/DataDog/agent-payload/v5/gogen"

	"github.com/DataDog/datadog-agent/pkg/metrics/event"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	ddclient "github.com/DataDog/datadog-agent/test/e2e-framework/testing/utils/clients/datadog"
	"github.com/DataDog/datadog-agent/test/fakeintake/aggregator"
	fakeintake "github.com/DataDog/datadog-agent/test/fakeintake/client"
)

type baseSuite[Env any] struct {
	e2e.BaseSuite[Env]

	Fakeintake    *fakeintake.Client
	datadogClient *datadog.Client
	clusterName   string

	eventMu     sync.Mutex
	eventClosed bool
	eventWG     sync.WaitGroup

	// envContainerTags are regexes for tags that the environment attaches to every
	// container-sourced payload (for example authoritative EKS cluster identity).
	// They are accepted as optional on metrics, logs, and check runs and asserted
	// explicitly by environment-specific suites where they must be present.
	envContainerTags []string
}

func (suite *baseSuite[Env]) SetupSuite() {
	suite.BaseSuite.SetupSuite()

	ddClient, err := ddclient.NewClient()
	suite.Require().NoError(err)
	suite.datadogClient = ddClient
}

func (suite *baseSuite[Env]) TearDownSuite() {
	defer suite.drainEvents()
	suite.BaseSuite.TearDownSuite()
}

func (suite *baseSuite[Env]) drainEvents() {
	suite.eventMu.Lock()
	suite.eventClosed = true
	suite.eventMu.Unlock()

	done := make(chan struct{})
	go func() {
		suite.eventWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		log.Println("Timed out waiting for Datadog events to finish posting")
	}
}

func (suite *baseSuite[Env]) postEvent(ev *datadog.Event) {
	if ev.Time == nil {
		ev.Time = new(int(time.Now().Unix()))
	}
	suite.eventMu.Lock()
	defer suite.eventMu.Unlock()
	if suite.eventClosed {
		return
	}

	client := suite.datadogClient
	suite.eventWG.Go(func() {
		if _, err := client.PostEvent(ev); err != nil {
			log.Printf("Failed to post event %q: %s\n", ev.GetTitle(), err)
		}
	})
}

// envContainerTagRegexes compiles envContainerTags.
func (suite *baseSuite[Env]) envContainerTagRegexes() []*regexp.Regexp {
	return lo.Map(suite.envContainerTags, func(tag string, _ int) *regexp.Regexp { return regexp.MustCompile(tag) })
}

func (suite *baseSuite[Env]) BeforeTest(suiteName, testName string) {
	suite.T().Logf("START  %s/%s %s", suiteName, testName, time.Now())
	suite.BaseSuite.BeforeTest(suiteName, testName)
}

func (suite *baseSuite[Env]) AfterTest(suiteName, testName string) {
	suite.T().Logf("FINISH %s/%s %s", suiteName, testName, time.Now())
	suite.BaseSuite.AfterTest(suiteName, testName)
}

type testMetricArgs struct {
	Filter   testMetricFilterArgs
	Expect   testMetricExpectArgs
	Optional testMetricExpectArgs
	// Timeout is how long to wait for a matching metric. Defaults to 2 minutes.
	Timeout time.Duration `yaml:"timeout,omitempty"`
}

type testMetricFilterArgs struct {
	Name string
	// Tags are used to filter the metrics
	// Regexes are supported
	Tags []string
}

type testMetricExpectArgs struct {
	// Tags are the tags expected to be present
	// Regexes are supported
	Tags                 *[]string
	Value                *testMetricExpectValueArgs
	AcceptUnexpectedTags bool
}

type testMetricExpectValueArgs struct {
	Min float64
	Max float64
	// RecentWindow, when set, also accepts in-range values from series with the expected
	// tags received up to that long before the latest one. Use it for fluctuating metrics:
	// several samples can arrive between two polls, and the latest alone can miss them.
	RecentWindow time.Duration `yaml:"recentWindow,omitempty"`
}

// myCollectT does nothing more than "github.com/stretchr/testify/assert".CollectT
// It’s used only to get access to `errors` field which is otherwise private.
type myCollectT struct {
	*assert.CollectT

	errors []error
}

func (mc *myCollectT) Errorf(format string, args ...interface{}) {
	mc.errors = append(mc.errors, fmt.Errorf(format, args...))
	mc.CollectT.Errorf(format, args...)
}

func (suite *baseSuite[Env]) testMetric(args *testMetricArgs) {
	prettyMetricQuery := fmt.Sprintf("%s{%s}", args.Filter.Name, strings.Join(args.Filter.Tags, ","))

	suite.Run("metric   "+prettyMetricQuery, func() {
		var expectedTags []*regexp.Regexp
		if args.Expect.Tags != nil {
			expectedTags = lo.Map(*args.Expect.Tags, func(tag string, _ int) *regexp.Regexp { return regexp.MustCompile(tag) })
		}

		optionalTags := []*regexp.Regexp{regexp.MustCompile("stackid:.*")} // The stackid tag is added by the framework itself to allow filtering on the stack id
		if args.Optional.Tags != nil {
			optionalTags = lo.Map(*args.Optional.Tags, func(tag string, _ int) *regexp.Regexp { return regexp.MustCompile(tag) })
		}
		optionalTags = append(optionalTags, suite.envContainerTagRegexes()...)

		sendEvent := func(alertType, text string) {
			formattedArgs, err := yaml.Marshal(args)
			suite.Require().NoError(err)

			tags := lo.Map(args.Filter.Tags, func(tag string, _ int) string {
				return "filter_tag_" + tag
			})

			suite.postEvent(&datadog.Event{
				Title: new("testMetric " + prettyMetricQuery),
				Text: new(fmt.Sprintf(`%%%%%%
### Result

`+"```"+`
%s
`+"```"+`

### Query

`+"```"+`
%s
`+"```"+`
 %%%%%%`, text, formattedArgs)),
				AlertType: &alertType,
				Tags: append([]string{
					"app:agent-new-e2e-tests-containers",
					"cluster_name:" + suite.clusterName,
					"metric:" + args.Filter.Name,
					"test:" + suite.T().Name(),
				}, tags...),
			})
		}

		defer func() {
			if suite.T().Failed() {
				sendEvent("error", fmt.Sprintf("Failed finding %s with proper tags and value", prettyMetricQuery))
			} else {
				sendEvent("success", "All good!")
			}
		}()

		suite.EventuallyWithTf(func(collect *assert.CollectT) {
			c := &myCollectT{
				CollectT: collect,
				errors:   []error{},
			}
			// To enforce the use of myCollectT instead
			collect = nil //nolint:ineffassign

			defer func() {
				if len(c.errors) > 0 {
					sendEvent("warning", errors.Join(c.errors...).Error())
				}
			}()

			regexTags := lo.Map(args.Filter.Tags, func(tag string, _ int) *regexp.Regexp {
				return regexp.MustCompile(tag)
			})

			metrics, err := suite.Fakeintake.FilterMetrics(
				args.Filter.Name,
				fakeintake.WithMatchingTags[*aggregator.MetricSeries](regexTags),
			)
			require.NoErrorf(c, err, "Failed to query fake intake")
			require.NotEmptyf(c, metrics, "No `%s` metrics yet", prettyMetricQuery)

			// The series are grouped by intake endpoint (v2, v1, v3), so the last one
			// is not necessarily the most recent.
			latest := lo.LatestBy(metrics, (*aggregator.MetricSeries).GetCollectedTime)

			checkTags := func(m *aggregator.MetricSeries) error {
				if expectedTags == nil {
					return nil
				}
				return assertTags(m.GetTags(), expectedTags, optionalTags, args.Expect.AcceptUnexpectedTags)
			}

			// Check tags
			assert.NoErrorf(c, checkTags(latest), "Tags mismatch on `%s`", prettyMetricQuery)

			// Check value
			if args.Expect.Value != nil {
				recentSince := latest.GetCollectedTime().Add(-args.Expect.Value.RecentWindow)
				recentSeries := lo.Filter(metrics, func(m *aggregator.MetricSeries, _ int) bool {
					return !m.GetCollectedTime().Before(recentSince) && checkTags(m) == nil
				})
				recentValues := lo.FlatMap(recentSeries, func(m *aggregator.MetricSeries, _ int) []float64 {
					return lo.Map(m.GetPoints(), func(p *gogen.MetricPayload_MetricPoint, _ int) float64 {
						return p.GetValue()
					})
				})
				assert.Truef(c, lo.ContainsBy(recentValues, func(v float64) bool {
					return v >= args.Expect.Value.Min && v <= args.Expect.Value.Max
				}), "No recent value of `%s` is in the range [%f;%f]: %v",
					prettyMetricQuery,
					args.Expect.Value.Min,
					args.Expect.Value.Max,
					recentValues,
				)
			}
		}, cmp.Or(args.Timeout, 2*time.Minute), 10*time.Second, "Failed finding `%s` with proper tags and value", prettyMetricQuery)
	})
}

type testLogArgs struct {
	Filter testLogFilterArgs
	Expect testLogExpectArgs
}

type testLogFilterArgs struct {
	Service string
	Tags    []string
}

type testLogExpectArgs struct {
	Tags    *[]string
	Message string
}

func (suite *baseSuite[Env]) testLog(args *testLogArgs) {
	prettyLogQuery := fmt.Sprintf("%s{%s}", args.Filter.Service, strings.Join(args.Filter.Tags, ","))

	suite.Run("log   "+prettyLogQuery, func() {
		var expectedTags []*regexp.Regexp
		if args.Expect.Tags != nil {
			expectedTags = lo.Map(*args.Expect.Tags, func(tag string, _ int) *regexp.Regexp { return regexp.MustCompile(tag) })
		}

		var expectedMessage *regexp.Regexp
		if args.Expect.Message != "" {
			expectedMessage = regexp.MustCompile(args.Expect.Message)
		}

		sendEvent := func(alertType, text string) {
			formattedArgs, err := yaml.Marshal(args)
			suite.Require().NoError(err)

			tags := lo.Map(args.Filter.Tags, func(tag string, _ int) string {
				return "filter_tag_" + tag
			})

			suite.postEvent(&datadog.Event{
				Title: new("testLog " + prettyLogQuery),
				Text: new(fmt.Sprintf(`%%%%%%
### Result

`+"```"+`
%s
`+"```"+`

### Query

`+"```"+`
%s
`+"```"+`
 %%%%%%`, text, formattedArgs)),
				AlertType: &alertType,
				Tags: append([]string{
					"app:agent-new-e2e-tests-containers",
					"cluster_name:" + suite.clusterName,
					"log_service:" + args.Filter.Service,
					"test:" + suite.T().Name(),
				}, tags...),
			})
		}

		defer func() {
			if suite.T().Failed() {
				sendEvent("error", fmt.Sprintf("Failed finding %s with proper tags and message", prettyLogQuery))
			} else {
				sendEvent("success", "All good!")
			}
		}()

		suite.EventuallyWithTf(func(collect *assert.CollectT) {
			c := &myCollectT{
				CollectT: collect,
				errors:   []error{},
			}
			// To enforce the use of myCollectT instead
			collect = nil //nolint:ineffassign

			defer func() {
				if len(c.errors) > 0 {
					sendEvent("warning", errors.Join(c.errors...).Error())
				}
			}()

			regexTags := lo.Map(args.Filter.Tags, func(tag string, _ int) *regexp.Regexp {
				return regexp.MustCompile(tag)
			})

			logs, err := suite.Fakeintake.FilterLogs(
				args.Filter.Service,
				fakeintake.WithMatchingTags[*aggregator.Log](regexTags),
			)
			require.NoErrorf(c, err, "Failed to query fake intake")
			require.NotEmptyf(c, logs, "No `%s` logs yet", prettyLogQuery)

			// Check tags
			if expectedTags != nil {
				// Allow additional tags that the Agent may legitimately attach but that
				// are not deterministic per log line, so they must not fail the assertion:
				//   - logsource:*            e.g. logsource:stdout, logsource:stderr
				//   - multiline:*            added by auto multi-line detection when lines are
				//                            combined (e.g. multiline:auto_multiline, multiline:go_stack).
				//                            auto_multi_line_detection defaults to true, so any log
				//                            line may carry this tag depending on its content.
				//   - truncated:*            added when a log line is truncated.
				optionalTags := []*regexp.Regexp{
					regexp.MustCompile("logsource:.*"),
					regexp.MustCompile("multiline:.*"),
					regexp.MustCompile("truncated:.*"),
				}
				optionalTags = append(optionalTags, suite.envContainerTagRegexes()...)
				err := assertTags(logs[len(logs)-1].GetTags(), expectedTags, optionalTags, false)
				assert.NoErrorf(c, err, "Tags mismatch on `%s`", prettyLogQuery)
			}

			// Check message
			if args.Expect.Message != "" {
				assert.NotEmptyf(c, lo.Filter(logs, func(m *aggregator.Log, _ int) bool {
					return expectedMessage.MatchString(m.Message)
				}), "No log of `%s` is matching %q",
					prettyLogQuery,
					args.Expect.Message,
				)
			}
		}, 2*time.Minute, 10*time.Second, "Failed finding `%s` with proper tags and message", prettyLogQuery)
	})
}

type testCheckRunArgs struct {
	Filter   testCheckRunFilterArgs
	Expect   testCheckRunExpectArgs
	Optional testCheckRunExpectArgs
}

type testCheckRunFilterArgs struct {
	Name string
	// Tags are used to filter the checkRun
	// Regexes are supported
	Tags []string
}

type testCheckRunExpectArgs struct {
	// Tags are the tags expected to be present
	// Regexes are supported
	Tags                 *[]string
	AcceptUnexpectedTags bool
}

func (suite *baseSuite[Env]) testCheckRun(args *testCheckRunArgs) {
	prettyCheckRunQuery := fmt.Sprintf("%s{%s}", args.Filter.Name, strings.Join(args.Filter.Tags, ","))

	suite.Run("checkRun   "+prettyCheckRunQuery, func() {
		var expectedTags []*regexp.Regexp
		if args.Expect.Tags != nil {
			expectedTags = lo.Map(*args.Expect.Tags, func(tag string, _ int) *regexp.Regexp { return regexp.MustCompile(tag) })
		}

		var optionalTags []*regexp.Regexp
		if args.Optional.Tags != nil {
			optionalTags = lo.Map(*args.Optional.Tags, func(tag string, _ int) *regexp.Regexp { return regexp.MustCompile(tag) })
		}
		optionalTags = append(optionalTags, suite.envContainerTagRegexes()...)

		sendEvent := func(alertType, text string) {
			formattedArgs, err := yaml.Marshal(args)
			suite.Require().NoError(err)

			tags := lo.Map(args.Filter.Tags, func(tag string, _ int) string {
				return "filter_tag_" + tag
			})

			suite.postEvent(&datadog.Event{
				Title: new("testCheckRun " + prettyCheckRunQuery),
				Text: new(fmt.Sprintf(`%%%%%%
### Result

`+"```"+`
%s
`+"```"+`

### Query

`+"```"+`
%s
`+"```"+`
 %%%%%%`, text, formattedArgs)),
				AlertType: &alertType,
				Tags: append([]string{
					"app:agent-new-e2e-tests-containers",
					"cluster_name:" + suite.clusterName,
					"check_run:" + args.Filter.Name,
					"test:" + suite.T().Name(),
				}, tags...),
			})
		}

		defer func() {
			if suite.T().Failed() {
				sendEvent("error", fmt.Sprintf("Failed finding %s with proper tags and value", prettyCheckRunQuery))
			} else {
				sendEvent("success", "All good!")
			}
		}()

		suite.EventuallyWithTf(func(collect *assert.CollectT) {
			c := &myCollectT{
				CollectT: collect,
				errors:   []error{},
			}
			// To enforce the use of myCollectT instead
			collect = nil //nolint:ineffassign

			defer func() {
				if len(c.errors) > 0 {
					sendEvent("warning", errors.Join(c.errors...).Error())
				}
			}()

			regexTags := lo.Map(args.Filter.Tags, func(tag string, _ int) *regexp.Regexp {
				return regexp.MustCompile(tag)
			})

			checkRuns, err := suite.Fakeintake.FilterCheckRuns(
				args.Filter.Name,
				fakeintake.WithMatchingTags[*aggregator.CheckRun](regexTags),
			)
			require.NoErrorf(c, err, "Failed to query fake intake")
			require.NotEmptyf(c, checkRuns, "No `%s` checkRun yet", prettyCheckRunQuery)

			// Check tags
			if expectedTags != nil {
				err := assertTags(checkRuns[len(checkRuns)-1].GetTags(), expectedTags, optionalTags, args.Expect.AcceptUnexpectedTags)
				assert.NoErrorf(c, err, "Tags mismatch on `%s`", prettyCheckRunQuery)
			}

		}, 2*time.Minute, 10*time.Second, "Failed finding `%s` with proper tags and value", prettyCheckRunQuery)
	})
}

type testEventArgs struct {
	Filter testEventFilterArgs
	Expect testEventExpectArgs
}

type testEventFilterArgs struct {
	Source string
	Tags   []string
}

type testEventExpectArgs struct {
	Tags      *[]string
	Title     string
	Text      string
	Priority  event.Priority
	AlertType event.AlertType
}

func (suite *baseSuite[Env]) testEvent(args *testEventArgs) {
	prettyEventQuery := fmt.Sprintf("%s{%s}", args.Filter.Source, strings.Join(args.Filter.Tags, ","))

	suite.Run("event   "+prettyEventQuery, func() {
		var expectedTags []*regexp.Regexp
		if args.Expect.Tags != nil {
			expectedTags = lo.Map(*args.Expect.Tags, func(tag string, _ int) *regexp.Regexp { return regexp.MustCompile(tag) })
		}

		sendEvent := func(alertType, text string) {
			formattedArgs, err := yaml.Marshal(args)
			suite.Require().NoError(err)

			tags := lo.Map(args.Filter.Tags, func(tag string, _ int) string {
				return "filter_tag_" + tag
			})

			suite.postEvent(&datadog.Event{
				Title: new("testEvent " + prettyEventQuery),
				Text: new(fmt.Sprintf(`%%%%%%
### Result

`+"```"+`
%s
`+"```"+`

### Query

`+"```"+`
%s
`+"```"+`
 %%%%%%`, text, formattedArgs)),
				AlertType: &alertType,
				Tags: append([]string{
					"app:agent-new-e2e-tests-containers",
					"cluster_name:" + suite.clusterName,
					"event_source:" + args.Filter.Source,
					"test:" + suite.T().Name(),
				}, tags...),
			})
		}

		defer func() {
			if suite.T().Failed() {
				sendEvent("error", fmt.Sprintf("Failed finding %s with proper tags and message", prettyEventQuery))
			} else {
				sendEvent("success", "All good!")
			}
		}()

		suite.EventuallyWithTf(func(collect *assert.CollectT) {
			c := &myCollectT{
				CollectT: collect,
				errors:   []error{},
			}
			// To enforce the use of myCollectT instead
			collect = nil //nolint:ineffassign

			defer func() {
				if len(c.errors) > 0 {
					sendEvent("warning", errors.Join(c.errors...).Error())
				}
			}()

			regexTags := lo.Map(args.Filter.Tags, func(tag string, _ int) *regexp.Regexp {
				return regexp.MustCompile(tag)
			})

			events, err := suite.Fakeintake.FilterEvents(
				args.Filter.Source,
				fakeintake.WithMatchingTags[*aggregator.Event](regexTags),
			)
			require.NoErrorf(c, err, "Failed to query fake intake")
			require.NotEmptyf(c, events, "No `%s` events yet", prettyEventQuery)

			// Check tags
			if expectedTags != nil {
				err := assertTags(events[len(events)-1].GetTags(), expectedTags, []*regexp.Regexp{}, false)
				assert.NoErrorf(c, err, "Tags mismatch on `%s`", prettyEventQuery)
			}

			// Check title
			if args.Expect.Title != "" {
				assert.Regexpf(c, args.Expect.Title, events[len(events)-1].Title,
					"Event title mismatch on `%s`", prettyEventQuery)
			}

			// Check text
			if args.Expect.Text != "" {
				assert.Regexpf(c, args.Expect.Text, events[len(events)-1].Text,
					"Event text mismatch on `%s`", prettyEventQuery)
			}

			// Check priority
			if len(args.Expect.Priority) != 0 {
				assert.Equalf(c, args.Expect.Priority, events[len(events)-1].Priority,
					"Event priority mismatch on `%s`", prettyEventQuery)
			}

			// Check alert type
			if len(args.Expect.AlertType) != 0 {
				assert.Equalf(c, args.Expect.AlertType, events[len(events)-1].AlertType,
					"Event alert type mismatch on `%s`", prettyEventQuery)
			}
		}, 2*time.Minute, 10*time.Second, "Failed finding `%s` with proper tags and message", prettyEventQuery)
	})
}

type testHostTags struct {
	ExpectedTags []string
	OptionalTags []string
}

func sendEvent[Env any](suite *baseSuite[Env], alertType, text string, args *testHostTags) {
	formattedArgs, err := yaml.Marshal(args)
	suite.Require().NoError(err)

	suite.postEvent(&datadog.Event{
		Title:     new("test Host-Tags " + suite.T().Name()),
		AlertType: &alertType,
		Tags: append([]string{
			"app:agent-new-e2e-tests-containers",
			"cluster_name:" + suite.clusterName,
			"test:" + suite.T().Name(),
		}, args.ExpectedTags...),
		Text: new(fmt.Sprintf(
			`%%%%%%
### Result

`+"```"+`
%s
`+"```"+`

### Expected Tags

`+"```"+`
%s
`+"```"+`
%%%%%%
`, text, formattedArgs)),
	})
}

func (suite *baseSuite[Env]) testHostTags(args *testHostTags) {
	suite.EventuallyWithT(func(ct *assert.CollectT) {
		c := &myCollectT{
			CollectT: ct,
			errors:   []error{},
		}

		defer func() {
			if len(c.errors) == 0 {
				sendEvent(suite, "success", "All good!", args)
			} else {
				sendEvent(suite, "warning", errors.Join(c.errors...).Error(), args)
			}
		}()

		hosts, err := suite.Fakeintake.GetHosts()
		assert.NoError(c, err, "failed to get hosts from host-tags payload")
		assert.GreaterOrEqual(c, len(hosts), 1, "empty host-tags payload, no hosts found")

		regexTags := lo.Map(args.ExpectedTags, func(tag string, _ int) *regexp.Regexp {
			return regexp.MustCompile(tag)
		})

		var optionalRegexTags []*regexp.Regexp
		if args.OptionalTags != nil {
			optionalRegexTags = lo.Map(args.OptionalTags, func(tag string, _ int) *regexp.Regexp {
				return regexp.MustCompile(tag)
			})
		}

		for _, host := range hosts {
			suite.T().Logf("%s - validate host tags on host %s", time.Now().Format(time.TimeOnly), host)

			hostInfos, err := suite.Fakeintake.GetHostTags(host)
			require.NoError(c, err, "failed to get host-tags for host %s", host)
			require.NotEmpty(c, hostInfos, "missing host tags in payload, should be len >= 1")

			// we only want the latest known hostInfos
			hostInfo := hostInfos[len(hostInfos)-1]

			// we don't know how to handle payloads with no host-name.
			// these are fargate host that runs side containers for the test.
			if hostInfo.InternalHostname == "" {
				continue
			}

			hostTags := hostInfo.HostTags

			suite.T().Logf("Found host tags:\n- %s\n", strings.ReplaceAll(strings.Join(hostTags, "\n"), "\n", "\n- "))

			require.NotNil(c, hostTags, "wrong payload, could not find 'host-tags' object in payload")
			err = assertTags(hostTags, regexTags, optionalRegexTags, false)
			assert.NoError(c, err)
		}

	}, 33*time.Minute, 15*time.Second, "Failed to validate all host-tags")
}
