// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2017-present Datadog, Inc.

//go:build kubeapiserver

// Package admission runs the admission controller managed by the Cluster Agent.
package admission

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	stdLog "log"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/ext"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"

	admiv1 "k8s.io/api/admission/v1"
	admiv1beta1 "k8s.io/api/admission/v1beta1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	corelisters "k8s.io/client-go/listers/core/v1"

	admicommon "github.com/DataDog/datadog-agent/pkg/clusteragent/admission/common"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/admission/metrics"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	"github.com/DataDog/datadog-agent/pkg/status/health"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver/common/namespace"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/certificate"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	pkglogsetup "github.com/DataDog/datadog-agent/pkg/util/log/setup"
)

const jsonContentType = "application/json"

// Admission errors may contain object data or user information. Export only a
// fixed category to tracing, leaving the original response and logs unchanged.
var errAdmissionRequest = errors.New("admission request failed")

// maxRequestBodyBytes returns admission_controller.max_request_bytes.
func maxRequestBodyBytes() int64 {
	return pkgconfigsetup.Datadog().GetInt64("admission_controller.max_request_bytes")
}

// Request contains the information of an admission request
type Request struct {
	// Context is canceled when the HTTP admission request is canceled.
	Context context.Context
	// ProcessingFailed distinguishes internal webhook failures from policy denials
	// for tracing only. It does not change the admission response.
	ProcessingFailed bool
	// UID is the unique identifier of the AdmissionRequest
	UID types.UID
	// Name is the name of the object
	Name string
	// Namespace is the namespace of the object
	Namespace string
	// Kind is the kind of the object
	Kind metav1.GroupVersionKind
	// Operation is the operation of the request
	Operation admissionregistrationv1.OperationType
	// UserInfo contains information about the requesting user
	UserInfo *authenticationv1.UserInfo
	// Object is the new object being admitted. It is null for DELETE operations
	Object []byte
	// OldObject is the existing object. It is null for CREATE and CONNECT operations
	OldObject []byte
	// DryRun indicates whether the request is a dry-run
	// If true, the webhook should not create any side effects
	DryRun *bool
	// DynamicClient holds a dynamic Kubernetes client
	DynamicClient dynamic.Interface
	// APIClient holds a Kubernetes client
	APIClient kubernetes.Interface
}

// WebhookFunc is the function that runs the webhook logic.
// We always return an `admissionv1.AdmissionResponse` as it will be converted to the appropriate version if needed.
type WebhookFunc func(request *Request) *admiv1.AdmissionResponse

// Server TODO <container-integrations>
type Server struct {
	decoder       runtime.Decoder
	mux           *http.ServeMux
	secretsLister corelisters.SecretLister
}

// NewServer creates an admission webhook server.
func NewServer(secretsLister corelisters.SecretLister) *Server {
	s := &Server{
		mux:           http.NewServeMux(),
		secretsLister: secretsLister,
	}

	s.initDecoder()

	return s
}

// Handler returns the handler that serves the registered webhooks, the same one that Run serves.
// It has none of the listener and TLS of Run.
func (s *Server) Handler() http.Handler {
	return s.mux
}

// initDecoder sets the server's decoder.
func (s *Server) initDecoder() {
	scheme := runtime.NewScheme()
	err := admiv1.AddToScheme(scheme)
	if err != nil {
		log.Warnf("Couldn't register the admission/v1 scheme: %v", err)
	}

	err = admiv1beta1.AddToScheme(scheme)
	if err != nil {
		log.Warnf("Couldn't register the admission/v1beta1 scheme: %v", err)
	}

	s.decoder = serializer.NewCodecFactory(scheme).UniversalDeserializer()
}

// Register adds an admission webhook handler.
// Register must be called to register the desired webhook handlers before calling Run.
func (s *Server) Register(uri string, webhookName string, webhookType admicommon.WebhookType, f WebhookFunc, dc dynamic.Interface, apiClient kubernetes.Interface) {
	s.mux.HandleFunc(uri, func(w http.ResponseWriter, r *http.Request) {
		s.handle(w, r, webhookName, webhookType, f, dc, apiClient)
	})
}

