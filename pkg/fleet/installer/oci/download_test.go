// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// for now the installer is not supported on windows
//go:build !windows

package oci

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/http2"

	"github.com/google/go-containerregistry/pkg/authn"
	oci "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/google"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"

	"github.com/DataDog/datadog-agent/pkg/fleet/installer/env"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/fixtures"
)

type testDownloadServer struct {
	*fixtures.Server
	m     *testMirrorServer
	guard *localOnlyTransport
}

func newTestDownloadServer(t *testing.T) *testDownloadServer {
	s := fixtures.NewServer(t)
	return &testDownloadServer{
		Server: s,
		m:      newTestMirrorServer(s.URL()),
		guard:  &localOnlyTransport{},
	}
}

// DownloaderWithMirror sends requests through s.guard, so any that skip the mirror are refused and recorded.
func (s *testDownloadServer) DownloaderWithMirror() *Downloader {
	return NewDownloader(&env.Env{Mirror: s.m.URL() + "/mirror"}, &http.Client{Transport: s.guard})
}

// localOnlyTransport refuses requests to non-loopback hosts and records them.
type localOnlyTransport struct {
	mu      sync.Mutex
	refused []string
}

func (t *localOnlyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if ip := net.ParseIP(req.URL.Hostname()); ip == nil || !ip.IsLoopback() {
		t.mu.Lock()
		t.refused = append(t.refused, req.URL.Host)
		t.mu.Unlock()
		return nil, fmt.Errorf("refusing request to non-local host %s", req.URL.Host)
	}
	return http.DefaultTransport.RoundTrip(req)
}

func (t *localOnlyTransport) Refused() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]string(nil), t.refused...)
}

func (s *testDownloadServer) Downloader() *Downloader {
	return NewDownloader(&env.Env{}, http.DefaultClient)
}

func (s *testDownloadServer) DownloaderWithEnv(env *env.Env) *Downloader {
	return NewDownloader(env, http.DefaultClient)
}

func (s *testDownloadServer) Image(f fixtures.Fixture) oci.Image {
	downloadedPackage, err := s.Downloader().Download(context.Background(), s.PackageURL(f))
	if err != nil {
		panic(err)
	}
	return downloadedPackage.Image
}

func TestDownload(t *testing.T) {
	s := newTestDownloadServer(t)
	d := s.Downloader()

	downloadedPackage, err := d.Download(context.Background(), s.PackageURL(fixtures.FixtureSimpleV1))
	assert.NoError(t, err)
	assert.Equal(t, fixtures.FixtureSimpleV1.Package, downloadedPackage.Name)
	assert.Equal(t, fixtures.FixtureSimpleV1.Version, downloadedPackage.Version)
	assert.NotZero(t, downloadedPackage.Size)
	tmpDir := t.TempDir()
	err = downloadedPackage.ExtractLayers(context.Background(), DatadogPackageLayerMediaType, tmpDir)
	assert.NoError(t, err)
	fixtures.AssertEqualFS(t, s.PackageFS(fixtures.FixtureSimpleV1), os.DirFS(tmpDir))
}

func TestDownloadMirror(t *testing.T) {
	s := newTestDownloadServer(t)
	defer s.Close()
	d := s.DownloaderWithMirror()

	downloadedPackage, err := d.Download(context.Background(), s.PackageURL(fixtures.FixtureSimpleV1))
	assert.NoError(t, err)
	assert.Empty(t, s.guard.Refused())
	assert.Equal(t, fixtures.FixtureSimpleV1.Package, downloadedPackage.Name)
	assert.Equal(t, fixtures.FixtureSimpleV1.Version, downloadedPackage.Version)
	assert.NotZero(t, downloadedPackage.Size)
	tmpDir := t.TempDir()
	err = downloadedPackage.ExtractLayers(context.Background(), DatadogPackageLayerMediaType, tmpDir)
	assert.NoError(t, err)
	fixtures.AssertEqualFS(t, s.PackageFS(fixtures.FixtureSimpleV1), os.DirFS(tmpDir))
}

