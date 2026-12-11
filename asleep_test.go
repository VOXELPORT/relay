package main

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"runtime"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/gorilla/websocket"
)

// What the server list shows for a sleeping server (Status MOTD, legacy kick), and what a join attempt is told.
const (
	wantAsleepListText = "Sleeping to save resources on the host's PC.\nJoin to wake it up."
	wantAsleepJoinText = "This server was sleeping to save resources on the host's PC. It is waking up now: try joining again in about 20 seconds."
)

// mcHandshake builds a modern (1.7+) serverbound Handshake packet exactly as a real client sends it:
// VarInt length, VarInt id 0x00, VarInt protocol version, string address, u16 port, VarInt next_state.
func mcHandshake(nextState int32) []byte {
	host := "play.voxelport.in"
	var body []byte
	body = putVarInt(body, 0x00)
	body = putVarInt(body, 773) // any protocol version; the relay does not validate it
	body = putVarInt(body, int32(len(host)))
	body = append(body, host...)
	body = binary.BigEndian.AppendUint16(body, 25565)
	body = putVarInt(body, nextState)
	return append(putVarInt(nil, int32(len(body))), body...)
}

// mcLoginStart is what a real client sends right after a Login handshake: id 0x00, name, 16-byte UUID.
func mcLoginStart(name string) []byte {
	var body []byte
	body = putVarInt(body, 0x00)
	body = putVarInt(body, int32(len(name)))
	body = append(body, name...)
	body = append(body, make([]byte, 16)...)
	return append(putVarInt(nil, int32(len(body))), body...)
}

// mcStatusRequest is the empty Status Request (length 1, id 0x00) that follows a Status handshake.
var mcStatusRequest = []byte{0x01, 0x00}

// readMCStringPacket reads one VarInt-framed clientbound packet whose body is a single string
// (Login Disconnect and Status Response both are) and returns its packet id and the string.
func readMCStringPacket(t *testing.T, conn net.Conn) (int32, string) {
	t.Helper()
	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	br := bufio.NewReader(conn)
	size, err := readVarInt(br)
	if err != nil || size <= 0 || size > 1<<16 {
		t.Fatalf("bad packet length %d: %v", size, err)
	}
	packet := make([]byte, size)
	if _, err := io.ReadFull(br, packet); err != nil {
		t.Fatalf("short packet: %v", err)
	}
	pr := bufio.NewReader(bytesReader(packet))
	id, err := readVarInt(pr)
	if err != nil {
		t.Fatalf("packet id: %v", err)
	}
	n, err := readVarInt(pr)
	if err != nil || n < 0 {
		t.Fatalf("string length %d: %v", n, err)
	}
	s := make([]byte, n)
	if _, err := io.ReadFull(pr, s); err != nil {
		t.Fatalf("short string: %v", err)
	}
	if rest, _ := io.ReadAll(pr); len(rest) != 0 {
		t.Fatalf("packet has %d unexpected trailing bytes", len(rest))
	}
	if _, err := br.Peek(1); err == nil {
		t.Fatal("expected the connection to close after the one reply packet, got more data")
	}
	return id, string(s)
}

// expectClosedWithoutReply asserts the relay closed the player connection without writing a byte.
func expectClosedWithoutReply(t *testing.T, conn net.Conn) {
	t.Helper()
	conn.SetReadDeadline(time.Now().Add(6 * time.Second))
	buf := make([]byte, 64)
	n, err := conn.Read(buf)
	if n > 0 {
		t.Fatalf("expected no reply, got %d bytes: %x", n, buf[:n])
	}
	if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Fatal("the relay never closed the connection")
	}
}

// expectNoWSMessage asserts the app receives nothing (no wake, no connect) within d.
func expectNoWSMessage(t *testing.T, ws *websocket.Conn, d time.Duration) {
	t.Helper()
	ws.SetReadDeadline(time.Now().Add(d))
	if _, raw, err := ws.ReadMessage(); err == nil {
		t.Fatalf("expected no message for the app, got %s", raw)
	}
}

