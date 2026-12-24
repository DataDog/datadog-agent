// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package workloadmetaimpl

import (
	"encoding/json"
	"testing"

	v1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	wmdef "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/languagedetection/languagemodels"
)

func TestDump(t *testing.T) {
	s := newWorkloadmetaObject(t)

	container := &wmdef.Container{
		EntityID: wmdef.EntityID{
			Kind: wmdef.KindContainer,
			ID:   "ctr-id",
		},
		EntityMeta: wmdef.EntityMeta{
			Name: "ctr-name",
		},
		Image: wmdef.ContainerImage{
			Name: "ctr-image",
		},
		Resources: wmdef.ContainerResources{
			GPUVendorList: []string{"nvidia"},
		},
		ResizePolicy: wmdef.ContainerResizePolicy{
			CPURestartPolicy:    "NotRequired",
			MemoryRestartPolicy: "RestartContainer",
		},
		ResolvedAllocatedResources: []wmdef.ContainerAllocatedResource{
			{Name: "nvidia.com/gpu", ID: "GPU-1234"},
		},
		Runtime:       wmdef.ContainerRuntimeDocker,
		RuntimeFlavor: wmdef.ContainerRuntimeFlavorKata,
		EnvVars: map[string]string{
			"DD_SERVICE":  "my-svc",
			"DD_ENV":      "prod",
			"DD_VERSION":  "v1",
			"NOT_ALLOWED": "not-allowed",
		},
	}

	ctrToMerge := &wmdef.Container{
		EntityID: wmdef.EntityID{
			Kind: wmdef.KindContainer,
			ID:   "ctr-id",
		},
		EntityMeta: wmdef.EntityMeta{
			Labels: map[string]string{"foo": "bar"},
		},
		Image: wmdef.ContainerImage{
			Tag: "latest",
		},
		PID:        1,
		CgroupPath: "/default/ctr-id",
	}

	s.handleEvents([]wmdef.CollectorEvent{
		{
			Type:   wmdef.EventTypeSet,
			Source: "source1",
			Entity: container,
		},
		{
			Type:   wmdef.EventTypeSet,
			Source: "source2",
			Entity: ctrToMerge,
		},
	})

	shortDump := s.Dump(false)
	expectedShort := wmdef.WorkloadDumpResponse{
		Entities: map[string]wmdef.WorkloadEntity{
			"container": {
				Infos: map[string]string{
					"sources(merged):[source1 source2] id: ctr-id": `----------- Entity ID -----------
Kind: container ID: ctr-id
----------- Entity Meta -----------
Name: ctr-name
Namespace: 
----------- Image -----------
Name: ctr-image
Tag: latest
----------- Container Info -----------
Runtime: docker
RuntimeFlavor: kata
Running: false
----------- Resources -----------
GPUVendor: [nvidia]
----------- Allocated Resources -----------
Name: nvidia.com/gpu, ID: GPU-1234
`,
				},
			},
		},
	}

	assert.EqualValues(t, expectedShort, shortDump)

	verboseDump := s.Dump(true)
	expectedVerbose := wmdef.WorkloadDumpResponse{
		Entities: map[string]wmdef.WorkloadEntity{
			"container": {
				Infos: map[string]string{
					"source:source1 id: ctr-id": `----------- Entity ID -----------
Kind: container ID: ctr-id
----------- Entity Meta -----------
Name: ctr-name
Namespace: 
Annotations: 
Labels: 
----------- Image -----------
Name: ctr-image
Tag: 
ID: 
Raw Name: 
Short Name: 
Repo Digest: 
----------- Container Info -----------
Runtime: docker
RuntimeFlavor: kata
Running: false
Status: 
Health: 
Created At: 0001-01-01 00:00:00 +0000 UTC
Started At: 0001-01-01 00:00:00 +0000 UTC
Finished At: 0001-01-01 00:00:00 +0000 UTC
----------- Resources -----------
GPUVendor: [nvidia]
----------- Resize Policy -----------
RestartPolicy (CPU): NotRequired
RestartPolicy (Memory): RestartContainer
----------- Allocated Resources -----------
Name: nvidia.com/gpu, ID: GPU-1234
Hostname: 
Network IPs: 
PID: 0
Cgroup path: 
`,
					"source:source2 id: ctr-id": `----------- Entity ID -----------
Kind: container ID: ctr-id
----------- Entity Meta -----------
Name: 
Namespace: 
Annotations: 
Labels: foo:bar 
----------- Image -----------
Name: 
Tag: latest
ID: 
Raw Name: 
Short Name: 
Repo Digest: 
----------- Container Info -----------
Runtime: 
RuntimeFlavor: 
Running: false
Status: 
Health: 
Created At: 0001-01-01 00:00:00 +0000 UTC
Started At: 0001-01-01 00:00:00 +0000 UTC
Finished At: 0001-01-01 00:00:00 +0000 UTC
----------- Resources -----------
----------- Resize Policy -----------
----------- Allocated Resources -----------
Hostname: 
Network IPs: 
PID: 1
Cgroup path: /default/ctr-id
`,
					"sources(merged):[source1 source2] id: ctr-id": `----------- Entity ID -----------
Kind: container ID: ctr-id
----------- Entity Meta -----------
Name: ctr-name
Namespace: 
Annotations: 
Labels: foo:bar 
----------- Image -----------
Name: ctr-image
Tag: latest
ID: 
Raw Name: 
Short Name: 
Repo Digest: 
----------- Container Info -----------
Runtime: docker
RuntimeFlavor: kata
Running: false
Status: 
Health: 
Created At: 0001-01-01 00:00:00 +0000 UTC
Started At: 0001-01-01 00:00:00 +0000 UTC
Finished At: 0001-01-01 00:00:00 +0000 UTC
----------- Resources -----------
GPUVendor: [nvidia]
----------- Resize Policy -----------
RestartPolicy (CPU): NotRequired
RestartPolicy (Memory): RestartContainer
----------- Allocated Resources -----------
Name: nvidia.com/gpu, ID: GPU-1234
Hostname: 
Network IPs: 
PID: 1
Cgroup path: /default/ctr-id
`,
				},
			},
		},
	}

	assert.EqualValues(t, expectedVerbose, verboseDump)
}

