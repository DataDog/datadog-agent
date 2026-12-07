// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package helpers

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/DataDog/datadog-agent/comp/core/config"
	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	configUtils "github.com/DataDog/datadog-agent/pkg/config/utils"
	httputils "github.com/DataDog/datadog-agent/pkg/util/http"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/scrubber"
	"github.com/DataDog/datadog-agent/pkg/version"
)

var (
	datadogSupportURL = "/support/flare"
	httpTimeout       = time.Duration(60) * time.Second
)

// any modification to this struct should also be applied to datadog-agent/test/fakeintake/server/body.go
type flareResponse struct {
	CaseID      int    `json:"case_id,omitempty"`
	Error       string `json:"error,omitempty"`
	RequestUUID string `json:"request_uuid,omitempty"`
}

// FlareSource has metadata about why the flare was sent
type FlareSource struct {
	sourceType  string
	rcTaskUUID  string
	flareSource string
	tags        []string
}

// NewLocalFlareSource returns a flare source struct for local flares
func NewLocalFlareSource() FlareSource {
	return FlareSource{
		sourceType: "local",
	}
}

// NewRemoteConfigFlareSource returns a flare source struct for remote-config
func NewRemoteConfigFlareSource(rcTaskUUID string) FlareSource {
	return FlareSource{
		sourceType: "remote-config",
		rcTaskUUID: rcTaskUUID,
	}
}

// WithFlareSourceTags returns a copy of the FlareSource with the given flare source and tags attached.
// These come from the AGENT_TASK config args ("source" and "tags") and are forwarded to the support upload.
func (s FlareSource) WithFlareSourceTags(flareSource string, tags []string) FlareSource {
	s.flareSource = flareSource
	s.tags = tags
	return s
}

type flareBody struct {
	*io.PipeReader
	done     <-chan struct{}
	deadline time.Time
	release  func()
}

func newFlareBody(reader *io.PipeReader, done <-chan struct{}, deadline time.Time) *flareBody {
	b := &flareBody{PipeReader: reader, done: done, deadline: deadline}
	b.release = sync.OnceFunc(b.closeAndWait)
	return b
}

// closeAndWait waits for the upload goroutine only until the attempt deadline (not at all once it has passed),
// because closing the pipe cannot interrupt a stalled open or read of the archive.
func (b *flareBody) closeAndWait() {
	b.PipeReader.Close() //nolint:errcheck
	timer := time.NewTimer(time.Until(b.deadline))
	defer timer.Stop()
	select {
	case <-b.done:
	case <-timer.C:
	}
}

type responseBody struct {
	io.ReadCloser
	request *flareBody
}

func (b *responseBody) Close() error {
	err := b.ReadCloser.Close()
	b.request.release()
	return err
}

