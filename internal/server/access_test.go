package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/KisaesDevLab/Vibe-Backup/internal/config"
	"github.com/KisaesDevLab/Vibe-Backup/internal/engine"
	"github.com/KisaesDevLab/Vibe-Backup/internal/state"
)

var testKey = strings.Repeat("k", 40)

func testServer(t *testing.T, key string) *Server {
	t.Helper()
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{StateDir: t.TempDir(), Location: time.UTC, BackupAt: "01:30", DrillDay: 1}
	return &Server{Engine: &engine.Engine{Cfg: cfg, Store: store}, Version: "1.2.3", ConsoleKey: key}
}

func call(h http.Handler, method, path, header, value string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader("{}"))
	r.Header.Set("Content-Type", "application/json")
	if header != "" {
		r.Header.Set(header, value)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, r)
	return rr
}

// Every address, so that one added later without the key fails here.
var guarded = [][2]string{
	{"GET", "/"}, {"GET", "/api/status"}, {"GET", "/api/kit.pdf"}, {"GET", "/api/snapshots"},
	{"GET", "/api/restore/file"}, {"GET", "/api/evidence"}, {"POST", "/api/restore/module"},
	{"POST", "/api/setup"}, {"POST", "/api/kit/confirm"}, {"POST", "/api/notify/email"},
	{"POST", "/api/notify/test"}, {"POST", "/api/backup/run"}, {"POST", "/api/drill/run"},
	{"POST", "/api/b2/test"}, {"POST", "/api/b2/change"}, {"POST", "/api/targets/local"},
	{"POST", "/api/targets/b2"}, {"POST", "/api/schedule"}, {"POST", "/api/start-over"},
	// A second way to write an address must not be a way around it.
	{"GET", "//api/status"}, {"GET", "/api/health/../status"}, {"POST", "/api/health"},
}

func TestOnlyTheConsoleGetsIn(t *testing.T) {
	h := testServer(t, testKey).Handler()
	for _, g := range guarded {
		for _, key := range []string{"", testKey + "x", testKey[1:], "Bearer " + testKey} {
			if rr := call(h, g[0], g[1], ConsoleKeyHeader, key); rr.Code != 401 {
				t.Errorf("%s %s with key %q: %d, want 401", g[0], g[1], key, rr.Code)
			}
		}
	}
	for _, p := range []string{"/", "/api/status", "/api/evidence"} {
		if rr := call(h, "GET", p, ConsoleKeyHeader, testKey); rr.Code != 200 {
			t.Errorf("GET %s with the key: %d", p, rr.Code)
		}
	}
	// The appliance's health probe has no key.
	if rr := call(h, "GET", "/api/health", "", ""); rr.Code != 200 {
		t.Errorf("health: %d", rr.Code)
	}
	if rr := call(h, "GET", "/api/ping", "", ""); rr.Code != 204 {
		t.Errorf("ping: %d", rr.Code)
	}
}

func TestNoKeyChangesNothingAndAShortOneOpensNothing(t *testing.T) {
	if rr := call(testServer(t, "").Handler(), "GET", "/api/status", "", ""); rr.Code != 200 {
		t.Errorf("no key set: %d, want 200", rr.Code)
	}
	if rr := call(testServer(t, "short").Handler(), "GET", "/api/status", ConsoleKeyHeader, "short"); rr.Code != 401 {
		t.Errorf("a short key: %d, want 401", rr.Code)
	}
}

func summary(t *testing.T, s *Server) (map[string]any, string) {
	t.Helper()
	rr := call(s.SummaryHandler(testKey), "GET", "/api/qms-summary", "Authorization", "Bearer "+testKey)
	if rr.Code != 200 {
		t.Fatalf("summary: %d", rr.Code)
	}
	var out map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out, rr.Body.String()
}

func TestSummaryHasItsOwnKeyAndNothingElse(t *testing.T) {
	s := testServer(t, testKey)
	h := s.SummaryHandler(testKey)
	for _, v := range []string{"", testKey, "Bearer ", "Bearer x" + testKey} {
		if rr := call(h, "GET", "/api/qms-summary", "Authorization", v); rr.Code != 401 || strings.Contains(rr.Body.String(), "facts") {
			t.Errorf("with %q: %d", v, rr.Code)
		}
	}
	for _, g := range guarded {
		if rr := call(h, g[0], g[1], "Authorization", "Bearer "+testKey); rr.Code == 200 {
			t.Errorf("the summary's port also serves %s %s", g[0], g[1])
		}
	}
	// And the console's port does not serve the summary.
	if rr := call(s.Handler(), "GET", "/api/qms-summary", ConsoleKeyHeader, testKey); rr.Code != 404 {
		t.Errorf("summary on the console's port: %d", rr.Code)
	}
}

func TestSummaryFacts(t *testing.T) {
	s := testServer(t, "")
	out, _ := summary(t, s)
	want := map[string]any{
		"lastBackupOk": nil, "lastRestoreTest": nil, "keyHolders": 0.0,
		"copies":        map[string]any{"local": false, "offsite": false},
		"offsiteLocked": map[string]any{"on": false, "days": nil},
	}
	same(t, out["facts"], want)

	at := time.Date(2027, 3, 3, 1, 30, 0, 0, time.FixedZone("CST", -6*3600))
	s.Engine.Store.Mutate(func(st *state.State, _ *state.Secrets) error {
		st.FirmName, st.NotifyEmail = "Secret Firm", "someone@example.test"
		st.Custodians = []state.Custodian{{Name: "Secret Person"}, {Name: "Secret Person Two"}}
		st.LastBackups = []state.RunRecord{
			{At: at.AddDate(0, 0, -1), OK: true, Destinations: []string{"local"}},
			{At: at, OK: true, Destinations: []string{"local", "b2"}},
			{At: at.AddDate(0, 0, 1), Error: "Secret disk"},
		}
		st.LastDrills = []state.DrillRecord{{At: at, OK: true}, {At: at, Error: "Secret module"}}
		return nil
	})
	out, body := summary(t, s)
	if strings.Contains(body, "Secret") || strings.Contains(body, "example.test") {
		t.Fatalf("the summary names something: %s", body)
	}
	same(t, out["facts"], map[string]any{
		"lastBackupOk":    "2027-03-03T07:30:00Z",
		"lastRestoreTest": map[string]any{"at": "2027-03-03T07:30:00Z", "passed": false},
		"copies":          map[string]any{"local": true, "offsite": true},
		"offsiteLocked":   map[string]any{"on": true, "days": 90.0}, "keyHolders": 2.0,
	})
	if out["app"] != "backup" || out["contract"] != 1.0 || out["version"] != "1.2.3" {
		t.Errorf("wrapper: %v", out)
	}
}

func same(t *testing.T, got, want any) {
	t.Helper()
	a, _ := json.Marshal(got)
	b, _ := json.Marshal(want)
	if string(a) != string(b) {
		t.Errorf("got  %s\nwant %s", a, b)
	}
}
