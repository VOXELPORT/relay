package main

import (
	"bytes"
	"net"
	"path/filepath"
	"testing"
)

func TestVoiceAutoRequiresSupporterPlus(t *testing.T) {
	// Both "voice": true and "voice_auto": true require Supporter Plus (relay.go's gate:
	// `(reg.Voice || reg.VoiceAuto) && r.hasVoice(clientID)`) — neither is an unconditional ask.
	// bedrockRegister's helper cannot send "voice_auto" (it only ever sets "voice"), so this
	// test writes the registration frame directly; the "voice": true free-tier-denied case is
	// covered by TestVoiceRequiresSupporterPlusEvenWhenExplicitlyAsked below, via that helper.
	cfg := bedrockConfig(t, filepath.Join(t.TempDir(), "ports.json"))
	srv, r := newTestServerWithConfig(cfg)
	defer srv.Close()
	ws := dialWS(t, srv)
	if err := ws.WriteJSON(map[string]any{"type": "register", "token": "vp_voice_auto_free_tier_1234567890", "voice_auto": true}); err != nil {
		t.Fatal(err)
	}
	port := readBedrockMsg(t, ws)
	defer func() { ws.Close(); waitBedrockCleanup(t, r) }()
	if port.VoicePort != 0 {
		t.Fatalf("free tier got a voice port via voice_auto: %+v", port)
	}
}

func TestVoiceRequiresSupporterPlusEvenWhenExplicitlyAsked(t *testing.T) {
	// A free-tier host sending "voice": true must be denied exactly like "voice_auto": true —
	// an explicit ask is not a way around the rank check (otherwise anyone could permanently
	// reserve a durable voice port for free just by setting this flag).
	cfg := bedrockConfig(t, filepath.Join(t.TempDir(), "ports.json"))
	srv, r := newTestServerWithConfig(cfg)
	defer srv.Close()
	ws, port := bedrockRegister(t, srv, "vp_voice_explicit_free_tier_1234567890", false, false, false, true)
	defer func() { ws.Close(); waitBedrockCleanup(t, r) }()
	if port.VoicePort != 0 {
		t.Fatalf("free tier got a voice port via an explicit \"voice\": true ask: %+v", port)
	}
}

func TestVoiceAutoGrantedToSupporterPlusWithoutAsking(t *testing.T) {
	dir := t.TempDir()
	cfg := bedrockConfig(t, filepath.Join(dir, "ports.json"))
	var err error
	cfg.Ranks, err = loadRankStore(filepath.Join(dir, "ranks.json"))
	if err != nil {
		t.Fatal(err)
	}
	token := "vp_voice_auto_supporter_plus_1234567890"
	if err := cfg.Ranks.set(clientIDFor(token), "supporter_plus"); err != nil {
		t.Fatal(err)
	}
	srv, r := newTestServerWithConfig(cfg)
	defer srv.Close()
	ws := dialWS(t, srv)
	if err := ws.WriteJSON(map[string]any{"type": "register", "token": token, "voice_auto": true}); err != nil {
		t.Fatal(err)
	}
	port := readBedrockMsg(t, ws)
	defer func() { ws.Close(); waitBedrockCleanup(t, r) }()
	if port.VoicePort == 0 {
		t.Fatalf("supporter plus did not get a voice port via voice_auto: %+v", port)
	}
}

func TestVoiceGrantedToSupporterPlus(t *testing.T) {
	dir := t.TempDir()
	cfg := bedrockConfig(t, filepath.Join(dir, "ports.json"))
	var err error
	cfg.Ranks, err = loadRankStore(filepath.Join(dir, "ranks.json"))
	if err != nil {
		t.Fatal(err)
	}
	token := "vp_voice_supporter_plus_1234567890"
	if err := cfg.Ranks.set(clientIDFor(token), "supporter_plus"); err != nil {
		t.Fatal(err)
	}
	srv, r := newTestServerWithConfig(cfg)
	defer srv.Close()
	ws, port := bedrockRegister(t, srv, token, false, false, false, true)
	defer func() { ws.Close(); waitBedrockCleanup(t, r) }()
	if port.VoicePort == 0 {
		t.Fatalf("supporter plus did not get a voice port: %+v", port)
	}
}

func TestVoiceOversizedInboundDatagramsDropWithoutKillingListener(t *testing.T) {
	dir := t.TempDir()
	cfg := bedrockConfig(t, filepath.Join(dir, "ports.json"))
	var err error
	cfg.Ranks, err = loadRankStore(filepath.Join(dir, "ranks.json"))
	if err != nil {
		t.Fatal(err)
	}
	token := "vp_voice_datagrams_1234567890"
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
	for _, n := range []int{maxUDPDatagram + 1, 8192} {
		if _, err := u.Write(bytes.Repeat([]byte{0x7f}, n)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := u.Write(svcPacket("still alive")); err != nil {
		t.Fatal(err)
	}
	_, got := bedrockPayload(t, ws, true, frameVoiceUDP, "voice_udp")
	if string(got) != string(svcPacket("still alive")) {
		t.Fatalf("oversize voice datagram was forwarded as %d truncated bytes", len(got))
	}
}

func TestVoiceChannelPortReleasedOnTeardown(t *testing.T) {
	dir := t.TempDir()
	cfg := bedrockConfig(t, filepath.Join(dir, "ports.json"))
	var err error
	cfg.Ranks, err = loadRankStore(filepath.Join(dir, "ranks.json"))
	if err != nil {
		t.Fatal(err)
	}
	token := "vp_voice_teardown_1234567890"
	if err := cfg.Ranks.set(clientIDFor(token), "supporter_plus"); err != nil {
		t.Fatal(err)
	}
	srv, r := newTestServerWithConfig(cfg)
	defer srv.Close()
	ws, port := bedrockRegister(t, srv, token, false, false, false, true)
	if port.VoicePort == 0 {
		t.Fatalf("no voice port: %+v", port)
	}
	ws.Close()
	waitBedrockCleanup(t, r)
	u, err := net.ListenUDP("udp", &net.UDPAddr{Port: port.VoicePort})
	if err != nil {
		t.Fatalf("voice UDP port not released: %v", err)
	}
	u.Close()
}