func getFlareReader(multipartBoundary, archivePath, caseID, email, hostname string, source FlareSource, deadline time.Time) *flareBody {
	bodyReader, bodyWriter := io.Pipe()
	done := make(chan struct{})

	writer := multipart.NewWriter(bodyWriter)
	writer.SetBoundary(multipartBoundary) //nolint:errcheck

	//Write stuff to the pipe will block until it is read from the other end, so we don't load everything in memory
	go func() {
		defer close(done)
		// defer order matters to avoid empty result when reading the form.
		defer bodyWriter.Close()
		defer writer.Close()

		if caseID != "" {
			writer.WriteField("case_id", caseID) //nolint:errcheck
		}
		if email != "" {
			writer.WriteField("email", email) //nolint:errcheck
		}
		if source.sourceType != "" {
			writer.WriteField("source", source.sourceType) //nolint:errcheck
		}
		if source.rcTaskUUID != "" {
			// UUID of the remote-config task sending the flare
			writer.WriteField("rc_task_uuid", source.rcTaskUUID) //nolint:errcheck
		}
		if source.flareSource != "" {
			// Source provided by the AGENT_TASK config (describes what triggered the flare)
			writer.WriteField("flare_source", source.flareSource) //nolint:errcheck
		}
		for _, tag := range source.tags {
			// Tags provided by the AGENT_TASK config, one field per tag
			writer.WriteField("tags", tag) //nolint:errcheck
		}

		p, err := writer.CreateFormFile("flare_file", filepath.Base(archivePath))
		if err != nil {
			bodyWriter.CloseWithError(err) //nolint:errcheck
			return
		}
		file, err := openArchive(archivePath)
		if err != nil {
			bodyWriter.CloseWithError(err) //nolint:errcheck
			return
		}
		defer file.Close()
		// Ends a blocked read at the attempt deadline where the handle supports it; regular files on Unix do not.
		file.SetReadDeadline(deadline) //nolint:errcheck

		_, err = io.Copy(p, file)
		if err != nil {
			bodyWriter.CloseWithError(err) //nolint:errcheck
			return
		}

		agentFullVersion, _ := version.Agent()
		writer.WriteField("agent_version", agentFullVersion.String()) //nolint:errcheck
		writer.WriteField("hostname", hostname)                       //nolint:errcheck
	}()

	return newFlareBody(bodyReader, done, deadline)
}

func readAndPostFlareFile(archivePath, caseID, email, hostname, url string, source FlareSource, client *http.Client, apiKey string) (*http.Response, error) {
	// Having resolved the POST URL, we do not expect to see further redirects, so do not
	// handle them.
	client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}

	request, err := http.NewRequest("POST", url, nil) //nil body, we set it manually later
	if err != nil {
		return nil, err
	}
	request.Header.Add("DD-API-KEY", apiKey)

	// We need to set the Content-Type header here, but we still haven't created the writer
	// to obtain it from. Here we create one which only purpose is to give us a proper
	// Content-Type. Note that this Content-Type header will contain a random multipart
	// boundary, so we need to make sure that the actual writter uses the same boundary.
	boundaryWriter := multipart.NewWriter(nil)
	request.Header.Set("Content-Type", boundaryWriter.FormDataContentType())

	timeout := client.Timeout
	if timeout <= 0 {
		timeout = httpTimeout
	}
	// Manually set the Body and ContentLenght. http.NewRequest doesn't do all of this
	// for us, since a PipeReader is not one of the Reader types it knows how to handle.
	body := getFlareReader(boundaryWriter.Boundary(), archivePath, caseID, email, hostname, source, time.Now().Add(timeout))
	request.Body = body

	// -1 here means 'unknown' and makes this a 'chunked' request. See https://github.com/golang/go/issues/18117
	request.ContentLength = -1

	// The transport may close the request body after Do returns, so release waits, up to the attempt deadline, for the
	// upload to close the archive.
	resp, err := client.Do(request)
	if err != nil {
		body.release()
		return resp, err
	}
	resp.Body = &responseBody{ReadCloser: resp.Body, request: body}

	// Convert 5xx HTTP error status codes to Go errors for retry logic
	if resp.StatusCode >= 500 && resp.StatusCode < 600 {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp, fmt.Errorf("HTTP %d %s\nServer returned:\n%s", resp.StatusCode, http.StatusText(resp.StatusCode), string(body))
	}

	return resp, nil
}

