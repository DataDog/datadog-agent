// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package apikey resolves the Datadog API key from AWS Secrets Manager when
// DD_API_KEY_SECRET_ARN is set, mirroring the Datadog Lambda extension.
package apikey

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	// Aliased because "arn" is the natural name for the ARN strings handled here.
	awsarn "github.com/aws/aws-sdk-go-v2/aws/arn"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials/ec2rolecreds"
	"github.com/aws/aws-sdk-go-v2/feature/ec2/imds"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"

	"github.com/DataDog/datadog-agent/pkg/config/model"
	httputils "github.com/DataDog/datadog-agent/pkg/util/http"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// SecretARNEnvVar names the Secrets Manager secret that holds the API key.
// When set, it takes precedence over DD_API_KEY.
const SecretARNEnvVar = "DD_API_KEY_SECRET_ARN"

const (
	fetchTimeout = 10 * time.Second
	// attemptTimeout caps each Secrets Manager request, so a stalled connection
	// fails that attempt and leaves room in fetchTimeout for a retry (the SDK
	// waits up to 2s before the second attempt).
	attemptTimeout = 3 * time.Second
	imdsTimeout    = 2 * time.Second

	// A failed fetch is permanent on a Lambda MicroVM, where it is captured in
	// the snapshot, so the SDK retries throttling, 5xx and network errors.
	maxAttempts = 3

	// Keys looked up, in order, when the secret is a JSON object. dd_api_key is
	// the Lambda extension's convention; apiKey is the field used by AWS's
	// managed rotation for Datadog API key secrets.
	jsonKeyDDAPIKey = "dd_api_key"
	jsonKeyAPIKey   = "apiKey"
)

// Apply sets api_key from the secret named by DD_API_KEY_SECRET_ARN, on an AWS
// Lambda MicroVM only. It does nothing when the variable is unset. Elsewhere it
// warns that the variable is ignored and never contacts AWS. When the fetch
// fails it logs an error and leaves api_key unchanged, so the Agent behaves as
// it does with DD_API_KEY alone: it uses DD_API_KEY if that is set and runs
// without a key otherwise.
func Apply(ctx context.Context, cfg model.Config, onMicroVM bool) {
	// Check before building the fetcher: creating the Agent transport has
	// process-wide side effects (it opens sslkeylogfile once).
	if strings.TrimSpace(os.Getenv(SecretARNEnvVar)) == "" {
		return
	}
	if !onMicroVM {
		// serverless-init logs at error by default, so a warning would be
		// hidden; with no key to fall back to, this is why telemetry is off.
		if strings.TrimSpace(cfg.GetString("api_key")) == "" {
			log.Errorf("%s is ignored: it is only supported on AWS Lambda MicroVM; no API key, so trace and metric collection are disabled", SecretARNEnvVar)
		} else {
			log.Warnf("%s is ignored: it is only supported on AWS Lambda MicroVM", SecretARNEnvVar)
		}
		return
	}
	apply(ctx, cfg, defaultFetcher(cfg))
}

