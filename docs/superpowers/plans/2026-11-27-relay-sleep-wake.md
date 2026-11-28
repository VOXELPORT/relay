# Relay: sleep/wake signaling Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Let a desktop app tell the relay its local Minecraft process is asleep, so a connecting player gets a clear "waking up, try again" disconnect instead of being bridged to nothing, while the relay also tells the app someone tried to join.

**Architecture:** A new `asleep bool` field on `*client`, guarded by its existing `mu` (same as `listing`/`peers`/`direct`). Two new client→relay `Msg.Type` values (`"asleep"`, `"awake"`) flip it. `handleTCP` checks it right after `admitPlayer` succeeds and, if set, sends a legacy Minecraft disconnect packet to the player and `{"type":"wake"}` to the client instead of bridging.

**Tech Stack:** Go, existing `gorilla/websocket`-based relay, `go test` with `httptest.Server` + raw `net.Dial` for the fake Minecraft client, exactly as the existing test suite already does.

**Spec:** `docs/superpowers/specs/2026-11-27-auto-sleep-wake-design.md`

## Global Constraints

- No new Minecraft protocol parsing — only a legacy (pre-Netty) disconnect packet is written, never parsed or read.
- `asleep` lives in the existing `mu`-guarded block of `*client`, not a new lock.
- Disconnect message text (exact copy, so both this plan and the desktop plan use the same words): `"This server is waking up. Try joining again in about 20 seconds."`
- A `wake` event fires on every join attempt while asleep, not deduplicated — no new rate-limiting on the relay side (the desktop app's wake handler is where the once-per-60s cap lives, per the design).
- Every existing test must keep passing; `asleep` defaults to `false` (Go zero value) so every connection that doesn't opt in behaves exactly as today.

## Review Focus

- A connection that arrives already past `admitPlayer` but is immediately rejected for being asleep must still release its admitted slot (`ipCounts`), or asleep tunnels would leak capacity under repeated join attempts — Task 2's test covers this directly.
- `{"type":"asleep"}` / `{"type":"awake"}` from a token that isn't registered yet (arrives before `"register"`) must be a no-op, not a crash — `handleClientMsg` already runs after `register` succeeds for every other message type, so this falls out for free, but Task 1's test pins it explicitly rather than assuming.
- The disconnect packet must be bytes a real Minecraft client (1.6 through current, which all still support the legacy ping/disconnect path for pre-handshake errors) can actually parse into a readable message — Task 2 pins the exact byte layout against a worked example, not just "a string".
- Sending `wake` must not block or slow down the rejection of the player's connection (the player should be disconnected promptly regardless of whether the app's WebSocket write succeeds) — Task 2's test covers a disconnected app during a join attempt.
- A tunnel's `asleep` flag must not survive past that specific `*client` — a reconnect creates a fresh `*client` with `asleep` back at its zero value, so there is nothing to explicitly reset on disconnect; Task 1's test confirms a fresh registration starts non-asleep even if a prior connection for the same token had set it.

---

### Task 1: `asleep`/`awake` messages flip a per-tunnel flag

**Files:**
- Modify: `client` struct in `relay.go` (add `asleep bool` to the `mu`-guarded block)
- Modify: `relay.go`'s `handleClientMsg` switch (add `case "asleep"`, `case "awake"`)
- Test: `relay_test.go`

**Interfaces:**
- Produces: `c.asleep` (bool, read/written only while holding `c.mu`), reachable from Task 2's code in the same file.
- Consumes: nothing new — `Msg.Type` already exists as a plain string field.

- [ ] **Step 1: Write the failing tests**

