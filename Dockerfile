# The image that runs orc.man: one static binary, and a directory for conversations.
#
#   docker build --build-arg ORCMAN_VERSION=$(git describe --always --dirty) \
#                --build-arg ORCMAN_BUILD_TIME=$(date -u +%Y-%m-%dT%H:%M:%SZ) \
#                -t orc-man-server:$(git rev-parse --short HEAD) .
#   docker run -d --name orc.man -p 127.0.0.1:8090:8090 -v orc-man-data:/data \
#                orc-man-server:$(git rev-parse --short HEAD)
#
# The tag is the commit and the commit is in the binary, so `docker logs` of the running
# container and `docker images` agree about which build is which. An existing deployment
# mounts its own config and data dir in place of the named volume above:
# `-v /srv/orc.man/config.yaml:/etc/orc.man/config.yaml:ro -v /srv/orc.man/data:/data`.
#
# The two build args are the binary's own identity: `orc.man version` prints them and the
# server logs them as it comes up. Leave them out and it says `dev`, which is true but
# useless - see the paragraph on them below ARG SOURCE_DATE_EPOCH.
#
# It is Dockerfile, and Dockerfile.agent is the other image - the one an agent works in and
# the merge check runs in, with a Go toolchain and pi inside. This one ships neither: the
# toolchain belongs to the stage that builds, and the final stage is scratch.
#
# Everything the server serves is in the binary, so there is no asset stage: the final stage
# holds the binary, the CA bundle, the default config and an empty /data. A front end goes in
# the same way, with go:embed, and changes nothing here.
#
# Requires BuildKit, which docker has used by default since 23.0: COPY --chmod and
# SOURCE_DATE_EPOCH below are BuildKit's, and both fail loudly rather than quietly under
# DOCKER_BUILDKIT=0.

# Pinned at the version go.mod names, the way Dockerfile.agent pins its tarball. Move
# go.mod's go directive and move this with it; GOTOOLCHAIN=local below keeps a build from
# quietly downloading some other Go instead.
ARG GO_VERSION=1.27.3

# Which build this is, stamped into the binary by the build stage below. The image build
# context carries no .git - see .dockerignore, and a build that read a repository would
# read whoever's repository it was - so the commit has to be handed in from outside:
#
#   docker build \
#     --build-arg ORCMAN_VERSION=$(git describe --always --dirty) \
#     --build-arg ORCMAN_BUILD_TIME=$(date -u +%Y-%m-%dT%H:%M:%SZ) \
#     --build-arg SOURCE_DATE_EPOCH=$(git log -1 --format=%ct) \
#     -t orc-man-server:$(git rev-parse --short HEAD) .
#
# `scripts/build` stamps the same two values into a binary built outside docker, and
# `scripts/install` refuses one that says dev; the defaults here are dev rather than a
# guess, because `docker build .` in a tree nobody named has no better answer, and
# `docker logs` on a container built without the args says so on its first line.
#
# Both are for the link step, and both are reproducible: pass the commit's own time
# (`git log -1 --format=%cI`) instead of "now" and two builds of one commit link the same
# bytes. See TestImageBuildLineCarriesTheStamp, which runs the build stage's line with
# the args set and reads the answer back out of the binary it produced.
#
# BuildKit clamps the timestamps of the files it writes into layers, so a rebuild of an
# unchanged tree produces the same layers instead of layers that differ only by the minute
# they were built. The value has to reach BuildKit as a build arg; this declaration is what
# lets it through without an "unused build arg" warning. The commit decides the value, as
# in the command above. `docker image inspect --format '{{.Created}}'` on two rebuilds is
# the check.
ARG SOURCE_DATE_EPOCH=0

# ---- build -------------------------------------------------------------
# The gate and the binary, in one stage: the gate is the tree's own check, the same file
# `devenv shell check` runs, so a `docker build` of a tree that does not pass cannot
# finish. Its steps are not repeated here; scripts/check is the one definition.
FROM golang:${GO_VERSION} AS build

# Local, so a go.mod that names a newer Go than this image stops the build with a message
# about the toolchain rather than fetching one over the network.
ENV GOTOOLCHAIN=local

# Declared here rather than above the first FROM: an ARG before it is visible to FROM
# lines only, and these two belong to the link step in this stage. Their defaults are the
# dev stamp, which is what `orc.man version` says about a binary nobody stamped.
ARG ORCMAN_VERSION=dev
ARG ORCMAN_BUILD_TIME=dev

WORKDIR /src

# Dependencies first, in their own layer: editing a .go file does not re-download the
# module graph, and go.sum decides what a download means.
COPY go.mod go.sum ./
RUN go mod download

COPY . .

# build, vet, gofmt clean, tests under -race. A failing step ends the script non-zero and
# so ends the build: nothing after it runs, and no image is produced.
RUN ./scripts/check