func TestDownloadLayout(t *testing.T) {
	s := newTestDownloadServer(t)
	d := s.Downloader()

	downloadedPackage, err := d.Download(context.Background(), s.PackageLayoutURL(fixtures.FixtureSimpleV1))
	assert.NoError(t, err)
	assert.Equal(t, fixtures.FixtureSimpleV1.Package, downloadedPackage.Name)
	assert.Equal(t, fixtures.FixtureSimpleV1.Version, downloadedPackage.Version)
	assert.NotZero(t, downloadedPackage.Size)
	tmpDir := t.TempDir()
	err = downloadedPackage.ExtractLayers(context.Background(), DatadogPackageLayerMediaType, tmpDir)
	assert.NoError(t, err)
	fixtures.AssertEqualFS(t, s.PackageFS(fixtures.FixtureSimpleV1), os.DirFS(tmpDir))
}

func TestDownloadConfigLayer(t *testing.T) {
	s := newTestDownloadServer(t)
	d := s.Downloader()

	downloadedPackage, err := d.Download(context.Background(), s.PackageURL(fixtures.FixtureSimpleV1))
	assert.NoError(t, err)
	assert.Equal(t, fixtures.FixtureSimpleV1.Package, downloadedPackage.Name)
	assert.Equal(t, fixtures.FixtureSimpleV1.Version, downloadedPackage.Version)
	assert.NotZero(t, downloadedPackage.Size)
	tmpDir := t.TempDir()
	err = downloadedPackage.ExtractLayers(context.Background(), DatadogPackageExtensionLayerMediaType, tmpDir, LayerAnnotation{Key: "com.datadoghq.package.extension.name", Value: "simple-extension"})
	assert.NoError(t, err)

	extensionsFS := s.ExtensionsFS(fixtures.FixtureSimpleV1WithExtension)
	fixtures.AssertEqualFS(t, extensionsFS["simple-v1-extension"], os.DirFS(tmpDir))
}

func TestDownloadInvalidHash(t *testing.T) {
	s := newTestDownloadServer(t)
	// The mirror keeps the fallback to the default registries on the local server.
	d := s.DownloaderWithMirror()

	pkgURL := s.PackageURL(fixtures.FixtureSimpleV1)
	pkgURL = pkgURL[:strings.Index(pkgURL, "@sha256:")] + "@sha256:2857b8e9faf502169c9cfaf6d4ccf3a035eccddc0f5b87c613b673a807ff6d23"
	_, err := d.Download(context.Background(), pkgURL)
	assert.Error(t, err)
	assert.Empty(t, s.guard.Refused(), "fallback requests skipped the mirror")
}

func TestDownloadPlatformNotAvailable(t *testing.T) {
	s := newTestDownloadServer(t)
	d := s.Downloader()

	pkg := s.PackageURL(fixtures.FixtureSimpleV1Linux2Amd128)
	_, err := d.Download(context.Background(), pkg)
	assert.Error(t, err)
}

func TestDownloadRegistryWithOverride(t *testing.T) {
	s := newTestDownloadServer(t)
	defer s.Close()
	var overrideHits atomic.Int32
	override := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		overrideHits.Add(1)
		http.NotFound(w, r)
	}))
	defer override.Close()
	d := s.DownloaderWithEnv(&env.Env{
		RegistryOverride: override.URL,
	})

	_, err := d.Download(context.Background(), s.PackageURL(fixtures.FixtureSimpleV1))
	assert.Error(t, err)
	assert.NotZero(t, overrideHits.Load(), "override registry was not contacted")
}

