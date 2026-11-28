# syntax=docker/dockerfile:1
#
# The built-in ssh-agent broker's companion image.
# Build from the repository root:
#
#   docker build -f images/ssh-agent/Dockerfile -t companion-ssh-agent .
#
# The runner starts it with --network none, a read-only root, every
# capability dropped and a 1 MiB tmpfs at /run/agent for the agent's socket.
# PID 1 is ssh-agent; `hatchward-companion configure` loads the key with
# destination constraints (ssh-add -h, OpenSSH 8.9 or later) and
# `hatchward-channel ssh-agent` carries one agent connection.
#
# A v* tag publishes it as ghcr.io/hatchward/companion-ssh-agent:<tag>
# (.github/workflows/ci.yml), and the Hatchward runner pins that version tag.

ARG GO_IMAGE=golang:1.26.5-alpine3.23
ARG BASE_IMAGE=alpine:3.23

FROM ${GO_IMAGE} AS helper
WORKDIR /src
COPY go.mod ./
COPY cmd/hatchward-companion ./cmd/hatchward-companion
COPY companionhelper ./companionhelper
RUN CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o /out/hatchward-companion ./cmd/hatchward-companion

FROM ${BASE_IMAGE}
RUN apk add --no-cache openssh-client-default \
 && ssh -V 2>&1 | grep -Eq '^OpenSSH_(8\.9|9\.|[1-9][0-9]+\.)' \
 && adduser -D -H -u 10003 companion
COPY --from=helper /out/hatchward-companion /usr/local/bin/hatchward-companion
RUN ln -s hatchward-companion /usr/local/bin/hatchward-channel
ENV HATCHWARD_COMPANION_BROKER=ssh-agent \
    HATCHWARD_COMPANION_ENDPOINTS=ssh-agent=unix:/run/agent/ssh-agent.sock
USER 10003:10003
ENTRYPOINT ["/usr/bin/ssh-agent", "-D", "-a", "/run/agent/ssh-agent.sock"]
LABEL org.hatchward.companion.contract="1" \
      org.hatchward.companion.broker="ssh-agent"
