// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package privateconnection

import (
	"errors"
	"time"

	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/encryptioncontext"
)

type AuthType string

const (
	TokenAuthType AuthType = "Token Auth"
	BasicAuthType AuthType = "Basic Auth"
)

type PrivateCredentials struct {
	Type        AuthType
	Tokens      []PrivateCredentialsToken
	HttpDetails HttpDetails
	// OAuth2Refresh is set when Datadog lets this task refresh the connection's
	// OAuth2 access token. Its values are never template variables.
	OAuth2Refresh *OAuth2Refresh
}

// OAuth2Refresh is what a task needs to run an OAuth2 refresh_token grant and
// return the token endpoint response sealed to Datadog.
type OAuth2Refresh struct {
	TokenURL string
	ClientID string
	Scope    string
	// Resource is the RFC 8707 resource indicator; empty when the connection has none.
	Resource         string
	ClientSecret     string
	RefreshToken     string
	NotAfter         time.Time
	AccessTokenField string
	ResultKey        encryptioncontext.ResponseKey
}

type PrivateCredentialsToken struct {
	Name  string
	Value string
}

type HttpDetails struct {
	BaseURL       string
	Headers       []PrivateCredentialsToken
	UrlParameters []PrivateCredentialsToken
	Body          HttpDetailsBody
	Testing       *HttpDetailsTesting
}

type HttpDetailsTesting struct {
	Path string
	Verb string
}

type HttpDetailsBody struct {
	Content     string
	ContentType string
}

func (p PrivateCredentialsToken) GetNameSegments() []string {
	return []string{p.Name}
}

func (p PrivateCredentials) GetUsernamePasswordBasicAuth() (string, string, error) {
	if p.Type != BasicAuthType {
		return "", "", errors.New("not a basic auth credential")
	}
	tokens := p.AsTokenMap()
	return tokens[UsernameTokenName], tokens[PasswordTokenName], nil
}

func (p PrivateCredentials) AsTokenMap() map[string]string {
	tokenMap := make(map[string]string)
	for _, token := range p.Tokens {
		tokenMap[token.Name] = token.Value
	}
	return tokenMap
}