func TestScrubCreatedBy(t *testing.T) {
	tests := []struct {
		name      string
		createdBy string
		expected  string
	}{
		{
			name:      "non-sensitive ARG is kept",
			createdBy: "ARG APP_VERSION=1.0",
			expected:  "ARG APP_VERSION=1.0",
		},
		{
			name:      "ARG without value is kept",
			createdBy: "ARG AWS_SECRET_ACCESS_KEY",
			expected:  "ARG AWS_SECRET_ACCESS_KEY",
		},
		{
			name:      "access key ARG",
			createdBy: "ARG AWS_ACCESS_KEY_ID=AKIAIOSFODNN7EXAMPLE",
			expected:  "ARG AWS_ACCESS_KEY_ID=********",
		},
		{
			name:      "secret ENV",
			createdBy: "ENV AWS_SECRET_ACCESS_KEY=wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
			expected:  "ENV AWS_SECRET_ACCESS_KEY=********",
		},
		{
			name:      "token ARG",
			createdBy: "ARG GITHUB_TOKEN=ghp_FAKEFAKEFAKEFAKEFAKEFAKEFAKEFAKEFAKE",
			expected:  "ARG GITHUB_TOKEN=********",
		},
		{
			name:      "token ARGs",
			createdBy: "RUN |3 AWS_SESSION_TOKEN=a GH_TOKEN=b NPM_TOKEN=c /bin/sh -c npm ci",
			expected:  "RUN |3 AWS_SESSION_TOKEN=******** GH_TOKEN=******** NPM_TOKEN=******** /bin/sh -c npm ci",
		},
		{
			name:      "name containing token but not ending with it is kept",
			createdBy: "ENV MAX_TOKENS=1024",
			expected:  "ENV MAX_TOKENS=1024",
		},
		{
			name:      "private key ARGs",
			createdBy: "RUN |2 SSH_PRIVATE_KEY=a GPG_PRIVATE_KEY=b /bin/sh -c make",
			expected:  "RUN |2 SSH_PRIVATE_KEY=******** GPG_PRIVATE_KEY=******** /bin/sh -c make",
		},
		{
			name:      "quoted value",
			createdBy: `ENV DB_PASSWORD="hunter 2"`,
			expected:  `ENV DB_PASSWORD=********`,
		},
		{
			name:      "classic builder ENV",
			createdBy: "/bin/sh -c #(nop)  ENV NPM_TOKEN=abc123",
			expected:  "/bin/sh -c #(nop)  ENV NPM_TOKEN=********",
		},
		{
			name:      "buildkit RUN with build args keeps the command intact",
			createdBy: `RUN |5 APP_VERSION=1.0 AWS_ACCESS_KEY_ID=AKIAIOSFODNN7EXAMPLE AWS_SECRET_ACCESS_KEY=wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY GITHUB_TOKEN=ghp_FAKE DB_PASSWORD=hunter2 /bin/sh -c echo "version ${APP_VERSION}" > /version # buildkit`,
			expected:  `RUN |5 APP_VERSION=1.0 AWS_ACCESS_KEY_ID=******** AWS_SECRET_ACCESS_KEY=******** GITHUB_TOKEN=******** DB_PASSWORD=******** /bin/sh -c echo "version ${APP_VERSION}" > /version # buildkit`,
		},
		{
			name:      "buildkit ENV value with spaces redacts the rest of the line",
			createdBy: "ENV API_SECRET=env first second APP_MODE=web",
			expected:  "ENV API_SECRET=********",
		},
		{
			name:      "ARG value that looks like a pair",
			createdBy: "ARG GITHUB_TOKEN=abc foo=bar",
			expected:  "ARG GITHUB_TOKEN=********",
		},
		{
			name:      "ENV pairs before a sensitive value are kept",
			createdBy: "ENV APP_MODE=web API_SECRET=abc foo=bar",
			expected:  "ENV APP_MODE=web API_SECRET=********",
		},
		{
			name:      "RUN build arg value that looks like a pair",
			createdBy: "RUN |2 GITHUB_TOKEN=abc foo=bar APP_VERSION=1.0 /bin/sh -c make # buildkit",
			expected:  "RUN |2 GITHUB_TOKEN=******** /bin/sh -c make # buildkit",
		},
		{
			name:      "RUN build args after a sensitive one are kept when their number matches",
			createdBy: "RUN |2 GITHUB_TOKEN=abc APP_VERSION=1.0 /bin/sh -c make # buildkit",
			expected:  "RUN |2 GITHUB_TOKEN=******** APP_VERSION=1.0 /bin/sh -c make # buildkit",
		},
		{
			name:      "buildkit ARG value with spaces",
			createdBy: "ARG DB_PASSWORD=arg first second",
			expected:  "ARG DB_PASSWORD=********",
		},
		{
			name:      "buildkit RUN build args with spaces",
			createdBy: "RUN |3 APP_VERSION=1.0 DB_PASSWORD=arg first second GITHUB_TOKEN=buildarg first second /bin/sh -c echo hi # buildkit",
			expected:  "RUN |3 APP_VERSION=1.0 DB_PASSWORD=******** GITHUB_TOKEN=******** /bin/sh -c echo hi # buildkit",
		},
		{
			name:      "buildkit exec form RUN redacts up to the end when the command start is unknown",
			createdBy: "RUN |2 APP_VERSION=1.0 GITHUB_TOKEN=buildarg first second echo exec form # buildkit",
			expected:  "RUN |2 APP_VERSION=1.0 GITHUB_TOKEN=********",
		},
		{
			name:      "classic builder RUN build args with spaces",
			createdBy: "|1 GITHUB_TOKEN=first second /bin/sh -c make",
			expected:  "|1 GITHUB_TOKEN=******** /bin/sh -c make",
		},
		{
			name:      "multiline private key ARG",
			createdBy: "ARG SSH_PRIVATE_KEY=-----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBgkqhkiG9w0BAQEFAASC\nQUJDRA==\n-----END PRIVATE KEY-----",
			expected:  "ARG SSH_PRIVATE_KEY=********",
		},
		{
			name:      "multiline private key RUN build arg",
			createdBy: "RUN |2 SSH_PRIVATE_KEY=-----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBgkqhkiG9w0BAQEFAASC\nQUJDRA==\n-----END PRIVATE KEY----- APP_VERSION=1.0 /bin/sh -c echo hi # buildkit",
			expected:  "RUN |2 SSH_PRIVATE_KEY=******** APP_VERSION=1.0 /bin/sh -c echo hi # buildkit",
		},
		{
			name:      "PEM block with a non-sensitive name",
			createdBy: "ARG DEPLOY_KEY=-----BEGIN OPENSSH PRIVATE KEY-----\nb3BlbnNzaC1rZXktdjEAAAAA\nQUJDRA==\n-----END OPENSSH PRIVATE KEY-----",
			expected:  "ARG DEPLOY_KEY=********",
		},
		{
			name:      "sensitive variable set in the shell command",
			createdBy: "RUN /bin/sh -c GITHUB_TOKEN=abc make build # buildkit",
			expected:  "RUN /bin/sh -c GITHUB_TOKEN=******** make build # buildkit",
		},
		{
			name:      "command without key-value pairs is kept",
			createdBy: "COPY app /app # buildkit",
			expected:  "COPY app /app # buildkit",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.expected, scrubCreatedBy(test.createdBy))
		})
	}

	t.Run("credentials in a URL with a non-sensitive name", func(t *testing.T) {
		scrubbed := scrubCreatedBy("ENV PIP_INDEX_URL=https://user:hunter2@pypi.example.com/simple")
		assert.NotContains(t, scrubbed, "hunter2")
		assert.Contains(t, scrubbed, "pypi.example.com/simple")
	})
}

