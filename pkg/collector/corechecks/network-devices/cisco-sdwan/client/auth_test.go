// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024-present Datadog, Inc.

package client

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestAuth(t *testing.T) {
	timeNow = mockTimeNow

	mux := http.NewServeMux()

	loginHandler := newHandler(func(w http.ResponseWriter, r *http.Request, _ int32) {
		r.ParseForm()

		username := r.Form.Get("j_username")
		password := r.Form.Get("j_password")

		require.Equal(t, "username", username)
		require.Equal(t, "password", password)
		w.WriteHeader(http.StatusOK)
	})

	tokenHandler := newHandler(func(w http.ResponseWriter, _ *http.Request, _ int32) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("testtoken"))
	})

	endpointHandler := newHandler(func(w http.ResponseWriter, r *http.Request, _ int32) {
		token := r.Header.Get("X-XSRF-TOKEN")

		// Ensure token is correctly passed as header
		require.Equal(t, "testtoken", token)
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("{}"))
	})

	mux.HandleFunc("/j_security_check", loginHandler.Func)
	mux.HandleFunc("/dataservice/client/token", tokenHandler.Func)
	mux.HandleFunc("/dataservice/device", endpointHandler.Func)

	server := httptest.NewServer(mux)
	defer server.Close()

	client, err := NewClient(serverURL(server), "username", "password", true)
	require.NoError(t, err)

	_, err = client.GetDevices(context.Background())
	require.NoError(t, err)

	require.Equal(t, "testtoken", client.token, "Token should be set correctly")
	require.Equal(t, int64(946688400), client.tokenExpiry.Unix(), "Token expiry should be set correctly")

	// Ensure login endpoint has been called 1 times
	require.Equal(t, 1, loginHandler.numberOfCalls())
	// Ensure token endpoint has been called 1 times
	require.Equal(t, 1, loginHandler.numberOfCalls())

	// Re-call GetDevices and ensure auth is not re-called
	_, err = client.GetDevices(context.Background())
	require.NoError(t, err)

	// Ensure login endpoint has been called 1 times
	require.Equal(t, 1, loginHandler.numberOfCalls())
	// Ensure token endpoint has been called 1 times
	require.Equal(t, 1, loginHandler.numberOfCalls())

	// Fast-forward 1h01 and ensure token is correctly expired
	timeNow = func() time.Time {
		return mockTimeNow().Add(time.Hour + time.Minute)
	}

	// Re-call GetDevices and ensure auth is re-called
	_, err = client.GetDevices(context.Background())
	require.NoError(t, err)

	// Ensure login endpoint has been called 2 times
	require.Equal(t, 2, loginHandler.numberOfCalls())
	// Ensure token endpoint has been called 2 times
	require.Equal(t, 2, loginHandler.numberOfCalls())
}

func TestClearAuth(t *testing.T) {
	client, err := NewClient("test", "testuser", "testpass", false)
	require.NoError(t, err)

	client.token = "testtoken"
	client.clearAuth()
	require.Equal(t, "", client.token)
}

func TestIsAuthenticated(t *testing.T) {
	tests := []struct {
		headers  map[string]string
		expected bool
	}{
		{
			headers:  map[string]string{"content-type": "text/html"},
			expected: false,
		},
		{
			headers: map[string]string{
				"content-type": "text/html;charset=UTF-8",
			},
			expected: false,
		},
		{
			headers: map[string]string{
				"content-type": "application/json",
			},
			expected: true,
		},
		{
			headers:  map[string]string{},
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run("", func(t *testing.T) {
			headers := make(http.Header)
			for key, value := range tt.headers {
				headers.Add(key, value)
			}
			require.Equal(t, tt.expected, isAuthenticated(headers))
		})
	}
}

func TestLogout(t *testing.T) {
	mux := setupCommonServerMux()
	logoutHandler := newHandler(func(w http.ResponseWriter, r *http.Request, _ int32) {
		require.Equal(t, "testtoken", r.Header.Get("X-XSRF-TOKEN"))
		require.NotEmpty(t, r.URL.Query().Get("nocache"))
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/logout", logoutHandler.Func)
	mux.HandleFunc("/dataservice/device", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("{}"))
	})

	server := httptest.NewServer(mux)
	defer server.Close()

	client, err := testClient(server)
	require.NoError(t, err)

	// Not logged in yet: nothing to close
	require.NoError(t, client.Logout(context.Background()))
	require.Equal(t, 0, logoutHandler.numberOfCalls())

	_, err = client.GetDevices(context.Background())
	require.NoError(t, err)
	require.Equal(t, "testtoken", client.token)

	require.NoError(t, client.Logout(context.Background()))
	require.Equal(t, 1, logoutHandler.numberOfCalls())
	require.Empty(t, client.token)
	require.False(t, client.sessionOpen)
	serverURL, err := url.Parse(server.URL)
	require.NoError(t, err)
	require.Empty(t, client.httpClient.Jar.Cookies(serverURL))

	// Already logged out: no second request
	require.NoError(t, client.Logout(context.Background()))
	require.Equal(t, 1, logoutHandler.numberOfCalls())
}

func TestLogoutReauthenticates(t *testing.T) {
	mux := http.NewServeMux()
	loginHandler := newHandler(func(w http.ResponseWriter, _ *http.Request, _ int32) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/j_security_check", loginHandler.Func)
	mux.HandleFunc("/dataservice/client/token", tokenHandler)
	mux.HandleFunc("/logout", emptyHandler)
	mux.HandleFunc("/dataservice/device", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("{}"))
	})

	server := httptest.NewServer(mux)
	defer server.Close()

	client, err := testClient(server)
	require.NoError(t, err)

	for i := 1; i <= 2; i++ {
		_, err = client.GetDevices(context.Background())
		require.NoError(t, err)
		require.NoError(t, client.Logout(context.Background()))
		require.Equal(t, i, loginHandler.numberOfCalls())
	}
}

