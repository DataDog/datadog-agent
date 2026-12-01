# Preserve the exact Agent 6.53 builder or publisher parent selected by CI.
ARG PARENT_IMAGE
FROM ${PARENT_IMAGE}
USER 0
# Copy only the internal plugin from normal shared-image publication.
COPY --from=registry.ddbuild.io/images/docker:27.3.1 /usr/local/libexec/docker/cli-plugins/docker-buildx /usr/local/libexec/docker/cli-plugins/docker-buildx
RUN install -D -m 0755 /usr/local/libexec/docker/cli-plugins/docker-buildx "${DOCKER_CONFIG:-${HOME}/.docker}/cli-plugins/docker-buildx" \
    && selected_buildx="$(docker buildx version)" \
    && case "${selected_buildx}" in \
      "github.com/docker/buildx v"*-dd.*" "*) printf '%s\n' "${selected_buildx}" ;; \
      *) echo "Expected the shared image's internal Buildx: ${selected_buildx}" >&2; exit 1 ;; \
    esac