```go
func TestAsleepMessageSetsFlagAndAwakeClearsIt(t *testing.T) {
	srv, r := newTestServerWithConfig(testConfig())
	defer srv.Close()
	ws := dialWS(t, srv)
	defer ws.Close()
	writeMsg(t, ws, Msg{Type: "register", Token: "vp_sleeptoken1234567"})
	readMsg(t, ws) // port

	writeMsg(t, ws, Msg{Type: "asleep"})
	time.Sleep(50 * time.Millisecond) // handleClientMsg runs on the read goroutine
	r.mu.Lock()
	c := r.clients[clientIDFor("vp_sleeptoken1234567")]
	asleep := c.asleep
	r.mu.Unlock()
	if !asleep {
		t.Fatal("expected asleep to be set")
	}

	writeMsg(t, ws, Msg{Type: "awake"})
	time.Sleep(50 * time.Millisecond)
	r.mu.Lock()
	asleep = c.asleep
	r.mu.Unlock()
	if asleep {
		t.Fatal("expected asleep to be cleared")
	}
}

func TestAsleepBeforeRegisterIsANoOp(t *testing.T) {
	srv := newTestServer()
	defer srv.Close()
	ws := dialWS(t, srv)
	defer ws.Close()
	writeMsg(t, ws, Msg{Type: "asleep"}) // no register yet
	// Must not crash the connection: a register right after still works normally.
	writeMsg(t, ws, Msg{Type: "register", Token: "vp_noregtoken1234567"})
	portMsg := readMsg(t, ws)
	if portMsg.Type != "port" {
		t.Fatalf("expected port after register, got %+v", portMsg)
	}
}

func TestReconnectStartsNotAsleepEvenIfPriorConnectionSleptIt(t *testing.T) {
	srv, r := newTestServerWithConfig(testConfig())
	defer srv.Close()
	token := "vp_resleeptoken123456"

	ws1 := dialWS(t, srv)
	writeMsg(t, ws1, Msg{Type: "register", Token: token})
	readMsg(t, ws1)
	writeMsg(t, ws1, Msg{Type: "asleep"})
	time.Sleep(50 * time.Millisecond)
	ws1.Close()

	ws2 := dialWS(t, srv)
	defer ws2.Close()
	writeMsg(t, ws2, Msg{Type: "register", Token: token})
	readMsg(t, ws2)
	time.Sleep(50 * time.Millisecond)
	r.mu.Lock()
	c := r.clients[clientIDFor(token)]
	asleep := c.asleep
	r.mu.Unlock()
	if asleep {
		t.Fatal("a fresh registration must not start asleep")
	}
}
```

