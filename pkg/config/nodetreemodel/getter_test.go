// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package nodetreemodel

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGet(t *testing.T) {
	cfg := NewNodeTreeConfig("test", model.CoreSchema)
	cfg.SetEnvPrefix("")
	cfg.SetDefault("a", 1234)
	cfg.BuildSchema()

	assert.Equal(t, 1234, cfg.Get("a"))

	cfg.Set("a", 9876, model.SourceAgentRuntime)
	assert.Equal(t, 9876, cfg.Get("a"))

	assert.Equal(t, nil, cfg.Get("does_not_exists"))

	// set converts to default type at insert
	cfg.Set("a", "1111", model.SourceAgentRuntime)
	assert.Equal(t, 1111, cfg.Get("a"))
}

func TestGetDefaultType(t *testing.T) {
	cfg := NewNodeTreeConfig("test", model.CoreSchema)
	cfg.SetEnvPrefix("")
	cfg.BindEnvAndSetDefault("a", map[string]interface{}{})
	cfg.BindEnvAndSetDefault("b", map[string]interface{}{})
	cfg.BuildSchema()

	cfg.ReadConfig(strings.NewReader(`---
a:
  "url1":
   - apikey2
   - apikey3
  "url2":
   - apikey4
b:
  1:
   - a
   - b
  2:
   - c
`))

	expected := map[string]interface{}{
		"url1": []interface{}{"apikey2", "apikey3"},
		"url2": []interface{}{"apikey4"},
	}
	assert.Equal(t, expected, cfg.Get("a"))

	expected2 := map[string]interface{}{
		"1": []interface{}{"a", "b"},
		"2": []interface{}{"c"},
	}
	assert.Equal(t, expected2, cfg.Get("b"))
}

func TestGetInnerNode(t *testing.T) {
	cfg := NewNodeTreeConfig("test", model.CoreSchema)
	cfg.SetEnvPrefix("")
	cfg.SetDefault("a.b.c", 1234)
	cfg.SetDefault("a.e", 1234)
	cfg.BuildSchema()

	assert.Equal(t, 1234, cfg.Get("a.b.c"))
	assert.Equal(t, 1234, cfg.Get("a.e"))
	assert.Equal(t, map[string]interface{}{"c": 1234}, cfg.Get("a.b"))
	assert.Equal(t, map[string]interface{}{"b": map[string]interface{}{"c": 1234}, "e": 1234}, cfg.Get("a"))

	cfg.Set("a.b.c", 9876, model.SourceAgentRuntime)
	assert.Equal(t, 9876, cfg.Get("a.b.c"))
	assert.Equal(t, 1234, cfg.Get("a.e"))
	assert.Equal(t, map[string]interface{}{"c": 9876}, cfg.Get("a.b"))
	assert.Equal(t, map[string]interface{}{"b": map[string]interface{}{"c": 9876}, "e": 1234}, cfg.Get("a"))
}

func TestGetCastToDefault(t *testing.T) {
	cfg := NewNodeTreeConfig("test", model.CoreSchema)
	cfg.SetEnvPrefix("")
	cfg.SetDefault("a", []string{})
	cfg.BuildSchema()

	// set converts to default type at insert
	cfg.Set("a", 9876, model.SourceAgentRuntime)
	assert.Equal(t, []string{"9876"}, cfg.Get("a"))

	cfg.Set("a", "a b c", model.SourceAgentRuntime)
	assert.Equal(t, []string{"a", "b", "c"}, cfg.Get("a"))

	assert.Equal(t, nil, cfg.Get("does_not_exists"))
}

func TestGetString(t *testing.T) {
	cfg := NewNodeTreeConfig("test", model.CoreSchema)
	cfg.SetEnvPrefix("")
	cfg.SetDefault("a", 1234)
	cfg.SetDefault("b", "test")
	cfg.BuildSchema()

	assert.Equal(t, "1234", cfg.GetString("a"))
	assert.Equal(t, "test", cfg.GetString("b"))
	assert.Equal(t, "", cfg.GetString("does_not_exists"))
}

