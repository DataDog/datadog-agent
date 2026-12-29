// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package resolver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"runtime"
	"strings"

	"github.com/go-viper/mapstructure/v2"

	"github.com/DataDog/datadog-agent/pkg/config/model"
	par "github.com/DataDog/datadog-agent/pkg/privateactionrunner"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/config"
	log "github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/logging"
	connlib "github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/connection"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/httpdomain"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/privateconnection"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/runnerkey"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/types"
	privateactionspb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/privateactionrunner/privateactions"
)

const (
	maxCredentialsFileSize = 1 * 1024 * 1024 // 1 MB
)

// File-derived values and paths must never appear in these errors: they are returned to the backend.
var (
	errCredentialFileNotFound     = errors.New("credentials file not found")
	errCredentialFilePermission   = errors.New("permission denied reading credentials file")
	errCouldNotOpenCredentialFile = errors.New("could not open credentials file")
	errCouldNotReadCredentialFile = errors.New("could not read credentials file")
	errCredentialFileInvalidJSON  = errors.New("credentials file is not valid JSON")
)

type PrivateCredentialResolver interface {
	ResolveCredentials(ctx context.Context, task *types.Task) (*privateconnection.PrivateCredentials, error)
}

// Only exact FQNs and trailing integration/sub-bundle wildcards are supported.
var actionPattern = regexp.MustCompile(`^com\.datadoghq\.[A-Za-z0-9_-]+(?:\.[A-Za-z0-9_-]+)*\.(?:[A-Za-z0-9_-]+|\*)$`)

func allowsAction(task *types.Task, patterns []string) bool {
	if patterns == nil {
		return true
	}
	fqn := task.GetFQN()
	if !actionPattern.MatchString(fqn) || strings.Contains(fqn, "*") || strings.Contains(task.Data.Attributes.Name, ".") {
		return false
	}
	return config.NewActionsAllowlist(patterns).IsActionAllowed(task.Data.Attributes.BundleID, task.Data.Attributes.Name)
}

type privateCredentialResolver struct {
	config  model.Reader
	keyring *runnerkey.Keyring
}

type PrivateConnectionConfig struct {
	AuthType    privateconnection.AuthType `json:"auth_type"`
	Credentials []Credential               `json:"credentials"`
}

type Credential struct {
	TokenName  string `json:"tokenName,omitempty"`
	TokenValue string `json:"tokenValue,omitempty"`
	Username   string `json:"username,omitempty"`
	Password   string `json:"password,omitempty"`
}

// NewPrivateCredentialResolver validates configured credentials and retains the
// live config so subsequent tasks pick up secret refreshes. A nil config supports
// connections that do not reference runner credentials. keyring opens secrets
// Datadog seals to the runner encryption key; it is nil for runners without one.
func NewPrivateCredentialResolver(config model.Reader, keyring *runnerkey.Keyring) (PrivateCredentialResolver, error) {
	if config != nil {
		if _, err := readCredentialValues(config); err != nil {
			return nil, err
		}
	}
	return &privateCredentialResolver{config: config, keyring: keyring}, nil
}