func analyzeResponse(r *http.Response, apiKey string) (string, error) {
	if r.StatusCode == http.StatusForbidden {
		var errStr string

		if len(apiKey) == 0 {
			errStr = "API key is missing"
		} else {
			if len(apiKey) > 5 {
				apiKey = apiKey[len(apiKey)-5:]
			}
			errStr = fmt.Sprintf("Make sure your API key is valid. API Key ending with: %v", apiKey)
		}

		return "", fmt.Errorf("HTTP 403 Forbidden: %s", errStr)
	}

	res := flareResponse{}

	var err error
	b, _ := io.ReadAll(r.Body)
	if r.StatusCode != http.StatusOK {
		err = fmt.Errorf("HTTP %d %s", r.StatusCode, r.Status)
	} else if contentType := r.Header.Get("Content-Type"); !strings.HasPrefix(contentType, "application/json") {
		if contentType != "" {
			err = fmt.Errorf("Server returned a %d but with an unknown content-type %s", http.StatusOK, contentType)
		} else {
			err = fmt.Errorf("Server returned a %d but with no content-type header", http.StatusOK)
		}
	} else {
		err = json.Unmarshal(b, &res)
	}

	if err != nil {
		response := "Error: could not deserialize response body -- Please contact support by email."
		sample := string(b)
		if len(sample) > 150 {
			sample = sample[:150]
		}
		return response, fmt.Errorf("%v\nServer returned:\n%s", err, sample)
	}

	if res.Error != "" {
		var uuidReport string
		if res.RequestUUID != "" {
			uuidReport = fmt.Sprintf(" and facilitate the request uuid: `%s`", res.RequestUUID)
		}
		response := fmt.Sprintf("An error occurred while uploading the flare: %s. Please contact support by email%s.", res.Error, uuidReport)
		return response, errors.New(res.Error)
	}

	return fmt.Sprintf("Your logs were successfully uploaded. For future reference, your internal case id is %d", res.CaseID), nil
}

// Resolve a flare URL to the URL at which a POST should be made.  This uses a HEAD request
// to follow any redirects, avoiding the problematic behavior of a POST that results in a
// redirect (and often in an early termination of the connection).
func resolveFlarePOSTURL(url string, client *http.Client, apiKey string) (string, error) {
	request, err := http.NewRequest("HEAD", url, nil)
	if err != nil {
		return "", err
	}
	request.Header.Add("DD-API-KEY", apiKey)

	r, err := client.Do(request)
	if err != nil {
		return "", err
	}

	defer r.Body.Close()
	// at the end of the chain of redirects, we should either have a 200 OK or a 404 (since
	// the server is expecting POST, not GET). Accept either one as successful.
	if r.StatusCode != http.StatusOK && r.StatusCode != http.StatusNotFound {
		return "", fmt.Errorf("We couldn't reach the flare backend %s via redirects: %s", scrubber.ScrubLine(url), r.Status)
	}

	// return the URL used to make the latest request (at the end of the chain of redirects)
	return r.Request.URL.String(), nil
}

func mkURL(baseURL string, caseID string) string {
	url := baseURL + datadogSupportURL
	if caseID != "" {
		url += "/" + caseID
	}
	return url
}

// SendTo sends a flare file to the backend. This is part of the "helpers" package while all the code is moved to
// components. When possible use the "Send" method of the "flare" component instead.
// SendTo sends the flare archive to Datadog support. hostname is reported in
// the upload form: pass the empty string when it could not be resolved, and
// "unknown" is used.
func SendTo(cfg pkgconfigmodel.Reader, archivePath, caseID, email, apiKey, url string, hostname string, source FlareSource) (string, error) {
	if hostname == "" {
		hostname = "unknown"
	}

	apiKey = configUtils.SanitizeAPIKey(apiKey)
	baseURL, err := buildFlareBaseURL(cfg, url)
	if err != nil {
		return "", err
	}

	transport := httputils.CreateHTTPTransport(cfg)
	client := &http.Client{
		Transport: transport,
		Timeout:   httpTimeout,
	}

	url = mkURL(baseURL, caseID)

	url, err = resolveFlarePOSTURL(url, client, apiKey)
	if err != nil {
		return "", err
	}

	// Retry logic for the actual flare file posting
	var lastErr error
	var baseDelay = 1 * time.Second

	for attempt := 3; attempt > 0; attempt-- {
		r, err := readAndPostFlareFile(archivePath, caseID, email, hostname, url, source, client, apiKey)
		if err != nil {
			// A response (even 5xx) means the server received the non-idempotent POST, so
			// don't retry; only a transport failure with no response is a retry candidate.
			responseReceived := r != nil
			if responseReceived {
				r.Body.Close()
			}
			lastErr = err

			if responseReceived || !isRetryableFlareError(err) {
				return "", err
			}
			log.Warn("Failed to send flare, retrying in 1 second")
			time.Sleep(baseDelay)
			continue
		}

		// Success case - analyze the response
		defer r.Body.Close()
		return analyzeResponse(r, apiKey)
	}
	return "", fmt.Errorf("failed to send flare after 3 attempts: %w", lastErr)
}

