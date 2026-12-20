# ovlfwd

Publish a port from one server on the public addresses of a group of nodes. Nodes forward traffic to each other directly with nftables (DNAT + masquerade, no tunnels), and pick between the direct path and a one-hop relay based on measured latency. Comes with a terminal UI.

The use case: a service runs on one machine and its users are spread across regions. You have a small VPS in each of several regions and want everyone to connect to the nearest one, which then carries the traffic to the service along the fastest path.

- One static Go binary. Each node runs an agent; the only dependency is nftables.
- Forwarding happens in the kernel: a 1 vCPU node forwarding over a gigabit uses a few percent CPU.
- Every candidate path is probed every second. When latency or loss changes, routes switch automatically, and only new connections are affected.
- Optional PROXY protocol v2 for TCP services, so the backend sees the user's real IP.
- Edit the service table on any node; it syncs to all of them.

The TUI, log messages and code comments are in Chinese.

## Concepts

- **Service**: a port on one node (its *owner*). Once published, the same port on every entry node forwards to it.
  - Empty target: the service runs on the owner itself, on the same port.
  - Target `IP:port`: the owner forwards further to that address, e.g. a server on its LAN at `192.168.1.20:25565`.
  - Empty entries means every node is an entry; you can also list specific nodes.
  - Protocol: `tcp`, `udp` or `tcp+udp`.
- **Routing**: from each node to each destination there are several candidate paths: direct, or through one relay node.
  - The agent probes every path over UDP once a second. Relay probes go through the relay's DNAT, so they measure exactly the path that forwarded traffic takes.
  - Carriers split traffic across links per connection (5-tuple). Between the same two nodes, different source ports can differ by tens of milliseconds (263–308 ms on one intercontinental pair), while a single source port stays stable. So every probe opens a new socket with a random source port, which effectively measures a new connection each time (still one packet per second).
  - Score: the mean of the last 32 probes (32 different connections) after dropping the highest and lowest 10%, i.e. the latency a random connection will see, plus a loss penalty (over the last 10 probes, 10% loss adds 100 ms). The `±N` shown in the TUI is half the 10th–90th percentile range: most connections fall within value ±N.
  - A new path has to be at least 10 ms and 5% faster for 10 seconds before traffic switches to it. After a switch, the route won't switch again for 30 seconds just because another path is faster.
  - Three probes in a row without a reply mark a path as down, and traffic switches away immediately.
  - Switching only affects new connections. Established ones are tracked by conntrack and stay on their path.
- **At most one relay hop**: traffic a relay receives from another node goes straight to the owner, never around in circles.

## Build

Requires Go 1.27.5 or later.

```
./build.sh                 # run the tests, build a static bin/ovlfwd (linux/amd64)
# or
go install github.com/ItsEricRao/ovlfwd/cmd/ovlfwd@latest
```

## Layout

| Path | Contents |
| --- | --- |
| `cmd/ovlfwd` | command line entry point |
| `internal/config` | configuration file |
| `internal/services` | service table: validation, storage |
| `internal/probe` | UDP probing and path statistics |
| `internal/sched` | route selection with hysteresis |
| `internal/nft` | renders and applies the `ip ovlfwd` nftables table |
| `internal/api` | signed HTTP API between nodes: client, request signing, state type |
| `internal/agent` | the agent: probing, routing, rule updates, service sync, PROXY protocol forwarder |
| `internal/tui` | terminal UI and the `status` / `snapshot` output |
| `deploy` | example config, systemd unit and host firewall |

## Deploy

On every node:

