// Package state is the sidecar's persistent bookkeeping: generation
// lifecycle (D-4), the Recovery Kit activation gate (BK-6), run and drill
// history (the console's "last verified restore" headline), and the B2
// wiring produced by the setup wizard.
//
// Two files in StateDir:
//   - state.json  — everything the UI shows; safe to read casually.
//   - secrets.json (0600) — generation passphrases and the B2 write key.
//     On-disk plaintext is accepted by design: the sidecar must run
//     unattended, and host compromise is answered by immutability (B2
//     Object Lock), not by hiding the current passphrase from root.
package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

type GateStatus string

const (
	// GateUnconfigured: wizard not completed.
	GateUnconfigured GateStatus = "unconfigured"
	// GateKitIssued: kit generated and downloadable; six-word code not yet
	// typed back. Backups refuse to start (BK-6 exit criterion).
	GateKitIssued GateStatus = "kit-issued"
	// GateActive: kit confirmed; backups run.
	GateActive GateStatus = "active"
)

type Generation struct {
	Number    int       `json:"number"`
	CreatedAt time.Time `json:"createdAt"`
	// KitConfirmedAt is when the operator typed the six-word code back.
	KitConfirmedAt time.Time `json:"kitConfirmedAt,omitzero"`
	// RetiredAt set on rotation; contents fully expire 90 days later (D-5).
	RetiredAt time.Time `json:"retiredAt,omitzero"`
	// B2Bucket/Prefix locate this generation's repository.
	B2Bucket string `json:"b2Bucket,omitempty"`
	B2Prefix string `json:"b2Prefix,omitempty"`
	// B2 wiring is per generation (2026-12-06): a retired generation in a
	// different bucket or account must keep restoring with ITS OWN
	// credentials until it expires. Secret halves live in secrets.json
	// under the same generation number.
	B2AccountID string `json:"b2AccountId,omitempty"`
	// B2KeyID is the write (application) key id — not a secret.
	B2KeyID string `json:"b2KeyId,omitempty"`
	// B2KeyCanDelete: the operator overrode the no-delete rule for this
	// generation's key. Surfaced as a permanent warning.
	B2KeyCanDelete bool `json:"b2KeyCanDelete,omitempty"`
	// B2KeyChangedAt is set when the write key was swapped in place
	// (same bucket, no new kit).
	B2KeyChangedAt time.Time `json:"b2KeyChangedAt,omitzero"`
	// B2Off pauses off-site copies for this generation (operator choice,
	// typed confirmation, persistent warning). Credentials are kept so
	// existing B2 snapshots stay restorable.
	B2Off bool `json:"b2Off,omitempty"`
	// KitStale: the restore key printed on this generation's kit was
	// rejected by Backblaze (usually replaced/deleted) — the paper kit can
	// no longer reach B2. Cleared only by issuing a new kit.
	KitStale bool `json:"kitStale,omitempty"`
	// KitKeyIsWriteKey: the kit prints the write key itself (existing-bucket
	// setup: one firm-supplied key serves both). A new kit cloned from this
	// generation prints the CURRENT write key.
	KitKeyIsWriteKey bool `json:"kitKeyIsWriteKey,omitempty"`
}

// HasB2 reports whether this generation writes to / reads from B2.
func (g *Generation) HasB2() bool { return g != nil && g.B2Bucket != "" }

// GenSecrets are one generation's B2 secrets.
type GenSecrets struct {
	// B2AppKey is the write key (list/read/write, no delete).
	B2AppKey string `json:"b2AppKey,omitempty"`
	// RestoreKeyID/RestoreKey are the read-only key printed on the kit.
	RestoreKeyID string `json:"restoreKeyId,omitempty"`
	RestoreKey   string `json:"restoreKey,omitempty"`
}

// Schedule holds operator overrides (owner decision 2026-12-06: schedule
// and LOCAL retention are operator-editable). Zero values mean "use the
// installer/env default". B2 retention is not here on purpose: it is
// fixed at 90 days by compliance-mode Object Lock (D-3/D-5).
type Schedule struct {
	BackupAt    string `json:"backupAt,omitempty"`
	DrillDay    int    `json:"drillDay,omitempty"`
	KeepDaily   int    `json:"keepDaily,omitempty"`
	KeepWeekly  *int   `json:"keepWeekly,omitempty"`
	KeepMonthly *int   `json:"keepMonthly,omitempty"`
	// ChangedAt: due windows that fell before this moment do not fire, so
	// moving the time to an already-passed hour doesn't start a backup now.
	ChangedAt time.Time `json:"changedAt,omitzero"`
}

