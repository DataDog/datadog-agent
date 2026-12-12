// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package settingsimpl

import (
	"bytes"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/core/config"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	settings "github.com/DataDog/datadog-agent/comp/core/settings/def"
	"github.com/DataDog/datadog-agent/pkg/config/model"
)

type runtimeTestSetting struct {
	value       string
	source      model.Source
	hidden      bool
	description string
}

type returnValue struct {
	Value  string
	Source model.Source
}

func (t *runtimeTestSetting) Description() string {
	return t.description
}

func (t *runtimeTestSetting) Get(_ config.Component) (interface{}, error) {
	return returnValue{
		Value:  t.value,
		Source: t.source,
	}, nil
}

func (t *runtimeTestSetting) Set(_ config.Component, v interface{}, source model.Source) error {
	t.value = v.(string)
	t.source = source
	return nil
}

func (t *runtimeTestSetting) Hidden() bool {
	return t.hidden
}

func TestRuntimeSettings(t *testing.T) {
	testCases := []struct {
		name       string
		assertFunc func(t *testing.T, comp settings.Component)
	}{
		{
			"GetRuntimeSetting",
			func(t *testing.T, comp settings.Component) {
				_, err := comp.GetRuntimeSetting("foo")
				assert.NoError(t, err)

				_, err = comp.GetRuntimeSetting("non_existing")
				assert.Error(t, err)
			},
		},
		{
			"SetRuntimeSetting",
			func(t *testing.T, comp settings.Component) {
				value, err := comp.GetRuntimeSetting("foo")
				assert.NoError(t, err)

				result := value.(returnValue)

				assert.Equal(t, "", result.Value)
				assert.Equal(t, model.Source(""), result.Source)

				err = comp.SetRuntimeSetting("foo", "hello world", model.SourceDefault)
				assert.NoError(t, err)

				value, err = comp.GetRuntimeSetting("foo")
				assert.NoError(t, err)

				result = value.(returnValue)

				assert.Equal(t, "hello world", result.Value)
				assert.Equal(t, model.SourceDefault, result.Source)

				err = comp.SetRuntimeSetting("non_existing", "hello world", model.SourceDefault)
				assert.Error(t, err)
			},
		},
		{
			"GetFullConfig",
			func(t *testing.T, comp settings.Component) {
				responseRecorder := httptest.NewRecorder()
				request := httptest.NewRequest("GET", "http://agent.host/test/", nil)

				comp.GetFullConfig("")(responseRecorder, request)
				resp := responseRecorder.Result()
				defer resp.Body.Close()
				body, _ := io.ReadAll(resp.Body)

				assert.Equal(t, 200, responseRecorder.Code)
				// The full config is too big to assert against
				// Ensure the response body is not empty to validate we wrote something
				assert.NotEqual(t, "", string(body))
			},
		},
		{
			"GetFullConfigWithoutDefaults",
			func(t *testing.T, comp settings.Component) {
				mockConfig := comp.(*settingsRegistry).config
				mockConfig.Set("default_setting", "default_value", model.SourceDefault)
				mockConfig.Set("custom_setting", "custom_value", model.SourceFile)

				responseRecorder := httptest.NewRecorder()
				request := httptest.NewRequest("GET", "http://agent.host/test/", nil)

				comp.GetFullConfigWithoutDefaults("")(responseRecorder, request)
				resp := responseRecorder.Result()
				defer resp.Body.Close()
				body, _ := io.ReadAll(resp.Body)

				assert.Equal(t, 200, responseRecorder.Code)
				assert.NotEqual(t, "", string(body))

				// Ensure the default setting is not present in the response
				assert.NotContains(t, string(body), "default_setting", "default config value should not be present")
				// Ensure the custom setting is present in the response
				assert.Contains(t, string(body), "custom_setting", "custom config value should be present")
			},
		},
		{
			"GetFullConfig vs GetFullConfigWithoutDefaults - Different Outputs",
			func(t *testing.T, comp settings.Component) {
				mockConfig := comp.(*settingsRegistry).config
				mockConfig.Set("default_setting", "default_value", model.SourceDefault)
				mockConfig.Set("custom_setting", "custom_value", model.SourceFile)

				recorder1 := httptest.NewRecorder()
				recorder2 := httptest.NewRecorder()
				request := httptest.NewRequest("GET", "http://agent.host/test/", nil)

				comp.GetFullConfig("")(recorder1, request)
				comp.GetFullConfigWithoutDefaults("")(recorder2, request)

				resp1 := recorder1.Result()
				defer resp1.Body.Close()
				body1, _ := io.ReadAll(resp1.Body)

				resp2 := recorder2.Result()
				defer resp2.Body.Close()
				body2, _ := io.ReadAll(resp2.Body)

				assert.Equal(t, 200, recorder1.Code)
				assert.Equal(t, 200, recorder2.Code)
				assert.NotEqual(t, string(body1), string(body2))

				// default_setting should be present in GetFullConfig, absent in GetFullConfigWithoutDefaults
				assert.Contains(t, string(body1), "default_setting", "default config value should be present in full config")
				assert.NotContains(t, string(body2), "default_setting", "default config value should not be present without defaults")

				// custom_setting should be present in both
				assert.Contains(t, string(body1), "custom_setting", "custom config value should be present in full config")
				assert.Contains(t, string(body2), "custom_setting", "custom config value should be present without defaults")
			},
		},
		{
			"GetFullConfigBySource",
			func(t *testing.T, comp settings.Component) {
				responseRecorder := httptest.NewRecorder()
				request := httptest.NewRequest("GET", "http://agent.host/test/", nil)

				comp.GetFullConfigBySource()(responseRecorder, request)
				resp := responseRecorder.Result()
				defer resp.Body.Close()
				body, _ := io.ReadAll(resp.Body)

				assert.Equal(t, 200, responseRecorder.Code)
				// The full config is too big to assert against
				// Ensure the response body is not empty to validate we wrote something
				assert.NotEqual(t, "", string(body))
			},
		},
		{
			"GetFullConfigBySource with http_replace_rules",
			func(t *testing.T, comp settings.Component) {
				// system-probe config contains []map[interface{}]interface{}, which 'encode/json'
				// cannot marshal. Using "github.com/json-iterator/go" instead fix the issue.
				//
				// This test verify that this is correctly handle byt settingsimpl.
				s := comp.(*settingsRegistry)
				s.config.Set(
					"service_monitoring_config.http_replace_rules",
					[]map[interface{}]interface{}{
						{
							"pattern": "/v\\d{1}\\.\\d{1}/traces",
						},
						{
							"pattern": "/v\\d{1}\\.\\d{1}/config",
						},
					},
					model.SourceUnknown)

				responseRecorder := httptest.NewRecorder()
				request := httptest.NewRequest("GET", "http://agent.host/test/", nil)

				comp.GetFullConfigBySource()(responseRecorder, request)
				resp := responseRecorder.Result()
				defer resp.Body.Close()
				body, _ := io.ReadAll(resp.Body)

				assert.Equal(t, 200, responseRecorder.Code)
				// The full config is too big to assert against
				// Ensure the response body is not empty to validate we wrote something
				assert.NotEqual(t, "", string(body))
			},
		},
		{
			"GetFullConfigBySource with big config layers",
			func(t *testing.T, comp settings.Component) {
				layerMaxSize := 1024 * 60
				config := comp.(*settingsRegistry).config
				t.Setenv("big_config_value", strings.Repeat("a", layerMaxSize))
				config.Set("big_config_value", strings.Repeat("b", layerMaxSize), model.SourceFile)
				config.Set("big_config_value", strings.Repeat("c", layerMaxSize), model.SourceAgentRuntime)

				responseRecorder := httptest.NewRecorder()
				request := httptest.NewRequest("GET", "http://agent.host/test/", nil)
				comp.GetFullConfigBySource()(responseRecorder, request)

				resp := responseRecorder.Result()
				defer resp.Body.Close()
				body, err := io.ReadAll(resp.Body)
				require.NoError(t, err)

				assert.Equal(t, 200, responseRecorder.Code)
				// The full config is too big to assert against
				// Ensure the response body is not empty to validate we wrote something
				assert.NotEqual(t, "", string(body))
			},
		},
		{
			"ListConfigurable",
			func(t *testing.T, comp settings.Component) {
				responseRecorder := httptest.NewRecorder()
				request := httptest.NewRequest("GET", "http://agent.host/test/", nil)

				comp.ListConfigurable(responseRecorder, request)
				resp := responseRecorder.Result()
				defer resp.Body.Close()
				body, _ := io.ReadAll(resp.Body)

				assert.Equal(t, 200, responseRecorder.Code)

				// Order of the map is not guaranteed by "github.com/json-iterator/go" so we can't
				// simply compare strings.
				expected := map[string]interface{}{}
				actual := map[string]interface{}{}
				json.Unmarshal([]byte("{\"foo\":{\"Description\":\"foo settings\",\"Hidden\":false},\"hidden setting\":{\"Description\":\"hidden setting\",\"Hidden\":true},\"bar\":{\"Description\":\"bar settings\",\"Hidden\":false}}"), &expected)
				err := json.Unmarshal(body, &actual)

				require.NoError(t, err, fmt.Sprintf("error loading JSON body: %s", err))
				assert.Equal(t, expected, actual)
			},
		},
		{
			"GetValue",
			func(t *testing.T, comp settings.Component) {
				router := http.NewServeMux()
				router.HandleFunc("GET /config/{setting}", comp.GetValue)
				ts := httptest.NewServer(router)
				defer ts.Close()

				request, err := http.NewRequest("GET", ts.URL+"/config/foo", nil)
				require.NoError(t, err)

				resp, err := ts.Client().Do(request)
				require.NoError(t, err)
				body, _ := io.ReadAll(resp.Body)
				resp.Body.Close()

				assert.Equal(t, 200, resp.StatusCode)
				assert.Equal(t, "{\"value\":{\"Value\":\"\",\"Source\":\"\"}}", string(body))

				requestWithSources, err := http.NewRequest("GET", ts.URL+"/config/foo?sources=true", nil)
				require.NoError(t, err)

				resp, err = ts.Client().Do(requestWithSources)
				require.NoError(t, err)
				body, _ = io.ReadAll(resp.Body)
				resp.Body.Close()

				assert.Equal(t, 200, resp.StatusCode)

				// Order of the map is not guaranteed by "github.com/json-iterator/go" so we can't
				// simply compare strings.
				expected := map[string]interface{}{}
				actual := map[string]interface{}{}
				json.Unmarshal([]byte("{\"value\":{\"Value\":\"\",\"Source\":\"\"},\"sources_value\":[{\"Source\":\"default\",\"Value\":null},{\"Source\":\"unknown\",\"Value\":null},{\"Source\":\"infra-mode\",\"Value\":null},{\"Source\":\"file\",\"Value\":null},{\"Source\":\"environment-variable\",\"Value\":null},{\"Source\":\"fleet-policies\",\"Value\":null},{\"Source\":\"config-post-init\",\"Value\":null},{\"Source\":\"secret\",\"Value\":null},{\"Source\":\"local-config-process\",\"Value\":null},{\"Source\":\"agent-runtime\",\"Value\":null},{\"Source\":\"remote-config\",\"Value\":null},{\"Source\":\"cli\",\"Value\":null}]}"), &expected)
				err = json.Unmarshal(body, &actual)

				require.NoError(t, err, fmt.Sprintf("error loading JSON body: %s", err))
				assert.Equal(t, expected, actual)

				unknownSettingRequest, err := http.NewRequest("GET", ts.URL+"/config/non_existing", nil)
				require.NoError(t, err)

				resp, err = ts.Client().Do(unknownSettingRequest)
				require.NoError(t, err)
				body, _ = io.ReadAll(resp.Body)
				resp.Body.Close()

				assert.Equal(t, 400, resp.StatusCode)
				assert.Equal(t, "{\"error\":\"setting non_existing not found\"}\n", string(body))
			},
		},
		{
			"SetValue",
			func(t *testing.T, comp settings.Component) {
				router := http.NewServeMux()
				router.HandleFunc("GET /config/{setting}", comp.GetValue)
				router.HandleFunc("POST /config/{setting}", comp.SetValue)
				ts := httptest.NewServer(router)
				defer ts.Close()

				requestBody := "value=" + html.EscapeString("fancy")
				request, err := http.NewRequest("POST", ts.URL+"/config/foo", bytes.NewBuffer([]byte(requestBody)))
				require.NoError(t, err)
				request.Header.Set("Content-Type", "application/x-www-form-urlencoded")

				resp, err := ts.Client().Do(request)
				require.NoError(t, err)
				body, _ := io.ReadAll(resp.Body)
				resp.Body.Close()

				assert.Equal(t, 200, resp.StatusCode)
				assert.Equal(t, "", string(body))

				request, err = http.NewRequest("GET", ts.URL+"/config/foo", nil)
				require.NoError(t, err)

				resp, err = ts.Client().Do(request)
				require.NoError(t, err)
				body, _ = io.ReadAll(resp.Body)
				resp.Body.Close()

				assert.Equal(t, 200, resp.StatusCode)
				assert.Equal(t, "{\"value\":{\"Value\":\"fancy\",\"Source\":\"cli\"}}", string(body))
			},
		},
		{
			"SetValue non-existent setting",
			func(t *testing.T, comp settings.Component) {
				router := http.NewServeMux()
				router.HandleFunc("POST /config/{setting}", comp.SetValue)
				ts := httptest.NewServer(router)
				defer ts.Close()

				requestBody := "value=" + html.EscapeString("test")
				request, err := http.NewRequest("POST", ts.URL+"/config/non_existing", bytes.NewBuffer([]byte(requestBody)))
				require.NoError(t, err)
				request.Header.Set("Content-Type", "application/x-www-form-urlencoded")

				resp, err := ts.Client().Do(request)
				require.NoError(t, err)
				body, _ := io.ReadAll(resp.Body)
				resp.Body.Close()

				assert.Equal(t, 400, resp.StatusCode)
				assert.Contains(t, string(body), "non_existing not found")
			},
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			deps := Requires{
				Log: logmock.New(t),
				Params: settings.Params{
					Config: config.NewMock(t),
					Settings: map[string]settings.RuntimeSetting{
						"foo": &runtimeTestSetting{
							hidden:      false,
							description: "foo settings",
						},
						"hidden setting": &runtimeTestSetting{
							hidden:      true,
							description: "hidden setting",
						},
						"bar": &runtimeTestSetting{
							hidden:      false,
							description: "bar settings",
						},
					},
				},
			}

			provides := NewComponent(deps)
			settingsComponent := provides.Comp

			testCase.assertFunc(t, settingsComponent)
		})
	}
}