// asleepTunnel registers a tunnel, marks it asleep, and waits until the relay has applied it.
func asleepTunnel(t *testing.T, token string) (*relay, *websocket.Conn, *client, int) {
	t.Helper()
	srv, r := newTestServerWithConfig(testConfig())
	t.Cleanup(srv.Close)
	ws := dialWS(t, srv)
	t.Cleanup(func() { ws.Close() })
	writeMsg(t, ws, Msg{Type: "register", Token: token})
	portMsg := readMsg(t, ws)
	if portMsg.Type != "port" {
		t.Fatalf("expected port, got %+v", portMsg)
	}
	writeMsg(t, ws, Msg{Type: "asleep"})
	r.mu.Lock()
	c := r.clients[clientIDFor(token)]
	r.mu.Unlock()
	waitAsleep(t, c, true)
	return r, ws, c, portMsg.Port
}

func waitAsleep(t *testing.T, c *client, want bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		c.mu.Lock()
		got := c.asleep
		c.mu.Unlock()
		if got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("asleep never became %v", want)
		}
		time.Sleep(time.Millisecond)
	}
}

func dialPort(t *testing.T, port int) net.Conn {
	t.Helper()
	p, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", itoa(port)))
	if err != nil {
		t.Fatalf("player dial: %v", err)
	}
	t.Cleanup(func() { p.Close() })
	return p
}

// (The Login / join-attempt case is TestConnectingWhileAsleepGetsDisconnectedAndTriggersWake in relay_test.go.)

// A server-list refresh (Handshake with next_state=1, then Status Request) gets a Status Response
// whose MOTD says the server is sleeping, and does NOT wake the server.
func TestAsleepStatusPingGetsStatusResponseWithoutWake(t *testing.T) {
	_, ws, _, port := asleepTunnel(t, "vp_asleepstatus123456")
	p := dialPort(t, port)
	p.Write(append(mcHandshake(1), mcStatusRequest...))

	id, body := readMCStringPacket(t, p)
	if id != 0x00 {
		t.Fatalf("expected Status Response (id 0x00), got id %#x", id)
	}
	var status struct {
		Version struct {
			Name     string `json:"name"`
			Protocol *int   `json:"protocol"`
		} `json:"version"`
		Players *struct {
			Max    int `json:"max"`
			Online int `json:"online"`
		} `json:"players"`
		Description struct {
			Text string `json:"text"`
		} `json:"description"`
	}
	if err := json.Unmarshal([]byte(body), &status); err != nil {
		t.Fatalf("status body is not JSON: %q: %v", body, err)
	}
	if status.Version.Name == "" || status.Version.Protocol == nil || status.Players == nil {
		t.Fatalf("status JSON missing version/players: %s", body)
	}
	if status.Players.Online != 0 {
		t.Fatalf("a sleeping server must report 0 players online: %s", body)
	}
	if status.Description.Text != wantAsleepListText {
		t.Fatalf("MOTD = %q, want %q", status.Description.Text, wantAsleepListText)
	}
	expectNoWSMessage(t, ws, 300*time.Millisecond) // no wake, no connect
}

// A legacy (pre-1.7) client's server-list ping (0xFE 0x01 0xFA ...) gets the legacy 0xFF kick,
// and does NOT wake the server.
func TestAsleepLegacyPingGetsLegacyKickWithoutWake(t *testing.T) {
	_, ws, _, port := asleepTunnel(t, "vp_asleeplegacy123456")
	p := dialPort(t, port)
	p.Write([]byte{0xFE, 0x01, 0xFA})

	p.SetReadDeadline(time.Now().Add(3 * time.Second))
	data, _ := io.ReadAll(p)
	if len(data) < 3 || data[0] != 0xFF {
		t.Fatalf("expected a legacy 0xFF kick, got %x", data)
	}
	n := int(data[1])<<8 | int(data[2])
	if len(data) != 3+n*2 {
		t.Fatalf("legacy kick length %d does not match %d UTF-16 units", len(data), n)
	}
	units := make([]uint16, n)
	for i := range units {
		units[i] = uint16(data[3+i*2])<<8 | uint16(data[3+i*2+1])
	}
	if got := string(utf16.Decode(units)); got != wantAsleepListText {
		t.Fatalf("legacy kick reason = %q, want %q", got, wantAsleepListText)
	}
	expectNoWSMessage(t, ws, 300*time.Millisecond)
}

