package main

import (
	"net/http/httptest"
	"testing"
)

func TestClientIPCloudflareProxy(t *testing.T) {
	r := &relay{}
	for _, tc := range []struct {
		name, peer, want string
	}{
		{"loopback Caddy", "127.0.0.1:54321", "203.0.113.7"},
		{"untrusted peer spoofing visitor", "198.51.100.8:54321", "198.51.100.8"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("GET", "/", nil)
			req.RemoteAddr = tc.peer
			req.Header.Set("X-Forwarded-For", "203.0.113.7")
			if got := r.clientIP(req); got != tc.want {
				t.Errorf("clientIP = %q, want %q", got, tc.want)
			}
		})
	}
}