func TestScrubImageHistoryKeepsNilLayers(t *testing.T) {
	assert.Nil(t, scrubImageHistory(&wmdef.ContainerImageMetadata{}).Layers)
}

func TestDumpScrubsImageHistory(t *testing.T) {
	s := newWorkloadmetaObject(t)

	const (
		imageID     = "sha256:leaky"
		leakyArg    = "ARG GITHUB_TOKEN=ghp_FAKE"
		scrubbedArg = "ARG GITHUB_TOKEN=********"
		harmlessArg = "ARG APP_VERSION=1.0"
	)

	s.handleEvents([]wmdef.CollectorEvent{
		{
			Type:   wmdef.EventTypeSet,
			Source: "source1",
			Entity: &wmdef.ContainerImageMetadata{
				EntityID: wmdef.EntityID{Kind: wmdef.KindContainerImageMetadata, ID: imageID},
				Layers: []wmdef.ContainerImageLayer{
					{History: &v1.History{CreatedBy: harmlessArg, EmptyLayer: true}},
					{History: &v1.History{CreatedBy: leakyArg, EmptyLayer: true}},
					{History: nil},
				},
			},
		},
	})

	t.Run("text dump", func(t *testing.T) {
		dump := s.Dump(true)
		infos := dump.Entities[string(wmdef.KindContainerImageMetadata)].Infos
		require.Len(t, infos, 1)
		for _, info := range infos {
			assert.Contains(t, info, "- createdBy: "+harmlessArg)
			assert.Contains(t, info, "- createdBy: "+scrubbedArg)
			assert.NotContains(t, info, "ghp_FAKE")
		}
	})

	t.Run("short text dump", func(t *testing.T) {
		dump := s.Dump(false)
		infos := dump.Entities[string(wmdef.KindContainerImageMetadata)].Infos
		require.Len(t, infos, 1)
		for _, info := range infos {
			assert.NotContains(t, info, "ghp_FAKE")
		}
	})

	t.Run("structured dump", func(t *testing.T) {
		dump := s.DumpStructured()
		entities := dump.Entities[string(wmdef.KindContainerImageMetadata)]
		require.Len(t, entities, 1)
		img, ok := entities[0].(*wmdef.ContainerImageMetadata)
		require.True(t, ok)
		require.Len(t, img.Layers, 3)
		assert.Equal(t, harmlessArg, img.Layers[0].History.CreatedBy)
		assert.Equal(t, scrubbedArg, img.Layers[1].History.CreatedBy)
		assert.Nil(t, img.Layers[2].History)
	})

	t.Run("store is not modified", func(t *testing.T) {
		img, err := s.GetImage(imageID)
		require.NoError(t, err)
		assert.Equal(t, leakyArg, img.Layers[1].History.CreatedBy)
	})
}

