// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package gnmiimpl

import (
	"context"
	"errors"
	"fmt"

	"go.yaml.in/yaml/v2"

	secrets "github.com/DataDog/datadog-agent/comp/core/secrets/def"
	gnmidef "github.com/DataDog/datadog-agent/comp/networkdevices/gnmi/def"
)

const secretsOrigin = "gnmi"

// SecretCredentials implements gnmidef.Component.
func (c *component) SecretCredentials(username, secretName string) gnmidef.CredentialProvider {
	return &secretCredentials{resolver: c.secrets, username: username, secretName: secretName}
}

// secretCredentials resolves the password from the Agent secrets backend each
// time credentials are needed. The resolver caches values and refreshes them
// on secret_refresh_interval, so a rotated password is picked up without
// reloading the check.
type secretCredentials struct {
	resolver   secrets.Component
	username   string
	secretName string
}

// Credentials returns the username and the current value of the secret.
func (s *secretCredentials) Credentials(context.Context) (string, string, error) {
	if s.resolver == nil {
		return "", "", errors.New("no secrets component available")
	}
	handle := "ENC[" + s.secretName + "]"
	in, err := yaml.Marshal(map[string]string{"password": handle})
	if err != nil {
		return "", "", fmt.Errorf("build secret request: %w", err)
	}
	out, err := s.resolver.Resolve(in, secretsOrigin, "", "", false)
	if err != nil {
		return "", "", fmt.Errorf("resolve secret %q: %w", s.secretName, err)
	}
	var resolved map[string]string
	if err := yaml.Unmarshal(out, &resolved); err != nil {
		return "", "", fmt.Errorf("parse resolved secret %q: %w", s.secretName, err)
	}
	password := resolved["password"]
	if password == "" || password == handle {
		// Without a configured secrets backend, Resolve returns the handle unchanged.
		return "", "", fmt.Errorf("secret %q was not resolved: is the secrets backend configured?", s.secretName)
	}
	return s.username, password, nil
}

// String never includes the password.
func (s *secretCredentials) String() string {
	return "SecretCredentials{Username=`" + s.username + "`, Secret=`" + s.secretName + "`}"
}

// GoString keeps %#v consistent with String.
func (s *secretCredentials) GoString() string { return s.String() }