func TestGetValueServesOnlyBooleansAndNumbers(t *testing.T) {
	cfg := config.NewMock(t)
	cfg.Set("logs_enabled", true, model.SourceFile)
	cfg.Set("api_key", "0123456789abcdef0123456789abcdef", model.SourceFile)
	cfg.Set("proxy.https", "https://user:password@proxy.example.com", model.SourceFile)

	comp := NewComponent(Requires{
		Log:    logmock.New(t),
		Params: settings.Params{Config: cfg, Settings: map[string]settings.RuntimeSetting{}},
	}).Comp

	router := http.NewServeMux()
	router.HandleFunc("GET /config/{setting}", comp.GetValue)
	ts := httptest.NewServer(router)
	defer ts.Close()

	get := func(setting string) (int, string) {
		resp, err := ts.Client().Get(ts.URL + "/config/" + setting)
		require.NoError(t, err)
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return resp.StatusCode, string(body)
	}

	for setting, expected := range map[string]string{
		"logs_enabled":   `{"value":true}`,
		"server_timeout": `{"value":30}`,
	} {
		status, body := get(setting)
		assert.Equal(t, 200, status, setting)
		assert.JSONEq(t, expected, body, setting)
	}

	// Strings, lists and maps can hold credentials and are never served unscrubbed
	for _, setting := range []string{"api_key", "proxy.https", "proxy", "dd_url", "non_existing"} {
		status, body := get(setting)
		assert.Equal(t, 400, status, setting)
		assert.NotContains(t, body, "0123456789abcdef", setting)
		assert.NotContains(t, body, "password", setting)
	}
}