func readCredentialValues(config model.Reader) (map[string]par.CredentialConfig, error) {
	values := make(map[string]par.CredentialConfig)
	decoder, err := mapstructure.NewDecoder(&mapstructure.DecoderConfig{
		Result:      &values,
		ErrorUnused: true,
		DecodeNil:   true,
		// A null policy must not become an omitted (unrestricted) policy. Also
		// avoid the config helper's weak conversions of scalars into lists.
		DecodeHook: func(from, to reflect.Value) (any, error) {
			if to.Type() == reflect.TypeFor[[]string]() && (from.Kind() != reflect.Slice || from.IsNil()) {
				return nil, errors.New("credential restrictions must be non-null lists")
			}
			return from.Interface(), nil
		},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to decode %s", par.CredentialsValues)
	}
	if err := decoder.Decode(config.Get(par.CredentialsValues)); err != nil {
		// Decoder errors can contain secret values; do not expose them to callers.
		return nil, fmt.Errorf("failed to decode %s", par.CredentialsValues)
	}
	for _, credential := range values {
		if err := httpdomain.ValidatePatterns(credential.AllowedHTTPDomains); err != nil {
			return nil, fmt.Errorf("invalid allowed_http_domains in %s: expected hostnames, IP addresses, or *.domain patterns", par.CredentialsValues)
		}
		for _, pattern := range credential.AllowedActions {
			if !actionPattern.MatchString(pattern) {
				return nil, fmt.Errorf("invalid allowed_actions in %s: expected an action FQN or a trailing integration/sub-bundle wildcard", par.CredentialsValues)
			}
		}
	}
	return values, nil
}

// ResolveCredentials checks restrictions against the verified task before returning secrets.
func (p *privateCredentialResolver) ResolveCredentials(ctx context.Context, task *types.Task) (*privateconnection.PrivateCredentials, error) {
	if task == nil || task.Data.Attributes == nil {
		return nil, errors.New("missing task for credential resolution")
	}
	connInfo := task.Data.Attributes.ConnectionInfo
	if connInfo == nil {
		return nil, nil
	}
	for _, token := range connInfo.GetTokens() {
		if token == nil || len(token.GetNameSegments()) == 0 {
			return nil, errors.New("connection token and its name must not be empty")
		}
	}
	tokens, details := privateconnection.ExtractConnectionDetails(connInfo)
	switch connInfo.CredentialsType {
	case privateactionspb.CredentialsType_TOKEN_AUTH:
		credentialTokens, err := resolveTokenAuthTokens(ctx, tokens)
		if err != nil {
			return nil, err
		}
		return &privateconnection.PrivateCredentials{
			Tokens:      credentialTokens,
			Type:        privateconnection.TokenAuthType,
			HttpDetails: details,
		}, nil
	case privateactionspb.CredentialsType_BASIC_AUTH:
		if len(connInfo.GetTokensV2()) > 0 {
			refreshTokens, tokensV2 := splitOAuth2RefreshTokens(connInfo.GetTokensV2())
			if len(refreshTokens) > 0 {
				return nil, errInvalidOAuth2Refresh
			}
			resolvedTokens, err := p.resolveConnectionTokensV2(ctx, tokensV2, task)
			if err != nil {
				return nil, err
			}
			tokens, details = privateconnection.ExtractConnectionDetails(&privateactionspb.ConnectionInfo{Tokens: resolvedTokens})
			credentialTokens, err := resolveTokenAuthTokens(ctx, tokens)
			if err != nil {
				return nil, err
			}
			return &privateconnection.PrivateCredentials{Tokens: credentialTokens, Type: privateconnection.BasicAuthType, HttpDetails: details}, nil
		}
		credentialTokens, err := resolveBasicAuthTokens(ctx, tokens)
		if err != nil {
			return nil, err
		}
		return &privateconnection.PrivateCredentials{
			Tokens:      credentialTokens,
			Type:        privateconnection.BasicAuthType,
			HttpDetails: details,
		}, nil
	case privateactionspb.CredentialsType_CONNECTION_TOKENS_V2:
		refreshTokens, tokensV2 := splitOAuth2RefreshTokens(connInfo.GetTokensV2())
		resolvedTokens, err := p.resolveConnectionTokensV2(ctx, tokensV2, task)
		if err != nil {
			return nil, err
		}
		refresh, err := p.resolveOAuth2Refresh(ctx, refreshTokens)
		if err != nil {
			return nil, err
		}
		tokens, details = privateconnection.ExtractConnectionDetails(&privateactionspb.ConnectionInfo{Tokens: resolvedTokens})
		credentialTokens, err := resolveTokenAuthTokens(ctx, tokens)
		if err != nil {
			return nil, err
		}
		return &privateconnection.PrivateCredentials{Tokens: credentialTokens, Type: privateconnection.TokenAuthType, HttpDetails: details, OAuth2Refresh: refresh}, nil
	}
	return nil, fmt.Errorf("unsupported credential type: %s", connInfo.CredentialsType)
}

func (p *privateCredentialResolver) resolveConnectionTokensV2(ctx context.Context, tokens []*privateactionspb.ConnectionTokenV2, task *types.Task) ([]*privateactionspb.ConnectionToken, error) {
	resolved := make([]*privateactionspb.ConnectionToken, 0, len(tokens))
	var domainRestrictions [][]string
	var credentialValues map[string]par.CredentialConfig
	for _, token := range tokens {
		if token == nil || len(token.GetNameSegments()) == 0 {
			return nil, errors.New("connection token and its name must not be empty")
		}
		var value string
		switch source := token.GetSource().(type) {
		case *privateactionspb.ConnectionTokenV2_PlainText_:
			value = source.PlainText.GetValue()
		case *privateactionspb.ConnectionTokenV2_RunnerCredential_:
			if p.config == nil {
				return nil, errors.New("runner credential configuration is unavailable")
			}
			key := source.RunnerCredential.GetKey()
			if key == "" {
				return nil, fmt.Errorf("runner credential key for connection token %q must not be empty", connlib.GetName(token))
			}
			// Read once per task so all tokens use the same config snapshot.
			if credentialValues == nil {
				var err error
				credentialValues, err = readCredentialValues(p.config)
				if err != nil {
					return nil, err
				}
			}
			credential, found := credentialValues[key]
			if !found {
				return nil, fmt.Errorf("could not resolve connection token %q: requested runner credential is not available", connlib.GetName(token))
			}
			if !allowsAction(task, credential.AllowedActions) {
				return nil, fmt.Errorf("runner credential %q is not allowed for action %q", key, task.GetFQN())
			}
			if credential.AllowedHTTPDomains != nil {
				domainRestrictions = append(domainRestrictions, credential.AllowedHTTPDomains)
			}
			value = credential.Value
		case *privateactionspb.ConnectionTokenV2_Sealed_:
			opened, err := p.openSealedToken(ctx, source.Sealed)
			if err != nil {
				return nil, fmt.Errorf("could not resolve connection token %q: %w", connlib.GetName(token), err)
			}
			value = opened
		default:
			return nil, fmt.Errorf("unsupported source for connection token %q", connlib.GetName(token))
		}
		resolved = append(resolved, privateconnection.NewPlainTextToken(token.GetNameSegments(), value))
	}
	if len(domainRestrictions) > 0 {
		target, err := httpDestination(task, resolved)
		if err != nil {
			// URLs and connection details may contain secrets.
			return nil, errors.New("cannot authorize runner credential: invalid HTTP destination")
		}
		for _, domains := range domainRestrictions {
			if !httpdomain.AllowsURL(domains, target) {
				return nil, errors.New("request domain is not allowed by runner credential policy")
			}
		}
	}
	return resolved, nil
}

// openSealedToken opens a secret Datadog sealed to the runner encryption key.
// Errors never include the plaintext.
func (p *privateCredentialResolver) openSealedToken(ctx context.Context, sealed *privateactionspb.ConnectionTokenV2_Sealed) (string, error) {
	if keyType := sealed.GetKeyType(); keyType != privateactionspb.ConnectionTokenV2_Sealed_RUNNER_ENCRYPTION_KEY {
		return "", fmt.Errorf("unsupported sealed key type %s", keyType)
	}
	if p.keyring == nil {
		return "", errors.New("secret is sealed to a runner encryption key, but this runner has no encryption key")
	}
	key, err := p.keyring.Lookup(ctx, sealed.GetKeyId())
	if err != nil {
		return "", err
	}
	plaintext, err := key.Open(sealed.GetEncryptedValue())
	if err != nil {
		return "", err
	}
	return string(plaintext), nil
}

// httpDestination reads only the verified payload. It does not constrain
// redirects or any later HTTP execution behavior.
func httpDestination(task *types.Task, tokens []*privateactionspb.ConnectionToken) (*url.URL, error) {
	attributes := task.Data.Attributes
	if attributes.BundleID != "com.datadoghq.http" {
		return nil, errors.New("domain restrictions require an HTTP action")
	}
	switch attributes.Name {
	case "request", "getChecksumFromURL":
		target, _ := attributes.Inputs["url"].(string)
		return url.Parse(target)
	case "testConnection":
		// Connection tests construct their URL from the connection details.
	default:
		return nil, errors.New("HTTP action does not support domain restrictions")
	}
	_, details := privateconnection.ExtractConnectionDetails(&privateactionspb.ConnectionInfo{Tokens: tokens})
	if details.Testing == nil || details.BaseURL == "" {
		return nil, errors.New("missing HTTP connection testing configuration")
	}
	base, err := url.Parse(details.BaseURL)
	if err != nil {
		return nil, err
	}
	return base.Parse(details.Testing.Path)
}

func resolveTokenAuthTokens(ctx context.Context, tokens []*privateactionspb.ConnectionToken) ([]privateconnection.PrivateCredentialsToken, error) {
	credentialTokens := make([]privateconnection.PrivateCredentialsToken, 0)
	for _, token := range tokens {
		tokenName := connlib.GetName(token)
		switch t := token.GetTokenValue().(type) {
		case *privateactionspb.ConnectionToken_PlainText_:
			credentialTokens = append(credentialTokens, privateconnection.PrivateCredentialsToken{
				Name: tokenName, Value: t.PlainText.GetValue(),
			})
		case *privateactionspb.ConnectionToken_FileSecret_:
			secret, err := getSecretFromDockerLocation(ctx, t.FileSecret.GetPath(), tokenName)
			if err != nil {
				return nil, err
			}
			credentialTokens = append(credentialTokens, privateconnection.PrivateCredentialsToken{
				Name: tokenName, Value: secret,
			})
		case *privateactionspb.ConnectionToken_YamlFile_:
			resolved, err := resolveYamlFileToken(ctx, t.YamlFile.GetPath())
			if err != nil {
				return nil, err
			}
			credentialTokens = append(credentialTokens, privateconnection.PrivateCredentialsToken{
				Name: tokenName, Value: resolved,
			})
		default:
			return nil, fmt.Errorf("unsupported on prem token kind: %T", token.GetTokenValue())
		}
	}
	return credentialTokens, nil
}

func resolveYamlFileToken(ctx context.Context, path string) (string, error) {
	data, err := validateAndReadFile(ctx, path)
	if err != nil {
		return "", credentialsFileError(ctx, path, err)
	}
	// TODO: this should probably also do the yaml parsing and validation but for now we're using runtimepb.Credential_TokenCredential_Token which only supports strings
	// so its the responsibility of the action to desarialize the yaml and validate it
	return string(data), nil
}

func resolveBasicAuthTokens(ctx context.Context, tokens []*privateactionspb.ConnectionToken) ([]privateconnection.PrivateCredentialsToken, error) {
	var username string
	var pwdToken *privateactionspb.ConnectionToken
	for _, token := range tokens {
		tokenName := connlib.GetName(token)
		switch tokenName {
		case privateconnection.UsernameTokenName:
			username = token.GetPlainText().GetValue()
		case privateconnection.PasswordTokenName:
			pwdToken = token
		}
	}
	if pwdToken == nil || username == "" {
		return []privateconnection.PrivateCredentialsToken{}, errors.New("no credential found")
	}
	secret, err := getSecretFromDockerLocation(ctx, pwdToken.GetFileSecret().GetPath(), username)
	if err != nil {
		return []privateconnection.PrivateCredentialsToken{}, err
	}
	return []privateconnection.PrivateCredentialsToken{
		{
			Name:  privateconnection.UsernameTokenName,
			Value: username,
		},
		{
			Name:  privateconnection.PasswordTokenName,
			Value: secret,
		},
	}, nil
}

func getSecretFromDockerLocation(
	ctx context.Context,
	dockerSecretPath string,
	secretName string,
) (secret string, err error) {
	privateCredentialConfig, err := loadConnectionCredentials(ctx, dockerSecretPath)
	if err != nil {
		return "", credentialsFileError(ctx, dockerSecretPath, err)
	}
	switch privateCredentialConfig.AuthType {
	case privateconnection.TokenAuthType:
		for _, cred := range privateCredentialConfig.Credentials {
			if cred.TokenName == secretName {
				return cred.TokenValue, nil
			}
		}
	case privateconnection.BasicAuthType:
		for _, cred := range privateCredentialConfig.Credentials {
			if cred.Username == secretName {
				return cred.Password, nil
			}
		}
	default:
		return "", credentialsFileError(ctx, dockerSecretPath, fmt.Errorf("the credential provided in the config file is not supported: auth_type must be %q or %q", privateconnection.TokenAuthType, privateconnection.BasicAuthType))
	}
	log.FromContext(ctx).Warn("credential not found in file", log.String("path", dockerSecretPath), log.String("secretName", secretName))
	return "", nil
}

/**
 * Connection config file format:
 * For token auth:
 * {
 *   "auth_type": "Token Auth",
 *   "credentials": [
 *     {
 *       "tokenName": "your-token-name-1",
 *       "tokenValue": "your-token-value-1"
 *     },
 *     {
 *       "tokenName": "your-token-name-2",
 *       "tokenValue": "your-token-value-2"
 *     }
 *   ]
 * }
 *
 * For Basic Auth:
 * {
 *   "auth_type": "Basic Auth",
 *   "credentials": [
 *     {
 *       "username": "your-username",
 *       "password": "your-password"
 *     }
 *   ]
 * }
 */
func loadConnectionCredentials(ctx context.Context, path string) (config *PrivateConnectionConfig, err error) {
	config = &PrivateConnectionConfig{}

	data, err := validateAndReadFile(ctx, path)
	if err != nil {
		return config, err
	}
	err = json.Unmarshal(data, config)
	if err != nil {
		return config, errCredentialFileInvalidJSON
	}
	return config, nil
}

// errCredentialsFile is returned for every credentials file failure because task
// errors are reported to Datadog and the details describe the runner host.
var errCredentialsFile = errors.New("could not load credentials file; see the Agent log for details")

func credentialsFileError(ctx context.Context, path string, err error) error {
	log.FromContext(ctx).Warn("could not load credentials file", log.String("path", path), log.ErrorField(err))
	return errCredentialsFile
}

func validateAndReadFile(ctx context.Context, path string) ([]byte, error) {
	if path == "" {
		return nil, errors.New("credential file path is empty")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, openCredentialFileError(err)
	}
	defer closeSafely(ctx, file)

	stat, err := file.Stat()
	if err != nil {
		return nil, errCouldNotReadCredentialFile
	}
	// AIX reads directories successfully and returns raw directory entries.
	if runtime.GOOS == "aix" && stat.IsDir() {
		return nil, errCouldNotReadCredentialFile
	}
	if stat.Size() == 0 {
		return nil, errors.New("the credentials file is empty")
	}
	if stat.Size() > maxCredentialsFileSize {
		return nil, fmt.Errorf("the credentials file is too large (maximum %d MB)", maxCredentialsFileSize>>20)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		return nil, errCouldNotReadCredentialFile
	}

	return data, nil
}

func openCredentialFileError(err error) error {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return errCredentialFileNotFound
	case errors.Is(err, fs.ErrPermission):
		return errCredentialFilePermission
	default:
		return errCouldNotOpenCredentialFile
	}
}

func closeSafely(ctx context.Context, closer io.Closer) {
	err := closer.Close()
	if err != nil {
		log.FromContext(ctx).Warn("failed to close credentials file safely")
	}
}
