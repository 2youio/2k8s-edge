# The image of 2k8s-hub; hack/build.sh makes its static binary first.
FROM scratch
ARG TARGETARCH
LABEL org.opencontainers.image.source=https://github.com/2youio/2k8s-edge
COPY dist/2k8s-hub-linux-${TARGETARCH} /2k8s-hub
COPY dist/licenses /licenses
USER 65532:65532
ENTRYPOINT ["/2k8s-hub"]