// Anything the relay cannot recognize as a Handshake (a port scanner, an HTTP probe, a malformed
// packet, or a client that connects and sends nothing) is closed with no reply and no wake.
func TestAsleepUnrecognizedConnectionGetsNoReplyAndNoWake(t *testing.T) {
	_, ws, _, port := asleepTunnel(t, "vp_asleepnoise1234567")
	cases := map[string][]byte{
		"connect and half-close": nil,
		"http probe":             []byte("GET / HTTP/1.1\r\nHost: x\r\n\r\n"),
		"wrong packet id":        {0x03, 0x05, 0x00, 0x00},
		"oversized length":       append(putVarInt(nil, 1<<20), 0x00, 0x01),
		"unknown next_state":     mcHandshake(7),
		"truncated handshake":    mcHandshake(2)[:6],
	}
	for name, payload := range cases {
		t.Run(name, func(t *testing.T) {
			p := dialPort(t, port)
			if len(payload) > 0 {
				p.Write(payload)
			}
			p.(*net.TCPConn).CloseWrite() // the client is done talking; the relay sees EOF, not a timeout
			expectClosedWithoutReply(t, p)
		})
	}
	expectNoWSMessage(t, ws, 300*time.Millisecond)
}

// Every rejected connection must release its playerConn's writer goroutine. A bare conn.Close()
// in the rejection path leaked one goroutine per attempt, forever.
func TestAsleepRejectionsDoNotLeakGoroutines(t *testing.T) {
	_, ws, _, port := asleepTunnel(t, "vp_asleepleak12345678")
	time.Sleep(50 * time.Millisecond)
	baseline := runtime.NumGoroutine()

	const attempts = 50
	for i := 0; i < attempts; i++ {
		p, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", itoa(port)))
		if err != nil {
			t.Fatalf("dial %d: %v", i, err)
		}
		p.Write(append(mcHandshake(2), mcLoginStart("Steve")...))
		if m := readMsg(t, ws); m.Type != "wake" {
			t.Fatalf("attempt %d: expected wake, got %+v", i, m)
		}
		p.SetReadDeadline(time.Now().Add(3 * time.Second))
		io.Copy(io.Discard, p) // the reply, then EOF
		p.Close()
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		now := runtime.NumGoroutine()
		if now <= baseline+5 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("goroutines grew from %d to %d after %d rejected attempts", baseline, now, attempts)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A rejected-while-asleep attempt never joined, so it must not show up anywhere in the tunnel's
// accounting: not the [usage] log / admin "conns" count, not the peak-players stat, not the live
// player map, not the per-source slot counts.
func TestAsleepRejectionIsNotCountedInStats(t *testing.T) {
	r, ws, c, port := asleepTunnel(t, "vp_asleepstats1234567")
	for i := 0; i < 3; i++ {
		p := dialPort(t, port)
		p.Write(append(mcHandshake(2), mcLoginStart("Steve")...))
		if m := readMsg(t, ws); m.Type != "wake" {
			t.Fatalf("expected wake, got %+v", m)
		}
		p.SetReadDeadline(time.Now().Add(3 * time.Second))
		io.Copy(io.Discard, p)
	}

	if n := c.totalConns.Load(); n != 0 {
		t.Fatalf("totalConns = %d, want 0: rejected attempts were counted as connections", n)
	}
	c.mu.Lock()
	peak, players := c.peakPlayers, len(c.players)
	slots := 0
	for _, n := range c.ipCounts {
		slots += n
	}
	c.mu.Unlock()
	if peak != 0 || players != 0 || slots != 0 {
		t.Fatalf("rejected attempts leaked into accounting: peak=%d players=%d slots=%d", peak, players, slots)
	}
	tunnels := r.adminState()["tunnels"].([]adminTunnel)
	if len(tunnels) != 1 || tunnels[0].Conns != 0 || tunnels[0].Peak != 0 {
		t.Fatalf("admin dashboard counted rejected attempts: %+v", tunnels)
	}
}

// A sleeping tunnel never admits a rejection into ipCounts/players, so without a cap of its own the normal
// per-source player limit would never see concurrent rejections as "full" — and a rejection now holds its
// connection open for a few seconds (asleep.go's handshake read, reply, and linger), unlike the immediate
// close the first version of this feature did. This proves asleepPending caps that hold the same way
// ipCounts caps a live player: one source cannot keep more than playerLimit rejections in flight at once.
func TestAsleepPendingRejectionsAreCappedPerSource(t *testing.T) {
	_, ws, c, port := asleepTunnel(t, "vp_asleeppending12345")
	// testConfig's per-source limit is set high (1000) so other tests aren't bound by it; the tunnel-wide
	// cap (maxPlayersPerTunnel) is the one that actually binds here, and proves the same thing: asleepPending
	// is checked against a real cap, not left unchecked.
	limit := maxPlayersPerTunnel

	var held []net.Conn
	defer func() {
		for _, p := range held {
			p.Close()
		}
	}()
	for i := 0; i < limit; i++ {
		p := dialPort(t, port)
		held = append(held, p)
		// Never send a handshake: these sit in the 3s read-deadline window, holding their asleepPending slot.
	}
	time.Sleep(100 * time.Millisecond) // let admitPlayer run for every dial above

	c.mu.Lock()
	pending := c.totalAsleepPendingLocked()
	c.mu.Unlock()
	if pending != limit {
		t.Fatalf("expected %d connections held pending, got %d", limit, pending)
	}

	// One more from the same source must be refused at once (admitRefused), not held: it gets no reply
	// and the connection closes immediately, rather than waiting out the 3s handshake deadline. The read
	// deadline here (well inside that 3s window) is what tells the two outcomes apart: a close arrives
	// well under it, but a held connection would still be open when it fires, reading back as a timeout
	// error rather than EOF/reset — so a timeout here is a failure, not just "no reply", or this test
	// would pass just as well with the cap silently missing.
	extra := dialPort(t, port)
	defer extra.Close()
	extra.SetReadDeadline(time.Now().Add(1 * time.Second))
	buf := make([]byte, 16)
	start := time.Now()
	n, err := extra.Read(buf)
	elapsed := time.Since(start)
	if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Fatalf("the over-cap connection was held instead of refused at once (read timed out after %v)", elapsed)
	}
	if n != 0 || err == nil {
		t.Fatalf("expected the over-cap connection to be refused at once with no reply, got n=%d err=%v", n, err)
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("expected an immediate refusal, took %v", elapsed)
	}

	// No wake for a connection that never spoke the handshake, held or refused.
	ws.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	if _, _, err := ws.ReadMessage(); err == nil {
		t.Fatal("expected no wake messages: none of these connections ever sent a Login handshake")
	}
}

// Same cap, exercised at the per-source limit instead of the tunnel-wide one: with a low
// MaxPlayersPerIPTunnel, asleepPending's own per-key check (not just the tunnel-wide total) is what
// refuses the over-cap connection.
func TestAsleepPendingRejectionsAreCappedPerSourceEvenBelowTheTunnelCap(t *testing.T) {
	cfg := testConfig()
	cfg.MaxPlayersPerIPTunnel = 3
	srv, r := newTestServerWithConfig(cfg)
	defer srv.Close()
	ws := dialWS(t, srv)
	defer ws.Close()
	token := "vp_asleeppersrc123456"
	writeMsg(t, ws, Msg{Type: "register", Token: token})
	portMsg := readMsg(t, ws)
	writeMsg(t, ws, Msg{Type: "asleep"})
	r.mu.Lock()
	c := r.clients[clientIDFor(token)]
	r.mu.Unlock()
	waitAsleep(t, c, true)

	var held []net.Conn
	defer func() {
		for _, p := range held {
			p.Close()
		}
	}()
	for i := 0; i < cfg.MaxPlayersPerIPTunnel; i++ {
		held = append(held, dialPort(t, portMsg.Port))
	}
	time.Sleep(100 * time.Millisecond)

	c.mu.Lock()
	pending := c.asleepPending[limitKey("127.0.0.1")]
	c.mu.Unlock()
	if pending != cfg.MaxPlayersPerIPTunnel {
		t.Fatalf("expected %d connections held pending for this source, got %d", cfg.MaxPlayersPerIPTunnel, pending)
	}

	// Same timeout-vs-fast-close distinction as TestAsleepPendingRejectionsAreCappedPerSource: a timeout
	// here means the connection was held, not refused, which would mean the per-source check did nothing.
	extra := dialPort(t, portMsg.Port)
	defer extra.Close()
	extra.SetReadDeadline(time.Now().Add(1 * time.Second))
	buf := make([]byte, 16)
	start := time.Now()
	n, err := extra.Read(buf)
	elapsed := time.Since(start)
	if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Fatalf("the over-cap connection was held instead of refused at once (read timed out after %v)", elapsed)
	}
	if n != 0 || err == nil {
		t.Fatalf("expected the over-cap connection to be refused at once, got n=%d err=%v", n, err)
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("expected an immediate refusal, took %v", elapsed)
	}
}

