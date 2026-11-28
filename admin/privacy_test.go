package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Test the response boundary for both regions, including IPv6 and an unexpected
// address field. Counts/actions must survive without exposing address lists or
// changing the original snapshots used for session tracking.
func TestOverviewOmitsClientAddresses(t *testing.T) {
	state := relaySnapshot("203.0.113.7", "2001:db8::7")
	original := state["tunnels"].([]any)[0].(map[string]any)
	original["source_ip"] = "198.51.100.20"
	original["host_address"] = "198.51.100.21"
	s := &sampler{relay: state, relayNA: state}
	u := &upstreams{relayNA: "http://second.test", r2: region2{ID: "eu"}}
	w := httptest.NewRecorder()
	writeJSON(w, http.StatusOK, overview(u, s, &downloads{}))
	for _, address := range []string{"203.0.113.7", "2001:db8::7", "198.51.100.20", "198.51.100.21"} {
		if strings.Contains(w.Body.String(), address) {
			t.Fatalf("dashboard response exposes address %s", address)
		}
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"relay", "relay_na"} {
		relay := body[key].(map[string]any)
		row := relay["tunnels"].([]any)[0].(map[string]any)
		if row["player_count"] != 3.0 || row["udp_sessions"] != 1.0 {
			t.Errorf("%s: TCP/Bedrock player counts changed: %v", key, row)
		}
		if row["id"] != original["id"] || row["port"] != original["port"] || row["listing"] == nil {
			t.Errorf("%s: missing server identity/action data", key)
		}
		for _, private := range []string{"source_ip", "players", "host_address"} {
			if _, exists := row[private]; exists {
				t.Errorf("%s: private field %s was forwarded", key, private)
			}
		}
	}
	if original["source_ip"] != "198.51.100.20" || len(original["players"].([]any)) != 2 {
		t.Fatal("filter mutated the sampler snapshot used by the tracker")
	}
}

func TestDashboardRelayStateOfflineAndEmpty(t *testing.T) {
	if dashboardRelayState(nil) != nil {
		t.Fatal("offline relay should stay nil")
	}
	s := relaySnapshot()
	row := dashboardRelayState(s)["tunnels"].([]any)[0].(map[string]any)
	if row["player_count"] != 1 {
		t.Fatalf("Bedrock-only count: %v", row["player_count"])
	}
	s["tunnels"] = []any{}
	if len(dashboardRelayState(s)["tunnels"].([]any)) != 0 {
		t.Fatal("empty relay should have no tunnels")
	}
}
