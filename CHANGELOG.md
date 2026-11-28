# Changelog

## [0.2.0] - 2026-11-28

The first release from this repository. The helper and the ssh-agent broker
image move here from hatchward/core, so the published image's source is public.

### Changed

- The helper's Go package is now `github.com/hatchward/companion/companionhelper`.
- The example custom broker moves to `examples/examplebroker`, and its image is
  based on `alpine:3.23`.
- Helper errors no longer carry Hatchward CLI error codes. They never reached
  the runner, so the messages are unchanged.

## [0.1.0] - 2026-11-28

`ghcr.io/hatchward/companion-ssh-agent:v0.1.0` was published from
hatchward/core before this repository existed.