func TestGetBool(t *testing.T) {
	cfg := NewNodeTreeConfig("test", model.CoreSchema)
	cfg.SetEnvPrefix("")
	cfg.SetDefault("a", false)
	cfg.SetDefault("b", "true")
	cfg.SetDefault("c", 1)
	cfg.SetDefault("d", 0)
	cfg.BuildSchema()

	assert.Equal(t, false, cfg.GetBool("a"))
	assert.Equal(t, true, cfg.GetBool("b"))
	assert.Equal(t, true, cfg.GetBool("c"))
	assert.Equal(t, false, cfg.GetBool("e"))
	assert.Equal(t, false, cfg.GetBool("does_not_exists"))
}

func TestGetInt(t *testing.T) {
	cfg := NewNodeTreeConfig("test", model.CoreSchema)
	cfg.SetEnvPrefix("")
	cfg.SetDefault("a", 1234)
	cfg.SetDefault("b", "987")
	cfg.BuildSchema()

	assert.Equal(t, 1234, cfg.GetInt("a"))
	assert.Equal(t, 987, cfg.GetInt("b"))
	assert.Equal(t, 0, cfg.GetInt("does_not_exists"))
}

func TestGetInt32(t *testing.T) {
	cfg := NewNodeTreeConfig("test", model.CoreSchema)
	cfg.SetEnvPrefix("")
	cfg.SetDefault("a", 1234)
	cfg.SetDefault("b", "987")
	cfg.BuildSchema()

	assert.Equal(t, int32(1234), cfg.GetInt32("a"))
	assert.Equal(t, int32(987), cfg.GetInt32("b"))
	assert.Equal(t, int32(0), cfg.GetInt32("does_not_exists"))
}

func TestGetInt64(t *testing.T) {
	cfg := NewNodeTreeConfig("test", model.CoreSchema)
	cfg.SetEnvPrefix("")
	cfg.SetDefault("a", 1234)
	cfg.SetDefault("b", "987")
	cfg.BuildSchema()

	assert.Equal(t, int64(1234), cfg.GetInt64("a"))
	assert.Equal(t, int64(987), cfg.GetInt64("b"))
	assert.Equal(t, int64(0), cfg.GetInt64("does_not_exists"))
}

func TestGetFloat64(t *testing.T) {
	cfg := NewNodeTreeConfig("test", model.CoreSchema)
	cfg.SetEnvPrefix("")
	cfg.SetDefault("a", 1234.25)
	cfg.SetDefault("b", "987.25")
	cfg.BuildSchema()

	assert.Equal(t, float64(1234.25), cfg.GetFloat64("a"))
	assert.Equal(t, float64(987.25), cfg.GetFloat64("b"))
	assert.Equal(t, float64(0.0), cfg.GetFloat64("does_not_exists"))
}

func TestGetDuration(t *testing.T) {
	cfg := NewNodeTreeConfig("test", model.CoreSchema)
	cfg.SetEnvPrefix("")
	cfg.SetDefault("a", 1234)
	cfg.SetDefault("b", "987")
	cfg.BuildSchema()

	assert.Equal(t, time.Duration(1234), cfg.GetDuration("a"))
	assert.Equal(t, time.Duration(987), cfg.GetDuration("b"))
	assert.Equal(t, time.Duration(0), cfg.GetDuration("does_not_exists"))
}

func TestGetStringSlice(t *testing.T) {
	cfg := NewNodeTreeConfig("test", model.CoreSchema)
	cfg.SetEnvPrefix("")
	cfg.SetDefault("a", []string{"a", "b", "c"})
	cfg.SetDefault("b", "a b c")
	cfg.BuildSchema()

	assert.Equal(t, []string{"a", "b", "c"}, cfg.GetStringSlice("a"))
	assert.Equal(t, []string{"a", "b", "c"}, cfg.GetStringSlice("b"))
	assert.Equal(t, []string(nil), cfg.GetStringSlice("does_not_exists"))
}