// After "awake", a connection bridges exactly as it always has (connect on its first bytes, then the bytes flow).
func TestAwakeTunnelBridgesNormallyAfterSleeping(t *testing.T) {
	_, ws, c, port := asleepTunnel(t, "vp_asleepawake1234567")
	writeMsg(t, ws, Msg{Type: "awake"})
	waitAsleep(t, c, false)
	p := dialPort(t, port)
	p.Write(mcHandshake(2))
	if m := readMsg(t, ws); m.Type != "connect" {
		t.Fatalf("expected connect once awake, got %+v", m)
	}
	if m := readMsg(t, ws); m.Type != "data" {
		t.Fatalf("expected the handshake bytes to be bridged, got %+v", m)
	}
	if n := c.totalConns.Load(); n != 1 {
		t.Fatalf("totalConns = %d, want 1 for a real bridged connection", n)
	}
}

// A Bedrock signaling connection is not a Java client: it gets no Java-protocol reply at all, but a
// Bedrock host trying to join is still a real join attempt, so the app is told to wake.
func TestAsleepBedrockSignalingGetsNoJavaReplyButWakes(t *testing.T) {
	token := "vp_asleep_bedrock_1234567890"
	cfg := bedrockConfig(t, t.TempDir()+"/ports.json")
	srv, r := newTestServerWithConfig(cfg)
	defer srv.Close()
	ws, port := bedrockRegister(t, srv, token, true, true, false, false)
	if port.BedrockPort == 0 {
		t.Fatalf("no Bedrock endpoint: %+v", port)
	}
	writeMsg(t, ws, Msg{Type: "asleep"})
	r.mu.Lock()
	c := r.clients[clientIDFor(token)]
	r.mu.Unlock()
	waitAsleep(t, c, true)

	p := dialPort(t, port.BedrockPort)
	if m := readMsg(t, ws); m.Type != "wake" {
		t.Fatalf("expected wake for a Bedrock join attempt, got %+v", m)
	}
	expectClosedWithoutReply(t, p)
	expectNoWSMessage(t, ws, 300*time.Millisecond)
}