Use whatever existing helper this file already has for turning a token into the client-ID map key (check `TestReconnectKeepsStickyPort` above for the real lookup pattern — `relay_test.go`'s own helpers, not a new one) if `clientIDFor` does not already exist; if it does not exist, read `c.id`'s computation at the top of `relay.go` (`sha256(token) hex`) and either reuse an existing test helper for it or add a one-line local one in `relay_test.go` matching that exact formula.

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./... -run 'TestAsleepMessageSetsFlagAndAwakeClearsIt|TestAsleepBeforeRegisterIsANoOp|TestReconnectStartsNotAsleepEvenIfPriorConnectionSleptIt' -v`
Expected: FAIL — `c.asleep` does not exist / `case "asleep"` not handled (first two tests fail to compile or the flag check fails; the no-op test may already pass by accident since nothing currently panics on an unknown `Msg.Type` — confirm by reading `handleClientMsg`'s `default` behavior, and if it already silently ignores unknown types, note in the ledger that this test passes before the case is added, and keep it anyway as a regression pin for after the case exists).

- [ ] **Step 3: Add `asleep bool` to the `mu`-guarded block of `client` in `relay.go`, and `case "asleep": c.mu.Lock(); c.asleep = true; c.mu.Unlock()` / `case "awake": c.mu.Lock(); c.asleep = false; c.mu.Unlock()` to `handleClientMsg`**

Place the two new cases near the other simple state-toggle cases (`claim_name`/`release_name`/`listing`) for readability; order relative to them does not matter.

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test ./... -run 'TestAsleepMessageSetsFlagAndAwakeClearsIt|TestAsleepBeforeRegisterIsANoOp|TestReconnectStartsNotAsleepEvenIfPriorConnectionSleptIt' -v`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add relay.go relay_test.go
git commit -m "Add asleep/awake messages to mark a tunnel's local server as sleeping"
```

---

### Task 2: A connecting player gets rejected with a wake-up message while asleep

**Files:**
- Modify: `relay.go`'s `handleTCP` (the asleep check and rejection path)
- Create: a small helper for the legacy disconnect packet (a package-level function in `relay.go`, e.g. `writeLegacyDisconnect(conn net.Conn, reason string) error` — no new file needed for one function)
- Test: `relay_test.go`

**Interfaces:**
- Consumes: `c.asleep` (Task 1), `c.admitPlayer`/`c.releasePlayerCountLocked` (existing), `c.send` (existing, for the `wake` message).
- Produces: `writeLegacyDisconnect(conn net.Conn, reason string) error`, usable by any future caller that needs the same rejection shape (none currently planned, but keep it a plain function rather than inlined, since Task tests call it directly to pin the byte layout).

- [ ] **Step 1: Write the failing tests**

```go
func TestLegacyDisconnectByteLayout(t *testing.T) {
	server, client := net.Pipe()
	defer server.Close()
	go func() { writeLegacyDisconnect(server, "hello") }()
	buf := make([]byte, 64)
	client.SetReadDeadline(time.Now().Add(2 * time.Second))
	n, err := client.Read(buf)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	data := buf[:n]
	if data[0] != 0xFF {
		t.Fatalf("expected kind byte 0xFF, got %#x", data[0])
	}
	// A length-prefixed (big-endian uint16, UTF-16BE code units) string follows.
	strLen := int(data[1])<<8 | int(data[2])
	if strLen != len("hello") {
		t.Fatalf("expected string length %d, got %d", len("hello"), strLen)
	}
	raw := data[3 : 3+strLen*2]
	decoded := make([]uint16, strLen)
	for i := range decoded {
		decoded[i] = uint16(raw[i*2])<<8 | uint16(raw[i*2+1])
	}
	got := string(utf16.Decode(decoded))
	if got != "hello" {
		t.Fatalf("expected %q, got %q", "hello", got)
	}
}

func TestConnectingWhileAsleepGetsDisconnectedAndTriggersWake(t *testing.T) {
	srv := newTestServer()
	defer srv.Close()
	ws := dialWS(t, srv)
	defer ws.Close()
	writeMsg(t, ws, Msg{Type: "register", Token: "vp_asleeptoken1234567"})
	portMsg := readMsg(t, ws)
	writeMsg(t, ws, Msg{Type: "asleep"})
	time.Sleep(50 * time.Millisecond)

	player, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", itoa(portMsg.Port)))
	if err != nil {
		t.Fatalf("player dial: %v", err)
	}
	defer player.Close()

	// The app is told someone wants in.
	wakeMsg := readMsg(t, ws)
	if wakeMsg.Type != "wake" {
		t.Fatalf("expected wake, got %+v", wakeMsg)
	}

	// The player is disconnected with a readable reason, never bridged.
	player.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 256)
	n, err := player.Read(buf)
	if err != nil {
		t.Fatalf("player read: %v", err)
	}
	if buf[0] != 0xFF {
		t.Fatalf("expected a legacy disconnect, got first byte %#x", buf[0])
	}
	if n2, err2 := player.Read(buf); err2 == nil && n2 > 0 {
		t.Fatalf("expected the connection to close after the disconnect, got more data: %q", buf[:n2])
	}

	// No "connect" was ever sent for this attempt.
	ws.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	if _, _, err := ws.ReadMessage(); err == nil {
		t.Fatal("expected no further messages (no connect) for a rejected sleeping connection")
	}
}

func TestAsleepConnectionDoesNotLeakAdmittedSlot(t *testing.T) {
	srv := newTestServer()
	defer srv.Close()
	ws := dialWS(t, srv)
	defer ws.Close()
	writeMsg(t, ws, Msg{Type: "register", Token: "vp_leaktoken12345678"})
	portMsg := readMsg(t, ws)
	writeMsg(t, ws, Msg{Type: "asleep"})
	time.Sleep(50 * time.Millisecond)

	// maxPlayersPerTunnel rejected connections in a row must never exhaust the tunnel's player cap.
	for i := 0; i < maxPlayersPerTunnel+5; i++ {
		p, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", itoa(portMsg.Port)))
		if err != nil {
			t.Fatalf("dial %d: %v", i, err)
		}
		readMsg(t, ws) // the wake message for this attempt
		buf := make([]byte, 16)
		p.SetReadDeadline(time.Now().Add(2 * time.Second))
		p.Read(buf) // drain the disconnect
		p.Close()
	}
}