func TestGetStringMap(t *testing.T) {
	cfg := NewNodeTreeConfig("test", model.CoreSchema)
	cfg.SetEnvPrefix("")
	cfg.SetDefault("a", map[string]interface{}{"a": 1, "b": "b", "c": nil})
	cfg.SetDefault("b", "{\"a\": 1234}") // viper handles JSON string implicitly so we have to reproduce this behavior
	cfg.BuildSchema()

	assert.Equal(t, map[string]interface{}{"a": 1, "b": "b", "c": nil}, cfg.GetStringMap("a"))
	assert.Equal(t, map[string]interface{}{"a": 1234.0}, cfg.GetStringMap("b"))
	assert.Equal(t, map[string]interface{}{}, cfg.GetStringMap("does_not_exists"))
}

func TestGetStringMapString(t *testing.T) {
	cfg := NewNodeTreeConfig("test", model.CoreSchema)
	cfg.SetEnvPrefix("")
	cfg.SetDefault("a", map[string]interface{}{"a": 123, "b": "b", "c": ""})
	cfg.SetDefault("b", "{\"a\": \"test\"}") // viper handles JSON string implicitly so we have to reproduce this behavior
	cfg.BuildSchema()

	assert.Equal(t, map[string]string{"a": "123", "b": "b", "c": ""}, cfg.GetStringMapString("a"))
	assert.Equal(t, map[string]string{"a": "test"}, cfg.GetStringMapString("b"))
	assert.Equal(t, map[string]string{}, cfg.GetStringMapString("does_not_exists"))
}

func TestGetStringMapStringSlice(t *testing.T) {
	cfg := NewNodeTreeConfig("test", model.CoreSchema)
	cfg.SetEnvPrefix("")
	cfg.SetDefault("a", map[string][]interface{}{"a": {1, 2}, "b": {"b", "bb"}, "c": nil})
	cfg.SetDefault("b", "{\"a\": [\"test\", \"test2\"]}") // viper handles JSON string implicitly so we have to reproduce this behavior
	cfg.BuildSchema()

	assert.Equal(t, map[string][]string{"a": {"1", "2"}, "b": {"b", "bb"}, "c": nil}, cfg.GetStringMapStringSlice("a"))
	assert.Equal(t, map[string][]string{"a": {"test", "test2"}}, cfg.GetStringMapStringSlice("b"))
	assert.Equal(t, map[string][]string{}, cfg.GetStringMapStringSlice("does_not_exists"))
}

func TestGetSizeInBytes(t *testing.T) {
	cfg := NewNodeTreeConfig("test", model.CoreSchema)
	cfg.SetEnvPrefix("")
	cfg.SetDefault("a", "123")
	cfg.SetDefault("b", "1kb")
	cfg.SetDefault("c", "1Mb")
	cfg.SetDefault("d", "1 GB")
	cfg.SetDefault("e", "-1")
	cfg.SetDefault("f", "invalid")
	cfg.BuildSchema()

	assert.Equal(t, uint(123), cfg.GetSizeInBytes("a"))
	assert.Equal(t, uint(1024), cfg.GetSizeInBytes("b"))
	assert.Equal(t, uint(1024*1024), cfg.GetSizeInBytes("c"))
	assert.Equal(t, uint(1024*1024*1024), cfg.GetSizeInBytes("d"))
	assert.Equal(t, uint(0), cfg.GetSizeInBytes("e"))
	assert.Equal(t, uint(0), cfg.GetSizeInBytes("f"))
}

func TestGetFloat64Slice(t *testing.T) {
	cfg := NewNodeTreeConfig("test", model.CoreSchema)
	cfg.SetEnvPrefix("")
	cfg.SetDefault("float_list", []float64{})
	cfg.SetDefault("string_list", []string{})
	cfg.BuildSchema()
	cfg.ReadConfig(strings.NewReader(`---
float_list:
  - 1.1
  - "2.2"
  - 3
string_list:
  - 1.1
  - "2.2"
  - 3
`))

	assert.Equal(t, []float64{1.1, 2.2, 3.0}, cfg.GetFloat64Slice("float_list"))
	assert.Equal(t, []float64{1.1, 2.2, 3.0}, cfg.GetFloat64Slice("string_list"))
}

func TestGetFloat64SliceError(t *testing.T) {
	cfg := NewNodeTreeConfig("test", model.CoreSchema)
	cfg.SetEnvPrefix("")
	cfg.SetDefault("float_list", []float64{})
	cfg.BuildSchema()
	cfg.ReadConfig(strings.NewReader(`---
float_list:
  - a
  - 2.2
  - 3.3
`))

	assert.Nil(t, cfg.GetFloat64Slice("float_list"))
}

