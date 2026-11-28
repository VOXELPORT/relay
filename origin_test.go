package main

import (
	"net/http/httptest"
	"testing"
)

// The desktop app, the Android app and the mod are not browsers: they send no Origin header. Rejecting them took every
// relay down on 2026-11-28.
func TestUpgraderAcceptsAppsWithoutOrigin(t *testing.T) {
	for _, origin := range []string{"", "http://tauri.localhost"} {
		req := httptest.NewRequest("GET", "https://eu.voxelport.in/ws", nil)
		req.RemoteAddr = "203.0.113.7:50000" // a real host, not a local proxy
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if !upgrader.CheckOrigin(req) {
			t.Errorf("CheckOrigin refused a host with Origin %q", origin)
		}
	}
}
