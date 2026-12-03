# flotillad + the flotilla CLI, static, on distroless (ADR-0003). Build context: the repo root.
#   docker build -f deploy/docker/flotillad.Dockerfile --build-arg VERSION=sha-<7> -t flotilla-flotillad:sha-<7> .
FROM golang@sha256:cfa27959837144bf4649802ba38e59daffd0dd2a7994aa83daaf113285b0f551 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd cmd
COPY internal internal
# the capability table internal/spec embeds (package fleets): only its two files, so a change to a fleet spec does not rebuild the binary
COPY fleets/harnesses.go fleets/harnesses.json fleets/
ARG VERSION=dev
# timetzdata: the store's local day (the budget day) does not depend on the image's zoneinfo
RUN CGO_ENABLED=0 go build -trimpath -tags timetzdata -ldflags "-s -w -X main.version=${VERSION}" -o /out/flotillad ./cmd/flotillad \
 && CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/flotilla ./cmd/flotilla \
 && mkdir -p /out/state /out/host-releases
# The host agent for every platform, signed with the release key CI mounts as a secret (ADR-0006 §9): flotillad hands a
# host agent the build for its platform when it runs another version. BUILT is CI's signing time, the order of releases.
# Without the secret (a local build) nothing is signed and the directory stays empty: no agent updates from it. The e2e
# mounts a key of its own, which its old agent pins.
ARG BUILT=0
ARG PLATFORMS="linux/amd64 linux/arm64 darwin/amd64 darwin/arm64"
RUN --mount=type=secret,id=release_key \
    if [ -s /run/secrets/release_key ]; then \
      for p in ${PLATFORMS}; do \
        CGO_ENABLED=0 GOOS=${p%/*} GOARCH=${p#*/} go build -trimpath -ldflags "-s -w -X main.version=${VERSION} -X main.built=${BUILT}" \
          -o /out/host-releases/flotilla-host-${p%/*}-${p#*/} ./cmd/flotilla-host || exit 1; \
      done \
      && go run ./cmd/flotilla-release -key-file /run/secrets/release_key -version "${VERSION}" -built "${BUILT}" /out/host-releases/flotilla-host-*; \
    else echo "no release key: no signed host agent builds in this image"; fi

FROM gcr.io/distroless/static-debian12@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
COPY --from=build /out/flotillad /out/flotilla /usr/local/bin/
COPY --from=build /out/host-releases /opt/flotilla/host-releases
# a new named volume takes the owner of the directory it is mounted on: without this the store's
# volume is root's and flotillad (nonroot) cannot open its database
COPY --from=build --chown=65532:65532 /out/state /var/lib/flotilla
# the specs travel with the image: a spec change is a deploy (ADR-0002)
COPY fleets /opt/flotilla/fleets
# the examples again, where an installation's own fleets mounted over /opt/flotilla/fleets do not reach: flotillad lists them, read-only, as the
# examples catalogue when its config sets examples_dir: /opt/flotilla/examples (v2 step 5). The same source as the line above (a test pins it)
COPY fleets /opt/flotilla/examples
COPY host/registry.json /opt/flotilla/host/registry.json
COPY blocks /opt/flotilla/blocks
USER nonroot:nonroot
ENTRYPOINT ["/usr/local/bin/flotillad"]
CMD ["-config", "/etc/flotilla/flotillad.yaml"]