func TestGetFloat64SliceStringFromEnv(t *testing.T) {
	cfg := NewNodeTreeConfig("test", model.CoreSchema)
	cfg.SetEnvPrefix("TEST")
	cfg.BindEnvAndSetDefault("float_list", []string{})
	t.Setenv("TEST_FLOAT_LIST", "1.1 2.2 3.3")
	cfg.BuildSchema()

	assert.Equal(t, []float64{1.1, 2.2, 3.3}, cfg.GetFloat64Slice("float_list"))
}

func TestGetAllSources(t *testing.T) {
	t.Setenv("TEST_A", "4")

	cfg := NewNodeTreeConfig("test", model.CoreSchema)
	cfg.SetEnvPrefix("TEST")
	cfg.BindEnvAndSetDefault("a", 0)
	cfg.BuildSchema()

	cfg.Set("a", 1, model.SourceUnknown)
	cfg.Set("a", 2, model.SourceInfraMode)
	cfg.Set("a", 3, model.SourceFile)
	cfg.Set("a", 5, model.SourceFleetPolicies)
	cfg.Set("a", 6, model.SourceConfigPostInit)
	cfg.Set("a", 7, model.SourceSecret)
	cfg.Set("a", 8, model.SourceLocalConfigProcess)
	cfg.Set("a", 9, model.SourceAgentRuntime)
	cfg.Set("a", 10, model.SourceRC)
	cfg.Set("a", 11, model.SourceCLI)

	res := cfg.GetAllSources("a")
	assert.Equal(t,
		[]model.ValueWithSource{
			{Source: model.SourceDefault, Value: 0},
			{Source: model.SourceUnknown, Value: 1},
			{Source: model.SourceInfraMode, Value: 2},
			{Source: model.SourceFile, Value: 3},
			{Source: model.SourceEnvVar, Value: 4},
			{Source: model.SourceFleetPolicies, Value: 5},
			{Source: model.SourceConfigPostInit, Value: 6},
			{Source: model.SourceSecret, Value: 7},
			{Source: model.SourceLocalConfigProcess, Value: 8},
			{Source: model.SourceAgentRuntime, Value: 9},
			{Source: model.SourceRC, Value: 10},
			{Source: model.SourceCLI, Value: 11},
		},
		res,
	)
}

func TestGetEnvVars(t *testing.T) {
	cfg := NewNodeTreeConfig("test", model.CoreSchema)
	cfg.SetEnvPrefix("TEST")

	cfg.BindEnvAndSetDefault("d", 0, "D")
	cfg.BindEnvAndSetDefault("a", 0, "ABC")
	cfg.BindEnvAndSetDefault("b", 0, "ABC", "DEF")
	cfg.BindEnvAndSetDefault("c", 0, "DEF")
	cfg.BindEnvAndSetDefault("x", 0)

	// testing that duplicate are removed and result is sorted
	assert.Equal(t, []string{"ABC", "D", "DEF", "TEST_X"}, cfg.GetEnvVars())
}

func TestSensitive(t *testing.T) {
	cfg := NewNodeTreeConfig("test", model.CoreSchema)
	cfg.SetEnvPrefix("TEST")

	cfg.BindEnvAndSetDefault("api_key", "", "TEST_API_KEY", "TEST_OTHER_API_KEY")
	cfg.BindEnvAndSetDefault("logs.api_key", "")
	cfg.BindEnvAndSetDefault("site", "")
	cfg.SetSensitive("api_key")
	cfg.SetSensitive("Logs.API_Key")
	cfg.BuildSchema()

	require.True(t, cfg.IsSensitive("api_key"))
	require.True(t, cfg.IsSensitive("LOGS.api_key"))
	require.False(t, cfg.IsSensitive("site"))
	require.False(t, cfg.IsSensitive("unknown"))
	require.Equal(t,
		[]string{"TEST_SITE", "UNKNOWN"},
		cfg.FilterSensitiveEnvVars([]string{"TEST_SITE", "TEST_OTHER_API_KEY", "test_logs_api_key", "UNKNOWN", "TEST_API_KEY"}),
	)
	require.Empty(t, cfg.FilterSensitiveEnvVars([]string{"TEST_API_KEY", "test_logs_api_key"}))

	assert.Panics(t, func() { cfg.SetSensitive("site") })
	assert.False(t, cfg.IsSensitive("site"))
}

