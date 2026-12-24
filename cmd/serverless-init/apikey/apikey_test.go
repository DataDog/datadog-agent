// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package apikey

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/config/model"
	pkglog "github.com/DataDog/datadog-agent/pkg/util/log"
)

const testARN = "arn:aws:secretsmanager:us-east-2:123456789012:secret:dd-api-key-AbCdEf"

// fakeSecretsManager answers GetSecretValue with each response in turn,
// repeating the last one, and records the last request it received.
type fakeSecretsManager struct {
	*httptest.Server
	mu        sync.Mutex
	responses []fakeResponse
	calls     int
	last      *http.Request
	lastBody  []byte
}

type fakeResponse struct {
	status int
	body   string
}

func newFakeSecretsManager(t *testing.T, responses ...fakeResponse) *fakeSecretsManager {
	t.Helper()
	f := &fakeSecretsManager{responses: responses}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		resp := f.responses[min(f.calls, len(f.responses)-1)]
		f.calls++
		f.last, f.lastBody = r.Clone(context.Background()), body
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		w.WriteHeader(resp.status)
		_, _ = w.Write([]byte(resp.body))
	}))
	t.Cleanup(f.Close)
	return f
}

func ok(secret string) fakeResponse {
	b, _ := json.Marshal(map[string]string{"SecretString": secret})
	return fakeResponse{http.StatusOK, string(b)}
}

// isolateAWSEnv keeps the developer's AWS environment and files out of the
// SDK's default credential chain.
func isolateAWSEnv(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	for _, k := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "AWS_PROFILE",
		"AWS_DEFAULT_PROFILE", "AWS_REGION", "AWS_DEFAULT_REGION", "AWS_ROLE_ARN", "AWS_WEB_IDENTITY_TOKEN_FILE",
		"AWS_CONTAINER_CREDENTIALS_FULL_URI", "AWS_CONTAINER_CREDENTIALS_RELATIVE_URI", "AWS_ENDPOINT_URL",
		"AWS_ENDPOINT_URL_SECRETS_MANAGER"} {
		t.Setenv(k, "")
	}
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(dir, "config"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(dir, "credentials"))
}

// endpointOnly points the client at the fake and removes retry backoff, but
// leaves credentials to the default chain.
func endpointOnly(url string) func(*secretsmanager.Options) {
	return func(o *secretsmanager.Options) {
		o.BaseEndpoint = aws.String(url)
		o.Retryer = retry.AddWithMaxBackoffDelay(o.Retryer, 0)
	}
}

func testFetcher(t *testing.T, url string) fetcher {
	t.Helper()
	isolateAWSEnv(t)
	return fetcher{
		client: http.DefaultClient,
		imds:   newIMDSClient(unreachableIMDS(t)),
		clientOptions: []func(*secretsmanager.Options){
			endpointOnly(url),
			func(o *secretsmanager.Options) {
				o.Credentials = credentials.NewStaticCredentialsProvider("AKIDEXAMPLE", "secret", "token")
			},
		},
	}
}