func TestGetRefAndKeychain(t *testing.T) {
	type test struct {
		registryOverride       string
		regOverrideByImage     map[string]string
		registryAuthOverride   string
		regAuthOverrideByImage map[string]string
		url                    string
		expectedRef            string
		expectedKeychain       authn.Keychain
	}

	tests := []test{
		{url: "install.datad0g.com/agent-package:latest", expectedRef: "install.datad0g.com/agent-package:latest", expectedKeychain: authn.DefaultKeychain},
		{url: "gcr.io/datadoghq/agent-package@sha256:1234", expectedRef: "gcr.io/datadoghq/agent-package@sha256:1234", expectedKeychain: authn.DefaultKeychain},
		{url: "install.datad0g.com/agent-package:latest", registryOverride: "fake.invalid", expectedRef: "fake.invalid/agent-package:latest", expectedKeychain: authn.DefaultKeychain},
		{url: "install.datad0g.com/agent-package:latest", registryOverride: "http://fake.invalid", expectedRef: "fake.invalid/agent-package:latest", expectedKeychain: authn.DefaultKeychain},
		{url: "install.datad0g.com/agent-package:latest", registryOverride: "https://fake.invalid", expectedRef: "fake.invalid/agent-package:latest", expectedKeychain: authn.DefaultKeychain},
		{url: "install.datad0g.com/agent-package:latest", registryOverride: "https://fake.invalid:443", expectedRef: "fake.invalid:443/agent-package:latest", expectedKeychain: authn.DefaultKeychain},
		{url: "gcr.io/datadoghq/agent-package@sha256:1234", registryOverride: "fake.invalid", expectedRef: "fake.invalid/agent-package@sha256:1234", expectedKeychain: authn.DefaultKeychain},
		{
			url:                "install.datad0g.com/agent-package:latest",
			regOverrideByImage: map[string]string{"agent-package": "fake.invalid"},
			expectedRef:        "fake.invalid/agent-package:latest",
			expectedKeychain:   authn.DefaultKeychain,
		},
		{
			url:                "gcr.io/datadoghq/agent-package@sha256:1234",
			regOverrideByImage: map[string]string{"agent-package": "fake.invalid"},
			expectedRef:        "fake.invalid/agent-package@sha256:1234",
			expectedKeychain:   authn.DefaultKeychain,
		},
		{
			url:                "gcr.io/datadoghq/agent-package@sha256:1234",
			regOverrideByImage: map[string]string{"agent-package": "fake.invalid"},
			expectedRef:        "fake.invalid/agent-package@sha256:1234",
			expectedKeychain:   authn.DefaultKeychain,
		},
		{
			url:                "gcr.io/datadoghq/agent-package@sha256:1234",
			registryOverride:   "fake-other.invalid",
			regOverrideByImage: map[string]string{"agent-package": "fake.invalid"},
			expectedRef:        "fake.invalid/agent-package@sha256:1234",
			expectedKeychain:   authn.DefaultKeychain,
		},
		{
			url:                  "gcr.io/datadoghq/agent-package@sha256:1234",
			registryAuthOverride: "gcr",
			expectedRef:          "gcr.io/datadoghq/agent-package@sha256:1234",
			expectedKeychain:     google.Keychain,
		},
		{
			url:                    "gcr.io/datadoghq/agent-package@sha256:1234",
			regAuthOverrideByImage: map[string]string{"agent-package": "gcr"},
			expectedRef:            "gcr.io/datadoghq/agent-package@sha256:1234",
			expectedKeychain:       google.Keychain,
		},
		// Userinfo in the override URL is dropped (credentials must use the
		// dedicated RegistryUsername / RegistryPassword fields).
		{
			url:              "install.datad0g.com/agent-package:latest",
			registryOverride: "https://user:pass@fake.invalid",
			expectedRef:      "fake.invalid/agent-package:latest",
			expectedKeychain: authn.DefaultKeychain,
		},
		{
			url:              "install.datad0g.com/agent-package:latest",
			registryOverride: "user:pass@fake.invalid",
			expectedRef:      "fake.invalid/agent-package:latest",
			expectedKeychain: authn.DefaultKeychain,
		},
		{
			url:              "install.datad0g.com/agent-package:latest",
			registryOverride: "http://user@fake.invalid:8080",
			expectedRef:      "fake.invalid:8080/agent-package:latest",
			expectedKeychain: authn.DefaultKeychain,
		},
		{
			url:                "install.datad0g.com/agent-package:latest",
			regOverrideByImage: map[string]string{"agent-package": "https://user:pass@fake.invalid"},
			expectedRef:        "fake.invalid/agent-package:latest",
			expectedKeychain:   authn.DefaultKeychain,
		},
	}

	for _, tt := range tests {
		env := &env.Env{
			RegistryOverride:            tt.registryOverride,
			RegistryOverrideByImage:     tt.regOverrideByImage,
			RegistryAuthOverride:        tt.registryAuthOverride,
			RegistryAuthOverrideByImage: tt.regAuthOverrideByImage,
		}
		actual := getRefAndKeychain(env, tt.url)
		assert.Equal(t, tt.expectedRef, actual.ref)
		assert.Equal(t, tt.expectedKeychain, actual.keychain)
	}
}

