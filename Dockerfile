# The image this project's runs and its post-merge check start from.

# It belongs to the project because the toolchain inside it is the project's business.
# The machine's orc-ai:latest ships whatever Go Alpine's apk happens to carry - 1.26.10
# today - and a Go older than this module's go directive refuses to build it at all, so
# an image that is not this repository's decides what Go this repository may use. Here the
# version is pinned instead, and it is pinned at the version go.mod names.
#
# When go.mod's go directive moves, move GO_VERSION here and rebuild:
#
#   docker build -t orc-man:latest .
#
# config.yaml names the result in docker.image, and a running server picks that up on
# SIGHUP or POST /reload. Runs already in flight keep the image they started from.

FROM alpine:3

RUN apk add --update --no-cache npm git curl ca-certificates tar gzip

# Go, from the official tarball, at go.mod's version, verified against the sha256 go.dev
# publishes for this exact file: a toolchain pulled over the network with nothing to
# compare it to is a build that can quietly be anything.
ENV GO_VERSION=1.27.3
ENV GO_SHA256=65efbc80fdc1fa2cd2631cad5b481777a68e8725f34e89f50fc6ac714e379b40
RUN arch=$(apk --print-arch) && \
    if [ "$arch" != "x86_64" ]; then \
      echo "GO_SHA256 is the go${GO_VERSION}.linux-amd64 hash; add the one for $arch" >&2; \
      exit 1; \
    fi && \
    curl -fsSL "https://go.dev/dl/go${GO_VERSION}.linux-amd64.tar.gz" -o /tmp/go.tgz && \
    echo "${GO_SHA256}  /tmp/go.tgz" | sha256sum -c - && \
    tar -C /usr/local -xzf /tmp/go.tgz && \
    rm /tmp/go.tgz
ENV PATH=/usr/local/go/bin:$PATH

# The agent. Unpinned, the way this machine installs it, so a new pi reaches every project
# here the day it ships; --ignore-scripts because a build hook runs as root at build time.
RUN npm install -g --ignore-scripts @earendil-works/pi-coding-agent

# pi writes into its agent directory as it starts - a session directory, a trust lock -
# under a HOME the harness sets to /tmp, and Docker makes the parent of any bind target
# root-owned. Make it here, and leave it open to whoever the container runs as: the host's
# uid, which is not a fixed one. The project's config.yaml binds models.json and mcp.json
# into this directory.
RUN mkdir -p /tmp/.pi/agent && chmod 777 /tmp/.pi/agent

WORKDIR /work
ENTRYPOINT [ "pi" ]
