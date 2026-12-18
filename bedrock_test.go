package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// Use the wire fields directly so these tests also exercise capability negotiation.
type bedrockWireMsg struct {
	Msg
	Bedrock     bool `json:"bedrock,omitempty"`
	BedrockPort int  `json:"bedrock_port,omitempty"`
}

func bedrockConfig(t *testing.T, path string) relayConfig {
	t.Helper()
	cfg := testConfig()
	// Use a fresh OS-selected pool so these integration tests do not contend
	// with the legacy suite's fixed ports or another relay test process.
	found := false
	for attempt := 0; attempt < 32; attempt++ {
		first, err := net.Listen("tcp", ":0")
		if err != nil {
			t.Fatal(err)
		}
		// Leave room for the next loopback httptest listener. On Windows it can
		// shadow a wildcard Bedrock listener on the same numbered port.
		min := first.Addr().(*net.TCPAddr).Port + 64
		if min+20 > 65535 {
			first.Close()
			continue
		}
		first.Close()
		var tcp []net.Listener
		var udp []*net.UDPConn
		available := true
		for port := min; port <= min+20; port++ {

			ln, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
			if err != nil {
				available = false
				break
			}
			tcp = append(tcp, ln)
			u, err := net.ListenUDP("udp", &net.UDPAddr{Port: port})
			if err != nil {
				available = false
				break
			}
			udp = append(udp, u)
		}
		for _, ln := range tcp {
			ln.Close()
		}
		for _, u := range udp {
			u.Close()
		}
		if available {
			cfg.MinPort, cfg.MaxPort = min, min+20
			found = true
			break
		}
	}
	if !found {
		t.Fatal("could not find a free TCP+UDP test port pool")
	}
	var err error
	cfg.Ports, err = loadPortStore(path, cfg.MinPort, cfg.MaxPort, nil)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func bedrockRegister(t *testing.T, srv *httptest.Server, token string, udp, bedrock, binary, voice bool) (*websocket.Conn, bedrockWireMsg) {
	t.Helper()
	ws := dialWS(t, srv)
	t.Cleanup(func() { ws.Close() })
	bin := 0
	if binary {
		bin = 1
	}
	if err := ws.WriteJSON(map[string]any{"type": "register", "token": token, "udp": udp, "bedrock": bedrock, "bin": bin, "voice": voice}); err != nil {
		t.Fatal(err)
	}
	return ws, readBedrockMsg(t, ws)
}

func readBedrockMsg(t *testing.T, ws *websocket.Conn) bedrockWireMsg {
	t.Helper()
	mt, raw := readRaw(t, ws)
	var m bedrockWireMsg
	if mt != websocket.TextMessage || json.Unmarshal(raw, &m) != nil {
		t.Fatalf("expected JSON control, got %d %q", mt, raw)
	}
	return m
}

func waitBedrockCleanup(t *testing.T, r *relay) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		r.mu.Lock()
		clean := len(r.clients) == 0 && len(r.usedPort) == 0 && len(r.ipTunnels) == 0
		r.mu.Unlock()
		if clean {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("registration/disconnect leaked clients, ports, or source counts")
		}
		time.Sleep(time.Millisecond)
	}
}

func bedrockPayload(t *testing.T, ws *websocket.Conn, binary bool, kind byte, typ string) (string, []byte) {
	t.Helper()
	mt, raw := readRaw(t, ws)
	if binary {
		if mt != websocket.BinaryMessage || len(raw) < frameHeaderLen || raw[0] != kind {
			t.Fatalf("expected binary kind %d, got %d %q", kind, mt, raw)
		}
		return hex.EncodeToString(raw[1:frameHeaderLen]), raw[frameHeaderLen:]
	}
	var m Msg
	if mt != websocket.TextMessage || json.Unmarshal(raw, &m) != nil || m.Type != typ {
		t.Fatalf("expected %s, got %q", typ, raw)
	}
	data, err := base64.StdEncoding.DecodeString(m.Data)
	if err != nil {
		t.Fatal(err)
	}
	return m.Conn, data
}

func echoBedrockPayload(t *testing.T, ws *websocket.Conn, binary bool, kind byte, typ, id string, data []byte) {
	t.Helper()
	if binary {
		if err := ws.WriteMessage(websocket.BinaryMessage, binFrame(kind, id, data)); err != nil {
			t.Fatal(err)
		}
	} else {
		writeMsg(t, ws, Msg{Type: typ, Conn: id, Data: base64.StdEncoding.EncodeToString(data)})
	}
}

