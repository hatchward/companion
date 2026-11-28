# syntax=docker/dockerfile:1
#
# A minimal custom broker image. Hatchward's runner Docker tests build it; it
# is never published. Build the two binaries for the daemon's architecture into
# the build context first:
#
#   CGO_ENABLED=0 go build -trimpath -o hatchward-companion ./cmd/hatchward-companion
#   CGO_ENABLED=0 go build -trimpath -o example-broker ./examples/examplebroker
#
# then list the built image in the runner's runtime.companionImages.

ARG BASE_IMAGE=alpine:3.23
FROM ${BASE_IMAGE}
COPY hatchward-companion example-broker /usr/local/bin/
RUN ln -s hatchward-companion /usr/local/bin/hatchward-channel \
 && ln -s example-broker /usr/local/bin/example-broker-configure \
 && adduser -D -H -u 10004 broker
# The broker's own listener inside the companion; the agent reaches it on
# whatever endpoint the project declares.
ENV HATCHWARD_COMPANION_BROKER=custom \
    HATCHWARD_COMPANION_ENDPOINTS=pg=tcp:127.0.0.1:15432 \
    HATCHWARD_COMPANION_CONFIGURE=/usr/local/bin/example-broker-configure \
    EXAMPLE_BROKER_UPSTREAM=db.example.test:5432
USER 10004:10004
ENTRYPOINT ["/usr/local/bin/example-broker"]
LABEL org.hatchward.companion.contract="1"