// Run starts the kubernetes admission webhook server.
func (s *Server) Run(mainCtx context.Context) error {
	// Registered before listening so that a failure to start leaves the server unhealthy.
	healthHandle := health.RegisterReadiness("admission-controller-webhook")

	var tlsMinVersion uint16 = tls.VersionTLS13
	if pkgconfigsetup.Datadog().GetBool("cluster_agent.allow_legacy_tls") {
		tlsMinVersion = tls.VersionTLS10
	}

	logWriter, _ := pkglogsetup.NewTLSHandshakeErrorWriter(4, log.WarnLvl)
	addr := fmt.Sprintf(":%d", pkgconfigsetup.Datadog().GetInt("admission_controller.port"))
	server := &http.Server{
		Addr:     addr,
		Handler:  s.mux,
		ErrorLog: stdLog.New(logWriter, "Error from the admission controller http API server: ", 0),
		TLSConfig: &tls.Config{
			GetCertificate: func(_ *tls.ClientHelloInfo) (*tls.Certificate, error) {
				secretNs := namespace.GetResourcesNamespace()
				secretName := pkgconfigsetup.Datadog().GetString("admission_controller.certificate.secret_name")
				cert, err := certificate.GetCertificateFromLister(s.secretsLister.Secrets(secretNs), secretName)
				if err != nil {
					log.Errorf("Couldn't fetch certificate: %v", err)
				}
				return cert, nil
			},
			MinVersion: tlsMinVersion,
		},
	}

	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("could not listen on %s: %w", addr, err)
	}

	tlsListener := tls.NewListener(listener, server.TLSConfig)

	servErrCh := make(chan error, 1)
	go func() {
		if err := server.Serve(tlsListener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Errorf("Admission controller webhook server error: %v", err)
			servErrCh <- err
		}
	}()

	log.Infof("Admission controller webhook server started on %s", addr)

	for {
		select {
		case <-mainCtx.Done():
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			healthHandle.Deregister() //nolint:errcheck
			return server.Shutdown(shutdownCtx)
		case err := <-servErrCh:
			return fmt.Errorf("admission controller webhook server stopped unexpectedly: %w", err)
		case <-healthHandle.C:
			// Drain the health check channel to stay healthy
		}
	}
}

