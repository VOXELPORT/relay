package main

import (
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestRelayAuthPolicy(t *testing.T) {
	for _, tc := range []struct {
		secret      string
		anonymous   bool
		token, want string
	}{
		{"", false, "vp_device_123456", "unauthorized token"},
		{"", true, "vp_device_123456", ""},
		{"secret_", true, "vp_device_123456", "unauthorized token"},
		{"secret_", false, "vp_secret_123456", ""},
		{"secret_", false, "", "invalid or missing token"},
	} {
		cfg := testConfig()
		cfg.TokenSecret, cfg.AllowAnonymous = tc.secret, tc.anonymous
		srv, r := newTestServerWithConfig(cfg)
		ws, m := registerFrom(t, srv.URL, "192.0.2.10", tc.token)
		if tc.want == "" && m.Type != "port" || tc.want != "" && (m.Type != "error" || m.Message != tc.want) {
			t.Errorf("%+v got %+v", tc, m)
		}
		ws.Close()
		r.shutdown()
		srv.Close()
	}
}

func TestRelayRegistrationBudget(t *testing.T) {
	cfg := testConfig()
	cfg.RegLimitIP = 1
	srv, r := newTestServerWithConfig(cfg)
	defer srv.Close()
	defer r.shutdown()
	first := dialWS(t, srv)
	defer first.Close()
	// The first connection has not even sent its register yet.
	second := dialWS(t, srv)
	defer second.Close()
	if m := readMsg(t, second); m.Type != "error" || m.Message != "Too many connection attempts from your network in the last minute \u2014 wait a minute and try again. If you're on mobile data, try Wi-Fi." {
		t.Fatal(m)
	}
}

func TestRelayRegisterSize(t *testing.T) {
	srv, r := newTestServerWithConfig(testConfig())
	defer srv.Close()
	defer r.shutdown()
	ws := dialWS(t, srv)
	defer ws.Close()
	writeMsg(t, ws, Msg{Type: "register", Token: "vp_device_123456", Client: strings.Repeat("x", maxRegisterBytes)})
	ws.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, _, err := ws.ReadMessage(); !websocket.IsCloseError(err, websocket.CloseMessageTooBig) {
		t.Fatalf("oversize: %v", err)
	}
	ws2, m := registerFrom(t, srv.URL, "192.0.2.11", "vp_device_123456")
	defer ws2.Close()
	if m.Type != "port" {
		t.Fatal(m)
	}
	writeMsg(t, ws2, Msg{Type: "ping", Data: strings.Repeat("x", maxRegisterBytes)})
	if got := readMsg(t, ws2); got.Type != "pong" {
		t.Fatal(got)
	}
}

type failingAccept struct {
	net.Listener
	calls int
}

func (l *failingAccept) Accept() (net.Conn, error) {
	l.calls++
	if l.calls < 3 {
		return nil, &net.DNSError{IsTemporary: true}
	}
	return nil, errors.New("permanent")
}

func TestRelayChannelFailures(t *testing.T) {
	if !isMessageTooLarge(fmt.Errorf("read: %w", datagramTooLarge)) || isMessageTooLarge(errors.New("message larger")) {
		t.Fatal("incorrect datagram error classification")
	}
	for _, kind := range []string{"udp", "tcp"} {
		t.Run(kind, func(t *testing.T) {
			srv, r := newTestServerWithConfig(testConfig())
			defer srv.Close()
			defer r.shutdown()
			ws := dialWS(t, srv)
			writeMsg(t, ws, Msg{Type: "register", Token: "vp_device_123456", UDP: kind == "udp"})
			m := readMsg(t, ws)
			defer ws.Close()
			if m.Type != "port" {
				t.Fatal(m)
			}
			c := r.liveClients()[0]
			if kind == "udp" {
				if c.udp == nil {
					t.Fatal("UDP unavailable")
				}
				c.udp.conn.Close()
			} else {
				ln := &failingAccept{Listener: c.ln}
				r.acceptTCP(c, ln, false)
				if ln.calls != 3 {
					t.Fatalf("accept calls %d", ln.calls)
				}
			}
			waitUntil(t, "failed tunnel released", func() bool { return len(r.liveClients()) == 0 && r.tunnelsForIP(c.sourceIP) == 0 })
		})
	}
}
