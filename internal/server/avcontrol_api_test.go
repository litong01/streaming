package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"streaming/internal/avcontrol"
)

func send(t *testing.T, s *Server, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	s.routes().ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
	return rec
}

// Without a controller every AV endpoint says so, and none of them crash.
func TestAVEndpointsWithoutAController(t *testing.T) {
	s := newTestServer(t)
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/api/avcontrol/config"},
		{http.MethodPost, "/api/avcontrol/config"},
		{http.MethodPost, "/api/avcontrol/config/discover"},
		{http.MethodPost, "/api/avcontrol/config/test"},
		{http.MethodPost, "/api/avcontrol/on"},
		{http.MethodPost, "/api/avcontrol/off"},
		{http.MethodPost, "/api/avcontrol/delay"},
	} {
		rec := send(t, s, tc.method, tc.path, `{}`)
		if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "not configured") {
			t.Errorf("%s %s: %d %s", tc.method, tc.path, rec.Code, rec.Body)
		}
	}
}

// The wrong HTTP method is refused everywhere, so a stray GET can never press
// a button or save a configuration.
func TestAVEndpointsRefuseTheWrongMethod(t *testing.T) {
	s := newTestServer(t)
	s.AttachAV(avcontrol.New(filepath.Join(t.TempDir(), "avcontrol.yaml"), avcontrol.Options{Seed: []byte(avConfigSeed)}))
	for _, tc := range []struct{ method, path string }{
		{http.MethodDelete, "/api/avcontrol/config"},
		{http.MethodGet, "/api/avcontrol/config/discover"},
		{http.MethodGet, "/api/avcontrol/config/test"},
		{http.MethodGet, "/api/avcontrol/on"},
		{http.MethodGet, "/api/avcontrol/off"},
		{http.MethodGet, "/api/avcontrol/delay"},
		{http.MethodPost, "/api/avcontrol/status"},
		{http.MethodPost, "/avcontrol"},
	} {
		if rec := send(t, s, tc.method, tc.path, ``); rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s %s: %d", tc.method, tc.path, rec.Code)
		}
	}
}

func TestAVConfigurationEndpointsRejectBrokenJSON(t *testing.T) {
	s := newTestServer(t)
	path := filepath.Join(t.TempDir(), "avcontrol.yaml")
	s.AttachAV(avcontrol.New(path, avcontrol.Options{Seed: []byte(avConfigSeed)}))
	before, _ := os.ReadFile(path)
	for _, p := range []string{"/api/avcontrol/config", "/api/avcontrol/config/discover", "/api/avcontrol/config/test"} {
		rec := send(t, s, http.MethodPost, p, `{not json`)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "error") {
			t.Errorf("%s: %d %s", p, rec.Code, rec.Body)
		}
	}
	if after, _ := os.ReadFile(path); string(after) != string(before) {
		t.Fatal("a rejected request changed the saved file")
	}
}

// A configuration that cannot be saved to disk is a server error, not a
// success, and it says so.
func TestAVSaveFailureIsReported(t *testing.T) {
	s := newTestServer(t)
	dir := t.TempDir()
	blocker := filepath.Join(dir, "file")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The saved file would have to live inside a regular file.
	s.AttachAV(avcontrol.New(filepath.Join(blocker, "avcontrol.yaml"), avcontrol.Options{Seed: []byte(avConfigSeed)}))
	body := `{"items":[{"id":"a","label":"Alpha","deviceId":"dev-a","localKey":"kept-key","protocol":"3.4","delaySec":2}]}`
	rec := send(t, s, http.MethodPost, "/api/avcontrol/config", body)
	if rec.Code == http.StatusOK {
		t.Fatalf("save into an unwritable place reported success: %s", rec.Body)
	}
	if !strings.Contains(rec.Body.String(), "error") {
		t.Fatalf("no reason shown: %d %s", rec.Code, rec.Body)
	}
}

// A button the controller refuses maps to a status the page can tell apart:
// nothing to delay is a conflict, a controller with no file is unavailable.
func TestAVButtonErrorsMapToStatuses(t *testing.T) {
	s := newTestServer(t)
	path := filepath.Join(t.TempDir(), "avcontrol.yaml")
	noShutdown := strings.Replace(avConfigSeed, `ensure_off_daily: "17:00"`, `ensure_off_daily: ""`, 1)
	s.AttachAV(avcontrol.New(path, avcontrol.Options{Seed: []byte(noShutdown)}))
	if rec := send(t, s, http.MethodPost, "/api/avcontrol/delay", ``); rec.Code != http.StatusConflict {
		t.Fatalf("delay with no shutdown pending: %d %s", rec.Code, rec.Body)
	}

	empty := newTestServer(t)
	empty.AttachAV(avcontrol.New(filepath.Join(t.TempDir(), "missing.yaml"), avcontrol.Options{}))
	for _, p := range []string{"/api/avcontrol/on", "/api/avcontrol/off", "/api/avcontrol/delay"} {
		if rec := send(t, empty, http.MethodPost, p, ``); rec.Code != http.StatusServiceUnavailable {
			t.Errorf("%s with no file: %d %s", p, rec.Code, rec.Body)
		}
	}
}
