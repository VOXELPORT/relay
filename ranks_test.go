package main

import (
	"encoding/base64"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestRanksOfflineGrantChangeAndPersistence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ranks.json")
	store, err := loadRankStore(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg := testConfig()
	cfg.Ranks = store
	r := newRelay(cfg)
	id := portIdentity("offline-owner")
	if err := r.adminDo(adminAction{Action: "set_rank", ID: id, Rank: "supporter_plus"}); err != nil {
		t.Fatal(err)
	}
	if !r.hasVoice(id) || !r.hasSupporter(id, "") {
		t.Fatal("Plus must include supporter perks and voice")
	}
	loaded, err := loadRankStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if tier, ok := loaded.lookup(id); !ok || tier != "supporter_plus" {
		t.Fatal("rank not persisted")
	}
	if err := r.adminDo(adminAction{Action: "set_rank", ID: id[:12], Rank: "supporter"}); err != nil {
		t.Fatal(err)
	}
	if r.hasVoice(id) || !r.hasSupporter(id, "") {
		t.Fatal("downgrade must revoke voice and retain supporter")
	}
	if err := r.adminDo(adminAction{Action: "set_rank", ID: id, Rank: "free"}); err != nil {
		t.Fatal(err)
	}
	if r.hasSupporter(id, "") {
		t.Fatal("rank was not removed")
	}
	if len(store.list()) != 1 {
		t.Fatal("overlapping prefixes were not consolidated")
	}
}

func TestRanksRejectTokensInvalidTiersAndFailedWrites(t *testing.T) {
	store, err := loadRankStore(filepath.Join(t.TempDir(), "ranks.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"", "vp_secret_device_token", "abcd1234"} {
		if store.set(id, "supporter") == nil {
			t.Fatal("accepted invalid identity")
		}
	}
	if store.set(portIdentity("a"), "admin") == nil {
		t.Fatal("accepted unknown tier")
	}
	store.path = filepath.Join(store.path, "blocked.json")
	if err := store.set(portIdentity("a"), "supporter_plus"); err != nil {
		t.Fatal(err)
	}
	// A directory at the destination makes an atomic replacement fail.
	store.path = filepath.Dir(store.path)
	if store.set(portIdentity("b"), "supporter_plus") == nil {
		t.Fatal("accepted failed save")
	}
	if _, ok := store.lookup(portIdentity("b")); ok {
		t.Fatal("failed save activated a rank")
	}
}

func TestVoiceRequiresPlusAndDoesNotBreakJava(t *testing.T) {
	for _, tier := range []string{"free", "supporter"} {
		t.Run(tier, func(t *testing.T) {
			ranks, _ := loadRankStore(filepath.Join(t.TempDir(), "ranks.json"))
			token := "vp_voice_not_plus_123456789012"
			ranks.set(portIdentity(token), tier)
			cfg := testConfig()
			cfg.Ranks = ranks
			srv, _ := newTestServerWithConfig(cfg)
			defer srv.Close()
			ws := dialWS(t, srv)
			defer ws.Close()
			writeMsg(t, ws, Msg{Type: "register", Token: token, Voice: true})
			got := readMsg(t, ws)
			if got.Type != "port" || got.VoicePort != 0 {
				t.Fatalf("unexpected registration: %+v", got)
			}
			if got := readMsg(t, ws); got.Type != "voice_error" {
				t.Fatalf("missing voice rejection: %+v", got)
			}
		})
	}
}

func TestVoiceAndBedrockHaveSeparateUDPChannels(t *testing.T) {
	for _, binary := range []bool{false, true} {
		label := "json"
		if binary {
			label = "binary"
		}
		t.Run(label, func(t *testing.T) {
			dir := t.TempDir()
			cfg := testConfig()
			ranks, err := loadRankStore(filepath.Join(dir, "ranks.json"))
			if err != nil {
				t.Fatal(err)
			}
			ports, err := loadPortStore(filepath.Join(dir, "ports.json"), cfg.MinPort, cfg.MaxPort, nil)
			if err != nil {
				t.Fatal(err)
			}
			token := "vp_voice_plus_123456789012"
			id := portIdentity(token)
			if err := ranks.set(id, "supporter_plus"); err != nil {
				t.Fatal(err)
			}
			cfg.Ranks = ranks
			cfg.Ports = ports
			srv, r := newTestServerWithConfig(cfg)
			defer srv.Close()
			ws := dialWS(t, srv)
			defer ws.Close()
			bin := 0
			if binary {
				bin = 1
			}
			writeMsg(t, ws, Msg{Type: "register", Token: token, UDP: true, Voice: true, Bin: bin})
			got := readMsg(t, ws)
			if got.Type != "port" || got.VoicePort == 0 || got.VoicePort == got.Port {
				t.Fatalf("voice port was not separate: %+v", got)
			}
			voicePort := got.VoicePort
			voiceConn := ""
			for _, voice := range []bool{false, true} {
				port, kind, jsonType := got.Port, frameUDP, "udp"
				if voice {
					port, kind, jsonType = voicePort, frameVoiceUDP, "voice_udp"
				}
				player, err := net.DialUDP("udp", nil, &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: port})
				if err != nil {
					t.Fatal(err)
				}
				defer player.Close()
				if voice {
					player.Write(svcPacket("hello"))
				} else {
					player.Write(rakPing("hello"))
				}
				var conn string
				if binary {
					ws.SetReadDeadline(time.Now().Add(3 * time.Second))
					typ, data, err := ws.ReadMessage()
					if err != nil || typ != websocket.BinaryMessage || len(data) < frameHeaderLen || data[0] != kind {
						t.Fatalf("wrong UDP frame kind: %d %v", typ, err)
					}
					raw := [16]byte{}
					copy(raw[:], data[1:17])
					conn = hexEncode(raw[:])
					ws.WriteMessage(websocket.BinaryMessage, binFrame(kind, conn, []byte("echo")))
				} else {
					m := readMsg(t, ws)
					if m.Type != jsonType {
						t.Fatalf("crossed UDP channels: %+v", m)
					}
					conn = m.Conn
					writeMsg(t, ws, Msg{Type: jsonType, Conn: conn, Data: base64.StdEncoding.EncodeToString([]byte("echo"))})
				}
				player.SetReadDeadline(time.Now().Add(3 * time.Second))
				if voice {
					voiceConn = conn
				}
				buf := make([]byte, 32)
				n, err := player.Read(buf)
				if err != nil || string(buf[:n]) != "echo" {
					t.Fatalf("UDP response failed: %v", err)
				}
			}
			if err := ranks.set(id, "free"); err != nil {
				t.Fatal(err)
			}
			r.mu.Lock()
			client := r.clients[id]
			r.mu.Unlock()
			if client.deliverVoiceUDP(voiceConn, []byte("denied")) {
				t.Fatal("revoked rank could send voice")
			}
			// Reconnect with the same identity: game and voice allocations are retained.
			if err := ranks.set(id, "supporter_plus"); err != nil {
				t.Fatal(err)
			}
			next := dialWS(t, srv)
			defer next.Close()
			writeMsg(t, next, Msg{Type: "register", Token: token, Voice: true})
			if back := readMsg(t, next); back.VoicePort != voicePort || back.Port != got.Port {
				t.Fatalf("ports changed on reconnect: %+v", back)
			}
		})
	}
}
