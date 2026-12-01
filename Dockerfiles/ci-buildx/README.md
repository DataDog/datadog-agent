# Agent 6.53 CI Buildx wrappers

The release branch still uses Docker 20.10-era builders. The normally published
current-main builders use Docker 27, so selecting them would also change the
release toolchain. This recipe copies only the internal Buildx plugin from the
maintained shared Docker image, leaving each exact legacy parent in place. It
asserts that Docker selects an internal client without adding a Buildx release pin.

`docker_build_agent6_ci_buildx` prepares three images: amd64 and arm64 build
wrappers based on `v123880596-84c4c277`, and the distinct amd64 publishing wrapper
based on `v125593286-e8c92987`. Its rules permit only normal push pipelines on
`6.53.x` when this recipe or its job definition changes. Feature branches, merge
request pipelines, tags, web pipelines and schedules do not publish these images.
The job signs each artifact and records its real tag and digest as a CI artifact.

This PR prepares publication; it does not change existing build or publish job
images. After merge and normal publication, inspect the images on their native
architectures, check `docker version` and `docker buildx version`, exercise an
actual build and manifest operation, and submit a separate consumer update using
the recorded artifacts. Keep the global compiler/package image variables intact.

The builder-only source proposals in ddoghq/images#12839 overlap with the two
builder variants here. Use one publication path; this release-branch job also
preserves the separate publishing parent that those proposals do not cover.