func TestDumpStructuredDeploymentLanguagesJSON(t *testing.T) {
	s := newWorkloadmetaObject(t)

	entityID := wmdef.EntityID{
		Kind: wmdef.KindKubernetesDeployment,
		ID:   "default/my-deployment",
	}

	s.handleEvents([]wmdef.CollectorEvent{
		{
			Type:   wmdef.EventTypeSet,
			Source: wmdef.SourceKubeAPIServer,
			Entity: &wmdef.KubernetesDeployment{
				EntityID: entityID,
				InjectableLanguages: languagemodels.ContainersLanguages{
					*languagemodels.NewContainer("app"):     {languagemodels.Java: {}},
					*languagemodels.NewInitContainer("app"): {languagemodels.Python: {}},
				},
			},
		},
		{
			Type:   wmdef.EventTypeSet,
			Source: wmdef.SourceLanguageDetectionServer,
			Entity: &wmdef.KubernetesDeployment{
				EntityID: entityID,
				DetectedLanguages: languagemodels.ContainersLanguages{
					*languagemodels.NewContainer("app"): {languagemodels.Go: {}},
				},
			},
		},
	})

	jsonBytes, err := wmdef.BuildWorkloadResponse(s, false, "", true)
	require.NoError(t, err)

	var response struct {
		Entities map[string][]struct {
			ID                  string
			InjectableLanguages json.RawMessage
			DetectedLanguages   json.RawMessage
		}
	}
	require.NoError(t, json.Unmarshal(jsonBytes, &response))

	deployments := response.Entities[string(wmdef.KindKubernetesDeployment)]
	require.Len(t, deployments, 1)
	assert.Equal(t, "default/my-deployment", deployments[0].ID)
	assert.JSONEq(t, `{"app": {"java": {}}, "init.app": {"python": {}}}`, string(deployments[0].InjectableLanguages))
	assert.JSONEq(t, `{"app": {"go": {}}}`, string(deployments[0].DetectedLanguages))
}
