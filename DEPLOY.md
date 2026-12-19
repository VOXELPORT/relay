# Going live — VoxelPort relay (Ubuntu x86_64, Caddy)

Assumes DNS for `relay.voxelport.in` **and** `play.voxelport.in` already points at
the VPS IP. `VPS` = run on the server over SSH; `LOCAL` = run on your machine.

## 1. Build & upload the relay binary  (LOCAL)

```bash
cd relay
GOOS=linux GOARCH=amd64 go build -o voxelport-relay .
scp voxelport-relay YOUR_VPS:/tmp/voxelport-relay
```

## 2. Install the relay  (VPS)

```bash
sudo useradd --system --no-create-home voxelport || true
sudo mkdir -p /opt/voxelport
sudo mv /tmp/voxelport-relay /opt/voxelport/voxelport-relay
sudo chmod +x /opt/voxelport/voxelport-relay
```

## 3. TLS via Caddy  (VPS)

Install Caddy, then use [deploy/Caddyfile](deploy/Caddyfile) — it fetches a
Let's Encrypt cert for `relay.voxelport.in` and proxies to the relay's local
`127.0.0.1:2526`.

```bash
sudo cp deploy/Caddyfile /etc/caddy/Caddyfile
sudo systemctl reload caddy
```

(Alternatively skip Caddy and run the relay with `-tls-cert`/`-tls-key` on `:443`.)

### Behind Cloudflare

Proxy only `relay.voxelport.in` (orange cloud) and use **Full (strict)** with a
valid origin certificate. Keep `play.voxelport.in` DNS-only (grey cloud) so
game TCP and UDP traffic reaches the VPS directly.

Enable both the global block and `header_up` in the Caddyfile. Replace the
placeholder with [Cloudflare's IPv4 and IPv6 ranges](https://www.cloudflare.com/ips/).
Restrict origin TCP 443 to those same ranges **in place of the public 443 rule
below**. Keep both lists current. Caddy must pass a single verified visitor IP
to the loopback relay. Otherwise users can share an edge IP's quota or spoof
the first forwarded address to bypass tunnel, registration and name claim limits.

## 4. Firewall  (VPS)

```bash
sudo ufw allow 443/tcp            # wss:// control connection (via Caddy)
sudo ufw allow 25500:29999/tcp    # public Minecraft player ports (4,500 of them)
```

## 5. Install the service  (VPS)

```bash
sudo cp deploy/voxelport-relay.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now voxelport-relay
sudo systemctl status voxelport-relay
```

The unit runs `voxelport-relay -listen 127.0.0.1:2526 -min-port 25500 -max-port 29999`.
Edit the `ExecStart` line to change the port range. Port 25565 (Minecraft's own default) is never handed out
(`-reserved-ports`), so a Minecraft server on the same machine can keep it. Anything else you run on this machine
that listens inside the range should be added to `-reserved-ports` too, as should the port of a
`-direct-listen` listener if you place it inside the range.

## 6. Verify

```bash
curl -s https://relay.voxelport.in/api/status
# {"forwards":[],"online":true,"tunnels":0}
```

Then start a host (mod or desktop app) — it should print a
`play.voxelport.in:<port>` address, and `/api/status` should list the tunnel.

## Notes

- **No Discord, no accounts, no database.** Hosts identify with an
  auto-generated `vp_…` device token created on first run — an anonymous
  bearer identity, not conventional account authentication. See README.md's
  "Authentication model" for exactly what this does and doesn't guarantee.
- `play.voxelport.in` and `relay.voxelport.in` should both resolve to this VPS.
  Players join `play.voxelport.in:<assigned-port>`; hosts connect to
  `wss://relay.voxelport.in`.
- The service stops via `systemctl stop` (SIGTERM) cleanly and quickly — it
  drains active tunnels itself before exiting, no forced kill needed under
  normal conditions.

## Upgrading to the capacity release

The release is backward compatible: apps and the mod that are already out keep working against it unchanged, and protocol
v2 (binary data frames) is opt-in per host. Do it in this order:

1. **Deploy the new relay binary first** (`go build`, copy it over, `systemctl restart voxelport-relay`). Existing flags
   keep working: `-min-port`/`-max-port` and `-max-tunnels-per-ip`/`-max-players-per-ip` now mean the IPv4 values, and
   `names.json` and the other files in `-data-dir` load as they are. A restart makes every host reconnect (they do it by
   themselves within seconds).
2. **Then open the router and firewall for the wider range**, if you widen it: forward and allow `25500-29999` (TCP, and
   UDP if you serve Bedrock players), or the range you chose.
3. **Then ship client updates** that ask for protocol v2 (the desktop app's `feat/protocol-v2`).

If your unit passes explicit `-min-port`/`-max-port` (the defaults only matter for a fresh install), widen the range by
changing those two flags. Keep anything else that listens inside your range out of the pool with `-reserved-ports`
(Minecraft's own 25565 is already reserved by default). A `-direct-listen` or `-listen` port inside the range must be listed
there too, or the relay refuses to start and says so.
