# hatchward-companion: the companion contract

A **companion** is a container the Hatchward runner starts beside an
assignment's agent. A **broker** companion holds one of the project's declared
secrets, so the agent can use the secret without ever holding it. Hatchward
ships one built-in broker (`ssh-agent`). Any other image an operator trusts can
be a **custom broker**.

This directory is the helper binary image authors build into a custom broker.
It implements the runner's side of the contract, so your image only has to hand
the secret to its own process and serve its endpoint.

## Trust

The runner starts a custom broker only when both of these hold:

- The project declares the secret with `delivery.mode: broker`, an `image`
  pinned by digest, an `endpoint`, and optional `egress`, and the runner's
  operator pinned that rule with `hatchward project secrets`.
- The operator lists the exact same image reference in `runner.yml`:

  ```yaml
  runtime:
    companionImages:
      - ghcr.io/acme/db-auth-proxy@sha256:<64 hex>
  ```

Otherwise the runner refuses the assignment before accepting it.

## How the runner runs your image

The runner creates your container with `--network none`, a read-only root,
every capability dropped, `no-new-privileges`, `--ipc none`, `--pids-limit 256`,
no log driver, and 64 MiB and 0.25 CPU taken from the assignment's ceilings.
The only writable path is a 1 MiB `noexec` tmpfs at `/run/hatchward`, shared
with the helper. Your image's `ENTRYPOINT` is PID 1 and must keep running.

Then, in order:

1. `hatchward-companion configure`, with the configuration on stdin. It must
   exit 0 within 30 s.
2. With egress, the runner starts four `hatchward-channel` helpers (below).
3. `hatchward-companion ready`, repeated until it exits 0, for up to 30 s.
4. The agent starts. Each agent connection to your endpoint runs
   `hatchward-channel <endpoint>` in your container, at most four at once.
5. When the assignment ends, the runner removes the container.

A failure at step 1 or 3 fails the assignment with the fixed reason
`companion unavailable`. Your stderr goes to the runner host's log only.

## Commands

Install the binary at `/usr/local/bin/hatchward-companion` and link
`/usr/local/bin/hatchward-channel` to it.

| Command | What it does |
|---|---|
| `hatchward-companion configure` | Reads and checks the configuration, starts the gateway when it has a `proxy`, then runs your configure hook with the configuration on its stdin. |
| `hatchward-companion ready` | Exits 0 when the gateway (if started) has a runner helper, and your ready hook exits 0, or, without a ready hook, every endpoint in `HATCHWARD_COMPANION_ENDPOINTS` accepts a connection. |
| `hatchward-channel <endpoint>` | Carries one agent connection to the endpoint's address in your container. It dials only when the first bytes arrive. |
| `hatchward-channel` | Carries one connection from the gateway to the runner's proxy. |
| `hatchward-companion gateway` | The gateway itself. `configure` starts it; you never run it. |

## Image environment

| Variable | Required | Meaning |
|---|---|---|
| `HATCHWARD_COMPANION_BROKER` | yes | `custom`. |
| `HATCHWARD_COMPANION_ENDPOINTS` | yes | Where each endpoint is served inside your container: comma-separated `name=tcp:127.0.0.1:<port>` or `name=unix:/run/hatchward/<file>`. The name is the project's `endpoint.name`. |
| `HATCHWARD_COMPANION_CONFIGURE` | yes | Absolute path of your configure hook, run with no arguments. It hands the secret to your broker and exits 0, or non-zero to fail the assignment. |
| `HATCHWARD_COMPANION_READY` | no | Absolute path of your ready hook, run with no arguments. |

These are fixed by your image. Nothing the runner or the project sends can
change them.

## The configuration

`configure` and your hook receive exactly this JSON on stdin, with no other
keys:

```json
{
  "secrets": { "db_password": "<base64 of the secret file's bytes>" },
  "proxy": {
    "url": "http://hatchward:<token>@127.0.0.1:3128",
    "ca": "-----BEGIN CERTIFICATE-----\n..."
  },
  "endpoints": [ { "name": "pg" } ]
}
```

- `secrets` has exactly one entry: the declared secret's name and its value.
  The runner trims one trailing line ending from the secret file. Keep the value
  in memory only.
- `proxy` is present only when the project declares `egress`. Use the URL as
  an HTTP CONNECT proxy, for example as `HTTPS_PROXY`. The token in it is this
  companion's own credential. It reaches exactly the declared `egress` host and
  port pairs as raw tunnels: no TLS termination, no other destination, and
  public addresses only. `ca` is the assignment proxy's CA. A raw tunnel
  doesn't need it.
- `endpoints` has exactly one entry, the project's `endpoint.name`, which must
  appear in `HATCHWARD_COMPANION_ENDPOINTS`.

## Egress: the companion-side gateway

Your container has no network. When the configuration has a `proxy`,
`configure` starts the gateway, which listens on `127.0.0.1:3128` inside your
container. Each connection to it is paired with one idle `hatchward-channel`
helper, which the runner bridges to the assignment's egress proxy. The gateway
never reads the bytes. The proxy checks your credential and refuses anything
not in your `egress`. The gateway holds at most four helpers, and a connection
waits up to 15 s for one.

## What the agent sees

The agent never sees the secret. It reaches your endpoint at the listener the
project declared, not at the one in `HATCHWARD_COMPANION_ENDPOINTS`. The
project names env keys for the agent, and the runner fills each from that
listener:

| Token | TCP endpoint | Socket endpoint |
|---|---|---|
| `address` | the listen address, such as `127.0.0.1` | — |
| `port` | the port, such as `5432` | — |
| `socket` | — | `/run/hatchward/<socket>.sock` |
| `url-host` | the listen address | the percent-encoded socket path, such as `%2Frun%2Fhatchward%2Fpg.sock` |

## Example

[`examples/examplebroker`](../../examples/examplebroker) is a minimal
database-style auth proxy that Hatchward's runner Docker tests build. It isn't published.
Its `Dockerfile` shows the layout:

```dockerfile
FROM alpine:3.23
COPY hatchward-companion example-broker /usr/local/bin/
RUN ln -s hatchward-companion /usr/local/bin/hatchward-channel \
 && ln -s example-broker /usr/local/bin/example-broker-configure \
 && adduser -D -H -u 10004 broker
ENV HATCHWARD_COMPANION_BROKER=custom \
    HATCHWARD_COMPANION_ENDPOINTS=pg=tcp:127.0.0.1:15432 \
    HATCHWARD_COMPANION_CONFIGURE=/usr/local/bin/example-broker-configure
USER 10004:10004
ENTRYPOINT ["/usr/local/bin/example-broker"]
```

Build the helper with `CGO_ENABLED=0 go build -trimpath ./cmd/hatchward-companion`
from this repository's root.
