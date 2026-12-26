# Changelog

All notable changes to the `pkg/pulse/pulseoutbox` module are documented here. Format:
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/). The module is versioned on its own, with tags
`pkg/pulse/pulseoutbox/vX.Y.Z`, apart from the Pulse releases in [the root changelog](../../../CHANGELOG.md).

## [0.1.0] - 2026-12-26

### Added

- `New` and `Connect`: a Pulse client as a `natsoutbox.Conn` of
  [go-x natsoutbox](https://pkg.go.dev/github.com/aurimasniekis/go-x/natsoutbox), for an outbox relay or a
  `natsoutbox.Switch` (PL-SDK-008). Requires go-pulse v0.2.4.

[0.1.0]: https://github.com/aurimasniekis/go-pulse/releases/tag/pkg%2Fpulse%2Fpulseoutbox%2Fv0.1.0
