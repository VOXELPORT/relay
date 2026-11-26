package main

import (
	"crypto/sha256"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func portIdentity(label string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(label))) }

func permanentTestRelay(t *testing.T, path string) *relay {
	t.Helper()
	cfg := testConfig()
	store, err := loadPortStore(path, cfg.MinPort, cfg.MaxPort, cfg.ReservedPorts)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Ports = store
	return newRelay(cfg)
}

func TestPermanentPortSurvivesDisconnectAndRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ports.json")
	r := permanentTestRelay(t, path)
	a, b := portIdentity("owner"), portIdentity("new-host")
	ln, port, err := r.reservePort(a)
	if err != nil {
		t.Fatal(err)
	}
	ln.Close()
	r.releasePort(port)
	// Another host must not take the disconnected owner's port.
	other, otherPort, err := r.reservePort(b)
	if err != nil {
		t.Fatal(err)
	}
	if otherPort == port {
		t.Fatal("offline owner's port was reassigned")
	}
	other.Close()
	r.releasePort(otherPort)
	// A fresh relay has no in-memory sticky state, only the persisted file.
	r = permanentTestRelay(t, path)
	r.sweepStalePorts()
	back, got, err := r.reservePort(a)
	if err != nil {
		t.Fatal(err)
	}
	defer back.Close()
	if got != port {
		t.Fatalf("after restart got %d, want %d", got, port)
	}
}

func TestPermanentPortUnavailableDoesNotChange(t *testing.T) {
	r := permanentTestRelay(t, filepath.Join(t.TempDir(), "ports.json"))
	id := portIdentity("owner")
	ln, port, err := r.reservePort(id)
	if err != nil {
		t.Fatal(err)
	}
	ln.Close()
	r.releasePort(port)
	blocker, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Close()
	if replacement, _, err := r.reservePort(id); err == nil {
		replacement.Close()
		t.Fatal("silently changed an unavailable owned port")
	}
	if r.ports.byID[id] != port {
		t.Fatal("ownership changed")
	}
}

func TestPermanentPortSaveFailureDoesNotAssign(t *testing.T) {
	dir := t.TempDir()
	r := permanentTestRelay(t, filepath.Join(dir, "blocked", "ports.json"))
	if err := os.WriteFile(filepath.Join(dir, "blocked"), []byte("file"), 0600); err != nil {
		t.Fatal(err)
	}
	if ln, _, err := r.reservePort(portIdentity("owner")); err == nil {
		ln.Close()
		t.Fatal("assigned a port without saving ownership")
	}
	if len(r.usedPort) != 0 || len(r.ports.byID) != 0 || len(r.ports.byPort) != 0 {
		t.Fatal("failed save leaked ownership or a listener reservation")
	}
}

func TestPermanentPortStoreRejectsInvalidState(t *testing.T) {
	id, other := portIdentity("a"), portIdentity("b")
	for name, raw := range map[string]string{
		"corrupt":       "{",
		"null":          "null",
		"identity":      `{"raw-token":26000}`,
		"duplicate":     fmt.Sprintf(`{"%s":26000,"%s":26000}`, id, other),
		"outside-range": fmt.Sprintf(`{"%s":27000}`, id),
		"reserved":      fmt.Sprintf(`{"%s":26001}`, id),
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "ports.json")
			if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := loadPortStore(path, 26000, 26050, []int{26001}); err == nil {
				t.Fatal("accepted invalid ownership state")
			}
		})
	}
}

func TestPermanentPortPoolDoesNotRecycleOfflineOwners(t *testing.T) {
	r := permanentTestRelay(t, filepath.Join(t.TempDir(), "ports.json"))
	ln, port, err := r.reservePort(portIdentity("owner"))
	if err != nil {
		t.Fatal(err)
	}
	ln.Close()
	r.releasePort(port)
	r.minPort, r.maxPort = port, port
	if ln, _, err := r.reservePort(portIdentity("stranger")); err == nil {
		ln.Close()
		t.Fatal("recycled permanent ownership when pool filled")
	}
}

func TestPermanentPortWebSocketReconnectAfterOtherHost(t *testing.T) {
	store, err := loadPortStore(filepath.Join(t.TempDir(), "ports.json"), 26000, 26050, nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg := testConfig()
	cfg.Ports = store
	srv, r := newTestServerWithConfig(cfg)
	defer srv.Close()
	first := dialWS(t, srv)
	writeMsg(t, first, Msg{Type: "register", Token: "vp_permanent_owner_123456789012"})
	assigned := readMsg(t, first)
	if assigned.Type != "port" {
		t.Fatalf("registration: %+v", assigned)
	}
	first.Close()
	// Wait until the server has completed disconnect cleanup.
	deadline := time.Now().Add(3 * time.Second)
	for {
		r.mu.Lock()
		busy := r.usedPort[assigned.Port]
		r.mu.Unlock()
		if !busy {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("disconnect did not release listener")
		}
		time.Sleep(time.Millisecond)
	}
	other := dialWS(t, srv)
	defer other.Close()
	writeMsg(t, other, Msg{Type: "register", Token: "vp_permanent_stranger_123456789012"})
	if got := readMsg(t, other); got.Type != "port" || got.Port == assigned.Port {
		t.Fatalf("offline owner lost port: %+v", got)
	}
	back := dialWS(t, srv)
	defer back.Close()
	writeMsg(t, back, Msg{Type: "register", Token: "vp_permanent_owner_123456789012"})
	if got := readMsg(t, back); got.Type != "port" || got.Port != assigned.Port {
		t.Fatalf("reconnect changed port: %+v", got)
	}
}