func TestBedrockSeparateTCPAndUDPEcho(t *testing.T) {
	for _, binary := range []bool{false, true} {
		t.Run(fmt.Sprintf("binary=%t", binary), func(t *testing.T) {
			dir := t.TempDir()
			cfg := bedrockConfig(t, filepath.Join(dir, "ports.json"))
			token := "vp_bedrock_echo_1234567890"
			var err error
			cfg.Ranks, err = loadRankStore(filepath.Join(dir, "ranks.json"))
			if err != nil {
				t.Fatal(err)
			}
			if err := cfg.Ranks.set(clientIDFor(token), "supporter_plus"); err != nil {
				t.Fatal(err)
			}
			srv, r := newTestServerWithConfig(cfg)
			defer srv.Close()
			old, java := bedrockRegister(t, srv, token, false, false, binary, false)
			ws, port := bedrockRegister(t, srv, token, true, true, binary, true)
			defer func() { ws.Close(); waitBedrockCleanup(t, r) }()
			old.Close()
			if port.Type != "port" || port.Port != java.Port || port.BedrockPort == 0 || port.BedrockPort == port.Port || port.VoicePort == 0 || port.BedrockPort == port.VoicePort {
				t.Fatalf("Java must stay fixed; Bedrock and voice must be distinct: %+v", port)
			}
			// A negotiated Bedrock host must not also bind legacy UDP on Java's port.
			unused, err := net.ListenUDP("udp", &net.UDPAddr{Port: port.Port})
			if err != nil {
				t.Fatalf("Bedrock still bound UDP on Java: %v", err)
			}
			defer unused.Close()
			for _, signaling := range []bool{true, false} {
				public := port.Port
				if signaling {
					public = port.BedrockPort
				}
				p, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", itoa(public)))
				if err != nil {
					t.Fatal(err)
				}
				defer p.Close()
				// Write first: a Java player is announced only once it speaks (Bedrock signaling at once); connect still comes first.
				// A Java player must open with a Minecraft Handshake (gate.go); the signaling endpoint is not checked.
				payload := append(mcHandshake(2), bytes.Repeat([]byte("signaling echo"), 3000)...)
				if _, err := p.Write(payload); err != nil {
					t.Fatal(err)
				}
				connect := readBedrockMsg(t, ws)
				if connect.Type != "connect" || connect.Bedrock != signaling || connect.Conn == "" || connect.IP == "" {
					t.Fatalf("wrong endpoint signaled: %+v", connect)
				}
				var got []byte
				for len(got) < len(payload) {
					id, chunk := bedrockPayload(t, ws, binary, frameTCP, "data")
					if id != connect.Conn {
						t.Fatal("TCP crossed connection IDs")
					}
					got = append(got, chunk...)
					echoBedrockPayload(t, ws, binary, frameTCP, "data", id, chunk)
				}
				if !bytes.Equal(got, payload) || !bytes.Equal(readPlayer(t, p, len(payload)), payload) {
					t.Fatal("TCP echo changed bytes")
				}
				// Host close must flush the final bytes on either TCP endpoint.
				echoBedrockPayload(t, ws, binary, frameTCP, "data", connect.Conn, []byte("bye"))
				writeMsg(t, ws, Msg{Type: "close", Conn: connect.Conn})
				if string(readPlayer(t, p, 3)) != "bye" {
					t.Fatal("close lost final payload")
				}
				if close := expectJSON(t, ws, "close"); close.Conn != connect.Conn {
					t.Fatal("close crossed connections")
				}
			}
			for _, voice := range []bool{false, true} {
				public, kind, typ := port.BedrockPort, frameUDP, "udp"
				if voice {
					public, kind, typ = port.VoicePort, frameVoiceUDP, "voice_udp"
				}
				p, err := net.Dial("udp", net.JoinHostPort("127.0.0.1", itoa(public)))
				if err != nil {
					t.Fatal(err)
				}
				defer p.Close()
				payload := bytes.Repeat([]byte{0x42}, maxUDPDatagram)
				if voice {
					payload[0] = 0xFF // a Simple Voice Chat header (gate.go)
				} else {
					copy(payload, rakPing("")) // a RakNet Unconnected Ping (gate.go)
				}
				if _, err := p.Write(payload); err != nil {
					t.Fatal(err)
				}
				id, got := bedrockPayload(t, ws, binary, kind, typ)
				if !bytes.Equal(got, payload) {
					t.Fatal("UDP payload was truncated or changed")
				}
				echoBedrockPayload(t, ws, binary, kind, typ, id, got)
				if !bytes.Equal(readPlayer(t, p, len(payload)), payload) {
					t.Fatal("UDP echo changed bytes")
				}
				// Sending the same ID on the other UDP channel must not cross-route.
				otherKind, otherType := frameVoiceUDP, "voice_udp"
				if voice {
					otherKind, otherType = frameUDP, "udp"
				}
				echoBedrockPayload(t, ws, binary, otherKind, otherType, id, []byte("crossed"))
				playerGetsNothing(t, p)
			}
		})
	}
}

