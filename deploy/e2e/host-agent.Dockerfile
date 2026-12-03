# The e2e's stand-in host: a small Debian with sudo (for visudo and the sudoers lines), and the
# flotilla-host binary at /opt/flotilla-host for deploy/host/remote-install.sh to install (and an older one,
# /opt/flotilla-host-old, for the self-update), the way
# install.sh stages it. Not shipped: the real host agent is built by the operator and installed over
# SSH (ADR-0006 §9). Build context: the repo root.
FROM golang@sha256:cfa27959837144bf4649802ba38e59daffd0dd2a7994aa83daaf113285b0f551 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd cmd
COPY internal internal
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/flotilla-host ./cmd/flotilla-host
# an older agent for the self-update (ADR-0006 §9): another version, the e2e's release key pinned in place of the real one
ARG RELEASE_KEY=
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=e2e-old -X main.built=1 -X main.releaseKey=${RELEASE_KEY}" -o /out/flotilla-host-old ./cmd/flotilla-host

FROM python@sha256:5e2bdb1b0d542d5039cffb8181c65930093949194a65c365dfb1b0fe13a4fa5b
RUN apt-get update && apt-get install -y --no-install-recommends sudo e2fsprogs && rm -rf /var/lib/apt/lists/*
COPY --from=build /out/flotilla-host /out/flotilla-host-old /opt/
ENTRYPOINT ["sleep", "infinity"]