// isRetryableFlareError reports whether a transport failure (no HTTP response) is safe to
// retry: only DNS- and dial-phase failures, where the non-idempotent POST never left.
func isRetryableFlareError(err error) bool {
	if err == nil {
		return false
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return opErr.Op == "dial"
	}
	// net/http's TLS handshake timeout error is unexported, so match on its message.
	return strings.Contains(err.Error(), "net/http: TLS handshake timeout")
}

// buildFlareBaseURL returns the versioned flare domain for a given raw endpoint URL.
func buildFlareBaseURL(cfg pkgconfigmodel.Reader, rawURL string) (string, error) {
	flareURL, err := configUtils.AddAgentVersionToDomain(rawURL, "flare")
	if err != nil || flareURL != rawURL {
		return flareURL, err
	}

	site := configUtils.ExtractSiteFromURL(rawURL)
	if site == "" {
		return rawURL, nil
	}
	// DDR aliases can serve an org in a different region from their DNS suffix.
	// Use the explicitly configured support-upload site rather than guessing US1
	// or following telemetry failover. Without it, stop before sending credentials.
	if configUtils.IsMRFAliasURL(rawURL) {
		if !cfg.IsConfigured("site") || strings.TrimSpace(cfg.GetString("site")) == "" {
			return "", errors.New("cannot determine the flare site from a DDR alias: configure site (DD_SITE) with your organization's Datadog site")
		}
		site = strings.TrimRight(strings.ToLower(strings.TrimSpace(cfg.GetString("site"))), ".")
		if site == "" || configUtils.ExtractSiteFromURL("https://"+site) != site {
			return "", errors.New("cannot build the flare endpoint for a DDR alias: site (DD_SITE) must be a recognized Datadog site")
		}
	}
	// Flares have a site-specific destination, independent of customer-chosen intake
	// URLs. Keep this fallback here: the shared AddAgentVersionToDomain also serves
	// the metrics forwarder, where rewriting custom domains would bypass DDR failover.
	return configUtils.AddAgentVersionToSite(site, "flare"), nil
}

// GetFlareEndpoint creates the flare endpoint URL
func GetFlareEndpoint(cfg config.Reader) string {
	// Create flare endpoint to the shape of "https://<version>-flare.agent.datadoghq.com/support/flare"
	flareRoute, err := buildFlareBaseURL(cfg, configUtils.GetInfraEndpoint(cfg))
	if err != nil {
		log.Warnf("Could not determine the flare endpoint: %v", err)
		return ""
	}
	return flareRoute + datadogSupportURL
}

// SendFlare sends a flare and returns the message returned by the backend. This entry point is deprecated in favor of
// the 'Send' method of the flare component.
// SendFlare sends a flare and returns the message returned by the backend. hostname is
// reported in the upload form: pass the empty string when it could not be resolved, and
// "unknown" is used. This entry point is deprecated in favor of the 'Send' method of the
// flare component.
func SendFlare(cfg pkgconfigmodel.Reader, archivePath string, caseID string, email string, hostname string, source FlareSource) (string, error) {
	return SendTo(cfg, archivePath, caseID, email, cfg.GetString("api_key"), configUtils.GetInfraEndpoint(cfg), hostname, source)
}