# Static: no libc to carry into the final stage, and no cgo for the linker to reach for.
# -trimpath keeps this machine's paths out of the binary, -buildvcs=false keeps the
# toolchain's own automatic VCS stamp out of it, -s -w drops the symbol table and DWARF,
# and the two -X flags put this build's identity where the running server can read it:
# `main.commit` and `main.buildTime` are the variables `orc.man version` prints and the
# server logs as it comes up. The commit arrives from the build arg above because the
# context has no .git to ask.
#
# Two builds of an unchanged tree with the same stamp come out byte-identical - a test
# builds it twice and compares. The stamp is the one part of a build that is not a function
# of the tree, so it is the one part worth pinning: ORCMAN_BUILD_TIME from the commit
# (`git log -1 --format=%cI`) rather than the minute the build happened to run.
#
# This is set here, after the gate, on purpose: `go test -race` needs cgo, so turning it off
# before the check would turn the gate's race detector off with it. The builder image carries
# gcc, which is what the race runtime links against.
ENV CGO_ENABLED=0
RUN go build -trimpath -buildvcs=false -ldflags "-s -w -X main.commit=$ORCMAN_VERSION -X main.buildTime=$ORCMAN_BUILD_TIME" -o /out/orc.man .

# /data, owned by the uid the container runs as and open to nobody else. It is made here
# rather than at run time because scratch has no shell to make it in, and because a volume
# mounted without a name inherits the ownership of the directory in the image: that is what
# lets a bare `docker run` write to /data at all, while leaving the same uid unable to write
# anywhere else on the root filesystem.
RUN install -d -m 0700 -o 65532 -g 65532 /out/rootfs/data

# /etc/orc.man, at a mode of its own, made here for the same reason: scratch has no shell, and
# a directory COPY would otherwise create gets the mode of the file copied through it. A config
# copied at 0644 behind a created directory arrives behind a directory that is also 0644 -
# readable, and not passable - so the server cannot open its own default config as the USER this
# image names. Root never notices, because root does not need the execute bit.
RUN install -d -m 0755 /out/rootfs/etc/orc.man

# ---- final -------------------------------------------------------------
FROM scratch

# The CA bundle, because deliver_to and the router may be https: an outbound call to a
# certificate the image cannot verify fails, and the image would be the reason. Copied from
# the builder, so it is the same bundle the build was made against and no second base image
# enters the picture.
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt

# The zone database, as the zip the Go distribution itself carries, and the
# ZONEINFO line that points at it. Scratch has no /usr/share/zoneinfo, and
# a reminder set for "09:00 Europe/Berlin" resolves — at creation, once —
# through time.LoadLocation: without a zone database every named zone would
# refuse and every reminder would fall back to UTC. The zip from the builder
# is the same database the tests resolved against, ships at one-sixth the
# size of the unpacked directory, and needs no package manager.
COPY --from=build /usr/local/go/lib/time/zoneinfo.zip /usr/share/zoneinfo/zoneinfo.zip
ENV ZONEINFO=/usr/share/zoneinfo/zoneinfo.zip

COPY --from=build /out/orc.man /orc.man

# 0700 and uid 65532, as made above. The conversations live here and nowhere else.
COPY --from=build --chown=65532:65532 --chmod=0700 /out/rootfs/data /data

# The directories under / first, at the mode they asked for, so the config below copies into an
# /etc/orc.man that is already there and already passable. Without this line the COPY underneath
# creates the directory and gives it the config's own 0644, and the image cannot read its own
# default config as its own user.
COPY --from=build --chown=root:root --chmod=0755 /out/rootfs/etc /etc

# The default config: /data for the conversations and 0.0.0.0 for the listener. A run that
# names its own config replaces this one; see deploy/container-config.yaml.
COPY --from=build --chown=root:root --chmod=0644 /src/deploy/container-config.yaml /etc/orc.man/config.yaml
ENV ORCMAN_CONFIG=/etc/orc.man/config.yaml

# A number rather than a name: scratch has no /etc/passwd to look a name up in, and a uid
# that is not 0 is the point. Nothing in the image is writable by it except /data.
USER 65532:65532

# The working directory matters because a relative data_dir resolves against it: with this
# as / and no config naming /data, the built-in ./data is still /data, the one volume.
WORKDIR /

# /data is a volume by construction. Declaring it means the mount is there even when the run
# names none: docker gives the container an anonymous volume with the ownership of the
# directory above, so the conversations land in something `docker volume ls` shows and
# `docker run --rm` does not take away. Undeclared, an unmounted /data is a directory on the
# container's own overlay - writable, so the server starts happily, and gone with the
# container, so it forgets everything it was told. That is the failure this is here to make
# impossible. Mount something over it for anything worth keeping; if what you mount is not
# writable by 65532, the server says so on its way out instead of writing elsewhere. It is
# also what lets the container run with `--read-only`: /data is the only path it writes.
VOLUME ["/data"]

# Documentation rather than configuration: the port the config shipped above listens on. The
# config can move it and the health check follows it wherever it goes; this line only says what
# `docker run -P` would publish, and the run command above names the port itself.
EXPOSE 8090

# The server's own binary does the probe: `orc.man -healthcheck` reads the same config the
# server read and asks that address's /health, so it follows ORCMAN_LISTEN and -config
# rather than a port written twice. --start-period covers a slow first start - a volume
# still mounting, a binary still being pulled off the registry's wire - so a container that
# is merely slow to come up is not declared unhealthy while it does; --retries 3 means an
# unhealthy means three misses in a row, not one hiccup.
HEALTHCHECK --interval=30s --timeout=3s --start-period=45s --retries=3 \
  CMD ["/orc.man", "-healthcheck"]

# Exec form, so this is the process docker talks to: PID 1, with SIGTERM reaching the
# server's own graceful shutdown rather than a shell that would have to forward it.
# `docker stop` waits for the in-flight requests to finish and the lock to be released.
ENTRYPOINT ["/orc.man"]