func TestFormatImageRef(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "bare host", in: "fake.invalid", want: "fake.invalid"},
		{name: "bare host with port", in: "fake.invalid:443", want: "fake.invalid:443"},
		{name: "https prefix", in: "https://fake.invalid", want: "fake.invalid"},
		{name: "http prefix", in: "http://fake.invalid", want: "fake.invalid"},
		{name: "https with port", in: "https://fake.invalid:443", want: "fake.invalid:443"},
		{name: "userinfo with scheme", in: "https://user:pass@fake.invalid", want: "fake.invalid"},
		{name: "userinfo without scheme", in: "user:pass@fake.invalid", want: "fake.invalid"},
		{name: "user-only userinfo", in: "https://user@fake.invalid", want: "fake.invalid"},
		{name: "userinfo with port", in: "http://user:pass@fake.invalid:8080", want: "fake.invalid:8080"},
		{name: "userinfo with path", in: "https://user:pass@fake.invalid/repo", want: "fake.invalid/repo"},
		{name: "trailing slash preserved", in: "fake.invalid/", want: "fake.invalid/"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, formatImageRef(tt.in))
		})
	}
}

func TestDownloadIndexVariantSelection(t *testing.T) {
	plat := oci.Platform{OS: runtime.GOOS, Architecture: runtime.GOARCH}

	baseImg, err := random.Image(64, 1)
	require.NoError(t, err)
	baseDigest, err := baseImg.Digest()
	require.NoError(t, err)

	fipsImg, err := random.Image(64, 1)
	require.NoError(t, err)
	fipsDigest, err := fipsImg.Digest()
	require.NoError(t, err)
	require.NotEqual(t, baseDigest, fipsDigest)

	bothFlavorIndex := mutate.AppendManifests(empty.Index,
		mutate.IndexAddendum{
			Add:        baseImg,
			Descriptor: oci.Descriptor{Platform: &plat},
		},
		mutate.IndexAddendum{
			Add: fipsImg,
			Descriptor: oci.Descriptor{
				Platform: &oci.Platform{OS: plat.OS, Architecture: plat.Architecture, Variant: VariantFIPS},
			},
		},
	)

	t.Run("FIPSMode=false picks the base manifest", func(t *testing.T) {
		d := NewDownloader(&env.Env{FIPSMode: false}, http.DefaultClient)
		got, err := d.downloadIndex(bothFlavorIndex)
		require.NoError(t, err)
		gotDigest, err := got.Digest()
		require.NoError(t, err)
		assert.Equal(t, baseDigest, gotDigest)
	})

	t.Run("FIPSMode=true picks the FIPS manifest", func(t *testing.T) {
		d := NewDownloader(&env.Env{FIPSMode: true}, http.DefaultClient)
		got, err := d.downloadIndex(bothFlavorIndex)
		require.NoError(t, err)
		gotDigest, err := got.Digest()
		require.NoError(t, err)
		assert.Equal(t, fipsDigest, gotDigest)
	})

	// Even if the FIPS manifest is listed first in the index, a non-FIPS
	// request must skip it instead of accepting it via Satisfies' empty-variant
	// wildcard.
	t.Run("FIPSMode=false skips FIPS manifest regardless of index order", func(t *testing.T) {
		reorderedIndex := mutate.AppendManifests(empty.Index,
			mutate.IndexAddendum{
				Add: fipsImg,
				Descriptor: oci.Descriptor{
					Platform: &oci.Platform{OS: plat.OS, Architecture: plat.Architecture, Variant: VariantFIPS},
				},
			},
			mutate.IndexAddendum{
				Add:        baseImg,
				Descriptor: oci.Descriptor{Platform: &plat},
			},
		)
		d := NewDownloader(&env.Env{FIPSMode: false}, http.DefaultClient)
		got, err := d.downloadIndex(reorderedIndex)
		require.NoError(t, err)
		gotDigest, err := got.Digest()
		require.NoError(t, err)
		assert.Equal(t, baseDigest, gotDigest)
	})

	// FIPS mode must not fall back to a base manifest if no FIPS variant is
	// present in the index.
	t.Run("FIPSMode=true returns ErrPackageNotFound when no FIPS manifest exists", func(t *testing.T) {
		baseOnlyIndex := mutate.AppendManifests(empty.Index,
			mutate.IndexAddendum{
				Add:        baseImg,
				Descriptor: oci.Descriptor{Platform: &plat},
			},
		)
		d := NewDownloader(&env.Env{FIPSMode: true}, http.DefaultClient)
		_, err := d.downloadIndex(baseOnlyIndex)
		require.Error(t, err)
	})
}

