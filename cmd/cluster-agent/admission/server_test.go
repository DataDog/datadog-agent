// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2017-present Datadog, Inc.

//go:build kubeapiserver

package admission

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	jsonpatch "github.com/evanphx/json-patch/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admiv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	admicommon "github.com/DataDog/datadog-agent/pkg/clusteragent/admission/common"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
)

const testProbeNamespace = "datadog-agent"

func probeRequest() *Request {
	dryRun := true
	return &Request{
		Kind:      metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"},
		Namespace: testProbeNamespace,
		Operation: admissionregistrationv1.Create,
		DryRun:    &dryRun,
		Object:    []byte(`{"metadata":{"generateName":"datadog-admission-probe-","labels":{"` + admicommon.ProbeLabelKey + `":"true"}}}`),
	}
}

func setProbeConfig(t *testing.T, enabled bool) {
	mockConfig := configmock.New(t)
	mockConfig.SetInTest("admission_controller.probe.enabled", enabled)
	mockConfig.SetInTest("kube_resources_namespace", testProbeNamespace)
}

func TestProbeResponse(t *testing.T) {
	notDryRun := false
	tests := []struct {
		name         string
		probeEnabled bool
		webhookType  admicommon.WebhookType
		modify       func(*Request)
		expectProbe  bool
	}{
		{name: "probe configmap", probeEnabled: true, webhookType: admicommon.MutatingWebhook, expectProbe: true},
		{name: "probe disabled", probeEnabled: false, webhookType: admicommon.MutatingWebhook},
		{name: "validating webhook", probeEnabled: true, webhookType: admicommon.ValidatingWebhook},
		{name: "pod", probeEnabled: true, webhookType: admicommon.MutatingWebhook, modify: func(r *Request) {
			r.Kind = metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "Pod"}
		}},
		{name: "other namespace", probeEnabled: true, webhookType: admicommon.MutatingWebhook, modify: func(r *Request) {
			r.Namespace = "default"
		}},
		{name: "update", probeEnabled: true, webhookType: admicommon.MutatingWebhook, modify: func(r *Request) {
			r.Operation = admissionregistrationv1.Update
		}},
		{name: "not dry-run", probeEnabled: true, webhookType: admicommon.MutatingWebhook, expectProbe: true, modify: func(r *Request) {
			r.DryRun = &notDryRun
		}},
		{name: "dry-run unset", probeEnabled: true, webhookType: admicommon.MutatingWebhook, expectProbe: true, modify: func(r *Request) {
			r.DryRun = nil
		}},
		{name: "without label", probeEnabled: true, webhookType: admicommon.MutatingWebhook, modify: func(r *Request) {
			r.Object = []byte(`{"metadata":{"labels":{"app":"nginx"}}}`)
		}},
		{name: "label not true", probeEnabled: true, webhookType: admicommon.MutatingWebhook, modify: func(r *Request) {
			r.Object = []byte(`{"metadata":{"labels":{"` + admicommon.ProbeLabelKey + `":"false"}}}`)
		}},
		{name: "invalid JSON", probeEnabled: true, webhookType: admicommon.MutatingWebhook, modify: func(r *Request) {
			r.Object = []byte(`not json`)
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setProbeConfig(t, tt.probeEnabled)
			req := probeRequest()
			if tt.modify != nil {
				tt.modify(req)
			}

			resp := probeResponse(tt.webhookType, req)
			if !tt.expectProbe {
				assert.Nil(t, resp)
				return
			}
			require.NotNil(t, resp)
			assert.True(t, resp.Allowed)
			require.NotNil(t, resp.PatchType)
			assert.Equal(t, admiv1.PatchTypeJSONPatch, *resp.PatchType)
		})
	}
}