1. **Binary**: install it as `/usr/local/bin/ovlfwd`.
2. **Config** at `/etc/ovlfwd/config.json` (see [deploy/config.example.json](deploy/config.example.json)). Only `self` and `wan` differ between nodes:

   | Field | Meaning |
   | --- | --- |
   | `self` | this node's name in `nodes` |
   | `wan` | public interface; only traffic arriving on it is handled |
   | `token_file` | shared secret file (at least 16 characters, mode 600), the same on all nodes; or put it inline as `token` |
   | `nodes` | all nodes: `name`, `id` (1–99, unique), `public` (public IPv4 or hostname; empty or `-` means the node doesn't forward), `relay` (whether it may relay for others) |
   | `reserved` | ports that must never be published, e.g. SSH: `{"proto": "tcp", "from": 22, "to": 22}` |
   | `sched` | routing parameters, usually left alone: `interval_ms`, `timeout_ms`, `window`, `flows`, `down_after`, `hold_s`, `min_dwell_s`, `margin_ms`, `margin_rel`, `loss_penalty_ms`, `reassert_s` |

   To generate a secret: `openssl rand -hex 24 > /etc/ovlfwd/token && chmod 600 /etc/ovlfwd/token`.
3. **Forwarding and firewall**: set `net.ipv4.ip_forward = 1`. ovlfwd only manages its own `ip ovlfwd` table (NAT) and marks every connection it takes over with conntrack mark `0x6f766c66`; your own filter rules have to accept that mark. See [deploy/nftables.conf](deploy/nftables.conf).
4. **systemd**: install [deploy/ovlfwd.service](deploy/ovlfwd.service) as `/etc/systemd/system/ovlfwd.service`, then `systemctl enable --now ovlfwd`. Node clocks must be within 60 seconds of each other (run NTP).

The agent replaces its `ip ovlfwd` table atomically and never touches other tables. It leaves the rules in place when it exits, so forwarding continues across restarts; if a reload of nftables.service wipes the table, the agent puts it back within `reassert_s` seconds (60 by default). The service table is stored in `/var/lib/ovlfwd/services.json`.

## Usage

On any node (the service table syncs to all of them):

```
ovlfwd tui        # management UI
ovlfwd status     # print the latency matrix and routes
ovlfwd snapshot   # print one frame of each TUI page
ovlfwd rules      # this node's current nftables rules
ovlfwd flush      # delete this node's ip ovlfwd table
```

The TUI is built with Charm's bubbletea and lipgloss and has three pages (switch with tab, ←→ or 1–3):

1. **Latency matrix**: direct round-trip latency between every pair of nodes (colour shows quality, loss in parentheses), followed by the routes currently going through a relay and the ones about to switch.
2. **Services**: the service list. Below it, how the selected service is reached from each entry and at what latency.
   - `a` add, `e`/enter edit, `d` delete (confirm with y), space enable/disable.
   - Form: tab/↑↓ move between fields, ←→ choose the owner, protocol and PROXY protocol, enter saves from any field, esc cancels. If a field is invalid, the cursor jumps to it and the reason is shown.
3. **Log**: route switches and sync events from all nodes.

## PROXY protocol: the user's real IP at the backend

With plain nftables forwarding the backend sees the entry or relay node as the source. For TCP services you can turn on the PROXY protocol in the form:

- Entry nodes (including the owner) redirect connections from users (sources that aren't other nodes) to local TCP 7781. ovlfwd forwards these in user space: it connects to the next hop chosen by the scheduler, writes a PROXY v2 header (user IP:port → entry IP:port), then relays in both directions.
- Connections relays and owners receive from other nodes already carry the header and still go through nftables.
- The backend has to enable PROXY protocol support. After that it only accepts connections with the header, so every user has to come in through an entry (direct LAN connections will fail):
  - Minecraft Paper: `proxy-protocol: true` under `proxies:` in `config/paper-global.yml`;
  - Velocity: `haproxy-protocol = true` in `velocity.toml`; BungeeCord: `proxy_protocol: true`;
  - nginx: `listen … proxy_protocol;` together with `real_ip_header proxy_protocol`.
- The service details show how many connections each node is currently forwarding with the PROXY protocol.

## Ports

| Port | Purpose |
| --- | --- |
| UDP 7777 | probe echo, answers other nodes only |
| UDP 7701–7799 | relay probes: 7700 + destination node ID, DNATed by the relay to the destination's 7777 |
| TCP 7780 | API between nodes: plain HTTP over the public internet, other nodes only. Each request is signed with HMAC-SHA256 over the method, path, timestamp and body using the shared secret; the secret itself never goes over the wire, and requests more than 60 seconds off are rejected. Not encrypted: the service table and latency data are visible in transit |
| TCP 7781 | user-space forwarder for PROXY protocol services, accepts only connections redirected by nftables |

These ports and everything in `reserved` cannot be published. The port numbers are configurable (`probe_port`, `relay_base`, `api_port`, `proxy_port`).

## Limitations

- IPv4 only.
- No encryption, the same as users connecting over the public internet directly.
- Services without the PROXY protocol see the forwarding node as the source (masquerade keeps replies on the same path), not the user's IP. UDP services have no PROXY protocol.

## License

[GPL-3.0](LICENSE)