// handle contains the main logic responsible for handling admission requests.
// It supports both v1 and v1beta1 requests.
func (s *Server) handle(w http.ResponseWriter, r *http.Request, webhookName string, webhookType admicommon.WebhookType, webhookFunc WebhookFunc, dc dynamic.Interface, apiClient kubernetes.Interface) {
	span, ctx := tracer.StartSpanFromContext(r.Context(), "cluster_agent.admission.request",
		tracer.ResourceName(webhookName),
		tracer.SpanType("web"),
		tracer.Tag(ext.SpanKind, ext.SpanKindServer),
		tracer.Tag("webhook_type", webhookType.String()))
	r = r.WithContext(ctx)
	statusCode := http.StatusOK
	var spanErr error
	var processingFailed bool
	defer func() {
		if p := recover(); p != nil {
			span.SetTag("failure_stage", "panic")
			span.Finish(tracer.WithError(errAdmissionRequest))
			panic(p)
		}
		span.SetTag("http.status_code", statusCode)
		span.Finish(tracer.WithError(spanErr))
	}()
	reject := func(status int, stage string) {
		spanErr = errAdmissionRequest
		statusCode = status
		span.SetTag("failure_stage", stage)
		w.WriteHeader(status)
	}
	// A non-200 reply makes the API server apply the webhook's configured failurePolicy.
	rejectNoResponse := func() {
		reject(http.StatusInternalServerError, "webhook")
		log.Errorf("Webhook %s returned no admission response", webhookName)
	}
	recordResponse := func(response *admiv1.AdmissionResponse) {
		span.SetTag("allowed", response.Allowed)
		// Mutation errors fail open; validation failures are reported explicitly.
		mutationFailed := webhookType == admicommon.MutatingWebhook && response.Allowed && response.Result != nil && response.Result.Message != ""
		if processingFailed || mutationFailed {
			spanErr = errAdmissionRequest
			span.SetTag("failure_stage", "webhook")
		}
	}

	// Increment the metrics for the received webhook.
	// We send the webhook name twice to keep the backward compatibility with `mutation_type` tag.
	metrics.WebhooksReceived.Inc(webhookName, webhookName, webhookType.String())

	// Measure the time it takes to process the request.
	start := time.Now()
	defer func() {
		// We send the webhook name twice to keep the backward compatibility with `mutation_type` tag.
		metrics.WebhooksResponseDuration.Observe(time.Since(start).Seconds(), webhookName, webhookName, webhookType.String())
	}()

	// Validate admission request.
	if r.Method != http.MethodPost {
		reject(http.StatusMethodNotAllowed, "method")
		log.Warnf("Invalid method %s, only POST requests are allowed", r.Method)
		return
	}

	if contentType := r.Header.Get("Content-Type"); contentType != jsonContentType {
		reject(http.StatusBadRequest, "content_type")
		log.Warnf("Unsupported content type %s, only %s is supported", contentType, jsonContentType)
		return
	}

	// ContentLength is -1 when unknown; skip observing in that case.
	if r.ContentLength >= 0 {
		metrics.WebhooksRequestSize.Observe(float64(r.ContentLength), webhookName, webhookType.String())
	}

	maxBytes := maxRequestBodyBytes()
	defer r.Body.Close()
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBytes))
	if err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			reject(http.StatusRequestEntityTooLarge, "body_too_large")
			log.Warnf("Request body exceeds %d bytes", maxBytes)
			return
		}
		reject(http.StatusBadRequest, "read_body")
		log.Warnf("Could not read request body: %v", err)
		return
	}

	// Deserialize admission request.
	obj, gvk, err := s.decoder.Decode(body, nil, nil)
	if err != nil {
		reject(http.StatusBadRequest, "decode_review")
		log.Warnf("Could not deserialize request: %v", err)
		return
	}

	// Handle the request based on `GroupVersionKind`.
	var response runtime.Object
	switch *gvk {
	case admiv1.SchemeGroupVersion.WithKind("AdmissionReview"):
		admissionReviewReq, ok := obj.(*admiv1.AdmissionReview)
		if !ok {
			reject(http.StatusBadRequest, "decode_review")
			log.Errorf("Expected v1.AdmissionReview, got type %T", obj)
			return
		}
		if admissionReviewReq.Request == nil {
			reject(http.StatusBadRequest, "missing_request")
			log.Warnf("Admission review has no request")
			return
		}

		admissionReview := &admiv1.AdmissionReview{}
		admissionReview.SetGroupVersionKind(*gvk)

		admissionRequest := Request{
			Context:       r.Context(),
			UID:           admissionReviewReq.Request.UID,
			Kind:          admissionReviewReq.Request.Kind,
			Name:          admissionReviewReq.Request.Name,
			Namespace:     admissionReviewReq.Request.Namespace,
			Operation:     admissionregistrationv1.OperationType(admissionReviewReq.Request.Operation),
			UserInfo:      &admissionReviewReq.Request.UserInfo,
			Object:        admissionReviewReq.Request.Object.Raw,
			OldObject:     admissionReviewReq.Request.OldObject.Raw,
			DryRun:        admissionReviewReq.Request.DryRun,
			DynamicClient: dc,
			APIClient:     apiClient,
		}
		var admissionResponse *admiv1.AdmissionResponse
		if probeResp := probeResponse(webhookType, &admissionRequest); probeResp != nil {
			admissionResponse = probeResp
		} else {
			admissionResponse = webhookFunc(&admissionRequest)
			processingFailed = admissionRequest.ProcessingFailed
		}
		if admissionResponse == nil {
			rejectNoResponse()
			return
		}

		recordResponse(admissionResponse)
		admissionReview.Response = admissionResponse
		admissionReview.Response.UID = admissionReviewReq.Request.UID
		response = admissionReview
	case admiv1beta1.SchemeGroupVersion.WithKind("AdmissionReview"):
		admissionReviewReq, ok := obj.(*admiv1beta1.AdmissionReview)
		if !ok {
			reject(http.StatusBadRequest, "decode_review")
			log.Errorf("Expected v1beta1.AdmissionReview, got type %T", obj)
			return
		}
		if admissionReviewReq.Request == nil {
			reject(http.StatusBadRequest, "missing_request")
			log.Warnf("Admission review has no request")
			return
		}

		admissionReview := &admiv1beta1.AdmissionReview{}
		admissionReview.SetGroupVersionKind(*gvk)

		admissionRequest := Request{
			Context:       r.Context(),
			UID:           admissionReviewReq.Request.UID,
			Kind:          admissionReviewReq.Request.Kind,
			Name:          admissionReviewReq.Request.Name,
			Namespace:     admissionReviewReq.Request.Namespace,
			Operation:     admissionregistrationv1.OperationType(admissionReviewReq.Request.Operation),
			UserInfo:      &admissionReviewReq.Request.UserInfo,
			Object:        admissionReviewReq.Request.Object.Raw,
			OldObject:     admissionReviewReq.Request.OldObject.Raw,
			DryRun:        admissionReviewReq.Request.DryRun,
			DynamicClient: dc,
			APIClient:     apiClient,
		}
		var admissionResponse *admiv1.AdmissionResponse
		if probeResp := probeResponse(webhookType, &admissionRequest); probeResp != nil {
			admissionResponse = probeResp
		} else {
			admissionResponse = webhookFunc(&admissionRequest)
			processingFailed = admissionRequest.ProcessingFailed
		}
		if admissionResponse == nil {
			rejectNoResponse()
			return
		}

		recordResponse(admissionResponse)
		admissionReview.Response = responseV1ToV1beta1(admissionResponse)
		admissionReview.Response.UID = admissionReviewReq.Request.UID
		response = admissionReview
	default:
		log.Errorf("Group version kind %v is not supported", gvk)
		reject(http.StatusBadRequest, "review_kind")
		return
	}

	encoder := json.NewEncoder(w)
	err = encoder.Encode(&response)
	if err != nil {
		log.Warnf("Failed to encode the response: %v", err)
		reject(http.StatusInternalServerError, "encode_response")
		return
	}
}