func TestBedrockPermanentReconnectRestartAndLegacy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ports.json")
	token := "vp_bedrock_stable_1234567890"
	cfg := bedrockConfig(t, path)
	srv, r := newTestServerWithConfig(cfg)
	defer srv.Close()
	ws, first := bedrockRegister(t, srv, token, false, true, false, false)
	if first.Type != "port" || first.BedrockPort == 0 || first.BedrockPort == first.Port {
		t.Fatalf("Bedrock capability alone must open both protocols: %+v", first)
	}
	// Replace a still-live host; old deferred cleanup must not release new ports.
	back, second := bedrockRegister(t, srv, token, true, true, false, false)
	if second.Port != first.Port || second.BedrockPort != first.BedrockPort {
		t.Fatalf("replacement changed endpoints: %+v -> %+v", first, second)
	}
	ws.Close()
	back.Close()
	waitBedrockCleanup(t, r)
	other, stranger := bedrockRegister(t, srv, "vp_bedrock_stranger_1234567890", true, true, false, false)
	if stranger.Type != "port" || stranger.Port == first.BedrockPort || stranger.BedrockPort == first.BedrockPort || stranger.Port == first.Port || stranger.BedrockPort == first.Port {
		t.Fatalf("offline ownership reassigned: %+v", stranger)
	}
	other.Close()
	waitBedrockCleanup(t, r)
	// A new relay has only the durable port store, no sticky cache.
	restartCfg := cfg
	var err error
	restartCfg.Ports, err = loadPortStore(path, cfg.MinPort, cfg.MaxPort, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv2, r2 := newTestServerWithConfig(restartCfg)
	defer srv2.Close()
	restarted, third := bedrockRegister(t, srv2, token, true, true, false, false)
	if third.Port != first.Port || third.BedrockPort != first.BedrockPort {
		t.Fatalf("restart changed endpoints: %+v", third)
	}
	r2.regSerialize.Lock()
	derived := fmt.Sprintf("%x", sha256.Sum256([]byte("voxelport/bedrock/"+clientIDFor(token))))
	owned := r2.ports.byID[derived]
	r2.regSerialize.Unlock()
	if owned != first.BedrockPort {
		t.Fatal("Bedrock allocation was not saved under its derived identity")
	}
	legacy, old := bedrockRegister(t, srv2, token, true, false, false, false)
	if old.Type != "port" || old.Port != first.Port || old.BedrockPort != 0 {
		t.Fatalf("legacy registration changed: %+v", old)
	}
	restarted.Close()
	p, id := openPlayer(t, legacy, old.Port)
	p.Close()
	expectJSON(t, legacy, "close")
	if id == "" {
		t.Fatal("legacy Java TCP missing")
	}
	u, err := net.Dial("udp", net.JoinHostPort("127.0.0.1", itoa(old.Port)))
	if err != nil {
		t.Fatal(err)
	}
	defer u.Close()
	legacyPing := rakPing("legacy")
	u.Write(legacyPing)
	udp := expectJSON(t, legacy, "udp")
	writeMsg(t, legacy, Msg{Type: "udp", Conn: udp.Conn, Data: udp.Data})
	if !bytes.Equal(readPlayer(t, u, len(legacyPing)), legacyPing) {
		t.Fatal("legacy UDP no longer shares Java port")
	}
	// The second TCP endpoint must be closed without Bedrock capability.
	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", first.BedrockPort))
	if err != nil {
		t.Fatalf("legacy host retained Bedrock signaling listener: %v", err)
	}
	ln.Close()
	legacy.Close()
	waitBedrockCleanup(t, r2)
}