func TestLogoutError(t *testing.T) {
	mux := setupCommonServerMux()
	mux.HandleFunc("/logout", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})

	server := httptest.NewServer(mux)
	defer server.Close()

	client, err := testClient(server)
	require.NoError(t, err)
	client.token = "testtoken"
	client.sessionOpen = true

	require.ErrorContains(t, client.Logout(context.Background()), "logout failed, status code: 500")
	// Auth state is cleared anyway so the next call logs in again
	require.Empty(t, client.token)
	require.False(t, client.sessionOpen)
}

func TestLogoutErrorDoesNotBlockNextLogin(t *testing.T) {
	mux := http.NewServeMux()
	loginHandler := newHandler(func(w http.ResponseWriter, _ *http.Request, _ int32) {
		http.SetCookie(w, &http.Cookie{Name: "JSESSIONID", Value: "session", Path: "/"})
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/j_security_check", loginHandler.Func)
	mux.HandleFunc("/dataservice/client/token", tokenHandler)
	logoutHandler := newHandler(func(w http.ResponseWriter, _ *http.Request, _ int32) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	mux.HandleFunc("/logout", logoutHandler.Func)
	mux.HandleFunc("/dataservice/device", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("{}"))
	})

	server := httptest.NewServer(mux)
	defer server.Close()

	client, err := testClient(server)
	require.NoError(t, err)
	serverURL, err := url.Parse(server.URL)
	require.NoError(t, err)

	for i := 1; i <= 2; i++ {
		// Every call logs in again, even though the previous logout failed
		_, err = client.GetDevices(context.Background())
		require.NoError(t, err)
		require.Equal(t, i, loginHandler.numberOfCalls())

		require.ErrorContains(t, client.Logout(context.Background()), "logout failed, status code: 500")
		require.Equal(t, i, logoutHandler.numberOfCalls())
		require.Empty(t, client.token)
		require.False(t, client.sessionOpen)
		require.Empty(t, client.httpClient.Jar.Cookies(serverURL))
	}
}

func TestLogoutPartialLogin(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/j_security_check", func(w http.ResponseWriter, _ *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "JSESSIONID", Value: "session", Path: "/"})
		w.WriteHeader(http.StatusOK)
	})
	// Fetching the CSRF token fails after the session was opened
	mux.HandleFunc("/dataservice/client/token", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	})
	logoutHandler := newHandler(func(w http.ResponseWriter, r *http.Request, _ int32) {
		// The session is identified by its cookie, there is no CSRF token to send
		cookie, err := r.Cookie("JSESSIONID")
		require.NoError(t, err)
		require.Equal(t, "session", cookie.Value)
		require.Empty(t, r.Header.Get("X-XSRF-TOKEN"))
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/logout", logoutHandler.Func)

	server := httptest.NewServer(mux)
	defer server.Close()

	client, err := testClient(server, WithMaxAttempts(1))
	require.NoError(t, err)

	_, err = client.GetDevices(context.Background())
	require.ErrorContains(t, err, "failed to retrieve csrf prevention token")
	serverURL, err := url.Parse(server.URL)
	require.NoError(t, err)
	require.NotEmpty(t, client.httpClient.Jar.Cookies(serverURL))

	require.NoError(t, client.Logout(context.Background()))
	require.Equal(t, 1, logoutHandler.numberOfCalls())
	require.False(t, client.sessionOpen)
	// The next login starts without the cookie of the closed session
	require.Empty(t, client.httpClient.Jar.Cookies(serverURL))

	require.NoError(t, client.Logout(context.Background()))
	require.Equal(t, 1, logoutHandler.numberOfCalls())
}
