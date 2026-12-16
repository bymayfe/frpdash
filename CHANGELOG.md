# Changelog

Notable changes to frpdash. Versions follow [Semantic Versioning](https://semver.org).

## 0.1.2 - 2026-12-16

### Added

- **Turn tunnels off on the client machine.** `sudo frpdash` lists the machine's tunnels to turn on or off; `frpdash off`,
  `on` and `status` do the same from the command line. Without a name, `off` stops the agent and keeps it stopped after a
  restart. The panel shows what is turned off but cannot turn it back on.
- **Edit services** in the panel: name, protocol, local address and VDS port. Granted access stays.
- Copy buttons for addresses and commands.
- The panel footer shows the version and build time.

### Changed

- Redesigned panel: every service shows the route that leads to it, with light and dark mode and a phone layout.
- The client page refreshes its online status on its own.
- When granting access, only clients that do not have it yet are offered.
- The service form keeps what you typed after an error.

### Fixed

- A VDS port typed by hand outside 20000-20999 was accepted by the panel but refused by frps ("port not allowed").
- A client that was deleted and added again on the same machine could miss its new services.

### Upgrading

Update the server first. The new commands need the new version on the client too: on the client page choose **Connect
again** and run the line it shows on that machine. Services and access are kept.

## 0.1.1 - 2026-11-29

### Security

- Changing a password ends all of that user's sessions.
- Panel logins are limited per IP address and username (5 failures in 15 minutes).
- Stricter systemd sandboxing and connection timeouts.

### Changed

- Internal packages reorganised; no change in behaviour.

## 0.1.0 - 2026-11-22

First release: web panel for frps and frpc, one-line client install, public (tcp/udp) and private (stcp) services, and
firewall management.
