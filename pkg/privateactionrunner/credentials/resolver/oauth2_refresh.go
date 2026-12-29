// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package resolver

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"time"

	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/encryptioncontext"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/privateconnection"
	privateactionspb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/privateactionrunner/privateactions"
)

const (
	oauth2RefreshGroupName         = "oauth2_refresh"
	oauth2RefreshVersion           = "1"
	defaultOAuth2AccessTokenField  = "access_token"
	oauth2RefreshResultKeyGroup    = "result_key"
	oauth2RefreshResultKeyType     = "key_type"
	oauth2RefreshResultKeyPublic   = "public_key"
	oauth2RefreshVersionName       = "version"
	oauth2RefreshGrantTypeName     = "grant_type"
	oauth2RefreshTokenURLName      = "token_url"
	oauth2RefreshClientIDName      = "client_id"
	oauth2RefreshScopeName         = "scope"
	oauth2RefreshClientAuthName    = "client_auth"
	oauth2RefreshClientSecretName  = "client_secret"
	oauth2RefreshRefreshTokenName  = "refresh_token"
	oauth2RefreshNotAfterName      = "not_after"
	oauth2RefreshAccessTokenFields = "access_token_field"
)

// errInvalidOAuth2Refresh never names a value, since the group holds secrets.
var errInvalidOAuth2Refresh = errors.New("the connection's OAuth2 refresh configuration is invalid")

// oauth2RefreshSecrets must come sealed to the runner key, never in plain text.
var oauth2RefreshSecrets = map[string]bool{
	oauth2RefreshClientSecretName: true,
	oauth2RefreshRefreshTokenName: true,
}

var oauth2RefreshPlainValues = map[string]bool{
	oauth2RefreshVersionName:                                         true,
	oauth2RefreshGrantTypeName:                                       true,
	oauth2RefreshTokenURLName:                                        true,
	oauth2RefreshClientIDName:                                        true,
	oauth2RefreshScopeName:                                           true,
	oauth2RefreshClientAuthName:                                      true,
	oauth2RefreshNotAfterName:                                        true,
	oauth2RefreshAccessTokenFields:                                   true,
	oauth2RefreshResultKeyGroup + "." + oauth2RefreshResultKeyType:   true,
	oauth2RefreshResultKeyGroup + "." + oauth2RefreshResultKeyPublic: true,
}

// splitOAuth2RefreshTokens takes the oauth2_refresh group out of tokens so that
// none of its values reach the connection's template variables.
func splitOAuth2RefreshTokens(tokens []*privateactionspb.ConnectionTokenV2) (refresh, rest []*privateactionspb.ConnectionTokenV2) {
	for _, token := range tokens {
		if segments := token.GetNameSegments(); len(segments) > 1 && segments[0] == oauth2RefreshGroupName {
			refresh = append(refresh, token)
			continue
		}
		rest = append(rest, token)
	}
	return refresh, rest
}