func TestPackageURL(t *testing.T) {
	type test struct {
		site     string
		pkg      string
		version  string
		expected string
	}

	tests := []test{
		{site: "datad0g.com", pkg: "datadog-agent", version: "latest", expected: "oci://install.datad0g.com/agent-package:latest"},
		{site: "datadoghq.com", pkg: "datadog-agent", version: "1.2.3", expected: "oci://install.datadoghq.com/agent-package:1.2.3"},
		{site: "datadoghq.com", pkg: "datadog-apm-inject", version: "latest", expected: "oci://install.datadoghq.com/apm-inject-package:latest"},
	}

	for _, tt := range tests {
		t.Run(tt.pkg+"-"+tt.version, func(t *testing.T) {
			actual := PackageURL(&env.Env{Site: tt.site}, tt.pkg, tt.version)
			if actual != tt.expected {
				t.Errorf("expected %s, got %s", tt.expected, actual)
			}
		})
	}
}

func TestIsStreamResetError(t *testing.T) {
	testCases := []struct {
		name     string
		err      error
		expected bool
	}{
		{
			name:     "nil error",
			err:      nil,
			expected: false,
		},
		{
			name:     "non stream reset error",
			err:      assert.AnError,
			expected: false,
		},
		{
			name:     "stream error - other error",
			err:      http2.StreamError{Code: http2.ErrCodeStreamClosed},
			expected: false,
		},
		{
			name:     "stream error - internal error - value",
			err:      http2.StreamError{Code: http2.ErrCodeInternal},
			expected: true,
		},
		{
			name:     "stream error - internal error - pointer",
			err:      &http2.StreamError{Code: http2.ErrCodeInternal},
			expected: true,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, isStreamResetError(tc.err))
		})
	}
}

func TestWithRegistryOverride(t *testing.T) {
	original := &env.Env{
		RegistryOverride:            "original.registry.invalid",
		RegistryAuthOverride:        "docker",
		RegistryUsername:            "origuser",
		RegistryPassword:            "origpass",
		RegistryOverrideByImage:     map[string]string{"agent-package": "image-scoped.invalid"},
		RegistryAuthOverrideByImage: map[string]string{"agent-package": "gcr"},
		Site:                        "datadoghq.com",
	}
	client := http.DefaultClient
	d := NewDownloader(original, client)

	overridden := d.WithRegistryOverride("custom.registry.invalid", "password", "newuser", "newpass")

	// Overridden downloader has new values
	assert.Equal(t, "custom.registry.invalid", overridden.env.RegistryOverride)
	assert.Equal(t, "password", overridden.env.RegistryAuthOverride)
	assert.Equal(t, "newuser", overridden.env.RegistryUsername)
	assert.Equal(t, "newpass", overridden.env.RegistryPassword)

	// Image-scoped override maps are preserved (env vars take precedence)
	assert.Equal(t, map[string]string{"agent-package": "image-scoped.invalid"}, overridden.env.RegistryOverrideByImage)
	assert.Equal(t, map[string]string{"agent-package": "gcr"}, overridden.env.RegistryAuthOverrideByImage)

	// Original is unchanged
	assert.Equal(t, "original.registry.invalid", d.env.RegistryOverride)
	assert.Equal(t, "docker", d.env.RegistryAuthOverride)
	assert.Equal(t, "origuser", d.env.RegistryUsername)
	assert.Equal(t, "origpass", d.env.RegistryPassword)

	// Shares same HTTP client
	assert.Same(t, d.client, overridden.client)

	// Non-registry fields are preserved
	assert.Equal(t, "datadoghq.com", overridden.env.Site)
}