// The Handshake classifier, byte by byte. Only a well-formed modern Handshake with next_state 1 or 2,
// or a legacy 0xFE ping, is recognized; everything else is noise.
func TestReadJoinIntent(t *testing.T) {
	withTrailing := mcHandshake(2)
	withTrailing[0]++ // claim one more byte than the fields use
	withTrailing = append(withTrailing, 0x00)
	longAddress := func(n int) []byte {
		var body []byte
		body = putVarInt(body, 0x00)
		body = putVarInt(body, 773)
		body = putVarInt(body, int32(n))
		body = append(body, make([]byte, n)...)
		body = binary.BigEndian.AppendUint16(body, 25565)
		body = putVarInt(body, 2)
		return append(putVarInt(nil, int32(len(body))), body...)
	}
	cases := []struct {
		name string
		in   []byte
		want joinIntent
	}{
		{"login", mcHandshake(2), intentLogin},
		{"login followed by login start", append(mcHandshake(2), mcLoginStart("Steve")...), intentLogin},
		{"status", mcHandshake(1), intentStatus},
		{"status followed by status request", append(mcHandshake(1), mcStatusRequest...), intentStatus},
		{"legacy 1.6 ping", []byte{0xFE, 0x01, 0xFA}, intentLegacyPing},
		{"legacy beta ping", []byte{0xFE}, intentLegacyPing},
		{"address at the vanilla 255-char limit", longAddress(255), intentLogin},
		{"empty", nil, intentUnknown},
		{"next_state 0", mcHandshake(0), intentUnknown},
		{"next_state 3 (transfer)", mcHandshake(3), intentUnknown},
		{"wrong packet id", []byte{0x03, 0x05, 0x00, 0x00}, intentUnknown},
		{"zero length", []byte{0x00}, intentUnknown},
		{"oversized length", append(putVarInt(nil, 1<<20), 0x00), intentUnknown},
		{"negative length", putVarInt(nil, -1), intentUnknown},
		{"truncated", mcHandshake(2)[:6], intentUnknown},
		{"trailing bytes inside the packet", withTrailing, intentUnknown},
		{"address longer than the packet", []byte{0x04, 0x00, 0x01, 0x7F, 0x00}, intentUnknown},
		{"varint too long", []byte{0x05, 0x00, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}, intentUnknown},
		{"http", []byte("GET / HTTP/1.1\r\n\r\n"), intentUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := readJoinIntent(bytesReader(tc.in)); got != tc.want {
				t.Fatalf("readJoinIntent(%x) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

// The reply packets round-trip through the same framing a client decodes.
func TestAsleepReplyPacketLayouts(t *testing.T) {
	for name, pkt := range map[string][]byte{
		"login disconnect": loginDisconnectPacket(wantAsleepJoinText),
		"status response":  statusResponsePacket(wantAsleepListText),
	} {
		t.Run(name, func(t *testing.T) {
			br := bufio.NewReader(bytesReader(pkt))
			size, err := readVarInt(br)
			if err != nil || int(size) != br.Buffered() {
				t.Fatalf("length prefix %d does not match the %d bytes that follow (%v)", size, br.Buffered(), err)
			}
			if id, _ := readVarInt(br); id != 0x00 {
				t.Fatalf("packet id = %#x, want 0x00", id)
			}
			n, _ := readVarInt(br)
			if int(n) != br.Buffered() {
				t.Fatalf("string length %d does not match the %d bytes that follow", n, br.Buffered())
			}
			rest, _ := io.ReadAll(br)
			if !json.Valid(rest) {
				t.Fatalf("body is not valid JSON: %s", rest)
			}
		})
	}
}

// A connection that opens and then says nothing is closed with no reply and no wake once the short
// handshake deadline passes — it cannot hold a goroutine for longer than that.
func TestAsleepSilentConnectionIsClosedAfterTheHandshakeDeadline(t *testing.T) {
	_, ws, _, port := asleepTunnel(t, "vp_asleepsilent123456")
	p := dialPort(t, port)
	start := time.Now()
	expectClosedWithoutReply(t, p)
	if took := time.Since(start); took < asleepHandshakeReadTimeout-500*time.Millisecond || took > asleepHandshakeReadTimeout+2*time.Second {
		t.Fatalf("silent connection closed after %v, want about %v", took, asleepHandshakeReadTimeout)
	}
	expectNoWSMessage(t, ws, 300*time.Millisecond)
}

// The port reply says this relay can wake a sleeping server. Apps only put a server to sleep after hearing it,
// because on a relay without that nothing would ever wake the server again.
func TestPortReplyAnnouncesSleepSupport(t *testing.T) {
	srv := newTestServer()
	defer srv.Close()
	ws := dialWS(t, srv)
	defer ws.Close()
	writeMsg(t, ws, Msg{Type: "register", Token: "vp_asleepannounce12345"})
	if m := readMsg(t, ws); m.Type != "port" || !m.Sleep {
		t.Fatalf("expected a port reply announcing sleep support, got %+v", m)
	}
}

// The sleeping texts name what the server actually runs on: a phone host is not a PC.
func TestAsleepTextsNameTheHostsDevice(t *testing.T) {
	for client, device := range map[string]string{"android/25": "phone", "desktop/2.0.1": "PC", "unknown": "PC", "": "PC", "myandroid/1": "PC"} {
		if got := hostDevice(client); got != device {
			t.Fatalf("hostDevice(%q) = %q, want %q", client, got, device)
		}
	}
	if got, want := asleepListText("phone"), "Sleeping to save resources on the host's phone.\nJoin to wake it up."; got != want {
		t.Fatalf("list = %q", got)
	}
	if got, want := asleepJoinText("phone"), "This server was sleeping to save resources on the host's phone. It is waking up now: try joining again in about a minute."; got != want {
		t.Fatalf("join = %q", got)
	}
}

func TestAsleepAndroidHostIsListedAsAPhone(t *testing.T) {
	srv, r := newTestServerWithConfig(testConfig())
	t.Cleanup(srv.Close)
	ws := dialWS(t, srv)
	t.Cleanup(func() { ws.Close() })
	writeMsg(t, ws, Msg{Type: "register", Token: "vp_asleepphone1234567", Client: "android/25"})
	portMsg := readMsg(t, ws)
	if portMsg.Type != "port" {
		t.Fatalf("expected port, got %+v", portMsg)
	}
	writeMsg(t, ws, Msg{Type: "asleep"})
	r.mu.Lock()
	c := r.clients[clientIDFor("vp_asleepphone1234567")]
	r.mu.Unlock()
	waitAsleep(t, c, true)

	conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", portMsg.Port))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.Write([]byte{0xFE, 0x01})
	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	reply, _ := io.ReadAll(conn)
	var units []uint16
	for i := 3; i+1 < len(reply); i += 2 {
		units = append(units, uint16(reply[i])<<8|uint16(reply[i+1]))
	}
	if got := string(utf16.Decode(units)); got != asleepListText("phone") {
		t.Fatalf("legacy reply = %q", got)
	}
}

// A PC wakes quickly; a phone took about 45 seconds when measured, so its players are told a minute.
func TestAsleepJoinTextSaysHowLongToWait(t *testing.T) {
	if got := asleepJoinText("PC"); got != wantAsleepJoinText {
		t.Fatalf("PC join = %q", got)
	}
}

// A connection that opens the port and closes it without sending a byte (an uptime monitor or port scanner) is not a
// player: the host is never told about it (no connect, no close, so it opens no local connection) and totalConns does
// not count it. A real player is announced and counted once, on its first byte.
func TestSilentProbeIsNotCountedAsConnection(t *testing.T) {
	_, ws, c, port := asleepTunnel(t, "vp_probecount12345678")
	writeMsg(t, ws, Msg{Type: "awake"})
	waitAsleep(t, c, false)

	for range 3 {
		dialPort(t, port).Close()
	}
	// Admission slots are released once each probe's read loop sees the close.
	deadline := time.Now().Add(2 * time.Second)
	for {
		c.mu.Lock()
		n := len(c.players)
		c.mu.Unlock()
		if n == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d silent probes are still held as players", n)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if n := c.totalConns.Load(); n != 0 {
		t.Fatalf("totalConns = %d after zero-byte probes, want 0", n)
	}

	p := dialPort(t, port)
	p.Write(mcHandshake(2))
	m := readMsg(t, ws)
	if m.Type != "connect" {
		t.Fatalf("the probes must not reach the host: expected the real player's connect first, got %+v", m)
	}
	if d := readMsg(t, ws); d.Type != "data" || d.Conn != m.Conn {
		t.Fatalf("expected the handshake bytes right after connect, got %+v", d)
	}
	p.Write(mcLoginStart("Steve"))
	if d := readMsg(t, ws); d.Type != "data" {
		t.Fatalf("expected data, got %+v", d)
	}
	if n := c.totalConns.Load(); n != 1 {
		t.Fatalf("totalConns = %d, want 1: a player is counted once, on its first byte", n)
	}
	p.Close()
	if d := readMsg(t, ws); d.Type != "close" || d.Conn != m.Conn {
		t.Fatalf("an announced player's close still reaches the host, got %+v", d)
	}
}
