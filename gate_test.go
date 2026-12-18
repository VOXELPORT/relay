package main

import (
	"bytes"
	"encoding/base64"
	"net"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"
)

// rakPing is a RakNet Unconnected Ping (id, 8-byte time, offline magic) with tag appended, the
// way a Bedrock client opens a session. Tests use the tag to tell datagrams apart.
func rakPing(tag string) []byte {
	p := append([]byte{0x01}, make([]byte, 8)...)
	p = append(p, raknetMagic...)
	return append(p, tag...)
}

// rakFrame is a connected RakNet frame set (first byte 0x84) carrying tag.
func rakFrame(tag string) []byte { return append([]byte{0x84}, tag...) }

// svcPacket is a client->server Simple Voice Chat datagram: 0xFF, 16-byte player UUID, payload.
func svcPacket(tag string) []byte {
	p := append([]byte{0xFF}, make([]byte, 16)...)
	return append(p, tag...)
}

// plasmoPacket is a client->server Plasmo Voice datagram: magic 0x4E9004E9, id, 16-byte secret, 8-byte time, body.
func plasmoPacket(tag string) []byte {
	p := []byte{0x4E, 0x90, 0x04, 0xE9, 0x02}
	p = append(p, make([]byte, 24)...)
	return append(p, tag...)
}