// unreachableIMDS fails the test if the SDK falls through to IMDS.
func unreachableIMDS(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected IMDS request: %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestFetchSendsSignedGetSecretValue(t *testing.T) {
	sm := newFakeSecretsManager(t, ok("abcdef0123456789"))

	key, err := testFetcher(t, sm.URL).fetch(context.Background(), testARN)

	require.NoError(t, err)
	assert.Equal(t, "abcdef0123456789", key)
	assert.Equal(t, http.MethodPost, sm.last.Method)
	assert.Equal(t, "secretsmanager.GetSecretValue", sm.last.Header.Get("X-Amz-Target"))
	assert.Equal(t, "token", sm.last.Header.Get("X-Amz-Security-Token"))
	auth := sm.last.Header.Get("Authorization")
	assert.Contains(t, auth, "Credential=AKIDEXAMPLE/")
	assert.Contains(t, auth, "/us-east-2/secretsmanager/aws4_request", "region comes from the ARN")
	assert.JSONEq(t, `{"SecretId":"`+testARN+`"}`, string(sm.lastBody))
}

func TestExtractAPIKey(t *testing.T) {
	for name, tc := range map[string]struct{ secret, want string }{
		"plain text":                  {"abcdef0123456789", "abcdef0123456789"},
		"plain text with newline":     {"abcdef0123456789\n", "abcdef0123456789"},
		"digits only":                 {"0123456789", "0123456789"},
		"json dd_api_key":             {`{"dd_api_key":"from-dd"}`, "from-dd"},
		"json apiKey":                 {`{"apiKey":"from-rotation"}`, "from-rotation"},
		"json prefers dd_api_key":     {`{"apiKey":"second","dd_api_key":"first"}`, "first"},
		"json skips blank dd_api_key": {`{"dd_api_key":" ","apiKey":"from-rotation"}`, "from-rotation"},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := extractAPIKey(tc.secret)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
	for name, secret := range map[string]string{
		"json without a known field": `{"api_key":"x"}`,
		"json with a non-string key": `{"dd_api_key":123}`,
		"json with only blank keys":  `{"dd_api_key":"","apiKey":" "}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := extractAPIKey(secret)
			assert.ErrorContains(t, err, "JSON object without")
		})
	}
	for name, secret := range map[string]string{
		"json with a trailing comma": `{"dd_api_key":"abc",}`,
		"json string":                `"abc"`,
		"json array":                 `["abc"]`,
		"json after whitespace":      "  {\"dd_api_key\": abc}\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := extractAPIKey(secret)
			assert.ErrorContains(t, err, "not a valid JSON object")
		})
	}
}

func TestFetchRetries(t *testing.T) {
	for name, tc := range map[string]struct {
		first     fakeResponse
		wantCalls int
	}{
		"a 5xx":      {fakeResponse{http.StatusServiceUnavailable, `{"__type":"InternalServiceError"}`}, 2},
		"throttling": {fakeResponse{http.StatusBadRequest, `{"__type":"ThrottlingException","message":"Rate exceeded"}`}, 2},
	} {
		t.Run("retries "+name, func(t *testing.T) {
			sm := newFakeSecretsManager(t, tc.first, ok("from-secret"))
			key, err := testFetcher(t, sm.URL).fetch(context.Background(), testARN)
			require.NoError(t, err)
			assert.Equal(t, "from-secret", key)
			assert.Equal(t, tc.wantCalls, sm.calls)
		})
	}
	t.Run("does not retry a permanent error", func(t *testing.T) {
		sm := newFakeSecretsManager(t, fakeResponse{http.StatusBadRequest, `{"__type":"AccessDeniedException","message":"not authorized"}`}, ok("x"))
		_, err := testFetcher(t, sm.URL).fetch(context.Background(), testARN)
		assert.ErrorContains(t, err, "AccessDeniedException")
		assert.Equal(t, 1, sm.calls)
	})
	t.Run("gives up after maxAttempts", func(t *testing.T) {
		sm := newFakeSecretsManager(t, fakeResponse{http.StatusInternalServerError, `{"__type":"InternalServiceError"}`})
		_, err := testFetcher(t, sm.URL).fetch(context.Background(), testARN)
		assert.ErrorContains(t, err, "InternalServiceError")
		assert.Equal(t, maxAttempts, sm.calls)
	})
}

// TestApplyRetriesAStalledRequest checks that a hung request does not use up
// the whole fetch budget: the default client's per-attempt timeout ends it, and
// the retry gets the key.
func TestApplyRetriesAStalledRequest(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Reading the body lets the server notice when the client hangs up.
		_, _ = io.ReadAll(r.Body)
		mu.Lock()
		calls++
		first := calls == 1
		mu.Unlock()
		if first {
			<-r.Context().Done()
			return
		}
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		_, _ = w.Write([]byte(ok("from-secret").body))
	}))
	t.Cleanup(srv.Close)
	t.Setenv(SecretARNEnvVar, testARN)
	cfg := configmock.New(t)
	f := testFetcher(t, srv.URL)
	f.client = defaultFetcher(cfg).client

	apply(context.Background(), cfg, f)

	assert.Equal(t, "from-secret", cfg.GetString("api_key"))
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, 2, calls)
}

func TestFetchErrors(t *testing.T) {
	t.Run("invalid ARN", func(t *testing.T) {
		_, err := testFetcher(t, "http://unused.invalid").fetch(context.Background(), "dd-api-key")
		assert.ErrorContains(t, err, "not a Secrets Manager secret ARN")
	})
	t.Run("binary secret", func(t *testing.T) {
		sm := newFakeSecretsManager(t, fakeResponse{http.StatusOK, `{"SecretBinary":"AAEC"}`})
		_, err := testFetcher(t, sm.URL).fetch(context.Background(), testARN)
		assert.ErrorContains(t, err, "no SecretString")
	})
	t.Run("empty secret", func(t *testing.T) {
		sm := newFakeSecretsManager(t, ok("  \n"))
		_, err := testFetcher(t, sm.URL).fetch(context.Background(), testARN)
		assert.ErrorContains(t, err, "empty")
	})
}

func TestApply(t *testing.T) {
	t.Run("unset variable leaves api_key alone", func(t *testing.T) {
		t.Setenv(SecretARNEnvVar, "")
		cfg := configmock.New(t)
		cfg.Set("api_key", "from-dd-api-key", model.SourceFile)
		apply(context.Background(), cfg, testFetcher(t, "http://unused.invalid"))
		assert.Equal(t, "from-dd-api-key", cfg.GetString("api_key"))
	})
	t.Run("secret wins over DD_API_KEY", func(t *testing.T) {
		sm := newFakeSecretsManager(t, ok(`{"dd_api_key":"from-secret"}`))
		t.Setenv(SecretARNEnvVar, testARN)
		cfg := configmock.New(t)
		cfg.Set("api_key", "from-dd-api-key", model.SourceFile)
		apply(context.Background(), cfg, testFetcher(t, sm.URL))
		assert.Equal(t, "from-secret", cfg.GetString("api_key"))
	})
	t.Run("JSON secret without a known field keeps DD_API_KEY", func(t *testing.T) {
		sm := newFakeSecretsManager(t, ok(`{"api_key":"wrong-field"}`))
		t.Setenv(SecretARNEnvVar, testARN)
		cfg := configmock.New(t)
		cfg.Set("api_key", "from-dd-api-key", model.SourceFile)
		apply(context.Background(), cfg, testFetcher(t, sm.URL))
		assert.Equal(t, "from-dd-api-key", cfg.GetString("api_key"))
	})
	t.Run("failed fetch keeps DD_API_KEY", func(t *testing.T) {
		sm := newFakeSecretsManager(t, fakeResponse{http.StatusBadRequest, `{"__type":"ResourceNotFoundException"}`})
		t.Setenv(SecretARNEnvVar, testARN)
		cfg := configmock.New(t)
		cfg.Set("api_key", "from-dd-api-key", model.SourceFile)
		apply(context.Background(), cfg, testFetcher(t, sm.URL))
		assert.Equal(t, "from-dd-api-key", cfg.GetString("api_key"))
	})
	t.Run("ignored outside a MicroVM", func(t *testing.T) {
		t.Setenv(SecretARNEnvVar, testARN)
		cfg := configmock.New(t)
		cfg.Set("api_key", "from-dd-api-key", model.SourceFile)
		Apply(context.Background(), cfg, false)
		assert.Equal(t, "from-dd-api-key", cfg.GetString("api_key"))
	})
}

// serverless-init logs at error unless DD_LOG_LEVEL is set, so the off-MicroVM
// message must be an error when it explains why there is no API key.
func TestApplyOutsideMicroVMLogsAtDefaultLevel(t *testing.T) {
	for name, tc := range map[string]struct {
		apiKey  string
		visible bool
	}{
		"no API key":        {"", true},
		"DD_API_KEY is set": {"from-dd-api-key", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(SecretARNEnvVar, testARN)
			cfg := configmock.New(t)
			cfg.Set("api_key", tc.apiKey, model.SourceFile)

			var logs bytes.Buffer
			logger, err := pkglog.LoggerFromWriterWithMinLevelAndLvlMsgFormat(&logs, pkglog.ErrorLvl)
			require.NoError(t, err)
			pkglog.SetupLogger(logger, "error")
			t.Cleanup(func() { pkglog.SetupLogger(pkglog.Default(), "off") })

			Apply(context.Background(), cfg, false)

			assert.Equal(t, tc.visible, strings.Contains(logs.String(), SecretARNEnvVar+" is ignored"), "logs: %s", logs.String())
		})
	}
}

func TestFetchErrorMessage(t *testing.T) {
	err := errors.New("AccessDeniedException")
	cfg := configmock.New(t)
	assert.Equal(t, "Could not read the API key from DD_API_KEY_SECRET_ARN: AccessDeniedException; no API key, so trace and metric collection are disabled",
		fetchErrorMessage(err, cfg))

	cfg.Set("api_key", "from-dd-api-key", model.SourceFile)
	assert.Equal(t, "Could not read the API key from DD_API_KEY_SECRET_ARN: AccessDeniedException; using DD_API_KEY instead",
		fetchErrorMessage(err, cfg))
}

func TestParseSecretARN(t *testing.T) {
	for arn, wantRegion := range map[string]string{
		testARN: "us-east-2",
		"arn:aws-cn:secretsmanager:cn-north-1:123456789012:secret:k":        "cn-north-1",
		"arn:aws-us-gov:secretsmanager:us-gov-west-1:123456789012:secret:k": "us-gov-west-1",
		"arn:aws:secretsmanager:us-east-1:123456789012:secret:team/dd-key":  "us-east-1",
	} {
		region, err := parseSecretARN(arn)
		require.NoError(t, err, arn)
		assert.Equal(t, wantRegion, region, arn)
	}

	for name, bad := range map[string]string{
		"empty":             "",
		"not an ARN":        "dd-api-key",
		"too few sections":  "arn:aws:secretsmanager:us-east-1:123456789012",
		"only colons":       "::::::",
		"empty partition":   "arn::secretsmanager:us-east-1:123456789012:secret:k",
		"other service":     "arn:aws:ssm:us-east-1:123456789012:secret:k",
		"empty region":      "arn:aws:secretsmanager::123456789012:secret:k",
		"not a secret":      "arn:aws:secretsmanager:us-east-1:123456789012:other:k",
		"no resource name":  "arn:aws:secretsmanager:us-east-1:123456789012:secret:",
		"no resource colon": "arn:aws:secretsmanager:us-east-1:123456789012:secret",
	} {
		_, err := parseSecretARN(bad)
		assert.ErrorContains(t, err, "not a Secrets Manager secret ARN", name)
	}
}

// fakeIMDS serves the instance role's credentials. With v2Only it behaves like
// the MicroVM metadata service: a request without the IMDSv2 token gets 401.
// Otherwise the token endpoint returns 403, as on a host without IMDSv2, and
// metadata is served without a token. It counts metadata requests.
func fakeIMDS(t *testing.T, v2Only bool) (string, *int) {
	t.Helper()
	var mu sync.Mutex
	metadataCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && r.URL.Path == "/latest/api/token" {
			if !v2Only {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			w.Header().Set("X-Aws-Ec2-Metadata-Token-Ttl-Seconds", "21600")
			_, _ = w.Write([]byte("imds-token"))
			return
		}
		mu.Lock()
		metadataCalls++
		mu.Unlock()
		if v2Only && r.Header.Get("X-Aws-Ec2-Metadata-Token") != "imds-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/latest/meta-data/iam/security-credentials/":
			_, _ = w.Write([]byte("execution_role"))
		case "/latest/meta-data/iam/security-credentials/execution_role":
			_, _ = w.Write([]byte(`{"Code":"Success","Type":"AWS-HMAC","AccessKeyId":"ASIAEXAMPLE","SecretAccessKey":"s3cr3t","Token":"session","Expiration":"2099-01-01T00:00:00Z"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL, &metadataCalls
}

func TestFetchUsesInstanceRoleOverIMDSv2(t *testing.T) {
	isolateAWSEnv(t)
	imdsURL, _ := fakeIMDS(t, true)
	sm := newFakeSecretsManager(t, ok("from-secret"))
	f := fetcher{client: http.DefaultClient, imds: newIMDSClient(imdsURL), clientOptions: []func(*secretsmanager.Options){endpointOnly(sm.URL)}}

	key, err := f.fetch(context.Background(), testARN)

	require.NoError(t, err)
	assert.Equal(t, "from-secret", key)
	assert.Contains(t, sm.last.Header.Get("Authorization"), "Credential=ASIAEXAMPLE/")
	assert.Equal(t, "session", sm.last.Header.Get("X-Amz-Security-Token"))
}

func TestFetchNeverFallsBackToIMDSv1(t *testing.T) {
	isolateAWSEnv(t)
	imdsURL, metadataCalls := fakeIMDS(t, false)
	sm := newFakeSecretsManager(t, ok("from-secret"))
	f := fetcher{client: http.DefaultClient, imds: newIMDSClient(imdsURL), clientOptions: []func(*secretsmanager.Options){endpointOnly(sm.URL)}}

	_, err := f.fetch(context.Background(), testARN)

	assert.Error(t, err)
	assert.Zero(t, *metadataCalls, "metadata must not be read without an IMDSv2 token")
	assert.Zero(t, sm.calls)
}

func TestFetchPrefersEnvironmentCredentials(t *testing.T) {
	isolateAWSEnv(t)
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIDENV")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "envsecret")
	sm := newFakeSecretsManager(t, ok("from-secret"))
	f := fetcher{client: http.DefaultClient, imds: newIMDSClient(unreachableIMDS(t)), clientOptions: []func(*secretsmanager.Options){endpointOnly(sm.URL)}}

	_, err := f.fetch(context.Background(), testARN)

	require.NoError(t, err)
	assert.Contains(t, sm.last.Header.Get("Authorization"), "Credential=AKIDENV/")
}

func TestDefaultFetcherUsesAgentProxy(t *testing.T) {
	cfg := configmock.New(t)
	cfg.Set("proxy.https", "http://proxy.example:3128", model.SourceFile)

	transport, ok := defaultFetcher(cfg).client.Transport.(*http.Transport)
	require.True(t, ok)
	req, err := http.NewRequest(http.MethodPost, "https://secretsmanager.us-east-2.amazonaws.com/", nil)
	require.NoError(t, err)
	proxyURL, err := transport.Proxy(req)
	require.NoError(t, err)
	require.NotNil(t, proxyURL)
	assert.Equal(t, "proxy.example:3128", proxyURL.Host)
}