type RunRecord struct {
	At         time.Time `json:"at"`
	OK         bool      `json:"ok"`
	SnapshotID string    `json:"snapshotId,omitempty"`
	Error      string    `json:"error,omitempty"`
	// Destinations that accepted the snapshot ("local", "b2").
	Destinations []string `json:"destinations,omitempty"`
}

type DrillRecord struct {
	At       time.Time         `json:"at"`
	OK       bool              `json:"ok"`
	Error    string            `json:"error,omitempty"`
	Canaries map[string]string `json:"canaries,omitempty"` // module -> "pass" | failure text
}

type Custodian struct {
	Name       string    `json:"name"`
	RecordedAt time.Time `json:"recordedAt"`
}

type State struct {
	Gate        GateStatus   `json:"gate"`
	FirmName    string       `json:"firmName,omitempty"`
	ApplianceID string       `json:"applianceId,omitempty"`
	Generations []Generation `json:"generations,omitempty"`
	Custodians  []Custodian  `json:"custodians,omitempty"`
	// VerificationCode is the six-word activation code for the CURRENT
	// kit. Not a secret — it proves possession of the kit, nothing more.
	VerificationCode string        `json:"verificationCode,omitempty"`
	LastBackups      []RunRecord   `json:"lastBackups,omitempty"`
	LastDrills       []DrillRecord `json:"lastDrills,omitempty"`
	// Legacy single-credential fields (pre 2026-12-06). Open copies them
	// onto any B2 generation without credentials of its own and clears
	// them in memory; persist writes them back as a mirror of the newest
	// B2 generation's key (withLegacyMirror) for rollback safety.
	LegacyB2KeyID        string `json:"b2KeyId,omitempty"`
	LegacyB2KeyCanDelete bool   `json:"b2KeyCanDelete,omitempty"`
	LegacyB2AccountID    string `json:"b2AccountId,omitempty"`
	// LastB2Health* describe the ACTIVE generation's write key.
	LastB2HealthOK      time.Time `json:"lastB2HealthOk,omitzero"`
	LastB2HealthProblem string    `json:"lastB2HealthProblem,omitempty"`
	// LastB2HealthCheck is the last attempt, pass or fail: a failing
	// account is re-probed every 15 minutes, not on every scheduler tick.
	LastB2HealthCheck time.Time `json:"lastB2HealthCheck,omitzero"`
	// DrillCounter counts drills ever run — drives the rotating B2
	// read-data subset (n/10) so every byte is verified over ~10 months.
	DrillCounter int `json:"drillCounter,omitempty"`
	// NotifyEmail receives failure alerts (BK-11 push path). Collected by
	// the wizard; empty = console-only alerting.
	NotifyEmail string `json:"notifyEmail,omitempty"`
	// LastAlerts rate-limits alert emails: alert kind -> last sent.
	LastAlerts map[string]time.Time `json:"lastAlerts,omitempty"`
	// LocalEnabled is the operator's local-target switch. nil = legacy:
	// local is on exactly when VIBE_BACKUP_LOCAL_REPO is set.
	LocalEnabled *bool `json:"localEnabled,omitempty"`
	// Schedule carries operator overrides of the backup calendar and the
	// local repository's GFS keep counts.
	Schedule Schedule `json:"schedule,omitzero"`
	// B2Changes is a short history of in-place key swaps and B2 changes
	// for the UI (no secrets).
	B2Changes []B2Change `json:"b2Changes,omitempty"`
}

// B2Change records one post-setup B2 change for the UI.
type B2Change struct {
	At         time.Time `json:"at"`
	Mode       string    `json:"mode"`
	Generation int       `json:"generation"`
	Bucket     string    `json:"bucket,omitempty"`
	OldKeyID   string    `json:"oldKeyId,omitempty"`
	NewKeyID   string    `json:"newKeyId,omitempty"`
	Note       string    `json:"note,omitempty"`
}

// RecordB2Change appends, keeping the last 20.
func (st *State) RecordB2Change(c B2Change) {
	st.B2Changes = append(st.B2Changes, c)
	if len(st.B2Changes) > 20 {
		st.B2Changes = st.B2Changes[len(st.B2Changes)-20:]
	}
}

// Generation returns the generation with that number, or nil.
func (st *State) Generation(n int) *Generation {
	for i := range st.Generations {
		if st.Generations[i].Number == n {
			return &st.Generations[i]
		}
	}
	return nil
}