func TestGateClassifiers(t *testing.T) {
	for _, tc := range []struct {
		name        string
		p           []byte
		established bool
		want        bool
	}{
		{"unconnected ping", rakPing(""), false, true},
		{"unconnected ping (open connections)", append([]byte{0x02}, rakPing("")[1:]...), false, true},
		{"open connection request 1", append([]byte{0x05}, raknetMagic...), false, true},
		{"open connection request 2", append(append([]byte{0x07}, raknetMagic...), 1, 2, 3), false, true},
		{"frame set before a handshake", rakFrame("x"), false, false},
		{"frame set in a session", rakFrame("x"), true, true},
		{"ack in a session", []byte{0xc0, 0, 1}, true, true},
		{"ping with bad magic", append(rakPing("")[:9], make([]byte, 16)...), false, false},
		{"short ping", rakPing("")[:20], false, false},
		{"DNS-looking junk", []byte{0x12, 0x34, 0x01, 0x00, 0x00, 0x01}, true, false},
		{"empty", nil, true, false},
	} {
		if got := raknetAllowed(tc.p, tc.established); got != tc.want {
			t.Errorf("raknetAllowed(%s) = %v, want %v", tc.name, got, tc.want)
		}
	}
	for _, tc := range []struct {
		name string
		p    []byte
		want bool
	}{
		{"simple voice chat", svcPacket("ab"), true},
		{"plasmo voice", plasmoPacket(""), true},
		{"simple voice chat too short", svcPacket("")[:18], false},
		{"plasmo header cut short", plasmoPacket("")[:28], false},
		{"raknet ping", rakPing("x"), false},
		{"text", []byte("GET / HTTP/1.1\r\nHost: x\r\n\r\n"), false},
	} {
		if got := voiceAllowed(tc.p); got != tc.want {
			t.Errorf("voiceAllowed(%s) = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// Anything that does not open with Minecraft is closed, and the host never hears of it.
func TestGateRefusesNonMinecraftTCP(t *testing.T) {
	srv, r := newTestServerWithConfig(testConfig())
	defer srv.Close()
	ws := dialWS(t, srv)
	defer ws.Close()
	writeMsg(t, ws, Msg{Type: "register", Token: "vp_gatetcp_aaaaaaaaaaaa"})
	port := readMsg(t, ws)

	for name, opening := range map[string][]byte{
		"http":         []byte("GET / HTTP/1.1\r\nHost: example.com\r\n\r\n"),
		"tls":          {0x16, 0x03, 0x01, 0x02, 0x00, 0x01, 0x00, 0x01, 0xfc, 0x03, 0x03},
		"ssh":          []byte("SSH-2.0-OpenSSH_9.6\r\n"),
		"socks5":       {0x05, 0x01, 0x00},
		"bad state":    mcHandshake(7),
		"huge length":  {0xff, 0xff, 0xff, 0x7f},
		"wrong packet": {0x03, 0x05, 0x00, 0x00},
	} {
		p, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", itoa(port.Port)))
		if err != nil {
			t.Fatal(err)
		}
		p.Write(opening)
		p.SetReadDeadline(time.Now().Add(3 * time.Second))
		if n, err := p.Read(make([]byte, 16)); err == nil {
			t.Fatalf("%s: connection stayed open (read %d bytes)", name, n)
		}
		p.Close()
	}
	// Nothing reached the host: the next message is the connect of a real player.
	for _, opening := range [][]byte{mcHandshake(1), mcHandshake(2), mcHandshake(3), {0xFE, 0x01, 0xFA}} {
		p, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", itoa(port.Port)))
		if err != nil {
			t.Fatal(err)
		}
		p.Write(opening)
		m := readMsg(t, ws)
		if m.Type != "connect" {
			t.Fatalf("a non-Minecraft connection reached the host: %+v", m)
		}
		data := readMsg(t, ws)
		got, _ := base64.StdEncoding.DecodeString(data.Data)
		if data.Type != "data" || !bytes.Equal(got, opening) {
			t.Fatalf("the opening was not forwarded unchanged: %+v", data)
		}
		p.Close()
		if c := readMsg(t, ws); c.Type != "close" {
			t.Fatalf("expected close, got %+v", c)
		}
	}
	r.mu.Lock()
	var refused int64
	for _, c := range r.clients {
		refused = c.refusedConns.Load()
	}
	r.mu.Unlock()
	if refused != 7 {
		t.Fatalf("refused connections = %d, want 7", refused)
	}
}

// A Handshake split across writes, followed straight away by Login Start, arrives at the host byte for byte.
func TestGateForwardsSplitHandshakeAndWhatFollows(t *testing.T) {
	srv := newTestServer()
	defer srv.Close()
	ws := dialWS(t, srv)
	defer ws.Close()
	writeMsg(t, ws, Msg{Type: "register", Token: "vp_gatesplit_aaaaaaaaaa"})
	port := readMsg(t, ws)

	p, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", itoa(port.Port)))
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	want := append(mcHandshake(2), mcLoginStart("Steve")...)
	p.Write(want[:3])
	time.Sleep(100 * time.Millisecond)
	p.Write(want[3:])

	if m := readMsg(t, ws); m.Type != "connect" {
		t.Fatalf("expected connect, got %+v", m)
	}
	var got []byte
	for len(got) < len(want) {
		m := readMsg(t, ws)
		if m.Type != "data" {
			t.Fatalf("expected data, got %+v", m)
		}
		b, _ := base64.StdEncoding.DecodeString(m.Data)
		got = append(got, b...)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("host got %x, want %x", got, want)
	}
}

// Non-RakNet datagrams on the Bedrock/legacy UDP channel never open a session or reach the host.
func TestGateDropsNonRakNetUDP(t *testing.T) {
	srv := newTestServer()
	defer srv.Close()
	ws, m := registerAs(t, srv, srv.URL, "vp_gateudp_aaaaaaaaaaaa", false, true)
	defer ws.Close()
	u, err := net.Dial("udp", net.JoinHostPort("127.0.0.1", itoa(m.Port)))
	if err != nil {
		t.Fatal(err)
	}
	defer u.Close()
	u.Write([]byte("not raknet"))
	u.Write(rakFrame("no handshake yet"))
	u.Write(svcPacket("voice on the wrong port"))
	u.Write(rakPing("real"))
	got := readMsg(t, ws)
	data, _ := base64.StdEncoding.DecodeString(got.Data)
	if got.Type != "udp" || !bytes.Equal(data, rakPing("real")) {
		t.Fatalf("expected only the RakNet ping, got %+v (%q)", got, data)
	}
	// In a session, connected frames pass but junk still does not.
	u.Write([]byte("junk"))
	u.Write(rakFrame("frame"))
	got = readMsg(t, ws)
	data, _ = base64.StdEncoding.DecodeString(got.Data)
	if !bytes.Equal(data, rakFrame("frame")) {
		t.Fatalf("expected the frame set, got %q", data)
	}
}

// Only Simple Voice Chat and Plasmo Voice datagrams pass on the voice channel.
func TestGateDropsNonVoiceUDP(t *testing.T) {
	dir := t.TempDir()
	cfg := bedrockConfig(t, filepath.Join(dir, "ports.json"))
	var err error
	cfg.Ranks, err = loadRankStore(filepath.Join(dir, "ranks.json"))
	if err != nil {
		t.Fatal(err)
	}
	token := "vp_gate_voice_1234567890"
	if err := cfg.Ranks.set(clientIDFor(token), "supporter_plus"); err != nil {
		t.Fatal(err)
	}
	srv, r := newTestServerWithConfig(cfg)
	defer srv.Close()
	ws, port := bedrockRegister(t, srv, token, false, false, true, true)
	defer func() { ws.Close(); waitBedrockCleanup(t, r) }()
	if port.VoicePort == 0 {
		t.Fatalf("no voice port: %+v", port)
	}
	u, err := net.Dial("udp", net.JoinHostPort("127.0.0.1", itoa(port.VoicePort)))
	if err != nil {
		t.Fatal(err)
	}
	defer u.Close()
	for _, want := range [][]byte{svcPacket("simple"), plasmoPacket("plasmo")} {
		u.Write([]byte("GET / HTTP/1.1\r\n\r\n"))
		u.Write(rakPing("bedrock on the voice port"))
		u.Write(want)
		_, got := bedrockPayload(t, ws, true, frameVoiceUDP, "voice_udp")
		if !bytes.Equal(got, want) {
			t.Fatalf("voice got %q, want %q", got, want)
		}
	}
}

func TestNonGameClassifiers(t *testing.T) {
	terraria := append([]byte{0x0F, 0x00, 0x01, 0x0B}, "Terraria279"...)
	for _, tc := range []struct {
		name string
		p    []byte
		want bool
	}{
		{"http", []byte("GET / HTTP/1.1\r\nHost: x\r\n\r\n"), true},
		{"http proxy connect", []byte("CONNECT example.com:443 HTTP/1.1\r\n\r\n"), true},
		{"http2 preface", []byte("PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"), true},
		{"tls client hello", []byte{0x16, 0x03, 0x01, 0x02, 0x00, 0x01, 0x00, 0x01, 0xfc}, true},
		{"ssh", []byte("SSH-2.0-OpenSSH_9.6\r\n"), true},
		{"socks5", []byte{0x05, 0x01, 0x00}, true},
		{"socks4", []byte{0x04, 0x01, 0x00, 0x50, 1, 2, 3, 4, 'u', 0x00}, true},
		{"rdp", []byte{0x03, 0x00, 0x00, 0x0b, 0x06, 0xe0, 0x00, 0x00, 0x00, 0x00, 0x00}, true},
		{"smb2", []byte{0x00, 0x00, 0x00, 0x40, 0xfe, 'S', 'M', 'B', 0x40, 0x00}, true},
		{"openvpn tcp", []byte{0x00, 0x0e, 0x38, 1, 2, 3, 4, 5, 6, 7, 8, 0, 0, 0, 0, 0}, true},
		{"bittorrent", []byte("\x13BitTorrent protocol\x00\x00\x00\x00"), true},
		{"postgres", []byte{0, 0, 0, 8, 0x04, 0xd2, 0x16, 0x2f}, true},
		{"redis", []byte("*1\r\n$4\r\nPING\r\n"), true},
		{"minecraft handshake", mcHandshake(2), false},
		{"minecraft legacy ping", []byte{0xFE, 0x01, 0xFA}, false},
		{"terraria connect", terraria, false},
		{"one byte", []byte{0x00}, false},
	} {
		if got := nonGameTCP(tc.p); got != tc.want {
			t.Errorf("nonGameTCP(%s) = %v, want %v", tc.name, got, tc.want)
		}
	}
	wgInit := append([]byte{0x01, 0, 0, 0}, make([]byte, 144)...)
	quic := append([]byte{0xC3, 0x00, 0x00, 0x00, 0x01}, make([]byte, 1250)...)
	for _, tc := range []struct {
		name string
		p    []byte
		want bool
	}{
		{"wireguard handshake", wgInit, true},
		{"wireguard data", append([]byte{0x04, 0, 0, 0}, make([]byte, 60)...), true},
		{"quic initial", quic, true},
		{"openvpn udp reset", append([]byte{0x38}, make([]byte, 13)...), true},
		{"raknet ping", rakPing("x"), false},
		{"steam-ish game datagram", []byte{0xff, 0xff, 0xff, 0xff, 'T', 'S', 'o', 'u', 'r', 'c', 'e'}, false},
		{"short quic-looking", quic[:100], false},
	} {
		if got := nonGameUDP(tc.p); got != tc.want {
			t.Errorf("nonGameUDP(%s) = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// gateServer starts a relay with a rank store, giving token the rank tier.
func gateServer(t *testing.T, token, tier string) (*httptest.Server, *relay) {
	t.Helper()
	cfg := testConfig()
	var err error
	cfg.Ranks, err = loadRankStore(filepath.Join(t.TempDir(), "ranks.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Ranks.set(clientIDFor(token), tier); err != nil {
		t.Fatal(err)
	}
	return newTestServerWithConfig(cfg)
}

// A Supporter's tunnel carries other games but still refuses non-game services; a free one stays Minecraft only.
func TestGateSupportersMayHostOtherGamesButNotServices(t *testing.T) {
	terraria := append([]byte{0x0F, 0x00, 0x01, 0x0B}, "Terraria279"...)
	for _, tier := range []string{"supporter", "supporter_plus", "free"} {
		t.Run(tier, func(t *testing.T) {
			token := "vp_gate_rank_" + tier + "_1234567890"
			srv, _ := gateServer(t, token, tier)
			defer srv.Close()
			ws, port := registerAs(t, srv, srv.URL, token, false, true)
			defer ws.Close()

			open := func(opening []byte) net.Conn {
				p, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", itoa(port.Port)))
				if err != nil {
					t.Fatal(err)
				}
				p.Write(opening)
				return p
			}
			refused := func(name string, opening []byte) {
				p := open(opening)
				defer p.Close()
				p.SetReadDeadline(time.Now().Add(3 * time.Second))
				if _, err := p.Read(make([]byte, 8)); err == nil {
					t.Fatalf("%s: connection stayed open", name)
				}
			}
			admitted := func(opening []byte) {
				p := open(opening)
				if m := readMsg(t, ws); m.Type != "connect" {
					t.Fatalf("expected connect, got %+v", m)
				}
				m := readMsg(t, ws)
				got, _ := base64.StdEncoding.DecodeString(m.Data)
				if m.Type != "data" || !bytes.Equal(got, opening) {
					t.Fatalf("opening not forwarded: %+v", m)
				}
				p.Close()
				readUntil(t, ws, "close")
			}

			refused("http", []byte("GET / HTTP/1.1\r\nHost: x\r\n\r\n"))
			refused("ssh", []byte("SSH-2.0-OpenSSH_9.6\r\n"))
			refused("socks5", []byte{0x05, 0x01, 0x00})
			admitted(mcHandshake(2))
			if tier == "free" {
				refused("terraria", terraria)
			} else {
				admitted(terraria)
			}

			u, err := net.Dial("udp", net.JoinHostPort("127.0.0.1", itoa(port.Port)))
			if err != nil {
				t.Fatal(err)
			}
			defer u.Close()
			game := []byte{0xff, 0xff, 0xff, 0xff, 'T', 'S', 'o', 'u', 'r', 'c', 'e'}
			u.Write(append([]byte{0x01, 0, 0, 0}, make([]byte, 144)...)) // WireGuard: never
			u.Write(game)                                                // another game: Supporters only
			u.Write(rakPing("bedrock"))                                  // Bedrock: always
			want := rakPing("bedrock")
			if tier != "free" {
				want = game
			}
			m := readUntil(t, ws, "udp")
			got, _ := base64.StdEncoding.DecodeString(m.Data)
			if !bytes.Equal(got, want) {
				t.Fatalf("first datagram to reach the host = %q, want %q", got, want)
			}
		})
	}
}
