# lantern-box

Lantern Box is a censorship circumvention proxy and client platform that's built on [sing-box](https://github.com/SagerNet/sing-box) -- the universal proxy platform -- with extra protocols built for places where the internet comes with walls. It adds [Samizdat](https://github.com/getlantern/samizdat), [Reflex](https://github.com/getlantern/engineering/issues/3166), [WATER](https://arxiv.org/html/2312.00163v2), [Outline SDK smart dialer](https://github.com/Jigsaw-Code/outline-sdk/tree/main/x/smart), [AmneziaWG](https://docs.amnezia.org/documentation/amnezia-wg/), [ALGeneva](https://www.usenix.org/system/files/sec22-harrity.pdf), and Hysteria2X (hysteria2 with QUIC-censorship evasions) to the sing-box ecosystem.

The goal is to be as useful as possible to the censorship circumvention community. Operators are encouraged to run servers and hand configs to users. We contribute changes upstream whenever we can.

There are three ways to use lantern-box:

1. **[Run a Lantern node](#run-a-lantern-node)** -- install it at home or on a VPS and it serves Lantern users, with its config from Lantern. Nothing to configure.
2. **Run the server binary** -- deploy it on a VPS and hand JSON configs to users. You get every sing-box protocol plus the Lantern additions.
3. **Import it as a Go library** -- integrate the protocols into your own tooling. One function call registers everything.

---

## Run a Lantern node

A Lantern node helps people in censored countries reach the open internet. It registers with Lantern, which sends it a proxy config and fresh credentials every hour, and Lantern's apps send users to it. A node in an uncensored country also runs an [Unbounded](https://github.com/getlantern/unbounded) volunteer, which relays for users over WebRTC.

Anyone in a country without internet censorship can run one. There's no sign-up.

**macOS, or Linux with Homebrew:**

```bash
brew install getlantern/tap/lamplighter
brew services start lamplighter
```

The formula used to be called `lantern-box`. If you installed that one, run `brew services stop lantern-box && brew uninstall lantern-box` first. The new formula moves the node's state over, so it keeps its identity and port. `install.sh` does this for you.

**Linux** (Debian, Ubuntu, Fedora, RHEL 8+, openSUSE or any other with systemd 235 or later, on amd64 or arm64):

```bash
curl -fsSL https://raw.githubusercontent.com/getlantern/lantern-box/main/install.sh | sh
```

It installs the latest Lamplighter release's `.deb` or `.rpm`, or its tarball, after checking it against the release's checksums, and starts the `lantern-node` systemd service, which runs as an unprivileged user and starts on boot. Run it again to upgrade. To pass flags, set them first:

```bash
curl -fsSL https://raw.githubusercontent.com/getlantern/lantern-box/main/install.sh |
  LANTERN_NODE_ARGS="--bandwidth-limit 10mbit" sh
```

Setting `LANTERN_NODE_ARGS` replaces any flags set before, so give all you want, or set it empty to clear them. Run without it, as to upgrade, the installer keeps them.

**Docker** (Linux, amd64):

```bash
docker run -d --name lantern-node --restart unless-stopped --network host \
  --stop-timeout 70 -v lantern-node:/var/lib/lantern-node \
  --entrypoint /usr/local/bin/lantern-box \
  getlantern/lantern-box:latest serve --register --state-dir /var/lib/lantern-node
```

Host networking lets the node find your router and be reached on its port. The longer stop timeout gives the node time to deregister and remove its port forward when it stops.

**Anywhere else**, download a binary from [Releases](https://github.com/getlantern/lantern-box/releases) and run:

```bash
lantern-box serve --register
```

### Ports

The node listens on a random TCP port, chosen on first run and kept. At home it asks your router to forward that port, over UPnP, NAT-PMP or PCP, and removes the forward when it stops. If your router doesn't support those, forward the port yourself and pass `--no-port-mapping`. On a VPS, open the port in its firewall. Lantern checks that it can reach the node before sending users to it. The node's log shows the port.

### Options

| Flag | What it does |
| ---- | ------------ |
| `--bandwidth-limit` | Caps the Unbounded volunteer's traffic in each direction, such as `10mbit` or `2MB/s`. |
| `--max-peers` | How many users the Unbounded volunteer serves at once. |
| `--port` | Listen on this port instead of a random one. |
| `--no-port-mapping` | Don't ask the router to forward the port. |
| `--state-dir` | Where the node keeps its identity and port. |

How you set them depends on how the node runs:

- **systemd:** run `install.sh` again with `LANTERN_NODE_ARGS`, or set `LANTERN_NODE_ARGS="..."` in `/etc/lantern-box/node.env` and run `sudo systemctl restart lantern-node`.
- **Homebrew:** put them in `$(brew --prefix)/etc/lamplighter.args` and run `brew services restart lamplighter`.
- **Docker:** stop and remove the container, then run it again with them after `--state-dir /var/lib/lantern-node`.

`LANTERN_NODE_ARGS` and the Homebrew flags file are split at whitespace, so a value there can't contain a space. In the Homebrew file, quotes are taken literally, so write `--max-peers 5`, not `--max-peers "5"`; a word starting with `#` begins a comment; and the service sets `--state-dir` itself, so the file's is ignored. Docker takes ordinary shell arguments.

The node keeps its identity and port in `node.json` in its state directory: `/var/lib/lantern-node` for the systemd service, `$(brew --prefix)/var/lamplighter` for Homebrew, and `lantern-box` in your user config directory otherwise. To start over as a new node on a new port, stop the node and delete it.

### Managing the node

| | Homebrew | systemd | Docker |
| --- | --- | --- | --- |
| Status | `brew services info lamplighter` | `systemctl status lantern-node` | `docker ps -f name=lantern-node` |
| Logs | `tail -f $(brew --prefix)/var/log/lamplighter.log` | `journalctl -u lantern-node -f` | `docker logs -f lantern-node` |
| Stop | `brew services stop lamplighter` | `sudo systemctl disable --now lantern-node` | `docker stop lantern-node && docker rm lantern-node` |
| Uninstall | `brew uninstall lamplighter`, then delete `$(brew --prefix)/etc/lamplighter.args` and `$(brew --prefix)/var/log/lamplighter.log`, and `$(brew --prefix)/var/lamplighter` (or `var/lantern-node`, from the old formula) to forget the node | `sudo apt remove lantern-box`, `sudo dnf remove lantern-box`, or remove `/usr/bin/lantern-box` and `/etc/systemd/system/lantern-node.service`; then delete `/etc/lantern-box/node.env`, and `/var/lib/private/lantern-node` and `/var/lib/lantern-node` to forget the node | `docker volume rm lantern-node` |

## Quick Start: Run the Server

Build and run the lantern-box binary:

```bash
cd cmd
make
cd -
./cmd/lantern-box run --config config.json
```

This gives you a full sing-box server with all built-in protocols (Shadowsocks, VMess, Trojan, Hysteria, WireGuard, etc.) plus the Lantern protocols documented below. The rest of this README is about what goes inside `config.json`.

## Quick Start: Go Library Integration

If you're building your own Go tool and want to use the Lantern protocols (client-side or server-side), import lantern-box as a module:

```bash
go get github.com/getlantern/lantern-box@latest
```

Then call `BaseContext()` to get a context with all sing-box and lantern-box protocols registered:

```go
package main

import (
	"os"

	box "github.com/sagernet/sing-box"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common/json"

	lanternbox "github.com/getlantern/lantern-box"
)

func main() {
	// Register all sing-box + lantern-box protocols
	ctx := lanternbox.BaseContext()

	// Load your config (same JSON format as the CLI)
	content, _ := os.ReadFile("config.json")
	options, _ := json.UnmarshalExtendedContext[option.Options](ctx, content)

	// Create and start the instance
	instance, _ := box.New(box.Options{
		Context: ctx,
		Options: options,
	})
	instance.Start()
}
```

`BaseContext()` registers every protocol -- Samizdat, WATER, ALGeneva, Outline SDK, AmneziaWG, plus all the sing-box built-ins. The JSON config format is the same whether you use the CLI binary or the library.

---

## Protocol Guide

Pick the protocol that fits your threat model.

| Protocol | Threat Model | Keys/Certs? | Server Needed? |
|---|---|---|---|
| **Samizdat** | Full DPI resistance (Russia-grade TSPU) | X25519 + TLS cert | Yes |
| **Reflex** | TLS fingerprinting + SNI extraction | TLS cert (self-signed) | Yes |
| **WATER** | Pluggable transport (swap WASM modules) | WASM hash | Yes |
| **Outline SDK** | DNS/SNI blocking (smart dialer) | No | No |
| **AmneziaWG** | WireGuard protocol fingerprinting | WireGuard keys | Yes |
| **ALGeneva** | HTTP-level DPI (header inspection) | No | Yes |
| **Hysteria2X** | QUIC Initial / SNI inspection (China's GFW) | Same as hysteria2 | Yes (stock hysteria2) |
| **Glamour** | TLS ClientHello / SNI inspection, under a TLS outbound | No | No (any TLS server) |

---

### Samizdat

[Samizdat](https://github.com/getlantern/samizdat) is built to defeat the full spectrum of modern DPI, including Russian TSPU infrastructure. It makes proxy traffic look like a browser visiting a real website over HTTP/2:

- **TLS 1.3** with a Chrome fingerprint via uTLS
- **HTTP/2 CONNECT** tunneling, with many streams sharing each TLS connection (100 by default, `max_streams_per_conn`)
- **Authentication in the TLS SessionID:** version 2 is sealed with an X25519 secret and bound to the whole ClientHello, as in REALITY; each server refuses SessionIDs it has already accepted, for as long as it remembers them (see `replay_window`)
- **TCP-level masquerade:** with `masquerade_domain` set, every connection that doesn't authenticate, including probes that aren't TLS, is forwarded to that real cover site (without it, such connections are closed)
- **Connection-start shaping:** the first 10 TLS records after the handshake follow sizes and directions drawn from a model of real TLS (CenKL, IEEE S&P 2027)
- **Geneva-inspired fragmentation** of the ClientHello around the SNI (best effort)
- **A lean HTTP/2 server** on the inbound: 66–90% less server CPU per GB downloaded in samizdat's benchmarks, and about half the CPU in a loopback test through lantern-box (#442)

**When to use it:** The censor is doing deep packet inspection, active probing, and traffic analysis. You need the heavy artillery.

See the [samizdat README](https://github.com/getlantern/samizdat/blob/main/README.md) for the full protocol design.

#### Credential generation

You need an X25519 keypair, a short ID, and a TLS certificate.

**Option A -- samizdat tool:**

```bash
go run github.com/getlantern/samizdat/cmd/samizdat-server --genkeys
```

**Option B -- openssl (for CI or scripting):**

```bash
# X25519 keypair
openssl genpkey -algorithm X25519 -out priv.pem
PRIVATE_KEY=$(openssl pkey -in priv.pem -outform DER | tail -c 32 | xxd -p | tr -d '\n')
PUBLIC_KEY=$(openssl pkey -in priv.pem -pubout -outform DER | tail -c 32 | xxd -p | tr -d '\n')

# Random short ID
SHORT_ID=$(openssl rand -hex 8)

# Self-signed TLS certificate
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 \
  -keyout key.pem -out cert.pem -days 365 -nodes \
  -subj "/CN=example.com"
```

#### Server config

```json
{
  "log": { "level": "info" },
  "inbounds": [
    {
      "type": "samizdat",
      "tag": "samizdat-in",
      "listen": "::",
      "listen_port": 443,
      "private_key": "PRIVATE_KEY_HEX",
      "short_ids": ["SHORT_ID_HEX"],
      "cert_path": "/etc/ssl/certs/cert.pem",
      "key_path": "/etc/ssl/private/key.pem",
      "masquerade_domain": "ok.ru"
    }
  ],
  "outbounds": [
    {
      "type": "direct",
      "tag": "direct"
    }
  ]
}
```

#### Client config

```json
{
  "inbounds": [
    {
      "type": "mixed",
      "tag": "mixed-in",
      "listen": "127.0.0.1",
      "listen_port": 1080
    }
  ],
  "outbounds": [
    {
      "type": "samizdat",
      "tag": "samizdat-out",
      "server": "YOUR_SERVER_IP",
      "server_port": 443,
      "public_key": "PUBLIC_KEY_HEX",
      "short_id": "SHORT_ID_HEX",
      "server_name": "ok.ru"
    }
  ]
}
```

#### All client options

| Field | Type | Default | Description |
|---|---|---|---|
| `public_key` | string | *required* | Server X25519 public key (64 hex chars) |
| `short_id` | string | *required* | Pre-shared 8-byte ID (16 hex chars) |
| `server_name` | string | | Cover site SNI (e.g. `"ok.ru"`) |
| `fingerprint` | string | `"chrome"` | TLS fingerprint: `"chrome"`, `"firefox"`, `"safari"` |
| `cert_spki_sha256` | string | | Pin the server's certificate (SHA-256 of its SubjectPublicKeyInfo, 64 hex chars). With it, a connection the server sends to the cover site (for instance because the client's clock is too far off) fails the TLS handshake. Without it, the client completes the cover site's handshake and sends its CONNECT requests, and their destinations, to the cover site |
| `disable_shaping` | bool | `false` | Don't shape the first TLS records after the handshake. Works with any server |
| `legacy_auth` | bool | `false` | Send version 1 auth, for servers older than version 2 (set `disable_shaping` too) |
| `disable_tcp_fragmentation` | bool | `false` | Don't fragment the ClientHello |
| `max_streams_per_conn` | int | `100` | Max H2 streams per TLS connection |
| `idle_timeout` | string | `"5m"` | Close idle connections after this duration |
| `connect_timeout` | string | `"15s"` | TCP+TLS connect timeout |
| `disable_jitter`, `max_jitter_ms` | | | Ignored. Samizdat's per-write timing jitter was removed; the keys still parse so older configs keep working |
| `disable_record_fragmentation` | bool | | No effect: samizdat doesn't implement record fragmentation |

#### All server options

| Field | Type | Default | Description |
|---|---|---|---|
| `private_key` | string | *required* | Server X25519 private key (64 hex chars) |
| `short_ids` | string[] | *required* | Allowed client short IDs |
| `cert_path` | string | | Path to TLS certificate PEM file |
| `key_path` | string | | Path to TLS key PEM file |
| `cert_pem` | string | | Inline TLS certificate PEM |
| `key_pem` | string | | Inline TLS key PEM |
| `masquerade_domain` | string | | Cover site that every connection that doesn't authenticate is forwarded to. Without it, those connections are closed, even with `masquerade_addr` set |
| `masquerade_addr` | string | | IP:port override for the cover site |
| `masquerade_idle_timeout` | string | `"5m"` | Accepted but not enforced yet: samizdat's masquerade doesn't apply an idle timeout |
| `masquerade_max_duration` | string | `"10m"` | Max masquerade connection duration |
| `max_concurrent_streams` | int | `250` | Max H2 streams per connection |
| `disable_shaping` | bool | `false` | Refuse clients that shape. Clients that shape then fail, so disable it on them first |
| `require_auth_v2` | bool | `false` | Refuse version 1 auth, once every client sends version 2 |
| `replay_window` | string | `"24h"` | How long this server refuses SessionIDs it has accepted: normally between it and twice it, less if more than a million authenticate in one window. In memory, per server: a restart forgets. Negative turns it off; otherwise at least twice `max_clock_skew` |
| `max_clock_skew` | string | `"12h"`, or half `replay_window` if smaller | How far a version 2 SessionID's time may be from the server's |
| `disable_lean_h2` | bool | `false` | Serve tunnels with Go's x/net HTTP/2 server instead of samizdat's lean one |

---

### Reflex

Reflex reverses TLS roles: the **server** sends the TLS ClientHello, and the **client** acts as the TLS server. This defeats censorship techniques that inspect outbound traffic from censored users:

- **No ClientHello in the client→server direction** -- censors can't extract SNI or compute JA3/JA4 fingerprints
- **Client's first data is a TLS ServerHello** (`\x16\x03...`) -- satisfies the [GFW's fully encrypted traffic exemption rules](https://gfw.report/publications/usenixsecurity23/en/)
- **Authentication via certificate fingerprint** -- the server validates the SHA-256 hash of the client's TLS certificate during the handshake. No pre-handshake bytes are exchanged.
- **Active probe resistance** -- an unauthorized client that doesn't present the expected certificate is rejected during the TLS handshake

**When to use it:** The censor is fingerprinting TLS ClientHello (JA3/JA4), extracting SNI, or detecting "fully encrypted" traffic. Reflex makes these techniques structurally impossible because the data they analyze never appears in the direction they inspect.

**How it works:**

```
Censored Client (TCP client, TLS server)     Proxy Server (TCP server, TLS client)
  |                                                |
  |--- TCP SYN ---------------------------------->|
  |<-- TCP SYN-ACK -------------------------------|
  |                                                |
  |<-- TLS ClientHello ----------------------------|  Server speaks first!
  |--- TLS ServerHello + Certificate ------------>|  Client presents cert
  |<-- TLS Finished -------------------------------|  Server validates fingerprint
  |--- TLS Finished ------------------------------>|
  |                                                |
  |--- destination (encrypted) ------------------>|
  |   Proxy tunnel active                          |
```

**What the censor sees in client→server direction:** TCP SYN, then a TLS ServerHello. No ClientHello, no SNI, no JA3.

#### Credential generation

You need a TLS certificate for the client (which acts as TLS server). The server validates its SHA-256 fingerprint.

```bash
# Generate ECDSA P-256 certificate for the client
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 \
  -keyout client-key.pem -out client-cert.pem -days 365 -nodes \
  -subj "/CN=www.example.com"

# Compute the SHA-256 fingerprint (this goes in the server config)
openssl x509 -in client-cert.pem -outform DER | shasum -a 256 | cut -d' ' -f1
```

#### Server config

The server acts as TLS client -- it sends ClientHello and validates the peer's certificate fingerprint.

```json
{
  "log": { "level": "info" },
  "inbounds": [
    {
      "type": "reflex",
      "tag": "reflex-in",
      "listen": "::",
      "listen_port": 443,
      "auth_tokens": ["CERT_SHA256_FINGERPRINT"],
      "server_name": "www.microsoft.com"
    }
  ],
  "outbounds": [
    {
      "type": "direct",
      "tag": "direct"
    }
  ]
}
```

#### Client config

The client acts as TLS server -- it presents a certificate that the server validates.

```json
{
  "inbounds": [
    {
      "type": "mixed",
      "tag": "mixed-in",
      "listen": "127.0.0.1",
      "listen_port": 1080
    }
  ],
  "outbounds": [
    {
      "type": "reflex",
      "tag": "reflex-out",
      "server": "YOUR_SERVER_IP",
      "server_port": 443,
      "cert_pem": "-----BEGIN CERTIFICATE-----\n...\n-----END CERTIFICATE-----",
      "key_pem": "-----BEGIN EC PRIVATE KEY-----\n...\n-----END EC PRIVATE KEY-----"
    }
  ]
}
```

#### All client (outbound) options

| Field | Type | Default | Description |
|---|---|---|---|
| `cert_pem` | string | | Inline TLS certificate PEM (client acts as TLS server) |
| `key_pem` | string | | Inline TLS private key PEM |
| `cert_path` | string | | Path to TLS certificate file (alternative to inline) |
| `key_path` | string | | Path to TLS key file (alternative to inline) |
| `connect_timeout` | string | `"15s"` | TCP + reversed TLS handshake timeout |

#### All server (inbound) options

| Field | Type | Default | Description |
|---|---|---|---|
| `auth_tokens` | string[] | *required* | SHA-256 cert fingerprints of allowed clients (lowercase hex, 64 chars) |
| `server_name` | string | `"www.example.com"` | SNI in the server's ClientHello (invisible to censor -- sent server→client) |

#### Composing with other techniques

Reflex composes powerfully with other evasion techniques:

- **Peer proxies** (residential IPs) + Reflex = no IP reputation issue + no TLS fingerprint
- **[Knock](https://github.com/getlantern/engineering/issues/3167)** (proxy connects inbound to censored user) + Reflex = natural TLS direction, defeats all outbound detection
- **CDN fronting** + Reflex = CDN terminates TLS normally, Reflex operates on the inner connection

See the [engineering ticket](https://github.com/getlantern/engineering/issues/3166) for the full design rationale.

---

### WATER

[WATER](https://arxiv.org/html/2312.00163v2) (WebAssembly Transport Executables Runtime) lets you swap transport logic at runtime by loading WASM modules. Both sides download the same WASM binary; the module handles how bytes move over the wire.

**When to use it:** You want pluggable transports without recompiling. New evasion logic ships as a `.wasm` file.

#### Credentials

You need a WASM module and its SHA-256 hash. The `plain.wasm` test module is bundled in the WATER Go module:

```bash
# Download the WATER module
go mod download github.com/refraction-networking/water@v0.7.1-alpha

# Find plain.wasm in the module cache
WASM_PATH="$(go env GOPATH)/pkg/mod/github.com/refraction-networking/water@v0.7.1-alpha/transport/v1/testdata/plain.wasm"

# Compute the SHA-256 hash
shasum -a 256 "$WASM_PATH"
```

Host the `.wasm` file on an HTTP server both sides can reach (a simple `python3 -m http.server 8888` works).

#### Server config

```json
{
  "log": { "level": "info" },
  "inbounds": [
    {
      "type": "water",
      "tag": "water-in",
      "listen": "::",
      "listen_port": 9003,
      "transport": "plain",
      "hashsum": "WASM_SHA256_HASH",
      "wasm_available_at": ["http://127.0.0.1:8888/plain.wasm"],
      "config": {}
    }
  ],
  "outbounds": [
    {
      "type": "direct",
      "tag": "direct"
    }
  ]
}
```

#### Client config

```json
{
  "inbounds": [
    {
      "type": "mixed",
      "tag": "mixed-in",
      "listen": "127.0.0.1",
      "listen_port": 1080
    }
  ],
  "outbounds": [
    {
      "type": "water",
      "tag": "water-out",
      "server": "YOUR_SERVER_IP",
      "server_port": 9003,
      "transport": "plain",
      "hashsum": "WASM_SHA256_HASH",
      "wasm_available_at": ["http://YOUR_SERVER_IP:8888/plain.wasm"],
      "download_timeout": "60s",
      "water_dir": "/tmp/water",
      "config": {}
    }
  ]
}
```

> **Gotcha:** The `"config"` field is optional. If omitted, WATER will still start, but it will not inject `remote_addr`/`remote_port` into the module config. Include `"config": {}` when your WASM module expects those values.

#### All client options

| Field | Type | Description |
|---|---|---|
| `transport` | string | Identifier for WASM logs |
| `hashsum` | string | SHA-256 of the WASM file (integrity check) |
| `wasm_available_at` | string[] | URLs to download the WASM module |
| `download_timeout` | string | Required. Per-URL download timeout (e.g. `"60s"`). No default is applied; must be a valid Go duration string. |
| `water_dir` | string | Required. Local directory for WATER files; must not be empty. |
| `config` | object | Config passed to the WASM module (can be `{}`) |
| `skip_handshake` | bool | Set `true` if the WASM module handles its own handshake |

---

### Outline SDK (Smart Dialer)

The [Outline SDK smart dialer](https://github.com/Jigsaw-Code/outline-sdk/tree/main/x/smart) is an outbound-only protocol that automatically tries DNS and TLS evasion strategies to reach blocked sites. It cycles through DNS resolvers (system, DoH, DoT, UDP, TCP) and TLS tricks (record fragmentation, packet reordering) until something works.

**When to use it:** DNS or SNI-based blocking, no server infrastructure available. The client figures out how to get through on its own.

**No server config needed.** This is a client-side dialer.

#### Client config

```json
{
  "inbounds": [
    {
      "type": "mixed",
      "tag": "mixed-in",
      "listen": "127.0.0.1",
      "listen_port": 1080
    }
  ],
  "outbounds": [
    {
      "type": "outline",
      "tag": "outline-out",
      "server": "blocked-site.example.com",
      "server_port": 443,
      "dns": [
        { "system": {} },
        { "https": { "name": "cloudflare-dns.com" } },
        { "tls": { "name": "dns.google", "address": "8.8.8.8:853" } },
        { "udp": { "address": "8.8.8.8:53" } },
        { "tcp": { "address": "1.1.1.1:53" } }
      ],
      "tls": ["fragmentation", "reordering"],
      "test_timeout": "10s",
      "domains": ["blocked-site.example.com"]
    }
  ]
}
```

#### DNS resolver types

| Type | Config | Description |
|---|---|---|
| `system` | `{}` | Use OS resolver |
| `https` | `{ "name": "cloudflare-dns.com" }` | DNS-over-HTTPS |
| `tls` | `{ "name": "dns.google", "address": "8.8.8.8:853" }` | DNS-over-TLS |
| `udp` | `{ "address": "8.8.8.8:53" }` | Plain UDP DNS |
| `tcp` | `{ "address": "1.1.1.1:53" }` | Plain TCP DNS |

---

### AmneziaWG

[AmneziaWG](https://docs.amnezia.org/documentation/amnezia-wg/) extends WireGuard with junk packet injection and magic header rewriting to defeat protocol fingerprinting. It's configured as a sing-box endpoint (not an inbound/outbound) with extra parameters on top of a standard WireGuard config.

**When to use it:** WireGuard is blocked by protocol fingerprinting. You need WireGuard semantics but with an unrecognizable wire format.

#### Endpoint config

Add the Amnezia parameters alongside your WireGuard endpoint config:

```json
{
  "endpoints": [
    {
      "type": "amneziawg",
      "tag": "awg-ep",
      "address": ["10.0.0.2/32"],
      "private_key": "WIREGUARD_PRIVATE_KEY",
      "peers": [
        {
          "public_key": "WIREGUARD_SERVER_PUBLIC_KEY",
          "endpoint": "YOUR_SERVER_IP:51820",
          "allowed_ips": ["0.0.0.0/0"]
        }
      ],
      "junk_packet_count": 4,
      "junk_packet_min_size": 40,
      "junk_packet_max_size": 70,
      "init_packet_junk_size": 10,
      "response_packet_junk_size": 10,
      "init_packet_magic_header": 1,
      "response_packet_magic_header": 2,
      "underload_packet_magic_header": 3,
      "transport_packet_magic_header": 4
    }
  ]
}
```

#### Amnezia parameters

| Field | JSON key | Description |
|---|---|---|
| Jc | `junk_packet_count` | Number of junk packets sent before session init |
| Jmin | `junk_packet_min_size` | Minimum junk packet size in bytes |
| Jmax | `junk_packet_max_size` | Maximum junk packet size in bytes |
| S1 | `init_packet_junk_size` | Junk bytes prepended to init handshake |
| S2 | `response_packet_junk_size` | Junk bytes prepended to response handshake |
| H1 | `init_packet_magic_header` | Magic header for init packets |
| H2 | `response_packet_magic_header` | Magic header for response packets |
| H3 | `underload_packet_magic_header` | Magic header for underload packets |
| H4 | `transport_packet_magic_header` | Magic header for transport packets |

Both client and server must use identical Amnezia parameters. See the [AmneziaWG docs](https://docs.amnezia.org/documentation/amnezia-wg/) for parameter tuning guidance.

---

### ALGeneva

Application-layer [Geneva](https://www.usenix.org/system/files/sec22-harrity.pdf) -- mutates HTTP headers on the fly to evade DPI that inspects header fields. No keys, no certs, no TLS. Just a strategy string that describes how to mangle traffic.

**When to use it:** The censor is doing simple HTTP header inspection. You want the fastest possible setup with zero credential management.

**Strategy syntax:** `[trigger]-action-|` where the trigger matches a header field and the action transforms it. Example: `[HTTP:host:*]-changecase{lower}-|` lowercases the Host header. The [algeneva strategies file](https://github.com/getlantern/algeneva/blob/main/strategies.go) has pre-built strategies tested against censors in China, India, and Kazakhstan.

#### Server config

```json
{
  "log": { "level": "info" },
  "inbounds": [
    {
      "type": "algeneva",
      "tag": "algeneva-in",
      "listen": "::",
      "listen_port": 9001
    }
  ],
  "outbounds": [
    {
      "type": "direct",
      "tag": "direct"
    }
  ]
}
```

The server doesn't need a strategy -- it just accepts connections and forwards them.

#### Client config

```json
{
  "inbounds": [
    {
      "type": "mixed",
      "tag": "mixed-in",
      "listen": "127.0.0.1",
      "listen_port": 1080
    }
  ],
  "outbounds": [
    {
      "type": "algeneva",
      "tag": "algeneva-out",
      "server": "YOUR_SERVER_IP",
      "server_port": 9001,
      "strategy": "[HTTP:host:*]-changecase{lower}-|"
    }
  ]
}
```

Point your browser's SOCKS5 proxy at `127.0.0.1:1080` and you're done.

---

### Hysteria2X

The stock sing-box [hysteria2](https://sing-box.sagernet.org/configuration/outbound/hysteria2/) outbound, plus client-side evasions against QUIC censorship. It's a drop-in client for an **unmodified hysteria2 server**: keep the server's `"type": "hysteria2"` inbound as it is, and change only the client outbound's `type` to `hysteria2x`. It accepts every hysteria2 outbound option, plus these:

| Option | Default | Effect |
|---|---|---|
| `pre_initial_junk` | `false` | Sends one random 8–64 byte datagram on each new UDP flow, including each port hop, before the QUIC Initial, as the socket is dialed. It can't be set together with `shaping`: glamour's `pre-initial-junk` spec sends the same junk, so add its prelude to the spec instead. |
| `shaping` | `""` | Shapes the QUIC datagrams with a [glamour](https://github.com/getlantern/glamour) spec, **as a JSON string**. Empty means no shaping. |
| `shaping_key` | `""` | The spec's key, base64, for a spec that needs one. Setting it without `shaping` is an error. |

**Why `pre_initial_junk` works:** China's GFW decrypts QUIC Initials and blocks by SNI. It assumes the first datagram of a UDP flow is the Initial, and when it can't parse that datagram it stops inspecting the flow, so the real Initial goes through uninspected (GFW Report, [Exposing and Circumventing SNI-based QUIC Censorship of the Great Firewall of China](https://gfw.report/publications/usenixsecurity25/en/), USENIX Security 2025, §7). The server drops the junk without replying: it's a long-header packet under 1200 bytes with an unknown version, so quic-go discards it before version negotiation.

**When to use it:** A censor that inspects QUIC by SNI, like China's since April 2024. It stacks with hysteria2's own ECH (`tls.ech`) and with quic-go's default SNI slicing. Leave salamander `obfs` off, because obfs already hides the Initial.

**`shaping`:** glamour wraps each UDP socket sing-quic dials, under sing-quic's own `obfs`, so the stack on the wire is QUIC, then `obfs` if set, then glamour, then UDP. Each port hop is a new socket, so a new flow with its own `flow_start` preludes. The spec can inject datagrams around QUIC's (preludes and `quic.datagram` rules) and rewrite the frames inside the client's own Initials (`initial` and `quic.initial` rules: CRYPTO cuts, including one inside the SNI, reordering, PINGs, PADDING placement). With `obfs` set, glamour sees obfuscated datagrams, so the outbound refuses a spec there that has to find a QUIC Initial or ClientHello in them: an `initial` section, `quic.initial` rules, `client_hello` preludes (such as `quicprelude-default`) and `client_hello` predicates on `quic.datagram` rules. `flow_start` preludes are fine.

The server is a stock hysteria2 inbound, so the outbound takes only specs it can undo:

- `client_only` specs, which a stock server ignores or accepts as they are;
- `stock_compatible` specs, such as glamour's `salamander-compat`, whose framing the inbound's own `obfs` undoes. The spec does the obfs, so leave the outbound's `obfs` unset, and give the spec's key (for Salamander, the base64 of the password) as `shaping_key`.

It refuses `engine` specs, which need a server running the spec, and specs with a `stream` section or `tls.client_hello` or `dns.query` rules. Of a spec's `transport` knobs it applies only `quic.initial_packet_size` and `quic.disable_path_mtu_discovery`, and it refuses a spec that sets any other client knob; the `server` knobs are the inbound's, and the outbound ignores them. With `shaping` set, QUIC opens with the Initial size glamour asks for (1232 bytes, less what an Initial rewrite may add, and less Salamander's 8-byte salt when `obfs` is set, so the datagram still fits an IPv6-minimum path; a spec's own `transport.quic.initial_packet_size` is QUIC's size as given, and the salt goes on top of it), and path MTU discovery stays off: glamour hides the socket from quic-go so nothing goes out unshaped, and quic-go would then assume Don't Fragment is set when it isn't. Without `shaping`, including with `pre_initial_junk`, QUIC keeps its own Initial size and path MTU discovery.

A spec the outbound refuses, or one that doesn't compile, disables that outbound: the box still starts, and every dial through the outbound fails with the reason, so it never dials unshaped. So does a `shaping_key` without `shaping`, the trace of a spec gone missing. `lantern-box check` refuses the config instead. The two are flat strings rather than an object because sing-box drops empty objects whenever it decodes and re-encodes options, as lantern-cloud does, which could leave a config with no spec and no sign one was meant.

```json
{
  "type": "hysteria2x",
  "tag": "hy2x-shaped",
  "server": "YOUR_SERVER_IP",
  "server_port": 65535,
  "password": "YOUR_PASSWORD",
  "shaping": "{\"shaping\":1,\"initial\":{\"crypto\":{\"pieces\":{\"uniform\":[2,4]},\"split_sni\":true,\"order\":\"shuffle\"},\"ping\":{\"uniform\":[0,2]}}}",
  "tls": { "enabled": true, "server_name": "example.com", "insecure": true }
}
```

quic-go's own ClientHello slicing (cutting the CRYPTO data inside the SNI) is on, and its Chrome parroting is off, whatever the options say: `hysteria2x` doesn't pass `disable_chrome_parrot` to sing-quic, and quic-go turns slicing off only through the process-wide `QUIC_GO_DISABLE_CLIENTHELLO_SCRAMBLING=true` environment variable.

The outbound is only registered in `with_quic` builds, the same as sing-box's hysteria2. A build without the tag doesn't advertise `hysteria2x`, so a Lantern server never assigns it a `hysteria2x` config.

#### Client config

```json
{
  "outbounds": [
    {
      "type": "hysteria2x",
      "tag": "hy2x-out",
      "server": "YOUR_SERVER_IP",
      "server_port": 65535,
      "password": "YOUR_PASSWORD",
      "pre_initial_junk": true,
      "tls": {
        "enabled": true,
        "server_name": "example.com",
        "insecure": true
      }
    }
  ]
}
```

### Glamour

A TCP dialer that shapes the TLS ClientHello another outbound writes, with a [glamour](https://github.com/getlantern/glamour) spec's `tls.client_hello` rules. Other outbounds use it as their `detour`: vless, trojan, anytls, or any outbound that honours `detour`. Their TLS stack's ClientHello goes out cut into the TLS records and TCP writes the spec asks for. The hello itself never changes, so the handshake still verifies, and the server needs nothing. Every byte after the ClientHello goes through untouched.

| Option | Effect |
|---|---|
| `spec` | A glamour spec with `tls.client_hello` rules, **as a JSON string**. sing-box drops empty objects when it reads an outbound's options, which would change a spec written as an object. |
| dial fields | As for any outbound, except `tcp_fast_open`, whose conn carries the first write in the SYN and hides its socket until then, and `detour`: it shapes what the network sees, so it dials the network itself. It dials the server address the outbound using it passes along, and resolves a domain with `domain_resolver` or `route.default_domain_resolver`. |

A spec that doesn't compile, or has no `tls.client_hello` rules, doesn't stop the box. The outbound logs why at startup, and every dial through it fails with that reason. `lantern-box check`, which a SIGHUP reload also runs first, refuses such a config.

**Samizdat and twiddle:** their servers used to read the ClientHello from its first TLS record alone to authenticate it, so a `split` into records failed authentication and the connection went to the cover site, or was closed if there was none. Both now reassemble a hello split across records: samizdat from getlantern/samizdat#52, and twiddle from getlantern/twiddle#14, which lantern-box takes in #501. Use `split` with a track only once its servers run those; until then, use `segment`, which both have always reassembled.

**TLS engines:** it works under sing-box's Go TLS and uTLS. sing-box's Apple TLS engine (`tls.engine: apple`) needs the TCP socket itself, and the glamour outbound keeps its socket out of reach on purpose, so that nothing writes past the shaping. Don't use the two together. The spec format, its actions (`split` into records, `segment` into TCP writes) and its named cut positions (`tls.sni.middle`, `tls.sni.start`, `tls.extensions.start`) are in glamour's README.

Don't combine it with sing-box's own `tls.fragment` or `tls.record_fragment`, or samizdat's own fragmenting. The glamour outbound holds the first flight until the whole ClientHello has arrived, so it rejoins their TCP writes and cuts its own. It keeps their record boundaries unless the spec has a `split`.

#### Client config

```json
{
  "outbounds": [
    {
      "type": "vless",
      "tag": "proxy",
      "server": "YOUR_SERVER",
      "server_port": 443,
      "uuid": "YOUR_UUID",
      "tls": { "enabled": true, "server_name": "example.com" },
      "detour": "shape"
    },
    {
      "type": "glamour",
      "tag": "shape",
      "spec": "{\"shaping\":1,\"rules\":[{\"on\":{\"unit\":\"tls.client_hello\",\"dir\":\"out\"},\"do\":[{\"split\":{\"field\":\"records\",\"pieces\":2,\"at\":[\"tls.sni.middle\"]}}]}]}"
    }
  ]
}
```

#### Stream framing

With a spec that has a `stream` section, such as a BIP324 lookalike, the glamour outbound frames the whole stream of the outbound dialing through it instead, and the server is a glamour inbound. The cover goes under an inner protocol that encrypts and authenticates on its own: Shadowsocks 2022, or vless or trojan with TLS. The outbound then also takes `key`, the spec's key in base64, and runs the stream's handshake as it dials.

The glamour inbound classifies each connection from its opening. One that isn't a client's, such as a prober's, goes to the masquerade, a real service relayed byte for byte. A client's inner stream goes to the inbound named in `detour`, which must accept injected TCP connections (shadowsocks, vless, trojan, mixed and the like).

| Option | Effect |
|---|---|
| `spec` | A glamour spec with a `stream` section, as a JSON string. |
| `key` | The spec's key, base64, as the clients' outbound holds it. |
| `detour` | The inbound served streams go to. `lantern-box check` and the box's start refuse one that names no such inbound. |
| `state_dir` | The replay cache, kept across restarts. It must be durable, on a volume that outlives the container. A new directory, or a start after a crash, splices everything for about three of the spec's epochs. |
| `masquerade` | `{"upstreams": ["host:port", ...], "seed": "<base64>"}` relays each peer to one upstream, chosen by its IPv4 address or IPv6 /64 under the seed; set the seed to keep that choice across restarts. On Linux with `CAP_NET_ADMIN`, `{"mode": "transparent", "upstream": "host:port", "mark": 51}` dials the upstream from the peer's own address and port. |

Each key, and each `state_dir` (symlinks resolved), belongs to one glamour inbound: its replay cache has to see every opening sent with the key. Keys are compared by the stream key the spec derives from them (glamour's `StreamKeyID`), so two configurations that reach the same key differently, such as kdf `raw` over SHA-256(K) and kdf `sha256-prefix` with no info over K, are one key; that comparison ignores `classify.epoch_s`, so two inbounds that differ only in it are duplicates too. `lantern-box check` and the box's start refuse a duplicate. Two limits: a `state_dir` whose path can't be resolved yet, say because a parent can't be searched, is claimed under its spelling alone, so an alias of it on another inbound passes the check and the start, and is caught only once it resolves on a retry, where the inbound logs the conflict every 30 seconds and splices meanwhile. And spellings that differ only in case are matched as the volume of their nearest existing directory treats case, which is that directory's own volume, or, when the directory doesn't exist yet, its parent's: a case-sensitive volume mounted under a case-insensitive one, as on macOS, can be misjudged. One inbound listening on `"::"` serves IPv4 and IPv6 alike; serving one key on more ports is left for later. If the stream server can't start, for instance because `state_dir` can't be written, the listener stays up, every connection goes to the masquerade, and the server is retried every 30 seconds.

```json
{
  "inbounds": [
    {
      "type": "glamour",
      "tag": "bitcoin",
      "listen": "::",
      "listen_port": 8333,
      "detour": "ss-in",
      "spec": "<stream spec as a JSON string>",
      "key": "<base64>",
      "state_dir": "/var/lib/lantern-box/glamour",
      "masquerade": { "upstreams": ["203.0.113.5:8333"], "seed": "<base64>" }
    },
    {
      "type": "shadowsocks",
      "tag": "ss-in",
      "listen": "127.0.0.1",
      "listen_port": 8388,
      "network": "tcp",
      "method": "2022-blake3-chacha20-poly1305",
      "password": "YOUR_PASSWORD"
    }
  ]
}
```

---

## Running Multiple Protocols

A single lantern-box instance can serve multiple protocols. Just put them all in one config:

```json
{
  "log": { "level": "info" },
  "inbounds": [
    {
      "type": "algeneva",
      "tag": "algeneva-in",
      "listen": "::",
      "listen_port": 9001
    },
    {
      "type": "samizdat",
      "tag": "samizdat-in",
      "listen": "::",
      "listen_port": 9002,
      "private_key": "PRIVATE_KEY_HEX",
      "short_ids": ["SHORT_ID_HEX"],
      "cert_path": "/etc/ssl/certs/cert.pem",
      "key_path": "/etc/ssl/private/key.pem",
      "masquerade_domain": "ok.ru"
    },
    {
      "type": "water",
      "tag": "water-in",
      "listen": "::",
      "listen_port": 9003,
      "transport": "plain",
      "hashsum": "WASM_SHA256_HASH",
      "wasm_available_at": ["http://127.0.0.1:8888/plain.wasm"],
      "config": {}
    }
  ],
  "outbounds": [
    {
      "type": "direct",
      "tag": "direct"
    }
  ]
}
```

---

## Selector recovery tests

Run `make recoverysim-compare BASE=main` to check the working tree against
the same simulated outages, traffic and exit-IP changes on `main`. The
[recovery simulator guide](test/recoverysim/README.md) explains how to
reproduce a trial, interpret failures and run the full comparison.

## Local protocol integration tests

Run `make protocol-integration` after changing dial, handshake or I/O behavior.
It runs Shadowsocks 2022, VLESS, Samizdat, Twiddle, Twiddle2 in schedule mode
and Hysteria2X (with `with_quic`). The proxies, probes, TCP destinations and
UDP echo server all use loopback. No cloud credentials or Docker are needed.

The first TCP request runs with background probes paused to exercise a cold
connection. The suite then enables probes and checks ClientInfo delivery,
anonymous probes, the first UDP datagram and peer closure. For every protocol,
the selector rejects a dial canceled before setup. Samizdat, Twiddle,
Twiddle2 and Hysteria2X also exercise cancellation during a cold handshake.

After 16 KiB of TCP data, one stream stalls for six seconds. The caller
closes it and retries. The test verifies that the alternate carries the retry,
the default changes only after further progress, and a healthy stream on
the original exit remains usable. A mixed pair exercises VLESS and Twiddle
together. Separate tests check cold failover, a paused transfer that resumes
on the same exit, and reconnection after a shared Twiddle tunnel breaks.

Verbose output reports setup, first-write and delivery times. These local
measurements are diagnostic. The assertions cover observable behavior, and
the suite does not model WAN latency, packet loss or ISP filtering.

## E2E Testing

The E2E test suite spins up a DigitalOcean droplet, deploys lantern-box, and runs traffic through ALGeneva, Samizdat, and WATER.

**Trigger it manually:**

```bash
gh workflow run e2e.yaml
```

It also runs automatically on pull requests to `main` that modify non-documentation files (docs-only changes are ignored).

**What it tests:** Each protocol gets a server instance on the droplet and a client instance on the CI runner. The test curls `http://example.com` through each proxy and checks for a valid response.

**Required secrets:** `DO_API_TOKEN` (DigitalOcean), `CI_PRIVATE_REPOS_GH_TOKEN` (private Go modules).

---

## Contributing

PRs welcome. The upstream goal means we prefer changes that are general enough to contribute back to sing-box when possible.

- Protocol adapters live in `protocol/`
- Option structs live in `option/`
- Build tags: `with_gvisor,with_quic,with_dhcp,with_wireguard,with_utls,with_acme,with_clash_api,with_tailscale`

Run tests with:

```bash
go test -tags "with_gvisor,with_quic,with_dhcp,with_wireguard,with_utls,with_acme,with_clash_api,with_tailscale" ./...
```

### Releases

Every merge to `main` that changes the binary is tagged as the next patch release and published, so clients can depend on it. The proxy fleet follows GitHub's latest release: lantern-cloud hot-swaps every box onto it.

Lantern nodes (Lamplighter) follow their own channel: the `lamplighter` formula in [getlantern/homebrew-tap](https://github.com/getlantern/homebrew-tap), which `install.sh` also reads. Only a merged PR labelled `release-lamplighter` updates it. A PR can carry both labels, to update the fleet and nodes together.

By default a release doesn't roll the fleet: it isn't marked latest, nor pushed as `getlantern/lantern-box:latest` or as the `sing-box:latest` image triangle backends run. A push to `main` builds `sing-box:main` instead. To roll the fleet onto a change, label its PR `release` before merging.

To roll out a release already published, move the `latest` pointers onto its existing artifacts rather than rerunning the release workflows, which would rebuild and replace them. This works for any tag, including ones cut before the `release` label existed:

```bash
gh release edit vX.Y.Z --latest
docker buildx imagetools create -t getlantern/lantern-box:latest getlantern/lantern-box:vX.Y.Z
docker buildx imagetools create -t us-docker.pkg.dev/lantern-cloud/containers/sing-box:latest \
  us-docker.pkg.dev/lantern-cloud/containers/sing-box:vX.Y.Z
```

The last command needs push access to lantern-cloud's Artifact Registry (`gcloud auth configure-docker us-docker.pkg.dev`).

## License

lantern-box is licensed under the GNU General Public License v3.0 or later (GPL-3.0-or-later), because it links [sing-box](https://github.com/SagerNet/sing-box), which is GPL-3.0-or-later. See [LICENSE](LICENSE).