type Secrets struct {
	// Passphrases by generation number.
	Passphrases map[string]string `json:"passphrases"`
	// Gens holds each generation's B2 secrets, keyed by generation number.
	Gens map[string]GenSecrets `json:"generations,omitempty"`
	// Legacy single-credential fields (pre 2026-12-06): migration input on
	// Open, rollback mirror on persist (see withLegacyMirror).
	LegacyB2AppKey     string `json:"b2AppKey,omitempty"`
	LegacyRestoreKeyID string `json:"restoreKeyId,omitempty"`
	LegacyRestoreKey   string `json:"restoreKey,omitempty"`
}

// Gen returns generation n's B2 secrets (zero value if none).
func (sec Secrets) Gen(n int) GenSecrets { return sec.Gens[fmt.Sprint(n)] }

// SetGen stores generation n's B2 secrets.
func (sec *Secrets) SetGen(n int, g GenSecrets) {
	if sec.Gens == nil {
		sec.Gens = map[string]GenSecrets{}
	}
	sec.Gens[fmt.Sprint(n)] = g
}

// DropGen removes everything secret about generation n. Callers must only
// use it for generations that are expired or never held data.
func (sec *Secrets) DropGen(n int) {
	delete(sec.Passphrases, fmt.Sprint(n))
	delete(sec.Gens, fmt.Sprint(n))
}

// Store serializes access and persists atomically (tmp+rename).
type Store struct {
	mu      sync.Mutex
	dir     string
	state   State
	secrets Secrets
}

func Open(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	s := &Store{dir: dir, state: State{Gate: GateUnconfigured}, secrets: Secrets{Passphrases: map[string]string{}}}
	if err := readJSON(filepath.Join(dir, "state.json"), &s.state); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("state: %w", err)
	}
	if err := readJSON(filepath.Join(dir, "secrets.json"), &s.secrets); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("state secrets: %w", err)
	}
	if s.secrets.Passphrases == nil {
		s.secrets.Passphrases = map[string]string{}
	}
	if migrate(&s.state, &s.secrets) {
		// Persist immediately so the migration is durable; both files are
		// rewritten, and migrate is idempotent if a crash lands between them.
		if err := s.persist(); err != nil {
			return nil, fmt.Errorf("state migration: %w", err)
		}
	}
	return s, nil
}

// migrate copies pre-2026-12-06 single-credential fields onto every
// generation that has a bucket but no credentials of its own. Two things
// leave state like that: a file written before per-generation credentials
// (every generation shared one bucket and one key — Rotate copied the
// bucket — so copying to all of them is exact), and a file rewritten by an
// older image after a self-update rollback (it drops the per-generation
// fields it doesn't know and keeps the legacy ones, which persist
// mirrors). A generation that already has credentials is never
// overwritten. The legacy fields are always cleared in memory; persist
// writes them back as a mirror. Each file is handled independently —
// Mutate writes state.json then secrets.json, so a crash can leave either
// one in the old shape. Returns whether a generation gained credentials.
func migrate(st *State, sec *Secrets) bool {
	changed := false
	if st.LegacyB2KeyID != "" || st.LegacyB2AccountID != "" || st.LegacyB2KeyCanDelete {
		for i := range st.Generations {
			g := &st.Generations[i]
			if g.B2Bucket == "" || g.B2KeyID != "" {
				continue
			}
			g.B2KeyID = st.LegacyB2KeyID
			g.B2AccountID = st.LegacyB2AccountID
			g.B2KeyCanDelete = st.LegacyB2KeyCanDelete
			restoreID := sec.LegacyRestoreKeyID
			if restoreID == "" {
				restoreID = sec.Gen(g.Number).RestoreKeyID
			}
			g.KitKeyIsWriteKey = restoreID != "" && restoreID == g.B2KeyID
			changed = true
		}
		st.LegacyB2KeyID, st.LegacyB2AccountID, st.LegacyB2KeyCanDelete = "", "", false
	}
	if sec.LegacyB2AppKey != "" || sec.LegacyRestoreKeyID != "" || sec.LegacyRestoreKey != "" {
		legacy := GenSecrets{B2AppKey: sec.LegacyB2AppKey, RestoreKeyID: sec.LegacyRestoreKeyID, RestoreKey: sec.LegacyRestoreKey}
		for _, g := range st.Generations {
			if g.B2Bucket == "" {
				continue
			}
			if _, ok := sec.Gens[fmt.Sprint(g.Number)]; ok {
				continue
			}
			// Only generations that still hold a passphrase can restore;
			// an expired generation gets nothing back.
			if _, ok := sec.Passphrases[fmt.Sprint(g.Number)]; !ok {
				continue
			}
			sec.SetGen(g.Number, legacy)
			changed = true
		}
		sec.LegacyB2AppKey, sec.LegacyRestoreKeyID, sec.LegacyRestoreKey = "", "", ""
	}
	return changed
}