func TestWakeIsSentEvenIfAppWebSocketIsSlowWithoutDelayingDisconnect(t *testing.T) {
	// A player's rejection must not wait on the app's WebSocket write succeeding.
	srv := newTestServer()
	defer srv.Close()
	ws := dialWS(t, srv)
	writeMsg(t, ws, Msg{Type: "register", Token: "vp_slowtoken12345678"})
	portMsg := readMsg(t, ws)
	writeMsg(t, ws, Msg{Type: "asleep"})
	time.Sleep(50 * time.Millisecond)
	ws.Close() // app's WebSocket is gone; c.send must fail fast, not block

	start := time.Now()
	player, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", itoa(portMsg.Port)))
	if err != nil {
		t.Fatalf("player dial: %v", err)
	}
	defer player.Close()
	buf := make([]byte, 16)
	player.SetReadDeadline(time.Now().Add(2 * time.Second))
	player.Read(buf)
	if time.Since(start) > time.Second {
		t.Fatalf("rejection took too long with a dead app connection: %v", time.Since(start))
	}
}
```

If `maxPlayersPerTunnel` is not the exact constant name, use whatever `admitPlayer`'s existing cap constant is called (seen in `relay.go` near `admitPlayer`'s definition).

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./... -run 'TestLegacyDisconnectByteLayout|TestConnectingWhileAsleepGetsDisconnectedAndTriggersWake|TestAsleepConnectionDoesNotLeakAdmittedSlot|TestWakeIsSentEvenIfAppWebSocketIsSlowWithoutDelayingDisconnect' -v`
Expected: FAIL — `writeLegacyDisconnect` undefined; the asleep check does not exist yet so a sleeping tunnel still bridges normally (no `wake`, no disconnect, player gets a normal `connect`).

- [ ] **Step 3: Implement `writeLegacyDisconnect` and wire the asleep check into `handleTCP`**

`writeLegacyDisconnect(conn net.Conn, reason string) error`: write byte `0xFF`, then `len(reason)` as big-endian `uint16`, then each rune of `reason` as a big-endian `uint16` (UTF-16BE; ASCII reason text needs no surrogate-pair handling — the one fixed message string in this feature is plain ASCII). Use `conn.SetWriteDeadline` with a short timeout (a couple seconds) so a stalled player socket can't hang the relay goroutine handling it.

In `handleTCP`, immediately after `admitPlayer` succeeds (same spot the design doc's "Relay-side behavior when asleep" section names), check `c.mu.Lock(); asleep := c.asleep; c.mu.Unlock()`. If asleep: release the slot (`c.mu.Lock(); delete(c.players, id); c.releasePlayerCountLocked(host); c.mu.Unlock()`), call `writeLegacyDisconnect(conn, "This server is waking up. Try joining again in about 20 seconds.")`, close `conn`, call `c.send(Msg{Type: "wake"})` (send it after the player-facing work, and ignore its error — a dead app WebSocket must never block or fail the player's rejection), and `return` before the existing `c.send(Msg{Type:"connect"...})` line.

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test ./... -run 'TestLegacyDisconnectByteLayout|TestConnectingWhileAsleepGetsDisconnectedAndTriggersWake|TestAsleepConnectionDoesNotLeakAdmittedSlot|TestWakeIsSentEvenIfAppWebSocketIsSlowWithoutDelayingDisconnect' -v`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add relay.go relay_test.go
git commit -m "Reject a connecting player with a wake-up message while the tunnel is asleep"
```

---

### Task 3: Full suite, cross-compiled Linux verification, deploy

**Files:** none (verification only)

- [ ] **Step 1: Run the full local test suite**

Run: `go test ./... -v`
Expected: PASS (all existing tests plus the 7 new ones from Tasks 1-2). Note any pre-existing flaky/Windows-only failures the same way prior sessions in this codebase have (do not treat them as caused by this change unless a bisect says otherwise).

- [ ] **Step 2: Cross-compile and run the suite on real Linux hardware**

Run (from a worktree with SSH access to one of the production relays, in a disposable directory, service never touched):
```bash
GOOS=linux GOARCH=amd64 go build -o /tmp/relay-sleep-check .
```
then sync the source (not just the binary) to a disposable `/tmp` directory on a Linux relay box and run `go test ./...` there if a Go toolchain is available on that box; if not (per this codebase's established pattern, production boxes have no Go toolchain), build and run the test binary itself (`go test -c -o relay.test .` locally, `GOOS=linux GOARCH=amd64`, then scp and run `./relay.test` on the box).
Expected: PASS, zero failures, explicitly confirmed by name for the 7 new tests.

- [ ] **Step 3: Commit is already done per-task; this task only verifies — no new commit unless verification finds a bug, in which case fix it under TDD and commit the fix separately.**