func TestBedrockRegistrationFailureReleasesActiveReservations(t *testing.T) {
	for _, failure := range []string{"tcp", "udp", "pool", "persist", "no-store"} {
		t.Run(failure, func(t *testing.T) {
			dir := t.TempDir()
			cfg := bedrockConfig(t, filepath.Join(dir, "ports.json"))
			token := "vp_bedrock_failure_1234567890"
			id := clientIDFor(token)
			derived := fmt.Sprintf("%x", sha256.Sum256([]byte("voxelport/bedrock/"+id)))
			javaPort, bedrockPort := cfg.MinPort, cfg.MinPort+1
			if err := cfg.Ports.claim(id, javaPort); err != nil {
				t.Fatal(err)
			}
			if failure != "pool" && failure != "no-store" {
				if err := cfg.Ports.claim(derived, bedrockPort); err != nil {
					t.Fatal(err)
				}
			}
			var blocker net.Listener
			var udpBlocker *net.UDPConn
			var err error
			switch failure {
			case "tcp":
				blocker, err = net.Listen("tcp", fmt.Sprintf(":%d", bedrockPort))
				if err == nil {
					defer blocker.Close()
				}
			case "udp":
				udpBlocker, err = net.ListenUDP("udp", &net.UDPAddr{Port: bedrockPort})
				if err == nil {
					defer udpBlocker.Close()
				}
			case "pool":
				cfg.MaxPort = cfg.MinPort
			case "persist":
				// Java is already owned; persisting the new Bedrock identity fails.
				delete(cfg.Ports.byID, derived)
				delete(cfg.Ports.byPort, bedrockPort)
				cfg.Ports.path = filepath.Join(dir, "blocked", "ports.json")
				err = os.WriteFile(filepath.Join(dir, "blocked"), []byte("file"), 0600)
			case "no-store":
				cfg.Ports = nil
			}
			if err != nil {
				t.Fatal(err)
			}
			srv, r := newTestServerWithConfig(cfg)
			defer srv.Close()
			ws, got := bedrockRegister(t, srv, token, true, true, false, false)
			if got.Type != "error" || got.BedrockPort != 0 {
				t.Fatalf("advertised partial registration after %s failure: %+v", failure, got)
			}
			ws.Close()
			waitBedrockCleanup(t, r)
			// Failed registration cannot leave the Java socket bound.
			ln, err := net.Listen("tcp", fmt.Sprintf(":%d", javaPort))
			if err != nil {
				t.Fatal(err)
			}
			ln.Close()
			if blocker != nil {
				blocker.Close()
			}
			if udpBlocker != nil {
				udpBlocker.Close()
			}
			if failure == "persist" {
				if err := os.Remove(filepath.Join(dir, "blocked")); err != nil {
					t.Fatal(err)
				}
			}
			if failure == "pool" || failure == "no-store" {
				return
			}
			retry, port := bedrockRegister(t, srv, token, true, true, false, false)
			if port.Type != "port" || port.Port != javaPort || port.BedrockPort != bedrockPort {
				t.Fatalf("retry did not recover the same endpoints: %+v", port)
			}
			retry.Close()
			waitBedrockCleanup(t, r)
		})
	}
}

