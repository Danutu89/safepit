# The server image: `sp`, CA certificates, nothing else, not root. It is what
# deploy/k3s/gateway.yaml runs. A node needs more than this image has:
# see deploy/k3s/node.yaml.
#
# The context is a directory with safepit-linux-amd64 and/or -arm64, LICENSE and
# THIRD_PARTY_NOTICES, so a release has the same binary in the image as in its files:
#   make image ARCH=arm64                         # safepit:dev
#   docker buildx build --platform linux/amd64,linux/arm64 \
#     -f deploy/docker/Dockerfile --build-arg VERSION=0.2.0 dist
FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5

ARG TARGETARCH
COPY --chmod=0755 safepit-linux-${TARGETARCH} /usr/local/bin/sp
COPY --chmod=0644 LICENSE THIRD_PARTY_NOTICES /usr/share/doc/safepit/

ARG VERSION=dev
ARG REVISION=unknown
LABEL org.opencontainers.image.title="safepit" \
      org.opencontainers.image.description="Sandboxes for AI agents: the Safepit server and CLI" \
      org.opencontainers.image.source="https://github.com/Danutu89/safepit" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.revision="${REVISION}"

USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/sp"]
