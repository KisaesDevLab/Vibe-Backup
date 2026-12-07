package server

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/KisaesDevLab/Vibe-Backup/internal/config"
	"github.com/KisaesDevLab/Vibe-Backup/internal/engine"
	"github.com/KisaesDevLab/Vibe-Backup/internal/state"
)

// GET /api/status must never carry a secret — the server has no auth by
// design (the appliance console's authenticated proxy is the only way in),
// so anything in it is one proxy misconfiguration from public.
func TestStatusCarriesNoSecrets(t *testing.T) {
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	secrets := []string{"PASSPHRASE-gen1-abcdef", "PASSPHRASE-gen2-abcdef", "APPKEY-SECRET-1", "APPKEY-SECRET-2", "RESTORE-SECRET-1", "RESTORE-SECRET-2"}
	now := time.Now().UTC()
	store.Mutate(func(st *state.State, sec *state.Secrets) error {
		st.Gate = state.GateKitIssued
		st.FirmName = "Firm"
		st.Generations = []state.Generation{
			{Number: 1, CreatedAt: now, KitConfirmedAt: now, B2Bucket: "bkt", B2Prefix: "gen1", B2KeyID: "KID1", B2AccountID: "acct"},
			{Number: 2, CreatedAt: now, B2Bucket: "bkt2", B2Prefix: "gen2", B2KeyID: "KID2", B2AccountID: "acct"},
		}
		sec.Passphrases["1"], sec.Passphrases["2"] = secrets[0], secrets[1]
		sec.SetGen(1, state.GenSecrets{B2AppKey: secrets[2], RestoreKeyID: "RID1", RestoreKey: secrets[4]})
		sec.SetGen(2, state.GenSecrets{B2AppKey: secrets[3], RestoreKeyID: "RID2", RestoreKey: secrets[5]})
		st.RecordB2Change(state.B2Change{At: now, Mode: "key-only", OldKeyID: "KID0", NewKeyID: "KID1"})
		return nil
	})
	s := &Server{Engine: &engine.Engine{Cfg: config.Config{StateDir: t.TempDir(), Location: time.UTC, BackupAt: "01:30", DrillDay: 1}, Store: store}}

	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", "/api/status", nil))
	if rr.Code != 200 {
		t.Fatalf("status %d", rr.Code)
	}
	body := rr.Body.String()
	for _, sec := range secrets {
		if strings.Contains(body, sec) {
			t.Fatalf("status leaks a secret (%s): %s", sec, body)
		}
	}
	var out struct {
		B2 struct {
			Bucket  string `json:"bucket"`
			KeyID   string `json:"keyId"`
			Pending struct {
				Generation int `json:"generation"`
			} `json:"pending"`
		} `json:"b2"`
		Generations []map[string]any `json:"generations"`
		Schedule    struct {
			Effective struct {
				B2RetentionDays int `json:"b2RetentionDays"`
			} `json:"effective"`
		} `json:"schedule"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.B2.Bucket != "bkt" || out.B2.KeyID != "KID1" || out.B2.Pending.Generation != 2 || len(out.Generations) != 2 || out.Schedule.Effective.B2RetentionDays != 90 {
		t.Fatalf("status shape: %s", body)
	}
}

// Typed confirmations are enforced server-side, not just in the UI.
func TestTypedConfirmationsEnforcedServerSide(t *testing.T) {
	store, _ := state.Open(t.TempDir())
	now := time.Now().UTC()
	store.Mutate(func(st *state.State, sec *state.Secrets) error {
		st.Gate = state.GateActive
		st.Generations = []state.Generation{{Number: 1, CreatedAt: now, KitConfirmedAt: now, B2Bucket: "bkt", B2Prefix: "gen1", B2KeyID: "K"}}
		sec.Passphrases["1"] = "p"
		return nil
	})
	s := &Server{Engine: &engine.Engine{Cfg: config.Config{StateDir: t.TempDir(), Location: time.UTC, LocalRepoDir: t.TempDir()}, Store: store}}
	for path, body := range map[string]string{
		"/api/targets/b2": `{"enabled":false,"confirm":"ok"}`,
		"/api/start-over": `{"confirm":"yes","firmName":"F","mode":"keep"}`,
		"/api/b2/change":  `{"mode":"bogus"}`,
		"/api/schedule":   `{"backupAt":"99:99","drillDay":1,"keepDaily":1}`,
	} {
		rr := httptest.NewRecorder()
		req := httptest.NewRequest("POST", path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		s.Handler().ServeHTTP(rr, req)
		if rr.Code != 400 {
			t.Fatalf("%s: want 400, got %d %s", path, rr.Code, rr.Body.String())
		}
	}
	if g := store.View().Generations; len(g) != 1 || g[0].B2Off {
		t.Fatalf("refused requests must change nothing: %+v", g)
	}
}

// A cross-site form POST (text/plain body shaped as JSON) must be refused
// before any handler runs.
func TestPOSTWithoutJSONContentTypeIsRefused(t *testing.T) {
	s := &Server{}
	for _, ct := range []string{"text/plain", "application/x-www-form-urlencoded", "multipart/form-data; boundary=x", ""} {
		rr := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/api/targets/b2", strings.NewReader(`{"enabled":false,"confirm":"no off-site backups"}`))
		if ct != "" {
			req.Header.Set("Content-Type", ct)
		}
		s.Handler().ServeHTTP(rr, req)
		if rr.Code != 415 {
			t.Fatalf("Content-Type %q: want 415, got %d", ct, rr.Code)
		}
	}
}