func TestBedrockSignalingSharesAdmissionButNotPlayerCounts(t *testing.T) {
	cfg := bedrockConfig(t, filepath.Join(t.TempDir(), "ports.json"))
	cfg.MaxPlayersPerIPTunnel = 1
	srv, r := newTestServerWithConfig(cfg)
	defer srv.Close()
	ws, port := bedrockRegister(t, srv, "vp_bedrock_admission_1234567890", true, true, false, false)
	defer func() { ws.Close(); waitBedrockCleanup(t, r) }()
	if port.BedrockPort == 0 {
		t.Fatalf("no Bedrock endpoint: %+v", port)
	}
	p, id := openPlayer(t, ws, port.BedrockPort)
	defer p.Close()
	r.mu.Lock()
	c := r.clients[clientIDFor("vp_bedrock_admission_1234567890")]
	r.mu.Unlock()
	c.mu.Lock()
	peak := c.peakPlayers
	c.mu.Unlock()
	if peak != 0 || c.totalConns.Load() != 0 {
		t.Fatal("signaling was counted as a game player")
	}
	status := httptest.NewRecorder()
	r.apiStatus(status, httptest.NewRequest("GET", "/api/status", nil))
	var counts struct {
		Players int `json:"players"`
	}
	if err := json.Unmarshal(status.Body.Bytes(), &counts); err != nil || counts.Players != 0 {
		t.Fatalf("signaling inflated public player count: %s", status.Body.String())
	}
	state := r.adminState()
	tunnels := state["tunnels"].([]adminTunnel)
	if len(tunnels) != 1 || len(tunnels[0].Players) != 0 || tunnels[0].Peak != 0 || tunnels[0].Conns != 0 {
		t.Fatalf("signaling inflated admin game-player counts: %+v", tunnels)
	}
	denied, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", itoa(port.Port)))
	if err != nil {
		t.Fatal(err)
	}
	defer denied.Close()
	denied.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := denied.Read(make([]byte, 1)); err == nil {
		t.Fatal("shared source cap did not close the extra TCP connection")
	} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Fatal("over-cap connection remained open")
	}
	writeMsg(t, ws, Msg{Type: "close", Conn: id})
	expectJSON(t, ws, "close")
	java, _ := openPlayer(t, ws, port.Port)
	java.Close()
	expectJSON(t, ws, "close")
	// Admission after close must fail even if accept was already dispatched.
	c.close(r)
	if admit(c, "late", "127.0.0.1") {
		t.Fatal("closed tunnel admitted another connection")
	}
}

func TestBedrockConcurrentReplacementDoesNotLeak(t *testing.T) {
	cfg := bedrockConfig(t, filepath.Join(t.TempDir(), "ports.json"))
	srv, r := newTestServerWithConfig(cfg)
	defer srv.Close()
	const token = "vp_bedrock_race_1234567890"
	ws, first := bedrockRegister(t, srv, token, true, true, false, false)
	if first.BedrockPort == 0 {
		t.Fatalf("missing Bedrock endpoint: %+v", first)
	}
	var hosts []*websocket.Conn
	for i := 0; i < 8; i++ {
		hosts = append(hosts, dialWS(t, srv))
	}
	var wg sync.WaitGroup
	for _, host := range hosts {
		wg.Add(1)
		go func(host *websocket.Conn) {
			defer wg.Done()
			host.WriteJSON(map[string]any{"type": "register", "token": token, "udp": true, "bedrock": true})
			host.SetReadDeadline(time.Now().Add(3 * time.Second))
			host.ReadMessage() // A concurrent replacement may close this socket before the reply.
			host.Close()
		}(host)
	}
	wg.Wait()
	ws.Close()
	waitBedrockCleanup(t, r)
	last, port := bedrockRegister(t, srv, token, true, true, false, false)
	if port.Port != first.Port || port.BedrockPort != first.BedrockPort {
		t.Fatalf("concurrent replacements lost endpoints: %+v", port)
	}
	last.Close()
	waitBedrockCleanup(t, r)
}