func TestGetProxiesInvalidation(t *testing.T) {
	cfg := NewNodeTreeConfig("test", model.CoreSchema)
	cfg.SetEnvPrefix("")
	cfg.SetDefault("fips.enabled", false)
	cfg.SetDefault("proxy.http", "")
	cfg.SetDefault("proxy.https", "")
	cfg.SetDefault("proxy.no_proxy", []string{})
	cfg.BuildSchema()

	require.Nil(t, cfg.GetProxies())

	cfg.Set("proxy.http", "http://proxy1:8080", model.SourceAgentRuntime)
	require.Equal(t, &model.Proxy{HTTP: "http://proxy1:8080", NoProxy: []string{}}, cfg.GetProxies())

	cfg.Set("proxy.http", "http://proxy2:8080", model.SourceAgentRuntime)
	require.Equal(t, &model.Proxy{HTTP: "http://proxy2:8080", NoProxy: []string{}}, cfg.GetProxies())

	cfg.Set("proxy.https", "https://proxy2:8443", model.SourceAgentRuntime)
	cfg.Set("proxy.no_proxy", []string{"localhost"}, model.SourceAgentRuntime)
	require.Equal(t, &model.Proxy{
		HTTP:    "http://proxy2:8080",
		HTTPS:   "https://proxy2:8443",
		NoProxy: []string{"localhost"},
	}, cfg.GetProxies())

	cfg.Set("fips.enabled", true, model.SourceAgentRuntime)
	require.Nil(t, cfg.GetProxies())

	cfg.UnsetForSource("fips.enabled", model.SourceAgentRuntime)
	require.Equal(t, &model.Proxy{
		HTTP:    "http://proxy2:8080",
		HTTPS:   "https://proxy2:8443",
		NoProxy: []string{"localhost"},
	}, cfg.GetProxies())

	cfg.UnsetForSource("proxy.http", model.SourceAgentRuntime)
	cfg.UnsetForSource("proxy.https", model.SourceAgentRuntime)
	cfg.UnsetForSource("proxy.no_proxy", model.SourceAgentRuntime)
	require.Nil(t, cfg.GetProxies())

	require.NoError(t, cfg.MergeConfig(strings.NewReader("proxy:\n  http: http://merged:8080\n")))
	require.Equal(t, &model.Proxy{HTTP: "http://merged:8080", NoProxy: []string{}}, cfg.GetProxies())

	require.NoError(t, cfg.ReadConfig(strings.NewReader("proxy:\n  http: http://read:8080\n")))
	require.Equal(t, &model.Proxy{HTTP: "http://read:8080", NoProxy: []string{}}, cfg.GetProxies())
}

func TestGetProxiesConcurrent(t *testing.T) {
	cfg := NewNodeTreeConfig("test", model.CoreSchema)
	cfg.SetEnvPrefix("")
	cfg.SetDefault("fips.enabled", false)
	cfg.SetDefault("proxy.http", "")
	cfg.SetDefault("proxy.https", "")
	cfg.SetDefault("proxy.no_proxy", []string{})
	cfg.BuildSchema()

	var wg sync.WaitGroup
	const iterations = 200

	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < iterations; i++ {
			if i%2 == 0 {
				cfg.Set("proxy.http", "http://proxy1:8080", model.SourceAgentRuntime)
			} else {
				cfg.Set("proxy.http", "http://proxy2:8080", model.SourceAgentRuntime)
			}
			cfg.Set("fips.enabled", i%3 == 0, model.SourceAgentRuntime)
			cfg.UnsetForSource("fips.enabled", model.SourceAgentRuntime)
		}
	}()

	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				p := cfg.GetProxies()
				if p != nil {
					_ = p.HTTP
				}
			}
		}()
	}

	wg.Wait()
	require.Equal(t, &model.Proxy{HTTP: "http://proxy2:8080", NoProxy: []string{}}, cfg.GetProxies())
}
