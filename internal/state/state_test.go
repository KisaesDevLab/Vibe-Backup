package state

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A pre-2026-12-06 install: one top-level B2 key shared by every
// generation (gen 1 retired, gen 2 active, same bucket).
const legacyState = `{
  "gate": "active",
  "firmName": "Old Firm",
  "generations": [
    {"number": 1, "createdAt": "2025-01-01T00:00:00Z", "kitConfirmedAt": "2025-01-01T01:00:00Z", "retiredAt": "2026-01-02T00:00:00Z", "b2Bucket": "firm-bkt", "b2Prefix": "gen1"},
    {"number": 2, "createdAt": "2026-01-01T00:00:00Z", "kitConfirmedAt": "2026-01-02T00:00:00Z", "b2Bucket": "firm-bkt", "b2Prefix": "gen2"}
  ],
  "verificationCode": "a b c d e f",
  "b2KeyId": "K-legacy",
  "b2KeyCanDelete": true,
  "b2AccountId": "acct-legacy"
}`

const legacySecrets = `{
  "passphrases": {"1": "pass1", "2": "pass2"},
  "b2AppKey": "APPKEY-legacy",
  "restoreKeyId": "R-legacy",
  "restoreKey": "RESTOREKEY-legacy"
}`

func writeFiles(t *testing.T, dir, st, sec string) {
	t.Helper()
	if st != "" {
		if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte(st), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if sec != "" {
		if err := os.WriteFile(filepath.Join(dir, "secrets.json"), []byte(sec), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMigrateLegacySingleCredential(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, legacyState, legacySecrets)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	st, sec := s.View(), s.SecretsView()
	for _, g := range st.Generations {
		if g.B2KeyID != "K-legacy" || g.B2AccountID != "acct-legacy" || !g.B2KeyCanDelete {
			t.Fatalf("gen %d not migrated: %+v", g.Number, g)
		}
		gs := sec.Gen(g.Number)
		if gs.B2AppKey != "APPKEY-legacy" || gs.RestoreKeyID != "R-legacy" || gs.RestoreKey != "RESTOREKEY-legacy" {
			t.Fatalf("gen %d secrets not migrated: %+v", g.Number, gs)
		}
	}
	if st.LegacyB2KeyID != "" || sec.LegacyB2AppKey != "" {
		t.Fatal("legacy fields must be cleared after migration")
	}
	if st.VerificationCode != "a b c d e f" || sec.Passphrases["1"] != "pass1" {
		t.Fatal("unrelated fields must survive")
	}

	// Durable: the files on disk are already migrated (per-generation
	// credentials written), and re-opening is a no-op.
	raw, _ := os.ReadFile(filepath.Join(dir, "state.json"))
	var top struct {
		Generations []map[string]any `json:"generations"`
	}
	json.Unmarshal(raw, &top)
	if len(top.Generations) == 0 || top.Generations[0]["b2KeyId"] != "K-legacy" {
		t.Fatal("state.json must carry per-generation key ids")
	}
	if !strings.Contains(string(raw), `"verificationCode"`) {
		t.Fatal("verificationCode must stay top-level (e2e reads it)")
	}
	rawSec, _ := os.ReadFile(filepath.Join(dir, "secrets.json"))
	var secTop map[string]any
	json.Unmarshal(rawSec, &secTop)
	if _, ok := secTop["generations"]; !ok {
		t.Fatal("secrets.json must carry per-generation secrets")
	}
	if fi, _ := os.Stat(filepath.Join(dir, "secrets.json")); fi.Mode().Perm() != 0o600 {
		t.Fatalf("secrets.json mode %v, want 0600", fi.Mode().Perm())
	}
	s2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if s2.SecretsView().Gen(1).B2AppKey != "APPKEY-legacy" {
		t.Fatal("second open lost migrated secrets")
	}
}

// Mutate writes state.json then secrets.json: a crash between them leaves
// state migrated and secrets legacy (or the reverse). Each half migrates
// on its own.
func TestMigrateHalfMigratedFiles(t *testing.T) {
	migratedState := strings.Replace(strings.Replace(strings.Replace(legacyState,
		`"b2KeyId": "K-legacy",`, "", 1),
		`"b2KeyCanDelete": true,`, "", 1),
		`"b2AccountId": "acct-legacy"`, `"lastB2HealthProblem": ""`, 1)
	migratedState = strings.Replace(migratedState, `"b2Prefix": "gen1"}`, `"b2Prefix": "gen1", "b2KeyId": "K-legacy", "b2AccountId": "acct-legacy"}`, 1)
	migratedState = strings.Replace(migratedState, `"b2Prefix": "gen2"}`, `"b2Prefix": "gen2", "b2KeyId": "K-legacy", "b2AccountId": "acct-legacy"}`, 1)

	dir := t.TempDir()
	writeFiles(t, dir, migratedState, legacySecrets)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := s.SecretsView().Gen(2).B2AppKey; got != "APPKEY-legacy" {
		t.Fatalf("legacy secrets with migrated state: gen2 key %q", got)
	}
	if s.View().Generations[1].B2KeyID != "K-legacy" {
		t.Fatal("migrated state must be left alone")
	}

	// And the reverse: legacy state, already-migrated secrets.
	dir2 := t.TempDir()
	writeFiles(t, dir2, legacyState, `{"passphrases":{"1":"pass1","2":"pass2"},"generations":{"1":{"b2AppKey":"NEW1"},"2":{"b2AppKey":"NEW2"}}}`)
	s2, err := Open(dir2)
	if err != nil {
		t.Fatal(err)
	}
	if s2.View().Generations[0].B2KeyID != "K-legacy" || s2.SecretsView().Gen(2).B2AppKey != "NEW2" {
		t.Fatalf("reverse half-migration wrong: %+v %+v", s2.View().Generations, s2.SecretsView().Gens)
	}
}

// An expired generation (passphrase already dropped) gets no keys back,
// and local-only generations get none.
func TestMigrateSkipsExpiredAndLocalOnly(t *testing.T) {
	st := strings.Replace(legacyState, `"b2Bucket": "firm-bkt", "b2Prefix": "gen1"`, `"b2Bucket": "firm-bkt", "b2Prefix": "gen1"`, 1)
	st = strings.Replace(st, `{"number": 2, "createdAt": "2026-01-01T00:00:00Z", "kitConfirmedAt": "2026-01-02T00:00:00Z", "b2Bucket": "firm-bkt", "b2Prefix": "gen2"}`,
		`{"number": 2, "createdAt": "2026-01-01T00:00:00Z", "kitConfirmedAt": "2026-01-02T00:00:00Z", "b2Bucket": "firm-bkt", "b2Prefix": "gen2"},
    {"number": 3, "createdAt": "2026-06-01T00:00:00Z"}`, 1)
	dir := t.TempDir()
	writeFiles(t, dir, st, strings.Replace(legacySecrets, `"1": "pass1", `, "", 1))
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	sec := s.SecretsView()
	if _, ok := sec.Gens["1"]; ok {
		t.Fatal("expired generation must not get keys back")
	}
	if _, ok := sec.Gens["3"]; ok {
		t.Fatal("local-only generation must not get B2 keys")
	}
	if sec.Gen(2).B2AppKey == "" {
		t.Fatal("live generation must be migrated")
	}
}

// Existing-bucket setups printed the write key itself on the kit; the
// migration records that so a cloned kit prints the current write key.
func TestMigrateKitKeyIsWriteKey(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, legacyState, strings.Replace(legacySecrets, `"restoreKeyId": "R-legacy"`, `"restoreKeyId": "K-legacy"`, 1))
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !s.View().Generations[1].KitKeyIsWriteKey {
		t.Fatal("kit key == write key must be recorded")
	}
	dir2 := t.TempDir()
	writeFiles(t, dir2, legacyState, legacySecrets)
	s2, _ := Open(dir2)
	if s2.View().Generations[1].KitKeyIsWriteKey {
		t.Fatal("a separate restore key must not be flagged")
	}
}

func TestOpenFreshDirNoMigration(t *testing.T) {
	dir := t.TempDir()
	if _, err := Open(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "state.json")); err == nil {
		t.Fatal("a fresh open must not write files")
	}
}

// A failed Mutate leaves memory untouched.
func TestMutateErrorIsAtomic(t *testing.T) {
	s, _ := Open(t.TempDir())
	s.Mutate(func(st *State, _ *Secrets) error { st.FirmName = "A"; return nil })
	err := s.Mutate(func(st *State, sec *Secrets) error {
		st.FirmName = "B"
		sec.Passphrases["9"] = "x"
		return os.ErrInvalid
	})
	if err == nil || s.View().FirmName != "A" || s.SecretsView().Passphrases["9"] != "" {
		t.Fatal("failed mutation leaked into state")
	}
}

// Rollback safety: the files keep the legacy top-level fields as a mirror
// of the newest B2 generation's key, so an image from before per-generation
// credentials still backs up to B2 after a self-update rollback.
func TestPersistMirrorsLegacyFields(t *testing.T) {
	dir := t.TempDir()
	s, _ := Open(dir)
	s.Mutate(func(st *State, sec *Secrets) error {
		st.Generations = []Generation{
			{Number: 1, B2Bucket: "old-bkt", B2Prefix: "gen1", B2KeyID: "K1", B2AccountID: "A1"},
			{Number: 2, B2Bucket: "new-bkt", B2Prefix: "gen2", B2KeyID: "K2", B2AccountID: "A2"},
			{Number: 3}, // local-only: never mirrored
		}
		sec.Passphrases["1"], sec.Passphrases["2"] = "p1", "p2"
		sec.SetGen(1, GenSecrets{B2AppKey: "APP1", RestoreKeyID: "R1", RestoreKey: "RK1"})
		sec.SetGen(2, GenSecrets{B2AppKey: "APP2", RestoreKeyID: "R2", RestoreKey: "RK2"})
		return nil
	})
	var top map[string]any
	raw, _ := os.ReadFile(filepath.Join(dir, "state.json"))
	json.Unmarshal(raw, &top)
	if top["b2KeyId"] != "K2" || top["b2AccountId"] != "A2" {
		t.Fatalf("state.json legacy mirror = %v/%v, want K2/A2", top["b2KeyId"], top["b2AccountId"])
	}
	var secTop map[string]any
	rawSec, _ := os.ReadFile(filepath.Join(dir, "secrets.json"))
	json.Unmarshal(rawSec, &secTop)
	if secTop["b2AppKey"] != "APP2" || secTop["restoreKeyId"] != "R2" || secTop["restoreKey"] != "RK2" {
		t.Fatalf("secrets.json legacy mirror wrong: %v", secTop)
	}
	if v := s.View(); v.LegacyB2KeyID != "" {
		t.Fatal("the mirror must not leak into memory")
	}

	// Re-opening the mirrored files changes nothing and overwrites no
	// generation's own credentials.
	s2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	v2 := s2.View()
	if g := v2.Generation(1); g.B2KeyID != "K1" || s2.SecretsView().Gen(1).B2AppKey != "APP1" {
		t.Fatalf("gen 1 credentials overwritten by the mirror: %+v", g)
	}
}

// After a rollback, the older image rewrites both files without the
// per-generation fields it doesn't know. Opening them again restores the
// credentials from the mirror it kept.
func TestReopenAfterOlderImageRewrite(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir,
		`{"gate":"active","generations":[{"number":1,"createdAt":"2026-01-01T00:00:00Z","kitConfirmedAt":"2026-01-02T00:00:00Z","b2Bucket":"bkt","b2Prefix":"gen1"}],"b2KeyId":"K2","b2AccountId":"A2"}`,
		`{"passphrases":{"1":"p1"},"b2AppKey":"APP2","restoreKeyId":"R2","restoreKey":"RK2"}`)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	v := s.View()
	g := v.Generation(1)
	if g.B2KeyID != "K2" || g.B2AccountID != "A2" || s.SecretsView().Gen(1).B2AppKey != "APP2" {
		t.Fatalf("credentials not recovered from the mirror: %+v", g)
	}
}