func TestWithRegistryOverridePartial(t *testing.T) {
	original := &env.Env{
		RegistryOverride:     "original.registry.invalid",
		RegistryAuthOverride: "docker",
		RegistryUsername:     "origuser",
		RegistryPassword:     "origpass",
	}
	d := NewDownloader(original, http.DefaultClient)

	// Only override URL, leave auth/username/password empty
	overridden := d.WithRegistryOverride("custom.registry.invalid", "", "", "")

	assert.Equal(t, "custom.registry.invalid", overridden.env.RegistryOverride)
	assert.Equal(t, "docker", overridden.env.RegistryAuthOverride)
	assert.Equal(t, "origuser", overridden.env.RegistryUsername)
	assert.Equal(t, "origpass", overridden.env.RegistryPassword)
}

func TestGetRefAndKeychains(t *testing.T) {
	type test struct {
		name                    string
		url                     string
		registryOverride        string
		registryAuthOverride    string
		expectedRefAndKeychains []urlWithKeychain
		isProd                  bool
	}

	tests := []test{
		{
			name: "no override - staging",
			url:  "install.datad0g.com/agent-package:latest",
			expectedRefAndKeychains: []urlWithKeychain{
				{ref: "install.datad0g.com/agent-package:latest", keychain: authn.DefaultKeychain},
			},
		},
		{
			name:   "no override - prod",
			url:    "install.datadoghq.com/agent-package@sha256:1234",
			isProd: true,
			expectedRefAndKeychains: []urlWithKeychain{
				{ref: "install.datadoghq.com/agent-package@sha256:1234", keychain: authn.DefaultKeychain},
				{ref: "gcr.io/datadoghq/agent-package@sha256:1234", keychain: authn.DefaultKeychain},
			},
		},
		{
			name:   "no override - different url",
			url:    "mysuperregistry.tv/agent-package@sha256:1234",
			isProd: true,
			expectedRefAndKeychains: []urlWithKeychain{
				{ref: "mysuperregistry.tv/agent-package@sha256:1234", keychain: authn.DefaultKeychain},
				{ref: "install.datadoghq.com/agent-package@sha256:1234", keychain: authn.DefaultKeychain},
				{ref: "gcr.io/datadoghq/agent-package@sha256:1234", keychain: authn.DefaultKeychain},
			},
		},
		{
			name:                 "override",
			url:                  "gcr.io/datadoghq/agent-package@sha256:1234",
			registryOverride:     "mysuperregistry.tv",
			registryAuthOverride: "gcr",
			isProd:               true,
			expectedRefAndKeychains: []urlWithKeychain{
				{ref: "mysuperregistry.tv/agent-package@sha256:1234", keychain: google.Keychain},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := &env.Env{
				Site:                 "datad0g.com",
				RegistryOverride:     tt.registryOverride,
				RegistryAuthOverride: tt.registryAuthOverride,
			}
			if tt.isProd {
				env.Site = "datadoghq.com"
			}
			actual := getRefAndKeychains(env, tt.url)
			assert.Len(t, actual, len(tt.expectedRefAndKeychains))
			for i, a := range actual {
				assert.Equal(t, tt.expectedRefAndKeychains[i].ref, a.ref)
				assert.Equal(t, tt.expectedRefAndKeychains[i].keychain, a.keychain)
			}
		})
	}
}