func apply(ctx context.Context, cfg model.ReaderWriter, f fetcher) {
	arn := strings.TrimSpace(os.Getenv(SecretARNEnvVar))
	if arn == "" {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()

	key, err := f.fetch(ctx, arn)
	if err != nil {
		log.Error(fetchErrorMessage(err, cfg))
		return
	}
	cfg.Set("api_key", key, model.SourceAgentRuntime)
	log.Debugf("Using the API key from the secret in %s", SecretARNEnvVar)
}

// fetchErrorMessage reports a failed fetch and what the Agent does instead.
func fetchErrorMessage(err error, cfg model.Reader) string {
	next := "using DD_API_KEY instead"
	if strings.TrimSpace(cfg.GetString("api_key")) == "" {
		next = "no API key, so trace and metric collection are disabled"
	}
	return fmt.Sprintf("Could not read the API key from %s: %v; %s", SecretARNEnvVar, err, next)
}

// parseSecretARN returns the region of a Secrets Manager secret ARN.
func parseSecretARN(s string) (region string, err error) {
	a, err := awsarn.Parse(s)
	if err != nil || a.Partition == "" || a.Service != "secretsmanager" || a.Region == "" ||
		!strings.HasPrefix(a.Resource, "secret:") || a.Resource == "secret:" {
		return "", errors.New("not a Secrets Manager secret ARN (arn:<partition>:secretsmanager:<region>:<account>:secret:<name>)")
	}
	return a.Region, nil
}

type fetcher struct {
	// client reaches Secrets Manager; imds provides the instance role's
	// credentials when the environment has none.
	client *http.Client
	imds   *imds.Client
	// clientOptions are applied to the Secrets Manager client after the
	// defaults; tests use them to set the endpoint and credentials.
	clientOptions []func(*secretsmanager.Options)
}

func defaultFetcher(cfg model.Reader) fetcher {
	return fetcher{
		// The Agent's transport applies its proxy and TLS settings, which
		// loadEarlyConfig has already read.
		client: &http.Client{Timeout: attemptTimeout, Transport: httputils.CreateHTTPTransport(cfg)},
		imds:   newIMDSClient(""),
	}
}

// newIMDSClient reads the instance role's credentials, which is how a Lambda
// MicroVM provides them. IMDS is link-local, so it never goes through a proxy,
// and IMDSv1 is disabled because the MicroVM metadata service rejects it with
// 401. An empty endpoint means the default 169.254.169.254.
func newIMDSClient(endpoint string) *imds.Client {
	return imds.New(imds.Options{
		Endpoint:       endpoint,
		HTTPClient:     &http.Client{Timeout: imdsTimeout, Transport: &http.Transport{}},
		EnableFallback: aws.FalseTernary,
	})
}

func (f fetcher) fetch(ctx context.Context, arn string) (string, error) {
	region, err := parseSecretARN(arn)
	if err != nil {
		return "", err
	}
	cfg, err := config.LoadDefaultConfig(ctx,
		config.WithRegion(region),
		config.WithHTTPClient(f.client),
		config.WithRetryMaxAttempts(maxAttempts),
		config.WithEC2RoleCredentialOptions(func(o *ec2rolecreds.Options) { o.Client = f.imds }),
	)
	if err != nil {
		return "", fmt.Errorf("loading the AWS configuration: %w", err)
	}
	out, err := secretsmanager.NewFromConfig(cfg, f.clientOptions...).GetSecretValue(ctx,
		&secretsmanager.GetSecretValueInput{SecretId: aws.String(arn)})
	if err != nil {
		return "", err
	}
	if out.SecretString == nil {
		return "", errors.New("the secret has no SecretString (binary secrets are not supported)")
	}
	key, err := extractAPIKey(*out.SecretString)
	if err != nil {
		return "", err
	}
	if key == "" {
		return "", errors.New("the secret is empty")
	}
	return key, nil
}

// extractAPIKey returns the API key held in a secret string: the dd_api_key or
// apiKey field of a JSON object, else the whole string. Unlike the Lambda
// extension, a JSON object with neither field is an error rather than a key, so
// it cannot replace a valid DD_API_KEY with a key the intake rejects. For the
// same reason, a secret that starts like JSON but is not a JSON object (a typo,
// an array, a quoted string) is an error rather than a plain-text key.
func extractAPIKey(secret string) (string, error) {
	secret = strings.TrimSpace(secret)
	if !strings.HasPrefix(secret, "{") && !strings.HasPrefix(secret, "[") && !strings.HasPrefix(secret, `"`) {
		return secret, nil
	}
	var fields map[string]any
	if err := json.Unmarshal([]byte(secret), &fields); err != nil {
		return "", fmt.Errorf("the secret looks like JSON but is not a valid JSON object: %w", err)
	}
	for _, k := range []string{jsonKeyDDAPIKey, jsonKeyAPIKey} {
		// Skip blank values, so an empty dd_api_key does not hide apiKey.
		if v, ok := fields[k].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v), nil
		}
	}
	return "", fmt.Errorf("the secret is a JSON object without a non-empty %q or %q string field", jsonKeyDDAPIKey, jsonKeyAPIKey)
}