func TestProbeResponsePatchKeepsAnnotations(t *testing.T) {
	tests := []struct {
		name     string
		object   string
		expected map[string]string
	}{
		{
			name:     "no annotations",
			object:   `{"metadata":{"labels":{"` + admicommon.ProbeLabelKey + `":"true"}}}`,
			expected: map[string]string{admicommon.ProbeReceivedAnnotationKey: "true"},
		},
		{
			name:     "null annotations",
			object:   `{"metadata":{"labels":{"` + admicommon.ProbeLabelKey + `":"true"},"annotations":null}}`,
			expected: map[string]string{admicommon.ProbeReceivedAnnotationKey: "true"},
		},
		{
			name:     "existing annotations",
			object:   `{"metadata":{"labels":{"` + admicommon.ProbeLabelKey + `":"true"},"annotations":{"my.org/keep":"value"}}}`,
			expected: map[string]string{"my.org/keep": "value", admicommon.ProbeReceivedAnnotationKey: "true"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setProbeConfig(t, true)
			req := probeRequest()
			req.Object = []byte(tt.object)

			resp := probeResponse(admicommon.MutatingWebhook, req)
			require.NotNil(t, resp)

			patch, err := jsonpatch.DecodePatch(resp.Patch)
			require.NoError(t, err)
			patched, err := patch.Apply(req.Object)
			require.NoError(t, err)

			var meta probeMeta
			require.NoError(t, json.Unmarshal(patched, &meta))
			assert.Equal(t, tt.expected, meta.Metadata.Annotations)
		})
	}
}

