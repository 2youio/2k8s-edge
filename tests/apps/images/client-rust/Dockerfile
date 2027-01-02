# kube-rs with its tests, and a program with a reflector and a lease. kube-rs has no lock file, so the versions of its crates are those of the build.
FROM docker.io/library/rust:1.98-trixie@sha256:a8a5f0a1e5fe7dfe1d352591e4a1c7dd2c08fd70475cae872cf3458ba0df0546 AS build
WORKDIR /src
ENV CARGO_PROFILE_DEV_DEBUG=0 CARGO_INCREMENTAL=0
RUN cargo install --locked --quiet cargo-nextest@0.9.155
ARG REPO COMMIT
ADD ${REPO}.git#${COMMIT} .
RUN cargo nextest archive --lib --workspace --exclude e2e --exclude kube-derive --all-features --archive-file /tests.tar.zst
COPY probe.rs examples/probe.rs
RUN printf '\n[[example]]\nname = "probe"\npath = "probe.rs"\n' >>examples/Cargo.toml && cargo build --quiet -p kube-examples --example probe

FROM docker.io/library/debian:trixie-slim@sha256:faa19aad47c2bab02ff384beff2e98af8a452d6a089015a639b502e123d48979
RUN apt-get update -qq && apt-get install -qqy --no-install-recommends ca-certificates libssl3t64 && rm -rf /var/lib/apt/lists
COPY --from=build /usr/local/cargo/bin/cargo-nextest /usr/local/bin/
COPY --from=build /tests.tar.zst /
# The sources without what was built: nextest wants the workspace.
COPY --from=build --exclude=target /src /src
COPY --from=build /src/target/debug/examples/probe /probe
CMD ["/probe"]