// resolveOAuth2Refresh returns nil when tokens is empty.
func (p *privateCredentialResolver) resolveOAuth2Refresh(ctx context.Context, tokens []*privateactionspb.ConnectionTokenV2) (*privateconnection.OAuth2Refresh, error) {
	if len(tokens) == 0 {
		return nil, nil
	}
	values := make(map[string]string, len(tokens))
	for _, token := range tokens {
		name := strings.Join(token.GetNameSegments()[1:], ".")
		if _, duplicate := values[name]; duplicate {
			return nil, errInvalidOAuth2Refresh
		}
		switch source := token.GetSource().(type) {
		case *privateactionspb.ConnectionTokenV2_PlainText_:
			if !oauth2RefreshPlainValues[name] {
				return nil, errInvalidOAuth2Refresh
			}
			values[name] = source.PlainText.GetValue()
		case *privateactionspb.ConnectionTokenV2_Sealed_:
			if !oauth2RefreshSecrets[name] {
				return nil, errInvalidOAuth2Refresh
			}
			opened, err := p.openSealedToken(ctx, source.Sealed)
			if err != nil {
				return nil, errors.New("could not open the connection's OAuth2 refresh secrets: " + err.Error())
			}
			values[name] = opened
		default:
			return nil, errInvalidOAuth2Refresh
		}
	}

	if values[oauth2RefreshVersionName] != oauth2RefreshVersion {
		return nil, errInvalidOAuth2Refresh
	}
	grantType, clientAuth, err := oauth2GrantType(values)
	if err != nil {
		return nil, err
	}
	tokenURL, err := url.Parse(values[oauth2RefreshTokenURLName])
	if err != nil || tokenURL.Host == "" || tokenURL.User != nil || (tokenURL.Scheme != "https" && tokenURL.Scheme != "http") {
		return nil, errInvalidOAuth2Refresh
	}
	notAfter, err := time.Parse(time.RFC3339, values[oauth2RefreshNotAfterName])
	if err != nil {
		return nil, errInvalidOAuth2Refresh
	}
	resultKey := encryptioncontext.ResponseKey{
		KeyType:   values[oauth2RefreshResultKeyGroup+"."+oauth2RefreshResultKeyType],
		PublicKey: values[oauth2RefreshResultKeyGroup+"."+oauth2RefreshResultKeyPublic],
	}
	// Datadog keeps no token from a client credentials grant: the runner requests one for each task.
	keepsNoToken := grantType == privateconnection.OAuth2GrantClientCredentials
	if !keepsNoToken || resultKey != (encryptioncontext.ResponseKey{}) {
		if _, err := encryptioncontext.ParseResponseKey(resultKey); err != nil {
			return nil, errInvalidOAuth2Refresh
		}
	}
	if values[oauth2RefreshClientIDName] == "" {
		return nil, errInvalidOAuth2Refresh
	}
	accessTokenField := values[oauth2RefreshAccessTokenFields]
	if accessTokenField == "" {
		accessTokenField = defaultOAuth2AccessTokenField
	}
	return &privateconnection.OAuth2Refresh{
		GrantType:        grantType,
		ClientAuth:       clientAuth,
		TokenURL:         tokenURL.String(),
		ClientID:         values[oauth2RefreshClientIDName],
		Scope:            values[oauth2RefreshScopeName],
		ClientSecret:     values[oauth2RefreshClientSecretName],
		RefreshToken:     values[oauth2RefreshRefreshTokenName],
		NotAfter:         notAfter,
		AccessTokenField: accessTokenField,
		ResultKey:        resultKey,
	}, nil
}

// oauth2GrantType checks that the group holds exactly the client authentication
// and secrets of its grant, so a runner never sends a secret meant for another grant.
// It returns the grant and its client authentication.
func oauth2GrantType(values map[string]string) (string, string, error) {
	clientAuth := values[oauth2RefreshClientAuthName]
	hasSecret := values[oauth2RefreshClientSecretName] != ""
	hasRefreshToken := values[oauth2RefreshRefreshTokenName] != ""
	switch values[oauth2RefreshGrantTypeName] {
	case "", privateconnection.OAuth2GrantRefreshToken:
		if clientAuth == "" {
			clientAuth = privateconnection.OAuth2ClientSecretPost
		}
		validAuth := clientAuth == privateconnection.OAuth2ClientSecretPost || (clientAuth == privateconnection.OAuth2ClientSecretBasic && hasSecret)
		if !validAuth || !hasRefreshToken {
			return "", "", errInvalidOAuth2Refresh
		}
		return privateconnection.OAuth2GrantRefreshToken, clientAuth, nil
	case privateconnection.OAuth2GrantClientCredentials:
		validAuth := clientAuth == privateconnection.OAuth2ClientSecretBasic || clientAuth == privateconnection.OAuth2ClientSecretPost
		if !validAuth || !hasSecret || hasRefreshToken {
			return "", "", errInvalidOAuth2Refresh
		}
		return privateconnection.OAuth2GrantClientCredentials, clientAuth, nil
	default:
		return "", "", errInvalidOAuth2Refresh
	}
}