func TestHandleProbeLabel(t *testing.T) {
	probeObject := `{"metadata":{"generateName":"datadog-admission-probe-","labels":{"` + admicommon.ProbeLabelKey + `":"true"}}}`
	podObject := `{"metadata":{"name":"app","labels":{"` + admicommon.ProbeLabelKey + `":"true"},"annotations":{"my.org/keep":"value"}}}`
	tests := []struct {
		name          string
		apiVersion    string
		request       string
		expectWebhook bool
	}{
		{
			name:       "v1 probe configmap",
			apiVersion: "admission.k8s.io/v1",
			request:    `{"uid":"test-uid","kind":{"group":"","version":"v1","kind":"ConfigMap"},"namespace":"` + testProbeNamespace + `","operation":"CREATE","dryRun":true,"object":` + probeObject + `}`,
		},
		{
			name:       "v1beta1 probe configmap",
			apiVersion: "admission.k8s.io/v1beta1",
			request:    `{"uid":"test-uid","kind":{"group":"","version":"v1","kind":"ConfigMap"},"namespace":"` + testProbeNamespace + `","operation":"CREATE","dryRun":true,"object":` + probeObject + `}`,
		},
		{
			name:       "v1 labelled configmap not dry-run",
			apiVersion: "admission.k8s.io/v1",
			request:    `{"uid":"test-uid","kind":{"group":"","version":"v1","kind":"ConfigMap"},"namespace":"` + testProbeNamespace + `","operation":"CREATE","dryRun":false,"object":` + probeObject + `}`,
		},
		{
			name:          "v1 labelled pod",
			apiVersion:    "admission.k8s.io/v1",
			request:       `{"uid":"test-uid","kind":{"group":"","version":"v1","kind":"Pod"},"namespace":"tenant","operation":"CREATE","object":` + podObject + `}`,
			expectWebhook: true,
		},
		{
			name:          "v1beta1 labelled pod",
			apiVersion:    "admission.k8s.io/v1beta1",
			request:       `{"uid":"test-uid","kind":{"group":"","version":"v1","kind":"Pod"},"namespace":"tenant","operation":"CREATE","object":` + podObject + `}`,
			expectWebhook: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setProbeConfig(t, true)
			s := NewServer(nil)
			called := false
			s.Register("/injectconfig", "test", admicommon.MutatingWebhook, func(*Request) *admiv1.AdmissionResponse {
				called = true
				return &admiv1.AdmissionResponse{Allowed: true}
			}, nil, nil)

			body := `{"apiVersion":"` + tt.apiVersion + `","kind":"AdmissionReview","request":` + tt.request + `}`
			req := httptest.NewRequest(http.MethodPost, "/injectconfig", bytes.NewReader([]byte(body)))
			req.Header.Set("Content-Type", jsonContentType)
			w := httptest.NewRecorder()

			s.mux.ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code)
			assert.Equal(t, tt.expectWebhook, called)

			var review struct {
				Response struct {
					UID   string `json:"uid"`
					Patch []byte `json:"patch"`
				} `json:"response"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &review))
			assert.Equal(t, "test-uid", review.Response.UID)
			if tt.expectWebhook {
				assert.Empty(t, review.Response.Patch)
			} else {
				assert.Contains(t, string(review.Response.Patch), admicommon.ProbeReceivedAnnotationKey)
			}
		})
	}
}

// countingFiller hands out up to `remaining` bytes without allocating them
// up front, and records how many were actually read.
type countingFiller struct {
	remaining int64
	read      int64
}

func (f *countingFiller) Read(p []byte) (int, error) {
	if f.remaining <= 0 {
		return 0, io.EOF
	}
	n := len(p)
	if int64(n) > f.remaining {
		n = int(f.remaining)
	}
	for i := range p[:n] {
		p[i] = 'a'
	}
	f.remaining -= int64(n)
	f.read += int64(n)
	return n, nil
}

func TestHandleBodyLimits(t *testing.T) {
	// Well over maxRequestBodyBytes (7 MiB), but small enough to not stress the runner.
	const oversizedBodySize = 32 << 20

	validReview := []byte(`{"apiVersion":"admission.k8s.io/v1","kind":"AdmissionReview","request":{"uid":"test-uid"}}`)

	tests := []struct {
		name           string
		method         string
		contentType    string
		body           []byte
		oversized      bool
		wantStatus     int
		wantWebhookHit bool
	}{
		{
			name:        "oversized body is rejected before being fully buffered",
			method:      http.MethodPost,
			contentType: jsonContentType,
			oversized:   true,
			wantStatus:  http.StatusRequestEntityTooLarge,
		},
		{
			name:        "oversized body with wrong content type is rejected without reading",
			method:      http.MethodPost,
			contentType: "text/plain",
			oversized:   true,
			wantStatus:  http.StatusBadRequest,
		},
		{
			name:        "oversized body with wrong method is rejected without reading",
			method:      http.MethodGet,
			contentType: jsonContentType,
			oversized:   true,
			wantStatus:  http.StatusMethodNotAllowed,
		},
		{
			name:           "valid v1 review is accepted",
			method:         http.MethodPost,
			contentType:    jsonContentType,
			body:           validReview,
			wantStatus:     http.StatusOK,
			wantWebhookHit: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := NewServer(nil)
			hit := false
			s.Register("/injectconfig", "test", admicommon.MutatingWebhook, func(_ *Request) *admiv1.AdmissionResponse {
				hit = true
				return &admiv1.AdmissionResponse{Allowed: true}
			}, nil, nil)

			var body io.Reader
			var filler *countingFiller
			if tt.oversized {
				filler = &countingFiller{remaining: oversizedBodySize}
				body = filler
			} else {
				body = bytes.NewReader(tt.body)
			}

			req := httptest.NewRequest(tt.method, "/injectconfig", body)
			req.Header.Set("Content-Type", tt.contentType)
			w := httptest.NewRecorder()

			s.mux.ServeHTTP(w, req)

			assert.Equal(t, tt.wantStatus, w.Code)
			assert.Equal(t, tt.wantWebhookHit, hit)
			if filler != nil {
				// Handler must not buffer meaningfully more than the cap.
				assert.LessOrEqual(t, filler.read, maxRequestBodyBytes()+int64(64<<10),
					"handler buffered more than the configured cap")
			}
		})
	}
}

func TestHandlePassesRequestContextToWebhook(t *testing.T) {
	s := NewServer(nil)
	var webhookContext context.Context
	s.Register("/injectconfig", "test", admicommon.MutatingWebhook, func(request *Request) *admiv1.AdmissionResponse {
		webhookContext = request.Context
		return &admiv1.AdmissionResponse{Allowed: true}
	}, nil, nil)

	body := bytes.NewReader([]byte(`{"apiVersion":"admission.k8s.io/v1","kind":"AdmissionReview","request":{"uid":"test-uid"}}`))
	request := httptest.NewRequest(http.MethodPost, "/injectconfig", body)
	request.Header.Set("Content-Type", jsonContentType)
	requestContext, cancel := context.WithCancel(request.Context())
	request = request.WithContext(requestContext)
	response := httptest.NewRecorder()

	s.mux.ServeHTTP(response, request)
	require.NotNil(t, webhookContext)
	cancel()

	assert.ErrorIs(t, webhookContext.Err(), context.Canceled)
}

func TestHandleBodyLimitAppliesToEveryRoute(t *testing.T) {
	s := NewServer(nil)
	for _, uri := range []string{"/injectconfig", "/autoscaling"} {
		s.Register(uri, "test", admicommon.MutatingWebhook, func(*Request) *admiv1.AdmissionResponse {
			t.Fatalf("webhook func should not be called for an oversized request to %s", uri)
			return nil
		}, nil, nil)
	}

	for _, uri := range []string{"/injectconfig", "/autoscaling"} {
		filler := &countingFiller{remaining: 32 << 20}
		req := httptest.NewRequest(http.MethodPost, uri, filler)
		req.Header.Set("Content-Type", jsonContentType)
		w := httptest.NewRecorder()

		s.mux.ServeHTTP(w, req)

		assert.Equal(t, http.StatusRequestEntityTooLarge, w.Code, "route %s", uri)
		assert.LessOrEqual(t, filler.read, maxRequestBodyBytes()+int64(64<<10), "route %s", uri)
	}
}

func TestHandleReviewWithoutRequest(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{name: "v1 review without request", body: `{"apiVersion":"admission.k8s.io/v1","kind":"AdmissionReview"}`},
		{name: "v1 review with null request", body: `{"apiVersion":"admission.k8s.io/v1","kind":"AdmissionReview","request":null}`},
		{name: "v1beta1 review without request", body: `{"apiVersion":"admission.k8s.io/v1beta1","kind":"AdmissionReview"}`},
		{name: "v1beta1 review with null request", body: `{"apiVersion":"admission.k8s.io/v1beta1","kind":"AdmissionReview","request":null}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := NewServer(nil)
			hit := false
			s.Register("/injectconfig", "test", admicommon.MutatingWebhook, func(*Request) *admiv1.AdmissionResponse {
				hit = true
				return &admiv1.AdmissionResponse{Allowed: true}
			}, nil, nil)

			req := httptest.NewRequest(http.MethodPost, "/injectconfig", bytes.NewReader([]byte(tt.body)))
			req.Header.Set("Content-Type", jsonContentType)
			w := httptest.NewRecorder()

			assert.NotPanics(t, func() { s.mux.ServeHTTP(w, req) })
			assert.Equal(t, http.StatusBadRequest, w.Code)
			assert.False(t, hit, "webhook func should not be called without a request")
		})
	}
}

