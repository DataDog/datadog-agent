// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package intake

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

// parse routes a POST of url through a mux with URLPattern. It returns the HTTP
// status of an unrouted request, or the result of parsePath.
func parse(t *testing.T, url string) (int, path, error) {
	t.Helper()
	var got path
	var err error
	mux := http.NewServeMux()
	mux.HandleFunc(URLPattern, func(_ http.ResponseWriter, r *http.Request) {
		got, err = parsePath(r)
	})
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, url, nil))
	return w.Code, got, err
}

func TestParsePath(t *testing.T) {
	const prefix = "/dogstatsd/aggregate/"

	valid := map[string]path{
		"0f8fad5b-d9cb-469f-a165-70867728950e/1700000000/10/0": {
			client: "0f8fad5b-d9cb-469f-a165-70867728950e", timestamp: 1700000000, seq: 0,
		},
		"0f8fad5b-d9cb-469f-a165-70867728950e/0/10/18446744073709551615": {
			client: "0f8fad5b-d9cb-469f-a165-70867728950e", timestamp: 0, seq: 18446744073709551615,
		},
	}
	for url, want := range valid {
		t.Run(url, func(t *testing.T) {
			code, got, err := parse(t, prefix+url)
			require.Equal(t, http.StatusOK, code)
			require.NoError(t, err)
			require.Equal(t, want, got)
		})
	}

	invalid := map[string]string{
		"0f8fad5bd9cb469fa16570867728950e/1700000000/10/0":                        "is not a lowercase UUID",
		"0f8fad5b-d9cb-469f-a165-70867728950g/1700000000/10/0":                    "is not a lowercase UUID",
		"0f8fad5b+d9cb-469f-a165-70867728950e/1700000000/10/0":                    "is not a lowercase UUID",
		"0F8FAD5B-D9CB-469F-A165-70867728950E/1700000000/10/0":                    "is not a lowercase UUID",
		"0f8fad5b-d9cb-469f-a165-70867728950E/1700000000/10/0":                    "is not a lowercase UUID",
		"0f8fad5b-d9cb-469f-a165-70867728950e/1700000005/10/0":                    "is not a multiple of 10",
		"0f8fad5b-d9cb-469f-a165-70867728950e/1700000000/60/0":                    "unsupported window duration 60",
		"0f8fad5b-d9cb-469f-a165-70867728950e/1700000000/10/01":                   "bad seq",
		"0f8fad5b-d9cb-469f-a165-70867728950e/1700000000/10/+1":                   "bad seq",
		"0f8fad5b-d9cb-469f-a165-70867728950e/1700000000/10/18446744073709551616": "bad seq",
		"0f8fad5b-d9cb-469f-a165-70867728950e/01700000000/10/0":                   "bad window timestamp",
		"0f8fad5b-d9cb-469f-a165-70867728950e/-10/10/0":                           "bad window timestamp",
		"0f8fad5b-d9cb-469f-a165-70867728950e/1700000000/010/0":                   "bad window duration",
	}
	for url, msg := range invalid {
		t.Run(url, func(t *testing.T) {
			code, _, err := parse(t, prefix+url)
			require.Equal(t, http.StatusOK, code)
			require.ErrorIs(t, err, errInvalidPath)
			require.ErrorContains(t, err, msg)
		})
	}

	t.Run("unrouted", func(t *testing.T) {
		code, _, _ := parse(t, prefix+"0f8fad5b-d9cb-469f-a165-70867728950e/1700000000/10")
		require.Equal(t, http.StatusNotFound, code)
	})
}
