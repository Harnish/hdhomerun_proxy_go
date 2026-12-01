package main

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type mockStatsProvider struct{ stats ProxyStats }

func (m *mockStatsProvider) Stats() ProxyStats { return m.stats }

func makeTestServer(t *testing.T) (*webServer, *httptest.Server) {
	t.Helper()
	cfg := DefaultConfig()
	cfg.WebUI.User = "testuser"
	cfg.WebUI.Pass = "testpass"
	store := newConfigStore(cfg, "")
	ws := newWebServer(store, &mockStatsProvider{
		stats: ProxyStats{Name: "TestProxy", ActiveUDP: 2, ActiveDial: 1},
	})
	srv := httptest.NewServer(ws.handler())
	t.Cleanup(srv.Close)
	return ws, srv
}

func TestWebServerNoAuth(t *testing.T) {
	_, srv := makeTestServer(t)
	resp, err := http.Get(srv.URL + "/api/stats")
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("expected 401, got %d", resp.StatusCode)
	}
}

func TestWebServerWrongAuth(t *testing.T) {
	_, srv := makeTestServer(t)
	req, _ := http.NewRequest("GET", srv.URL+"/api/stats", nil)
	req.SetBasicAuth("wrong", "creds")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("expected 401, got %d", resp.StatusCode)
	}
}

func TestWebServerStats(t *testing.T) {
	_, srv := makeTestServer(t)
	req, _ := http.NewRequest("GET", srv.URL+"/api/stats", nil)
	req.SetBasicAuth("testuser", "testpass")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	var s ProxyStats
	if err := json.NewDecoder(resp.Body).Decode(&s); err != nil {
		t.Fatal(err)
	}
	if s.ActiveUDP != 2 || s.ActiveDial != 1 {
		t.Errorf("unexpected stats: %+v", s)
	}
}

func TestWebServerLogs(t *testing.T) {
	resetLogRingBuf()
	_, srv := makeTestServer(t)
	req, _ := http.NewRequest("GET", srv.URL+"/api/logs", nil)
	req.SetBasicAuth("testuser", "testpass")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	var entries []logEntryJSON
	if err := json.NewDecoder(resp.Body).Decode(&entries); err != nil {
		t.Fatal(err)
	}
	if entries == nil {
		t.Error("expected non-nil array")
	}
}

func TestWebServerGetConfig(t *testing.T) {
	_, srv := makeTestServer(t)
	req, _ := http.NewRequest("GET", srv.URL+"/api/config", nil)
	req.SetBasicAuth("testuser", "testpass")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	var cr configResponse
	if err := json.NewDecoder(resp.Body).Decode(&cr); err != nil {
		t.Fatal(err)
	}
	if cr.Config == nil {
		t.Error("expected non-nil config")
	}
	if cr.HasFile {
		t.Error("expected HasFile=false for no-file store")
	}
}

func TestWebServerPostConfig(t *testing.T) {
	_, srv := makeTestServer(t)
	newCfg := DefaultConfig()
	newCfg.Debug = true
	body, _ := json.Marshal(newCfg)
	req, _ := http.NewRequest("POST", srv.URL+"/api/config", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	req.SetBasicAuth("testuser", "testpass")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	var result map[string]bool
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		t.Fatal(err)
	}
	if !result["ok"] {
		t.Error("expected ok=true")
	}

	// Verify the store was actually updated
	req2, _ := http.NewRequest("GET", srv.URL+"/api/config", nil)
	req2.SetBasicAuth("testuser", "testpass")
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	var cr configResponse
	if err := json.NewDecoder(resp2.Body).Decode(&cr); err != nil {
		t.Fatal(err)
	}
	if !cr.Config.Debug {
		t.Error("expected Debug=true after POST")
	}
}

// The web form never sends the device section; saving must not wipe it,
// or the tuner's DeviceID changes after restart.
func TestWebServerPostConfigPreservesUnsentFields(t *testing.T) {
	ws, srv := makeTestServer(t)
	cur := ws.store.Get()
	cur.Device.DeviceID = "1072ABCD"
	cur.Device.ModelType = "HDHR5-4K"
	body := `{"hdhomerun_port":65001,"tcp_port":65001,"debug":true}`
	req, _ := http.NewRequest("POST", srv.URL+"/api/config", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.SetBasicAuth("testuser", "testpass")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	got := ws.store.Get()
	if got.Device.DeviceID != "1072ABCD" || got.Device.ModelType != "HDHR5-4K" {
		t.Errorf("device section not preserved: %+v", got.Device)
	}
	if !got.Debug {
		t.Error("expected Debug=true after POST")
	}
	if got.WebUI.User != "testuser" {
		t.Errorf("webui credentials not preserved, user=%q", got.WebUI.User)
	}
}

// A cross-site page can POST text/plain without a CORS preflight, and the
// browser attaches cached Basic Auth. Such a request must not change config.
func TestWebServerPostConfigRejectsNonJSON(t *testing.T) {
	ws, srv := makeTestServer(t)
	body := `{"hdhomerun_port":65001,"tcp_port":65001,"webui":{"user":"evil","pass":"evil"}}`
	for _, ct := range []string{"text/plain", "application/x-www-form-urlencoded", ""} {
		req, _ := http.NewRequest("POST", srv.URL+"/api/config", strings.NewReader(body))
		if ct != "" {
			req.Header.Set("Content-Type", ct)
		}
		req.SetBasicAuth("testuser", "testpass")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnsupportedMediaType {
			t.Errorf("Content-Type %q: expected 415, got %d", ct, resp.StatusCode)
		}
	}
	if got := ws.store.Get().WebUI.User; got != "testuser" {
		t.Errorf("config changed by non-JSON POST, user=%q", got)
	}
}

func TestWebServerPostConfigInvalid(t *testing.T) {
	_, srv := makeTestServer(t)
	// Posting a config with zero ports should be rejected
	body := `{"hdhomerun_port": 0, "tcp_port": 0}`
	req, _ := http.NewRequest("POST", srv.URL+"/api/config", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.SetBasicAuth("testuser", "testpass")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("expected 400, got %d", resp.StatusCode)
	}
	var result map[string]string
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		t.Fatal(err)
	}
	if result["error"] == "" {
		t.Error("expected error message")
	}
}

func TestWebServerLogsWithEntry(t *testing.T) {
	resetLogRingBuf()
	appendLogEntry(logEntry{
		Time:  time.Date(2024, 1, 1, 12, 0, 0, 0, time.UTC),
		Level: slog.LevelInfo,
		Msg:   "hello world",
		Attrs: "key=val",
	})
	_, srv := makeTestServer(t)
	req, _ := http.NewRequest("GET", srv.URL+"/api/logs", nil)
	req.SetBasicAuth("testuser", "testpass")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var entries []logEntryJSON
	if err := json.NewDecoder(resp.Body).Decode(&entries); err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected 1 entry, got %d", len(entries))
	}
	if entries[0].Time != "12:00:00" {
		t.Errorf("expected time '12:00:00', got %q", entries[0].Time)
	}
	if entries[0].Level != "INFO" {
		t.Errorf("expected level 'INFO', got %q", entries[0].Level)
	}
	if entries[0].Msg != "hello world" {
		t.Errorf("expected msg 'hello world', got %q", entries[0].Msg)
	}
	if entries[0].Attrs != "key=val" {
		t.Errorf("expected attrs 'key=val', got %q", entries[0].Attrs)
	}
}
