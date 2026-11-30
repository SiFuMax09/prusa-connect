# prusa-driver-prusalink

A connector module for a self-hosted **Prusa Connect Local** server
(`github.com/prusa3d/prusa-connect`) that talks to **PrusaLink**, the local
web server on 8-bit and Buddy-firmware Prusa printers
(`github.com/prusa3d/Prusa-Link`).

## Getting the latest build onto a server

`.github/workflows/build-prusalink.yml` rebuilds `server-prusalink` from this
fork's `main` on every push to it, and also whenever
`.github/workflows/sync-upstream.yml` has merged
`prusa3d/prusa-connect`'s latest commits in - so a server always has a build
that is both current and carries this driver. Every such build replaces the
assets on the rolling **`prusalink-latest`** release.

On the server, as root:

```bash
curl -fsSL https://github.com/SiFuMax09/prusa-connect/releases/download/prusalink-latest/install-server-prusalink.sh | bash
```

`install-server-prusalink.sh` downloads the binary and its `sha256sum -c`
checksum from that release, stops `prusa-connect`, backs the running binary
up once to `prusa-connect.orig`, installs the new one and restarts. Run it
again any time to pick up whatever was built most recently.

## Why this file exists

The original version of this driver was built and installed on
`connect.local.web-sache.de` on 2026-11-17, against a real MK3S+. No copy of
its Go source survived on this machine — only the compiled server binary
(`server-prusalink`, in Downloads) and a chat log describing what it did and
how it was deployed. This directory is a **reconstruction**, built from:

- `go tool nm` on the surviving binary (module path, type names, method
  names: `Driver`/`Session` for the outbound side, `PushDriver`/`pushDevice`
  for the inbound side, and the exact SDK interfaces
  `github.com/prusa3d/prusa-connect/sdk/connectorapi.{Driver,Session}` they
  implement),
- the chat log's description of behaviour and config keys (`timeout`,
  `poll`, `motion` for `prusalink`; `quiet`, `command_timeout`, `motion`,
  `allow_fingerprints` for `prusalink-push`),
- the official SDK's own reference driver and scaffold
  (`adapters/connector/echo`, `cmd/scaffold-driver/templates`) in
  `github.com/prusa3d/prusa-connect`, and
- PrusaLink's published OpenAPI spec
  (`github.com/prusa3d/Prusa-Link-Web/spec/openapi.yaml`).

It compiles against the real SDK (`go build ./...` and `go test ./...` both
pass in this directory) and its logic is sound, but **it has not been run
against a real printer or a real Connect Local server.** Treat it as a
re-implementation to test and adjust, not a restored original.

## Two connectors, one printer at a time

### `prusalink` (outbound)

The server dials the printer directly, the way a `connector-endpoint` entry
works:

```
curl -X PUT https://connect.local.web-sache.de/api/v1/connector-endpoints/mk3s-1 \
  -H 'Content-Type: application/json' -H 'If-None-Match: *' \
  -H "Authorization: Bearer $TOKEN" \
  -d '{"connector":"prusalink","address":"http://192.168.1.50","enabled":true,"options":{"api_key":"<PrusaLink API key>"}}'
```

It polls PrusaLink's own REST API (`/api/v1/info`, `/api/version`,
`/api/v1/status`, `/api/v1/storage`, `/api/v1/files/{storage}/{path}`)
directly, authenticating with the `X-Api-Key` header PrusaLink expects. This
is the connector that can list files, create/delete folders, upload G-code
and start a print — the inbound one below cannot.

Config block (`core.connectors.prusalink.config`):

```yaml
core:
  connectors:
    prusalink:
      type: prusalink
      enabled: true
      config:
        timeout: 10s
        poll: 2s
        motion: false
```

### `prusalink-push` (inbound)

No `api_key`, no `connector-endpoint`, no address the server needs to reach.
Enter the server's own address in PrusaLink's **Settings → Connect** page
and click "Verbinden"; the server's own registration handshake (answered by
a core `xbuddy` connector, not by this module — see below) issues a code to
confirm, then this driver answers `/p/telemetry`, `/p/events` and
`/p/camera` for that session.

```yaml
core:
  connectors:
    xbuddy:
      type: xbuddy
      enabled: true
      config:
        mode: token
    prusalink-push:
      type: prusalink-push
      enabled: true
      config:
        quiet: 40s
        command_timeout: 30s
        motion: false
```

**Known limits, same ones the original chat log called out:**

- No file listing, no upload, no job commands — this path never opens a
  connection the server can write back on, so `Do` always refuses.
- The camera route is acknowledged and discarded, not forwarded anywhere.
- There is no token check on `/p/telemetry` beyond `allow_fingerprints`; the
  device is identified only by the serial it reports. Treat it as a trusted
  home network, not as something to expose past it.
- Use only one of the two connectors per physical printer.

**Wire format uncertainty:** the exact bytes PrusaLink posts to
`/p/telemetry` and `/p/events` were not recovered — see the comment at the
top of `push.go`. The shapes here follow PrusaLink's published `/api/v1/status`
fields as the closest documented reference, and the log confirms *that* a
real MK3S+ was admitted this way, but not the literal JSON. Capture a real
`POST /p/telemetry` body (`tcpdump`/`mitmproxy` on the Pi, or `level: debug`
on the server) and adjust `wireTelemetry` in `push.go` if the state does not
settle the way the original session's log describes.

## Building

```console
$ go build ./...
$ go test ./...
```

To link it into an actual Prusa Connect Local server binary, see
`build.yaml`: point `core.path` at a checkout of
`github.com/prusa3d/prusa-connect` and run

```console
$ make compose-build CONFIG=/path/to/this/directory/build.yaml
```

from inside that checkout.

## Deploying (same steps the chat log used)

```bash
systemctl stop prusa-connect
install -m 0755 bin/server-prusalink /var/lib/prusa-connect/bin/prusa-connect
systemctl start prusa-connect
journalctl -u prusa-connect --since "1 min ago" --no-pager \
  | grep -E "connector mounted|connector dials|level=ERROR"
```

Expect `connector dials ... connector=prusalink` and, if `prusalink-push` is
enabled, `connector mounted ... connector=prusalink-push
routes=[/p/telemetry /p/events /p/camera]`.