// withLegacyMirror returns copies of st and sec whose legacy top-level
// fields carry the newest B2 generation's credentials — the generation
// and the single key an image from before 2026-12-06 backs up with. This
// keeps off-site backups working if a self-update rolls back to such an
// image. Remove once no supported rollback target predates
// per-generation keys.
func withLegacyMirror(st State, sec Secrets) (State, Secrets) {
	for i := len(st.Generations) - 1; i >= 0; i-- {
		g := st.Generations[i]
		if !g.HasB2() || g.B2KeyID == "" {
			continue
		}
		gs := sec.Gen(g.Number)
		st.LegacyB2KeyID, st.LegacyB2AccountID, st.LegacyB2KeyCanDelete = g.B2KeyID, g.B2AccountID, g.B2KeyCanDelete
		sec.LegacyB2AppKey, sec.LegacyRestoreKeyID, sec.LegacyRestoreKey = gs.B2AppKey, gs.RestoreKeyID, gs.RestoreKey
		break
	}
	return st, sec
}

func (s *Store) persist() error {
	st, sec := withLegacyMirror(s.state, s.secrets)
	if err := writeJSON(filepath.Join(s.dir, "state.json"), &st, 0o644); err != nil {
		return err
	}
	return writeJSON(filepath.Join(s.dir, "secrets.json"), &sec, 0o600)
}

// View returns a copy of the current state for reading.
func (s *Store) View() State {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}

// SecretsView returns a copy of the secrets.
func (s *Store) SecretsView() Secrets {
	s.mu.Lock()
	defer s.mu.Unlock()
	sec := s.secrets
	sec.Passphrases = map[string]string{}
	for k, v := range s.secrets.Passphrases {
		sec.Passphrases[k] = v
	}
	sec.Gens = map[string]GenSecrets{}
	for k, v := range s.secrets.Gens {
		sec.Gens[k] = v
	}
	return sec
}

// Mutate applies fn under the lock and persists both files.
func (s *Store) Mutate(fn func(st *State, sec *Secrets) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	// fn works on copies so a returned error leaves memory untouched.
	st := cloneState(s.state)
	sec := cloneSecrets(s.secrets)
	if err := fn(&st, &sec); err != nil {
		return err
	}
	s.state, s.secrets = st, sec
	return s.persist()
}

func cloneState(in State) State {
	b, _ := json.Marshal(in)
	var out State
	json.Unmarshal(b, &out)
	return out
}

func cloneSecrets(in Secrets) Secrets {
	out := in
	out.Passphrases = map[string]string{}
	for k, v := range in.Passphrases {
		out.Passphrases[k] = v
	}
	out.Gens = map[string]GenSecrets{}
	for k, v := range in.Gens {
		out.Gens[k] = v
	}
	return out
}

// CurrentGeneration returns the newest generation, or nil.
func (st *State) CurrentGeneration() *Generation {
	if len(st.Generations) == 0 {
		return nil
	}
	return &st.Generations[len(st.Generations)-1]
}

// RecordBackup appends a run record, keeping the last 60.
func (st *State) RecordBackup(r RunRecord) {
	st.LastBackups = append(st.LastBackups, r)
	if len(st.LastBackups) > 60 {
		st.LastBackups = st.LastBackups[len(st.LastBackups)-60:]
	}
}

// RecordDrill appends a drill record, keeping the last 24.
func (st *State) RecordDrill(r DrillRecord) {
	st.LastDrills = append(st.LastDrills, r)
	if len(st.LastDrills) > 24 {
		st.LastDrills = st.LastDrills[len(st.LastDrills)-24:]
	}
}

// LastGoodBackup returns the newest successful run, or zero.
func (st *State) LastGoodBackup() (RunRecord, bool) {
	for i := len(st.LastBackups) - 1; i >= 0; i-- {
		if st.LastBackups[i].OK {
			return st.LastBackups[i], true
		}
	}
	return RunRecord{}, false
}

// LastGoodDrill returns the newest successful drill — the console
// headline, "last verified restore" (design rule 3).
func (st *State) LastGoodDrill() (DrillRecord, bool) {
	for i := len(st.LastDrills) - 1; i >= 0; i-- {
		if st.LastDrills[i].OK {
			return st.LastDrills[i], true
		}
	}
	return DrillRecord{}, false
}

func readJSON(path string, v any) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, v)
}

func writeJSON(path string, v any, mode os.FileMode) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