func TestHandleWebhookResponse(t *testing.T) {
	tests := []struct {
		name       string
		apiVersion string
		response   *admiv1.AdmissionResponse
		wantStatus int
	}{
		{name: "v1 webhook without response", apiVersion: "admission.k8s.io/v1", wantStatus: http.StatusInternalServerError},
		{name: "v1beta1 webhook without response", apiVersion: "admission.k8s.io/v1beta1", wantStatus: http.StatusInternalServerError},
		{name: "v1 webhook with response", apiVersion: "admission.k8s.io/v1", response: &admiv1.AdmissionResponse{Allowed: true}, wantStatus: http.StatusOK},
		{name: "v1beta1 webhook with response", apiVersion: "admission.k8s.io/v1beta1", response: &admiv1.AdmissionResponse{Allowed: true}, wantStatus: http.StatusOK},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := NewServer(nil)
			s.Register("/injectconfig", "test", admicommon.MutatingWebhook, func(*Request) *admiv1.AdmissionResponse {
				return tt.response
			}, nil, nil)

			body := `{"apiVersion":"` + tt.apiVersion + `","kind":"AdmissionReview","request":{"uid":"test-uid","operation":"UPDATE"}}`
			req := httptest.NewRequest(http.MethodPost, "/injectconfig", bytes.NewReader([]byte(body)))
			req.Header.Set("Content-Type", jsonContentType)
			w := httptest.NewRecorder()

			assert.NotPanics(t, func() { s.mux.ServeHTTP(w, req) })
			require.Equal(t, tt.wantStatus, w.Code)
			if tt.wantStatus != http.StatusOK {
				return
			}
			var review struct {
				Response struct {
					UID     string `json:"uid"`
					Allowed bool   `json:"allowed"`
				} `json:"response"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &review))
			assert.Equal(t, "test-uid", review.Response.UID)
			assert.True(t, review.Response.Allowed)
		})
	}
}
