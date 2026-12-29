// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package model

import "context"

// CredentialProvider supplies the username and password sent with each gNMI
// request. It lets credentials come from a source other than the instance
// config (for example a secrets backend) and be refreshed without restarting
// the stream. Implementations must be safe for concurrent use.
type CredentialProvider interface {
	Credentials(ctx context.Context) (username, password string, err error)
}

// InlineCredentials is a CredentialProvider returning fixed values, such as the
// resolved instance config. Its formatted form never includes the password.
type InlineCredentials struct {
	Username string
	Password string
}

// Credentials returns the inline username and password.
func (c InlineCredentials) Credentials(context.Context) (string, string, error) {
	return c.Username, c.Password, nil
}

// String redacts the password.
func (c InlineCredentials) String() string {
	return "InlineCredentials{Username=`" + c.Username + "`, Password=<redacted>}"
}

// GoString redacts the password for %#v.
func (c InlineCredentials) GoString() string { return c.String() }
