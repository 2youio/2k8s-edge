# client-go's examples, and a program with an informer and an election.
FROM docker.io/library/golang:1.27.5-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS build
ARG REPO COMMIT
WORKDIR /src
ADD ${REPO}.git#${COMMIT} .
RUN CGO_ENABLED=0 go build -ldflags=-s -o /examples/ ./examples/...
COPY probe.go.txt examples/probe/main.go
RUN CGO_ENABLED=0 go build -ldflags=-s -o /examples/ ./examples/probe

# The same image as tests/apps/client.go uses, which has sh, grep and timeout.
FROM quay.io/curl/curl:8.24.0@sha256:7e4453d5b75226300a567e6b7b865d8c0da503d1550bbf5cd57849d69c8d9d4c
USER root
COPY --from=build /examples /examples
ENTRYPOINT []
CMD ["/examples/probe"]
