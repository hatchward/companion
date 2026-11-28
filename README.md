# hatchward/companion

The code that runs inside a [Hatchward](https://hatchward.dev) **companion**: a
container the Hatchward runner starts next to an assignment's agent. A
**broker** companion holds one of the project's declared secrets, so the agent
can use that secret without ever holding it.

This repository has:

- [`cmd/hatchward-companion`](cmd/hatchward-companion), the helper binary built
  into every companion image. Its [README](cmd/hatchward-companion/README.md) is
  the companion contract: how the runner runs your image, and what a custom
  broker image has to do.
- [`companionhelper`](companionhelper), the helper's Go package. The Hatchward
  runner imports it to test its own side of the contract.
- [`images/ssh-agent`](images/ssh-agent), the built-in ssh-agent broker, published
  as `ghcr.io/hatchward/companion-ssh-agent:<version>` for linux/amd64 and
  linux/arm64.
- [`examples/examplebroker`](examples/examplebroker), a minimal custom broker:
  a database-style auth proxy you can start from.

## Develop

```bash
go vet ./...
go test ./...
docker build -f images/ssh-agent/Dockerfile -t companion-ssh-agent .
```

## Release

The image's version is its own semver, separate from Hatchward's. Add
`.github/releases/v<version>.md` and a `CHANGELOG.md` entry, merge them to
`main`, then run:

```bash
bin/release <version>
```

The script checks that the version moves forward, the commit is `main`'s tip,
CI passed on it, and the notes exist. Then it pushes the tag. The tag's CI run
publishes the image (it never overwrites a published version) and creates the
GitHub release. A runner uses the new image only after a reviewed hatchward
change pins it.