// probeMeta is used for lightweight partial unmarshalling of an object's metadata.
type probeMeta struct {
	Metadata struct {
		Labels      map[string]string `json:"labels"`
		Annotations map[string]string `json:"annotations"`
	} `json:"metadata"`
}

var probeKind = metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"}

// probeResponse returns a short-circuit AdmissionResponse for the ConfigMap
// creations the probe webhook routes here, adding the probe-received annotation
// without running any webhook logic. Returns nil for every other request.
func probeResponse(webhookType admicommon.WebhookType, req *Request) *admiv1.AdmissionResponse {
	if webhookType != admicommon.MutatingWebhook ||
		req.Kind != probeKind ||
		req.Operation != admissionregistrationv1.Create {
		return nil
	}

	var meta probeMeta
	if err := json.Unmarshal(req.Object, &meta); err != nil || meta.Metadata.Labels[admicommon.ProbeLabelKey] != "true" {
		return nil
	}

	if !pkgconfigsetup.Datadog().GetBool("admission_controller.probe.enabled") ||
		req.Namespace != namespace.GetResourcesNamespace() {
		return nil
	}

	patch := `[{"op":"add","path":"/metadata/annotations","value":{"` + admicommon.ProbeReceivedAnnotationKey + `":"true"}}]`
	if meta.Metadata.Annotations != nil {
		patch = `[{"op":"add","path":"/metadata/annotations/` + jsonPointerEscaper.Replace(admicommon.ProbeReceivedAnnotationKey) + `","value":"true"}]`
	}
	return admicommon.MutationResponse([]byte(patch), nil)
}

// jsonPointerEscaper escapes a JSON Pointer reference token (RFC 6901).
var jsonPointerEscaper = strings.NewReplacer("~", "~0", "/", "~1")

// responseV1ToV1beta1 converts a v1.AdmissionResponse into a v1beta1.AdmissionResponse.
func responseV1ToV1beta1(resp *admiv1.AdmissionResponse) *admiv1beta1.AdmissionResponse {
	var patchType *admiv1beta1.PatchType
	if resp.PatchType != nil {
		typ := admiv1beta1.PatchType(*resp.PatchType)
		patchType = &typ
	}

	return &admiv1beta1.AdmissionResponse{
		UID:              resp.UID,
		Allowed:          resp.Allowed,
		AuditAnnotations: resp.AuditAnnotations,
		Patch:            resp.Patch,
		PatchType:        patchType,
		Result:           resp.Result,
		Warnings:         resp.Warnings,
	}
}
