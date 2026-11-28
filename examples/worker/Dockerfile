# syntax=docker/dockerfile:1
#
# An idle agent for a phei team: Claude Code with phei's hooks and MCP
# tools, waiting for tasks (`phei team worker`). See docs/agent-teams.md.
#
#   docker build -f examples/worker/Dockerfile -t phei-worker .
#   docker run -d -e PHEI_URL=https://phei.example.org -e PHEI_TOKEN=... \
#     -e PHEI_WORKER_TEAM=shop -e CLAUDE_CODE_OAUTH_TOKEN=... \
#     -v ./shop:/work phei-worker

FROM --platform=$BUILDPLATFORM golang:1.27-trixie AS build
ARG TARGETOS TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags "-s -w" -o /out/phei .

FROM node:22-trixie-slim
ARG CLAUDE_CODE_VERSION=2.1.332
RUN apt-get update && apt-get install -y --no-install-recommends git ca-certificates \
    && rm -rf /var/lib/apt/lists/* \
    && npm install -g @anthropic-ai/claude-code@${CLAUDE_CODE_VERSION} \
    && npm cache clean --force
COPY --from=build /out/phei /usr/local/bin/phei
COPY examples/worker/entrypoint.sh /usr/local/bin/phei-worker
COPY examples/worker/settings.json /home/node/.claude/settings.json
RUN mkdir -p /work && chown -R node:node /work /home/node/.claude
# Claude Code refuses to skip permission prompts as root; the container is
# the sandbox, so the agent runs as node without prompts nobody would see.
USER node
WORKDIR /work
ENTRYPOINT ["phei-worker"]