func TestBedrockConcurrentEndpointsNeverCrossRoute(t *testing.T) {
	for _, binary := range []bool{false, true} {
		t.Run(fmt.Sprintf("binary=%t", binary), func(t *testing.T) {
			cfg := bedrockConfig(t, filepath.Join(t.TempDir(), "ports.json"))
			srv, r := newTestServerWithConfig(cfg)
			defer srv.Close()
			ws, port := bedrockRegister(t, srv, "vp_bedrock_routes_1234567890", true, true, binary, false)
			defer func() { ws.Close(); waitBedrockCleanup(t, r) }()
			java, javaID := openPlayer(t, ws, port.Port)
			defer java.Close()
			signal, signalID := openPlayer(t, ws, port.BedrockPort)
			defer signal.Close()
			udp, err := net.Dial("udp", net.JoinHostPort("127.0.0.1", itoa(port.BedrockPort)))
			if err != nil {
				t.Fatal(err)
			}
			defer udp.Close()
			udp.Write(rakPing("datagram"))
			udpID, _ := bedrockPayload(t, ws, binary, frameUDP, "udp")
			// Session IDs only belong to their own transport, including on one port.
			echoBedrockPayload(t, ws, binary, frameTCP, "data", udpID, []byte("wrong TCP"))
			echoBedrockPayload(t, ws, binary, frameUDP, "udp", signalID, []byte("wrong UDP"))
			echoBedrockPayload(t, ws, binary, frameUDP, "udp", javaID, []byte("wrong Java"))
			for _, route := range []struct {
				conn    net.Conn
				id      string
				payload string
				kind    byte
				typ     string
			}{
				{java, javaID, "java only", frameTCP, "data"},
				{signal, signalID, "signal only", frameTCP, "data"},
				{udp, udpID, "udp only", frameUDP, "udp"},
			} {
				echoBedrockPayload(t, ws, binary, route.kind, route.typ, route.id, []byte(route.payload))
				if string(readPlayer(t, route.conn, len(route.payload))) != route.payload {
					t.Fatal("payload crossed transport or TCP endpoint")
				}
			}
			for _, conn := range []net.Conn{java, signal, udp} {
				playerGetsNothing(t, conn)
			}
			// Another host cannot send data to any of these connection IDs.
			other, _ := bedrockRegister(t, srv, "vp_bedrock_routes_other_1234567890", true, true, binary, false)
			echoBedrockPayload(t, other, binary, frameTCP, "data", signalID, []byte("another host"))
			echoBedrockPayload(t, other, binary, frameUDP, "udp", udpID, []byte("another host"))
			playerGetsNothing(t, signal)
			playerGetsNothing(t, udp)
			other.Close()
		})
	}
}

func TestBedrockOversizedInboundDatagramsDropWithoutKillingListener(t *testing.T) {
	cfg := bedrockConfig(t, filepath.Join(t.TempDir(), "ports.json"))
	srv, r := newTestServerWithConfig(cfg)
	defer srv.Close()
	ws, port := bedrockRegister(t, srv, "vp_bedrock_datagrams_1234567890", true, true, true, false)
	defer func() { ws.Close(); waitBedrockCleanup(t, r) }()
	u, err := net.Dial("udp", net.JoinHostPort("127.0.0.1", itoa(port.BedrockPort)))
	if err != nil {
		t.Fatal(err)
	}
	defer u.Close()
	for _, n := range []int{maxUDPDatagram + 1, 8192} {
		if _, err := u.Write(bytes.Repeat([]byte{0x7f}, n)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := u.Write(rakPing("still alive")); err != nil {
		t.Fatal(err)
	}
	_, got := bedrockPayload(t, ws, true, frameUDP, "udp")
	if string(got) != string(rakPing("still alive")) {
		t.Fatalf("oversize datagram was forwarded as %d truncated bytes", len(got))
	}
}

func TestBedrockPreservesExistingJavaCustomName(t *testing.T) {
	dir := t.TempDir()
	cfg := bedrockConfig(t, filepath.Join(dir, "ports.json"))
	dns := newFakeDNS()
	var err error
	cfg.Names, err = loadNameStore(filepath.Join(dir, "names.json"), "example.test", dns)
	if err != nil {
		t.Fatal(err)
	}
	const token = "vp_bedrock_named_1234567890"
	javaPort := cfg.MinPort + 7
	if _, err := cfg.Names.claim(clientIDFor(token), "namedjava", javaPort); err != nil {
		t.Fatal(err)
	}
	srv, r := newTestServerWithConfig(cfg)
	defer srv.Close()
	ws, port := bedrockRegister(t, srv, token, true, true, false, false)
	defer func() { ws.Close(); waitBedrockCleanup(t, r) }()
	if port.Type != "port" || port.Port != javaPort || port.BedrockPort == 0 || port.BedrockPort == javaPort {
		t.Fatalf("existing Java custom port moved: %+v", port)
	}
	name := expectJSON(t, ws, "name")
	if name.Name != "namedjava" || name.Address != "namedjava.example.test" {
		t.Fatalf("existing Java name changed: %+v", name)
	}
	dns.mu.Lock()
	defer dns.mu.Unlock()
	if len(dns.repoints) != 0 {
		t.Fatalf("Bedrock repointed Java DNS: %v", dns.repoints)
	}
	for _, target := range dns.ports {
		if target != javaPort {
			t.Fatalf("Java SRV target changed to %d", target)
		}
	}
}
