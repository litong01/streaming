package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"streaming/internal/avcontrol"
	"streaming/internal/config"
	"streaming/internal/smp"
)

const testAVSeedYAML = `server:
  timezone: America/New_York
  log_level: info
control:
  command_mode: absolute
switches:
  - id: amp
    label: Main Amp
    device_id: dev-123
    ip: 192.168.1.50
    local_key: super-secret-local-key
    protocol: "3.4"
startup:
  - switch: amp
    settle_sec: 5
shutdown: reverse_of_startup
schedule:
  sunday:
    on: "08:30"
    off: "13:00"
  ensure_off_daily: "22:00"
off_delay:
  step_minutes: 30
developer.tuya.com:
  project_code: proj-1
  access_id: access-id-1
  access_secret: super-secret-access-key
  endpoint: https://openapi.tuyaus.com
`

func newTestBackupServer(t *testing.T, initial config.Config, avYAML string) (*Server, *config.Store, string) {
	t.Helper()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	store, err := config.LoadWithOptions(cfgPath, config.LoadOptions{
		InitialConfig: &initial,
	})
	if err != nil {
		t.Fatalf("load config store: %v", err)
	}
	avPath := filepath.Join(dir, "avcontrol.yaml")
	if avYAML != "" {
		if err := os.WriteFile(avPath, []byte(avYAML), 0o600); err != nil {
			t.Fatalf("write avcontrol.yaml: %v", err)
		}
	}
	srv := New(store, smp.New(), Pages{})
	av := avcontrol.New(avPath, avcontrol.Options{
		StreamActive: srv.StreamActive,
		Seed:         []byte(testAVSeedYAML),
	})
	srv.AttachAV(av)
	return srv, store, avPath
}

func TestConfigExportImportRoundTrip(t *testing.T) {
	srcCfg := config.Default()
	srcCfg.SmpHost = "10.0.0.42"
	srcCfg.SmpPort = 8443
	srcCfg.SmpUsername = "admin"
	srcCfg.SmpPassword = "top-secret-password"
	srcCfg.HTTPPort = 8080
	srcCfg.AutoVolume = true

	srcSrv, _, _ := newTestBackupServer(t, srcCfg, testAVSeedYAML)

	// Export from source server.
	req := httptest.NewRequest(http.MethodGet, "/api/config/export", nil)
	rec := httptest.NewRecorder()
	srcSrv.routes().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("export status = %d, body = %s", rec.Code, rec.Body.String())
	}
	exported := rec.Body.String()
	for _, want := range []string{
		"top-secret-password",
		"super-secret-local-key",
		"super-secret-access-key",
		"10.0.0.42",
	} {
		if !strings.Contains(exported, want) {
			t.Fatalf("exported bundle missing %q:\n%s", want, exported)
		}
	}

	// Import into a brand-new server with empty/default config.
	dstSrv, dstStore, dstAVPath := newTestBackupServer(t, config.Default(), "")
	importReq := httptest.NewRequest(http.MethodPost, "/api/config/import", strings.NewReader(exported))
	importRec := httptest.NewRecorder()
	dstSrv.routes().ServeHTTP(importRec, importReq)
	if importRec.Code != http.StatusOK {
		t.Fatalf("import status = %d, body = %s", importRec.Code, importRec.Body.String())
	}

	got := dstStore.Get()
	if got.SmpHost != srcCfg.SmpHost || got.SmpPort != srcCfg.SmpPort ||
		got.SmpUsername != srcCfg.SmpUsername || got.SmpPassword != srcCfg.SmpPassword ||
		got.AutoVolume != srcCfg.AutoVolume {
		t.Fatalf("imported streaming config mismatch: got %+v, want %+v", got, srcCfg)
	}

	gotAV, err := os.ReadFile(dstAVPath)
	if err != nil {
		t.Fatalf("read imported avcontrol.yaml: %v", err)
	}
	if !strings.Contains(string(gotAV), "super-secret-local-key") || !strings.Contains(string(gotAV), "super-secret-access-key") {
		t.Fatalf("imported avcontrol.yaml missing secrets:\n%s", string(gotAV))
	}
}

func TestConfigImportJSONAndRejectsInvalidAtomically(t *testing.T) {
	initial := config.Default()
	initial.SmpHost = "10.0.0.10"
	initial.SmpUsername = "keep-me"
	initial.SmpPassword = "keep-password"

	srv, store, _ := newTestBackupServer(t, initial, testAVSeedYAML)

	// Invalid AV control YAML must fail before saving streaming config.
	badPayload, _ := json.Marshal(map[string]any{
		"version": 1,
		"streaming": map[string]any{
			"smpHost":     "10.0.0.99",
			"smpPort":     443,
			"smpUsername": "new-user",
			"smpPassword": "new-password",
			"httpPort":    8080,
		},
		"avControl": "server:\n  timezone: Not/A_Timezone\n",
	})
	badReq := httptest.NewRequest(http.MethodPost, "/api/config/import", bytes.NewReader(badPayload))
	badRec := httptest.NewRecorder()
	srv.routes().ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid AV config, got %d: %s", badRec.Code, badRec.Body.String())
	}
	if got := store.Get(); got.SmpUsername != "keep-me" {
		t.Fatalf("streaming config was modified despite invalid AV config: %+v", got)
	}

	// Valid JSON bundle should succeed.
	goodPayload, _ := json.Marshal(map[string]any{
		"version": 1,
		"streaming": map[string]any{
			"smpHost":     "10.0.0.99",
			"smpPort":     443,
			"smpUsername": "json-user",
			"smpPassword": "json-password",
			"httpPort":    8080,
		},
	})
	goodReq := httptest.NewRequest(http.MethodPost, "/api/config/import", bytes.NewReader(goodPayload))
	goodRec := httptest.NewRecorder()
	srv.routes().ServeHTTP(goodRec, goodReq)
	if goodRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for valid JSON import, got %d: %s", goodRec.Code, goodRec.Body.String())
	}
	if got := store.Get(); got.SmpUsername != "json-user" || got.SmpPassword != "json-password" {
		t.Fatalf("unexpected imported config: %+v", got)
	}
}
