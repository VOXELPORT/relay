# Auto-sleep with wake-on-join (desktop) — Design

## Intent and why

The Android app shipped auto-sleep (build 24): stop the Minecraft server after
it has sat empty for a while, to save battery. It was deliberately shipped
without auto-wake, because waking the server back up when a friend tries to
join needs the relay to hold that connection open while the local server
boots — a change to the relay itself, not just the client app.

The user asked for the desktop (Tauri) app to get both auto-sleep and
auto-wake together, closing the gap with how Aternos (the host most VoxelPort
users are migrating from) behaves: joining a sleeping server wakes it, rather
than requiring the owner to notice and press Start by hand.

## Goals

- A desktop server can be set to stop itself after N minutes with nobody
  online (same shape as Android's setting: off by default, 10/20/30/60 min).
- A player who then tries to join sees a clear "waking up" message and
  succeeds on a retry a short time later, without the owner doing anything.
- The relay's existing public-port reservation and address keep working
  exactly as they do today for every other client; sleeping is opt-in
  per-connection, not a new idle-timeout the relay imposes on anyone.

## Non-goals (this round)

- A live "server is starting… 14s" status screen in the player's Minecraft
  client (the full ping/status-protocol interception). This round rejects the
  connection with a disconnect reason and relies on the player's client
  retrying (manually, or via whatever auto-retry their launcher does). The
  richer boot screen is explicitly a fast-follow, not part of this design.
- Auto-wake on Android. Android keeps sleep-only for now; bringing wake to
  Android is a separate follow-up once this is proven on desktop.
- Any change to how a tunnel's public port is reserved, released, or
  reclaimed. Sleeping never releases the port; it is a purely additive state
  on an already-live tunnel.

## Anti-goals

- A sleeping tunnel must never look, to the relay's existing logic
  (capacity accounting, admin dashboard, `set_rank`, backups, anything else
  built this session), different from a normal online tunnel except in the
  one new "do not bridge a player yet" behavior. No parallel code path that
  risks drifting from the real one.
- Never silently drop a player with no explanation. A rejected connection
  always carries a reason the player's client can show.

## Constraints

- The relay is a single compiled Go binary with no per-connection database;
  state is in-memory per `*client`, exactly like every other field on it
  (`c.players`, `c.listing`, etc.). Sleep/awake state follows the same
  pattern: a field on `*client` guarded by the client's existing mutex.
- The desktop app's `Tunnel` (Rust, `crates/voxelport-core/src/tunnel.rs`) is
  the only thing that talks to the relay; `ServerProcess` (same crate) is the
  only thing that runs the Minecraft process. Neither currently knows about
  the other's lifecycle — wiring that up is app-level, not inside either.
- **Correction (post-implementation, caught by final review):** the original
  version of this constraint claimed a single legacy (pre-1.7) `0xFF`
  disconnect packet "every Minecraft client version understands... before any
  handshake." That claim is wrong and was never verified against real
  protocol docs before this design was written. The legacy `0xFF` kick is a
  *response to a client-initiated legacy ping* (the client sends `0xFE` or
  `0xFE 0x01 0xFA` first); a modern (1.7+) client connecting to actually join
  never sends that probe and never reads an unsolicited `0xFF` byte as
  anything meaningful — it reads the stream as VarInt-framed packets from the
  first byte, so an unsolicited `0xFF` is read as part of a malformed packet
  and produces a decoder error, not a readable message. Since 1.7 is the
  floor of every Minecraft version VoxelPort actually supports, the original
  approach's core promise (every current player sees the wake-up text) does
  not hold for any of them. Verified against
  [wiki.vg Server List Ping](https://wikivg.booky.dev/Server_List_Ping),
  [VoidMC protocol spec (handshake)](https://voidminecraft.github.io/VoidMC/reference/protocol-specs/v26.1.2/handshake.html),
  and [VoidMC protocol spec (login)](https://voidminecraft.github.io/VoidMC/reference/protocol-specs/v26.1.2/login.html).
  The constraint is now: the relay reads the client's initial **Handshake**
  packet (serverbound, packet id `0x00` in the pre-login state: VarInt
  protocol version, string server address, unsigned short port, VarInt
  `next_state` — 1 = Status, 2 = Login) to learn what the client is actually
  doing, and replies accordingly (see "Relay-side behavior when asleep"
  below) instead of guessing with one fixed byte sequence. This is still
  bounded, well short of "implementing the real protocol": the relay never
  parses anything past the Handshake packet, never engages encryption or
  compression, and the two reply shapes it sends (Login Disconnect, Status
  response) are each one fixed, well-documented packet.

## Approaches considered

1. **Relay holds the raw TCP connection open, silent, until the host wakes**
   (approach #1 from the earlier conversation). Rejected: Minecraft clients
   impose their own connection timeout and show a frozen, unexplained
   "Connecting…" screen — worse than a clear rejection, and the relay would
   need to track an additional held-connection lifecycle (timeouts, cleanup
   on give-up) that approach 3 avoids entirely.
2. **Relay speaks the Minecraft status/ping protocol to show a live
   "waking up" screen with a countdown** (approach #2). The best player
   experience, matches Aternos. Deferred as the explicit fast-follow: it
   needs the relay to parse a (small, stable, well-documented) slice of the
   Minecraft wire protocol, which is new surface area worth its own
   design and testing once the simpler wake path is proven to work at all.
3. **Relay rejects the connection with a disconnect reason, triggers wake in
   the background** (approach #3) — **chosen**. A connecting player's
   Minecraft client shows the disconnect reason as an error dialog (standard
   Minecraft behavior for any disconnect before login) and the player
   retries, by which time the server is usually up. Originally scoped as
   "no protocol parsing" using a single legacy `0xFF` packet; corrected
   post-implementation (see the Constraints section above) to read the
   client's Handshake packet first, since the legacy-only version does not
   actually show the message to any supported client version. This is still
   the chosen approach, not a fallback to approach #2 — it remains a single
   rejection, not a live status screen.

## Protocol change (relay ⇄ desktop app)

Two new `Msg.Type` values on the existing control WebSocket, both using
fields the `Msg` struct already defines (`Type` only — no new fields
needed):

- `{"type":"asleep"}` — client → relay. Sent right before the app stops the
  local Minecraft process. The relay marks this tunnel's `*client` as
  asleep. The control WebSocket itself stays open (nothing else about the
  tunnel changes); the public port keeps its reservation, the address keeps
  resolving, `/state` on the admin API keeps listing it.
- `{"type":"awake"}` — client → relay. Sent once the local Minecraft process
  is confirmed up again (after a successful start, not just "process
  launched"). Clears the asleep flag; new connections bridge normally again.
- `{"type":"wake"}` — relay → client. Sent once per connection attempt while
  asleep (not deduplicated beyond "while still asleep, send on every new
  attempt" — a second rapid join attempt is a second useful signal that
  someone is waiting, not noise worth suppressing). The app's handler starts
  the server if it is not already starting.

A tunnel that disconnects from the relay entirely (app closed, network
drop) behaves exactly as it does today regardless of asleep state — asleep
is a property of a live tunnel, not a replacement for "offline."

## Relay-side behavior when asleep

In `acceptTCP`'s per-connection handler (`handleTCP` in `relay.go`), check
the client's asleep flag immediately after `admitPlayer` succeeds (so normal
capacity/rate limits still apply — a flood of join attempts while asleep is
still bounded by the existing per-IP and per-tunnel caps) and before sending
`connect` or relaying any bytes:

- If asleep: read the first bytes off the connection to learn what it's
  actually doing, then respond and close:
  - **First byte is `0xFE`** (a legacy pre-1.7 client's server-list ping):
    reply with the legacy `0xFF` kick — kind byte, then the reason string as
    a length-prefixed UTF-16BE string — exactly as the original design did.
    This path is kept because it is genuinely correct for the clients that
    actually send `0xFE`; it was only ever wrong to use it unconditionally.
  - **Otherwise, parse a Handshake packet** (VarInt length prefix, packet id
    `0x00`, VarInt protocol version, string address, unsigned short port,
    VarInt `next_state`):
    - `next_state == 2` (Login): this is a real join attempt. Reply with a
      **Login Disconnect** (clientbound, packet id `0x00` in the Login
      state, VarInt-length-prefixed, body is the reason as a JSON text
      component: `{"text":"This server is waking up. Try joining again in
      about 20 seconds."}`), then close. **This is the only case that sends
      `{"type":"wake"}`** — see the scanner/ping fix below.
    - `next_state == 1` (Status): a server-list refresh, not a join attempt.
      Reply with a minimal Status response (version name/protocol, zero
      players, the same wake-up text as the MOTD) so the player's server
      list shows something coherent, then close. Does **not** send `wake` —
      a status ping is not evidence anyone is trying to play.
    - Anything else (malformed, a port scanner, a client speaking a protocol
      revision with a different `next_state` enum than expected, or no
      bytes arriving before a short read timeout): close the connection with
      no reply and no `wake`. A connection the relay cannot make sense of is
      not treated as a join attempt.

    **Deferred polish, not required for correctness (both confirmed safe to
    defer by re-review; worth doing once the real-client test below has run
    at least once):** `next_state == 3` (Transfer, MC 1.20.5+, used when
    another server transfers a player — not the normal "a friend typed in an
    address" path) is currently treated as unknown/noise, so a transferred
    player simply sees the connection drop rather than a message; vanilla
    itself answers a Transfer handshake with a Login Disconnect, so folding
    `next_state == 3` into the Login case (`case 2, 3:`) would be
    protocol-correct and a one-line change if this matters in practice. The
    Status response's `protocol` field is currently a placeholder (`0`),
    which a modern client renders as a version mismatch (the server name
    shown in red) even though the actual wake-up text — the thing players
    need to see — still renders as the MOTD regardless; echoing the client's
    own protocol version back (already parsed and available, just discarded)
    would make the server-list entry look like an ordinary empty server
    instead.
  - In every branch: release the admitted player slot immediately, before
    reading or replying (the connection never really joined, and rejected
    attempts must not show up in `admitPlayer`'s capacity/stats accounting —
    see the Review Focus addition below). Always call the player
    connection's real close path (`pc.close()`), not a bare `conn.Close()`,
    so its write-loop goroutine and buffered outbox are released too — a
    bare socket close here was a real goroutine leak caught by final review.
  - **Bedrock signaling connections** (`bedrock == true` in `handleTCP`):
    these are a separate signaling channel, not a Java client — a Java-shaped
    disconnect means nothing to them. Skip the Handshake-parsing/reply
    entirely for this case: just release the slot and close. Still send
    `wake` (a Bedrock host trying to join is still a real join attempt the
    app should know about), since that part of the fix doesn't depend on
    Java protocol parsing.
  - Do not send `connect` or enter the relay loop for any asleep connection.
- If not asleep: unchanged, exactly today's behavior.

**Why read before reject instead of reject-on-accept:** the whole point of
telling a scanner or a stray TCP probe "go away, no wake" instead of "wake up,
try again" is knowing which one it is, and that can only be known once the
Handshake packet (or its absence) has actually been read. This read is
bounded (a short deadline; a connection that sends nothing in time is closed
with no reply, same as the "anything else" branch above) so a slow or silent
prober cannot hold a goroutine open longer than that deadline.

**A second cap, found by re-review after the first implementation landed:**
reading before rejecting means a rejection now holds its connection (and a
goroutine, and a few KB of buffers) for up to several seconds instead of
closing immediately — and because a sleeping tunnel's rejections never touch
`c.players`/`c.ipCounts` (the whole point of not skewing stats), the normal
per-source and tunnel-wide caps that bound a flood of *live* connections
never see a flood of *rejections* as "full" either. Without its own cap, one
source could hold an unbounded number of connections open against any
sleeping tunnel — a file-descriptor exhaustion risk for the whole relay
process, not just that one tunnel. The fix: a separate in-flight counter,
`asleepPending` (per-source, same `limitKey` shape as `ipCounts`), checked
and incremented inside `admitPlayer`'s existing critical section right
before returning `admitAsleep`, against the same per-source and tunnel-wide
cap values a live connection is held to — and decremented by
`rejectWhileAsleep` once it's done with the connection, regardless of which
branch it took. This keeps the "never shows up in capacity/stats accounting"
property for the real stats (`players`, `ipCounts`, `peakPlayers`,
`totalConns`) while still bounding how many rejections can be in flight at
once — `asleepPending` is a concurrency limiter, not a stats counter, so
it doesn't reintroduce the skew the original fix removed.

This affects only connections that arrive while `asleep` is set; a
connection already bridging when `asleep` arrives is never interrupted (the
app only calls `mark_asleep` once the local server has already stopped and
has no players to interrupt).

## Desktop app behavior

- A new idle-tracking piece in `voxelport-core`, directly mirroring
  Android's `SleepLogic`/`SleepSchedule` (parse settings, `online_names()`
  from `ServerProcess` standing in for Android's console-log parsing since
  the Rust side already tracks player names structurally — see
  `server_process.rs`'s existing `online_names()`), with the same
  off-by-default `idle_min` setting (10/20/30/60).
- On sleeping: call `ServerProcess::stop()` as today, but first call
  `tunnel.mark_asleep()` — the tunnel is **not** stopped, only the local
  process. (This is the one real behavioral difference from today's manual
  "Stop" button, which also tears down the tunnel; sleeping keeps the
  address alive on purpose.)
- On `TunnelEvent::WakeRequested`: call `ServerProcess::start()` unconditionally
  (same path the "Start" button uses) and call `tunnel.mark_awake()` once
  `ServerProcess` reports it is actually up — not merely "process launched,"
  since a just-launched JVM still refuses connections for a while.
  `ServerProcess::start()` already returns `Err(StartError::AlreadyRunning)`
  whenever `running` is true — which `server_process.rs` sets at the start of
  `start_command_as`, before the process even spawns, and holds through
  `Starting`, `Online`, and `Stopping`, clearing it only in `finish()`. So a
  manual "Start" click racing a wake-triggered `start()` call (or the reverse)
  is not a new case to guard against — it is the exact case `start()` already
  turns into `Err(AlreadyRunning)`. **Both call sites — the Start button's
  handler and the wake handler — must treat `Err(AlreadyRunning)` as "someone
  else is already bringing it up" and do nothing further (no error toast, no
  retry loop): whichever call actually started the process drives it to
  `Online`, and the loser's wake-UI simply waits on the same `TunnelEvent`
  stream everyone else already observes for the player-count/status update.**
  A `Crashed` process (a previous start attempt failed and the process exited)
  is not "already starting" by `running`'s own definition — `finish()` clears
  `running` on any exit, crash included — so a `wake` arriving in that state
  calls `start()` again exactly like a fresh start, with no special case
  needed. To avoid a hammering or flaky-boot client causing a crash/restart
  loop, the wake handler rate-limits itself: at most one `start()` attempt
  per sleep cycle per 60 seconds, counted from the first `wake` event after
  the process last stopped (further `wake` events inside that window are
  ignored — the player who triggered the first one already got a disconnect
  message telling them to retry in ~20s, which is well inside the window, so
  no second real wake is needed until the first attempt has had time to
  either come up or fail).
- Settings UI: an "Auto-sleep" panel next to wherever performance/tuning
  settings live, mirroring Android's wording and choices exactly, so the two
  apps read as one product.
- **Re-asserting state after a reconnect.** The relay's asleep/awake flag is
  in-memory on the `*client` for the current WebSocket connection; it does
  not survive that connection dropping and a new one being registered (a
  fresh `register` creates a fresh `*client`, same as every other per-tunnel
  field today — nothing here is special-cased beyond that). So immediately
  after any successful `register` (not only the first one — every
  reconnect), the app sends `asleep` if `ServerProcess::is_running()` is
  false, or nothing if it is true (the relay's default for a freshly
  registered tunnel is "not asleep," which matches "server is running").
  This makes reconnect self-healing by construction: the app always tells
  the relay its real current state right after every registration, so there
  is no separate "did the flag survive" question to answer, and no path
  where a stuck `asleep` flag can outlive the connection that set it.

## Review focus

The five things most likely to bite a real user that no obvious test covers
by accident:

1. **A manual "Start" while a wake is already in flight** (the owner notices
   the notification and clicks Start themselves, racing the wake handler).
   Resolved above: `ServerProcess::start()`'s existing `Err(AlreadyRunning)`
   is exactly this race already handled at the layer that owns process
   state; both callers discard that error rather than surfacing it.
2. **The relay announcing `wake` while the client's control WebSocket is
   mid-reconnect**, or the app crashing/losing power between sending
   `asleep` and later sending `awake`. Resolved above: the app re-asserts
   its real state (asleep or not) right after every successful `register`,
   so a stale flag never outlives the connection that set it, and a missed
   `wake` during a reconnect gap simply means the next join attempt (which
   will come, since the player got a "try again" message) arrives after
   reconnection and triggers a fresh `wake` normally.
3. **A player's Minecraft client with an aggressive or no auto-retry**
   (vanilla Minecraft does not auto-retry a failed join). The disconnect
   message must tell the player plainly to try again themselves, with a
   concrete wait, not assume their client retries for them.
4. **Sleeping while a backup is in progress.** The existing manual-stop path
   already waits for in-flight backup work before killing the process
   (mirroring Android's `BackupSchedule.backupBeforeStop`); auto-sleep must
   go through that same stop path, never a shortcut that skips it.
5. **Toggling auto-sleep off while the server is already asleep.** Turning
   the setting off should not itself wake the server (the owner turned off
   the setting, not necessarily asked to wake it now) — the server stays
   asleep until a join attempt or a manual Start, and the setting only
   governs whether sleeping happens *again* in the future.

## What's left to the plan/builder

- Exact Rust types/signatures for the new `TunnelEvent` variant and the
  `mark_asleep`/`mark_awake` methods.
- Exact byte layouts of all three reply packets (legacy `0xFF` kick, Login
  Disconnect, Status response) and of parsing the Handshake packet's VarInts
  — all individually well-documented; the plan should pin each with a
  hex-level test, and — given this exact area is where the original design
  got the protocol wrong once already — a real-client verification step
  (connecting an actual current Minecraft client to a test relay with a
  sleeping tunnel and confirming the disconnect message actually renders)
  before considering this done, not just a unit test against the relay's own
  encoder.
- Where in `voxelport-core` the sleep-settings persistence lives (likely
  alongside `settings.rs`).
- Exact wording/placement of the Settings panel (match Android's copy
  closely; final copy is the builder's call within that constraint).
