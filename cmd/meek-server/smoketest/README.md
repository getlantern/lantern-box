# meek-server smoke tests

End-to-end validation that a deployed meek-server behind a CDN actually
shuttles bytes from a fronted HTTPS client all the way to the public
internet.

## Reference deployment

```text
                            outer SNI  = a CDN hostname
                            inner Host = meek.example.com
client ──────HTTPS─────► CDN ──────HTTPS─────► origin host :443
                                                    │
                                                Caddy (TLS terminator, admin off)
                                                    │ HTTP
                                                    ▼
                                                meek-server 127.0.0.1:8080
                                                    │ TCP, public addresses only
                                                    ▼
                                                public internet
```

`meek.example.com` is the hostname the CDN serves, and `origin.example.com`
the origin host's own name. Replace both with yours.

### meek-server

Run it with no flags, as its own unprivileged user:

```ini
[Unit]
Description=meek-server
After=network-online.target
Wants=network-online.target

[Service]
ExecStart=/usr/local/bin/meek-server
DynamicUser=yes
NoNewPrivileges=yes
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes
Restart=on-failure

[Install]
WantedBy=multi-user.target
```

- It listens on `127.0.0.1:8080`, which only processes on the host itself can
  reach. Keep it that way: it serves plain HTTP.
- It answers the SOCKS5 CONNECT that opens each session itself. No SOCKS proxy
  runs next to it.
- It connects only to public addresses. It refuses loopback, link-local
  (including the cloud metadata address `169.254.169.254`), RFC 1918, CGNAT
  (`100.64.0.0/10`), IPv6 unique local, unspecified and multicast addresses,
  and the host's own addresses. The check applies to the address of each
  connection attempt, after DNS resolution, so a hostname is never connected
  to at a refused address it resolves to. A session refused for this reason
  is logged at warn level as `destination refused`.
- `-upstream` turns that off: the server then relays each session verbatim to
  the given address, and whatever listens there decides what a client can
  reach. It only starts that way with `-allow-unfiltered-upstream`. Clients
  are public, so `-auth-token` does not make an unfiltered upstream safe.

#### Upgrading

meek-server exits at startup when given `-upstream` without
`-allow-unfiltered-upstream`, and listens on loopback unless `-listen` says
otherwise. A binary that requires `-upstream` and this one therefore share no
command line, so a service that passes `-upstream` has to change together
with its binary:

1. Keep a copy of the service's unit file, and leave the SOCKS proxy it points
   at running.
2. Remove `-upstream` from the unit's command line and reload the service
   manager's configuration.
3. Run `deploy.sh`.
4. Once the smoke test passes, retire the SOCKS proxy.

`deploy.sh` stops with an error when the service is not running after the
restart, and leaves the previous binary next to the new one as
`meek-server.bak.<timestamp>`. When `MEEK_HEALTHZ_URL` is set and the health
check fails, it puts that binary back, but not the unit file. In both cases,
going back means restoring the binary and the unit file together: the previous
binary does not start without `-upstream`.

### Caddy

```caddyfile
{
	admin off
}

origin.example.com {
	reverse_proxy 127.0.0.1:8080
}
```

- `admin off` disables Caddy's admin API, which otherwise listens on
  `127.0.0.1:2019` and can replace the running configuration. Without the API,
  `caddy reload` does not work: restart the service to apply a new Caddyfile.
- The firewall below keeps a certificate authority's validation requests out,
  so obtain the certificate with the ACME DNS challenge, or install one issued
  elsewhere.

### CDN

Create a property for `meek.example.com` whose origin is
`origin.example.com` on port 443 over HTTPS, that sends the origin hostname
as the `Host` header and forwards requests uncached. The smoke test connects
to a hostname of the CDN (`FRONT_HOST`) and sends `meek.example.com` as the
inner `Host` (`INNER_HOST`).

### Host firewall

Admit port 443 only from the CDN's origin-facing ranges and SSH only from a
bastion, and drop other new inbound connections. With nftables:

```nft
table inet filter {
	set cdn4 {
		type ipv4_addr; flags interval
		elements = { 192.0.2.0/24 }      # replace with the CDN's published origin-facing ranges
	}
	set cdn6 {
		type ipv6_addr; flags interval
		elements = { 2001:db8::/32 }     # likewise
	}
	chain input {
		type filter hook input priority filter; policy drop;
		ct state established,related accept
		iif lo accept
		meta l4proto { icmp, ipv6-icmp } accept
		ip saddr @cdn4 tcp dport 443 accept
		ip6 saddr @cdn6 tcp dport 443 accept
		ip saddr 198.51.100.5 tcp dport 22 accept   # replace with the bastion's address
	}
}
```

Apply the same rules in the hosting provider's firewall where there is one.
Allow SSH with keys only. `deploy.sh` goes through the bastion when
`MEEK_SSH_JUMP` is set.

### Logs

Ship the journal of `caddy`, `meek-server` and `sshd` to a collector on
another machine, for example with `systemd-journal-upload` or a log agent
that reads journald, so the records do not depend on the host that produced
them.

## socks5.sh

A SOCKS5 CONNECT to `127.0.0.1:80`, which the server must refuse, then a
sequential SOCKS5 handshake + HTTP `GET /ip` against `httpbin.org:80`. A
successful run prints the origin IP httpbin observed — it should be the origin
host's public IP, confirming the request actually exited the box.

Run from anywhere with network access:

```bash
INNER_HOST=meek.example.com ./socks5.sh
```

`FRONT_HOST` selects the CDN hostname to connect to, `MEEK_AUTH_TOKEN` supplies
the server's `-auth-token` if it has one, and `HEALTHZ_URL` also fetches the
server's `/healthz`:

```bash
FRONT_HOST=a248.e.akamai.net \
INNER_HOST=meek.example.com \
HEALTHZ_URL=https://meek.example.com/healthz \
./socks5.sh
```

### How it works

The script speaks SOCKS5 in strict request-response order through the meek
tunnel:

0. **Refusal**: in a session of its own, method-select, then POST
   `05 01 00 01 7f 00 00 01 00 50` (CONNECT `127.0.0.1:80`) → expect `05 02`
1. **Method-select**: POST 3 bytes (`05 01 00`) → expect `05 00`
2. **CONNECT**: POST `05 01 00 03 <len> httpbin.org <port>` → expect `05 00 00 01 ...`
3. **HTTP**: POST `GET /ip HTTP/1.0\r\n...` → drain the HTTP response

Each phase is one or more `POST /` calls. Phase 0 uses one `X-Session-Id` and
phases 1–3 share another, so meek-server routes each group to one session.
Follow-up empty POSTs poll for response bytes that had not arrived yet.

### What a successful run looks like

```console
✅ End-to-end SUCCESS: "origin": "203.0.113.10"
The request traversed: curl → CDN → Caddy → meek-server → httpbin.org
```
