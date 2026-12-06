package engine

// Post-setup management (owner decision 2026-12-06, QUESTIONS.md): change
// B2 settings, switch the local and B2 targets, edit the schedule and the
// local repository's keep counts, and start over. This overrides design
// rule 1 ("the operator makes no backup decisions") for exactly these
// knobs. What it does NOT override:
//
//   - the activation gate: anything that changes what the printed kit
//     says (bucket, account, restore key, firm name) goes through a NEW
//     generation and a new kit confirmed by its six-word code;
//   - immutability: B2 retention stays 90 days (compliance Object Lock
//     can't be shortened; B2 is never pruned), and a delete-capable key is
//     still refused without the explicit override;
//   - restorability: every generation keeps its own credentials and
//     passphrase until it expires (ExpireOldPassphrases is the only place
//     they are dropped).

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/KisaesDevLab/Vibe-Backup/internal/b2"
	"github.com/KisaesDevLab/Vibe-Backup/internal/kit"
	"github.com/KisaesDevLab/Vibe-Backup/internal/state"
)

// B2 input modes.
const (
	// B2ModeExisting adopts an existing Object-Lock bucket with a
	// firm-supplied application key.
	B2ModeExisting = "existing"
	// B2ModeProvision uses a master key once to create a locked bucket and
	// mint no-delete keys; the master key is never stored.
	B2ModeProvision = "provision"
	// B2ModeNone means no off-site copy (local only).
	B2ModeNone = "none"
	// B2ModeKeep reuses the active generation's B2 wiring (start over
	// without touching Backblaze).
	B2ModeKeep = "keep"
)

// Typed confirmations, enforced server-side.
const (
	// NoOffsitePhrase must be typed to leave the appliance with no
	// off-site copy.
	NoOffsitePhrase = "no off-site backups"
	// StartOverPhrase must be typed to start over.
	StartOverPhrase = "start over"
)

// B2Input is a set of Backblaze inputs for setup, change, or start over.
type B2Input struct {
	Mode        string
	Bucket      string
	KeyID       string
	Key         string
	AllowDelete bool
	// APIBase overrides the endpoint in tests.
	APIBase string
}

func phraseMatches(want, typed string) bool {
	return strings.Join(strings.Fields(strings.ToLower(typed)), " ") == want
}

// resolveB2 validates B2 inputs and returns the wiring for a new
// generation (nil = local only). Existing-bucket keys must see a bucket
// with Object Lock, must not delete (unless overridden), and must pass a
// real write+list probe. Master keys provision a fresh locked bucket.
func (e *Engine) resolveB2(ctx context.Context, in B2Input, firmName string) (*b2.Provisioned, error) {
	api := in.APIBase
	if api == "" {
		api = e.Cfg.B2API
	}
	keyID, key := strings.TrimSpace(in.KeyID), strings.TrimSpace(in.Key)
	switch in.Mode {
	case B2ModeNone:
		return nil, nil
	case B2ModeExisting:
		if keyID == "" || key == "" {
			return nil, fmt.Errorf("enter both the application key ID and the application key")
		}
		c := b2.New(api)
		prov, err := b2.UseExisting(ctx, c, keyID, key, in.Bucket, in.AllowDelete)
		if err != nil {
			return nil, err
		}
		if err := c.ProbeWriteList(ctx, prov.Bucket.ID, e.Store.View().ApplianceID); err != nil {
			return nil, err
		}
		return prov, nil
	case B2ModeProvision:
		if keyID == "" || key == "" {
			return nil, fmt.Errorf("enter both the master key ID and the master key")
		}
		prov, err := b2.Provision(ctx, b2.New(api), keyID, key, firmName)
		if err != nil {
			return nil, err
		}
		// Prove the minted appliance key really writes.
		c := b2.New(api)
		if err := c.Authorize(ctx, prov.ApplianceKey.KeyID, prov.ApplianceKey.Key); err != nil {
			return nil, fmt.Errorf("b2: the new appliance key was not accepted: %w", err)
		}
		if err := c.ProbeWriteList(ctx, prov.Bucket.ID, e.Store.View().ApplianceID); err != nil {
			return nil, err
		}
		return prov, nil
	default:
		return nil, fmt.Errorf("unknown Backblaze option %q", in.Mode)
	}
}

// ---------------------------------------------------------------- targets

// LocalTargetInfo describes the local destination.
type LocalTargetInfo struct {
	Path string `json:"path"`
	// Source is "env" (VIBE_BACKUP_LOCAL_REPO) or "fixed" (the appliance mount).
	Source  string `json:"source"`
	Enabled bool   `json:"enabled"`
	// Available: the folder exists in the container (mounted).
	Available bool `json:"available"`
	// SameDiskAsState: the fixed appliance folder has no disk of its own
	// mounted — backups there sit on the appliance's own disk, which
	// protects against mistakes but not against that disk failing.
	SameDiskAsState bool `json:"sameDiskAsState"`
}

// LocalTarget resolves the local destination: env path wins over the
// fixed appliance mount; the switch in state wins over the default rule
// (see localEffective).
func (e *Engine) LocalTarget() LocalTargetInfo {
	st := e.Store.View()
	lt := LocalTargetInfo{Path: e.Cfg.LocalRepoDir, Source: "env"}
	if lt.Path == "" {
		lt.Path, lt.Source = e.Cfg.LocalRepoFixed, "fixed"
	}
	lt.Enabled = e.localEffective(&st, nil) && lt.Path != ""
	if lt.Path != "" {
		if fi, err := os.Stat(lt.Path); err == nil && fi.IsDir() {
			lt.Available = true
		}
	}
	if lt.Available && lt.Source == "fixed" {
		if same, err := sameFS(lt.Path, e.Cfg.StateDir); err == nil && same {
			lt.SameDiskAsState = true
		}
	}
	return lt
}

// fixedDiskReady: the appliance's fixed local folder has its own disk
// mounted (a different filesystem from the state folder) and this
// process can write to it.
func (e *Engine) fixedDiskReady() bool {
	path := e.Cfg.LocalRepoFixed
	if path == "" {
		return false
	}
	if fi, err := os.Stat(path); err != nil || !fi.IsDir() {
		return false
	}
	same, err := sameFS(path, e.Cfg.StateDir)
	return err == nil && !same && writableDir(path)
}

// localEffective: override (if given) > state switch > default. The
// default is on when VIBE_BACKUP_LOCAL_REPO is set (standalone installs),
// or when the appliance's fixed folder has a writable disk of its own
// mounted (owner decision 2026-12-06). A bare folder on the appliance's
// own disk stays off until the operator turns it on.
func (e *Engine) localEffective(st *state.State, override *bool) bool {
	path := e.Cfg.LocalRepoDir
	if path == "" {
		path = e.Cfg.LocalRepoFixed
	}
	if path == "" {
		return false
	}
	if override != nil {
		return *override
	}
	if st.LocalEnabled != nil {
		return *st.LocalEnabled
	}
	if e.Cfg.LocalRepoDir != "" {
		return true
	}
	return e.fixedDiskReady()
}

func (e *Engine) checkLocalAvailable() error {
	path := e.Cfg.LocalRepoDir
	if path == "" {
		path = e.Cfg.LocalRepoFixed
	}
	if path == "" {
		return fmt.Errorf("this installation has no local backup folder configured")
	}
	fi, err := os.Stat(path)
	if err != nil || !fi.IsDir() {
		return fmt.Errorf("the local backup folder is not connected (expected at %s) — ask whoever installed Vibe to mount it, then try again", path)
	}
	probe := filepath.Join(path, ".vibe-backup-write-test")
	if err := os.WriteFile(probe, []byte("ok"), 0o600); err != nil {
		return fmt.Errorf("the local backup folder (%s) is not writable by the backup service — fix its permissions, then try again", path)
	}
	os.Remove(probe)
	return nil
}

// SetLocal turns the local target on or off. On: the folder must be
// mounted and writable, and a restic repository is initialized there for
// the ACTIVE generation with that generation's passphrase (each
// generation is its own repository, gen<N>, under its own passphrase —
// the same layout backups already use). Off: refused when nothing else
// would receive backups.
func (e *Engine) SetLocal(ctx context.Context, on bool) error {
	st := e.Store.View()
	if on {
		if err := e.checkLocalAvailable(); err != nil {
			return err
		}
		if gen := activeGeneration(&st); gen != nil {
			pass := e.Store.SecretsView().Passphrases[fmt.Sprint(gen.Number)]
			if pass == "" {
				return fmt.Errorf("generation %d has no stored passphrase — state is corrupt", gen.Number)
			}
			if e.Restic == nil {
				return fmt.Errorf("restic is not available")
			}
			path := e.Cfg.LocalRepoDir
			if path == "" {
				path = e.Cfg.LocalRepoFixed
			}
			if err := e.Restic.Init(ctx, *localRepo(path, gen.Number, pass)); err != nil {
				return fmt.Errorf("could not prepare the local backup folder: %w", err)
			}
		}
	} else {
		gen := activeGeneration(&st)
		if gen == nil || !gen.HasB2() || gen.B2Off {
			return fmt.Errorf("the local folder is the only place backups go — turn on Backblaze first")
		}
	}
	err := e.Store.Mutate(func(st *state.State, _ *state.Secrets) error {
		v := on
		st.LocalEnabled = &v
		return nil
	})
	if err == nil {
		e.Evidence("target-local", true, fmt.Sprintf("local target enabled=%t", on))
	}
	return err
}

// SetB2Enabled pauses or resumes off-site copies for the active
// generation. Turning B2 off leaves the appliance with no off-site copy,
// so it demands the typed NoOffsitePhrase and a working local target; the
// status card then warns on every render. Credentials are kept: existing
// B2 snapshots stay restorable and turning it back on needs nothing else.
func (e *Engine) SetB2Enabled(on bool, confirm string) error {
	st := e.Store.View()
	gen := activeGeneration(&st)
	if gen == nil {
		return fmt.Errorf("backups are not active yet")
	}
	if !gen.HasB2() {
		if on {
			return fmt.Errorf("this appliance has no Backblaze bucket yet — add one with \"Issue a new Recovery Kit\" in the Backblaze B2 section")
		}
		return nil
	}
	if !on {
		if !phraseMatches(NoOffsitePhrase, confirm) {
			return fmt.Errorf("type %q to confirm — without Backblaze, fire, theft, or ransomware that reaches this site leaves nothing to restore", NoOffsitePhrase)
		}
		if !e.LocalTarget().Enabled {
			return fmt.Errorf("turn on the local backup folder first — otherwise there is nowhere to put a backup")
		}
	}
	bucket := gen.B2Bucket
	err := e.Store.Mutate(func(st *state.State, _ *state.Secrets) error {
		for i := range st.Generations {
			g := &st.Generations[i]
			// The active generation, plus a pending one in the same bucket
			// (so confirming a rotation doesn't silently flip it back).
			if g.B2Bucket == bucket && g.RetiredAt.IsZero() {
				g.B2Off = !on
			}
		}
		return nil
	})
	if err == nil {
		e.Evidence("target-b2", true, fmt.Sprintf("b2 target enabled=%t", on))
	}
	return err
}

// ---------------------------------------------------------------- B2 change

// B2TestResult reports a validation without saving anything.
type B2TestResult struct {
	OK            bool   `json:"ok"`
	Bucket        string `json:"bucket,omitempty"`
	DeleteCapable bool   `json:"deleteCapable,omitempty"`
	// SameAccount/SameBucket compare with the active generation.
	SameAccount bool   `json:"sameAccount"`
	SameBucket  bool   `json:"sameBucket"`
	Note        string `json:"note,omitempty"`
}

// TestB2 validates B2 inputs without changing state. For an existing
// bucket it authorizes, checks Object Lock and delete rules, and runs the
// write+list probe (which leaves one tiny object under
// vibe-backup-probe/ — it cannot be deleted under Object Lock). For a
// master key it only authorizes and checks it can create buckets and
// keys; nothing is created until the change is submitted.
func (e *Engine) TestB2(ctx context.Context, in B2Input) (*B2TestResult, error) {
	st := e.Store.View()
	cur := activeGeneration(&st)
	if in.Mode == "" || in.Mode == "key-only" {
		if cur == nil || !cur.HasB2() {
			return nil, fmt.Errorf("this appliance has no Backblaze bucket to put a new key on")
		}
		in.Mode, in.Bucket = B2ModeExisting, cur.B2Bucket
	}
	api := in.APIBase
	if api == "" {
		api = e.Cfg.B2API
	}
	res := &B2TestResult{}
	switch in.Mode {
	case B2ModeExisting:
		prov, err := e.resolveB2(ctx, in, st.FirmName)
		if err != nil {
			return nil, err
		}
		res.Bucket, res.DeleteCapable = prov.Bucket.Name, prov.DeleteCapable
		if cur != nil {
			res.SameAccount = cur.B2AccountID == "" || cur.B2AccountID == prov.AccountID
			res.SameBucket = cur.B2Bucket == prov.Bucket.Name
		}
	case B2ModeProvision:
		c := b2.New(api)
		if err := c.Authorize(ctx, strings.TrimSpace(in.KeyID), strings.TrimSpace(in.Key)); err != nil {
			return nil, fmt.Errorf("b2: that key was not accepted: %w", err)
		}
		if !c.CanProvision() {
			return nil, fmt.Errorf("b2: that key cannot create buckets and keys — use the account's master key, or enter an existing bucket name with its own key")
		}
		res.Note = "Master key accepted. A new locked bucket and keys will be created when you submit."
		if cur != nil {
			res.SameAccount = cur.B2AccountID == "" || cur.B2AccountID == c.AccountID()
		}
	default:
		return nil, fmt.Errorf("nothing to test for Backblaze option %q", in.Mode)
	}
	res.OK = true
	return res, nil
}

// KeyChangeResult tells the operator what the swap did to their kit.
type KeyChangeResult struct {
	Generations []int  `json:"generations"`
	KeyID       string `json:"keyId"`
	// KitStale: the kit's printed restore key was the replaced key and
	// Backblaze now rejects it — the paper kit can't reach B2 any more.
	KitStale bool   `json:"kitStale"`
	KitNote  string `json:"kitNote,omitempty"`
}

// ChangeB2Key swaps the write (application) key in place: same bucket,
// same account, no new kit, no new generation. The new key passes the
// same rules as setup (Object Lock bucket, no delete unless overridden)
// plus a real write+list probe before anything is saved.
//
// Every unexpired generation that used the old key in this bucket gets
// the new one (rotation copies the key, so they share it). When the kit's
// printed restore key IS the old key (the existing-bucket setup path uses
// one key for both), the old key is tried: if Backblaze rejects it, the
// kit is marked stale and the status card demands a new kit. A pending,
// unconfirmed kit carrying the old key is re-keyed and gets a fresh
// six-word code, so a copy printed before the swap can't be confirmed.
func (e *Engine) ChangeB2Key(ctx context.Context, keyID, key string, allowDelete bool) (*KeyChangeResult, error) {
	st := e.Store.View()
	cur := activeGeneration(&st)
	if cur == nil {
		return nil, fmt.Errorf("backups are not active yet — finish setup first")
	}
	if !cur.HasB2() {
		return nil, fmt.Errorf("this appliance has no Backblaze bucket — choose \"Issue a new Recovery Kit\" to add one")
	}
	prov, err := e.resolveB2(ctx, B2Input{Mode: B2ModeExisting, Bucket: cur.B2Bucket, KeyID: keyID, Key: key, AllowDelete: allowDelete}, st.FirmName)
	if err != nil {
		return nil, err
	}
	if cur.B2AccountID != "" && prov.AccountID != cur.B2AccountID {
		return nil, fmt.Errorf("that key belongs to a different Backblaze account — moving accounts needs a new Recovery Kit; choose \"Issue a new Recovery Kit\"")
	}
	return e.applyWriteKey(ctx, cur, prov, "key-only")
}

// sameBucketNewKey reports whether validated inputs name the current
// generation's bucket and account with a different write key.
func sameBucketNewKey(cur *state.Generation, prov *b2.Provisioned) bool {
	return cur.HasB2() && prov != nil && prov.Bucket.Name == cur.B2Bucket &&
		(cur.B2AccountID == "" || cur.B2AccountID == prov.AccountID) &&
		prov.ApplianceKey.KeyID != cur.B2KeyID
}

// applyWriteKey puts an already-validated key (same bucket, same account)
// on every unexpired generation that used the current one, checks whether
// the printed kit still reaches B2, and re-keys a pending kit.
func (e *Engine) applyWriteKey(ctx context.Context, cur *state.Generation, prov *b2.Provisioned, mode string) (*KeyChangeResult, error) {
	sec := e.Store.SecretsView()
	oldKeyID := cur.B2KeyID
	oldSec := sec.Gen(cur.Number)
	res := &KeyChangeResult{KeyID: prov.ApplianceKey.KeyID}

	// Does the printed kit still reach B2? Its restore key is often the
	// very key being replaced (the existing-bucket setup uses one key for
	// both), or one replaced by an earlier swap. Check it whenever it is
	// not the incoming key.
	if oldSec.RestoreKeyID != "" && oldSec.RestoreKeyID != prov.ApplianceKey.KeyID {
		aerr := b2.New(e.Cfg.B2API).Authorize(ctx, oldSec.RestoreKeyID, oldSec.RestoreKey)
		switch {
		case b2.KeyRejected(aerr):
			res.KitStale = true
			res.KitNote = "Backblaze rejects the key printed on your Recovery Kit, so the paper kit can no longer restore from Backblaze. Issue a new Recovery Kit now."
		case aerr != nil:
			res.KitNote = "Could not check whether the key printed on your Recovery Kit still works (Backblaze unreachable). If you deleted it, issue a new kit."
		case oldSec.RestoreKeyID == oldKeyID:
			res.KitNote = "Your printed Recovery Kit still uses the old key. It works today, but if you delete that key in Backblaze the kit stops working — issue a new kit before deleting it."
		}
	}

	now := time.Now().UTC()
	newCode := ""
	err := e.Store.Mutate(func(st *state.State, sec *state.Secrets) error {
		for i := range st.Generations {
			g := &st.Generations[i]
			n := fmt.Sprint(g.Number)
			if _, ok := sec.Passphrases[n]; !ok {
				continue // expired
			}
			if g.B2Bucket != cur.B2Bucket || g.B2KeyID != oldKeyID {
				continue
			}
			gs := sec.Gen(g.Number)
			g.B2KeyID = prov.ApplianceKey.KeyID
			g.B2KeyCanDelete = prov.DeleteCapable
			g.B2KeyChangedAt = now
			if g.B2AccountID == "" {
				g.B2AccountID = prov.AccountID
			}
			gs.B2AppKey = prov.ApplianceKey.Key
			if (gs.RestoreKeyID == oldKeyID || g.KitKeyIsWriteKey) && oldKeyID != prov.ApplianceKey.KeyID {
				if g.KitConfirmedAt.IsZero() {
					// Not yet confirmed: re-key the pending kit and force a
					// re-download by changing its activation code.
					gs.RestoreKeyID, gs.RestoreKey = prov.RestoreKey.KeyID, prov.RestoreKey.Key
					if newCode == "" {
						newCode = kit.NewVerificationCode()
					}
					st.VerificationCode = newCode
				}
			}
			if res.KitStale && !g.KitConfirmedAt.IsZero() && gs.RestoreKeyID == oldSec.RestoreKeyID {
				g.KitStale = true
			}
			sec.SetGen(g.Number, gs)
			res.Generations = append(res.Generations, g.Number)
		}
		st.LastB2HealthOK = now
		st.LastB2HealthProblem = ""
		st.RecordB2Change(state.B2Change{At: now, Mode: mode, Generation: cur.Number, Bucket: cur.B2Bucket,
			OldKeyID: oldKeyID, NewKeyID: prov.ApplianceKey.KeyID, Note: res.KitNote})
		return nil
	})
	if err != nil {
		return nil, err
	}
	if newCode != "" {
		res.KitNote = strings.TrimSpace(res.KitNote + " The Recovery Kit waiting for confirmation was updated with the new key — download and print it again; the old printout's activation code no longer works.")
	}
	e.Evidence("b2-key-changed", true, fmt.Sprintf("write key %s replaced by %s in bucket %s (generations %v)", oldKeyID, prov.ApplianceKey.KeyID, cur.B2Bucket, res.Generations))
	return res, nil
}

// NewB2Generation moves backups to a different bucket/account or a new
// restore key — anything the printed kit would get wrong. It issues a NEW
// generation with the new wiring and a new kit behind the activation gate.
// The current generation keeps receiving backups until that kit is
// confirmed, then stays restorable with its own credentials until it
// expires. Use B2ModeExisting with the SAME bucket to re-issue a kit after
// a key replacement made the old one stale.
func (e *Engine) NewB2Generation(ctx context.Context, in B2Input) (int, error) {
	st := e.Store.View()
	cur := activeGeneration(&st)
	if cur == nil {
		return 0, fmt.Errorf("backups are not active yet — finish setup first")
	}
	if in.Mode != B2ModeExisting && in.Mode != B2ModeProvision {
		return 0, fmt.Errorf("choose an existing bucket with its key, or a master key to create one")
	}
	prov, err := e.resolveB2(ctx, in, st.FirmName)
	if err != nil {
		return 0, err
	}
	// Same bucket, new key: the current generation must switch to the new
	// key too, or — if the old key was revoked — its backups keep failing
	// until the new kit is confirmed and it can't be read in-app afterwards.
	if sameBucketNewKey(cur, prov) {
		if _, err := e.applyWriteKey(ctx, cur, prov, "key-only (with new kit)"); err != nil {
			return 0, err
		}
	}
	n, err := e.issueGeneration(func(_ *state.State, _ *state.Secrets) (state.Generation, state.GenSecrets, error) {
		g, gs := genFromProvisioned(prov)
		return g, gs, nil
	}, true, func(st *state.State) {
		st.RecordB2Change(state.B2Change{At: time.Now().UTC(), Mode: "new-generation", Generation: cur.Number,
			Bucket: prov.Bucket.Name, OldKeyID: cur.B2KeyID, NewKeyID: prov.ApplianceKey.KeyID,
			Note: "new Recovery Kit issued; current generation keeps backing up until it is confirmed"})
	})
	if err != nil {
		return 0, err
	}
	e.Evidence("b2-new-generation", true, fmt.Sprintf("generation %d issued for bucket %s", n, prov.Bucket.Name))
	return n, nil
}

// ---------------------------------------------------------------- start over

// StartOverInput re-enters everything the wizard asked for.
type StartOverInput struct {
	// Confirm must be StartOverPhrase.
	Confirm     string
	FirmName    string
	NotifyEmail string
	B2          B2Input
	// Local, when non-nil, sets the local-target switch.
	Local *bool
	// ConfirmNoOffsite must be NoOffsitePhrase when the result has no
	// off-site copy but the current generation has one.
	ConfirmNoOffsite string
}

// StartOver is the guarded "re-run setup": a NEW generation through the
// kit gate, never a state wipe. Firm name, B2 (any mode, including keep
// and none) and the local choice are re-entered; a new kit is issued; the
// current generation keeps backing up until it is confirmed; and every
// prior generation stays restorable with its own credentials until it
// expires. No secret of an unexpired generation is deleted.
func (e *Engine) StartOver(ctx context.Context, in StartOverInput) (int, error) {
	if !phraseMatches(StartOverPhrase, in.Confirm) {
		return 0, fmt.Errorf("type %q to confirm — this issues a new Recovery Kit that must be printed and confirmed", StartOverPhrase)
	}
	if strings.TrimSpace(in.FirmName) == "" {
		return 0, fmt.Errorf("firm name is required — it appears on the Recovery Kit")
	}
	st := e.Store.View()
	if st.Gate == state.GateUnconfigured {
		return 0, fmt.Errorf("nothing to start over — complete setup instead")
	}
	cur := activeGeneration(&st)
	if in.Local != nil && *in.Local {
		if err := e.checkLocalAvailable(); err != nil {
			return 0, err
		}
	}
	if in.Local != nil && !*in.Local && cur != nil && (!cur.HasB2() || cur.B2Off) {
		return 0, fmt.Errorf("the local folder is where current backups go — keep it on now, and turn it off after the new kit is confirmed")
	}
	if in.B2.Mode == "" {
		return 0, fmt.Errorf("choose what to do with Backblaze (keep, existing bucket, new bucket, or none)")
	}
	var build func(*state.State, *state.Secrets) (state.Generation, state.GenSecrets, error)
	offsite := true
	switch in.B2.Mode {
	case B2ModeKeep:
		if cur == nil || !cur.HasB2() {
			return 0, fmt.Errorf("there is no current Backblaze bucket to keep")
		}
		offsite = !cur.B2Off
		build = func(st *state.State, sec *state.Secrets) (state.Generation, state.GenSecrets, error) {
			a := activeGeneration(st)
			if a == nil {
				return state.Generation{}, state.GenSecrets{}, fmt.Errorf("no active generation")
			}
			return cloneForNewKit(a, sec.Gen(a.Number))
		}
	default:
		prov, err := e.resolveB2(ctx, in.B2, in.FirmName)
		if err != nil {
			return 0, err
		}
		if cur != nil && sameBucketNewKey(cur, prov) {
			if _, err := e.applyWriteKey(ctx, cur, prov, "key-only (start over)"); err != nil {
				return 0, err
			}
		}
		offsite = prov != nil
		build = func(*state.State, *state.Secrets) (state.Generation, state.GenSecrets, error) {
			g, gs := genFromProvisioned(prov)
			return g, gs, nil
		}
	}
	if !offsite {
		if !e.localEffective(&st, in.Local) {
			return 0, fmt.Errorf("with no Backblaze and no local folder there is nowhere to put a backup — turn on the local folder or connect Backblaze")
		}
		if cur != nil && cur.HasB2() && !cur.B2Off && !phraseMatches(NoOffsitePhrase, in.ConfirmNoOffsite) {
			return 0, fmt.Errorf("type %q to confirm leaving this appliance without an off-site copy", NoOffsitePhrase)
		}
	}
	n, err := e.issueGeneration(build, true, func(st *state.State) {
		st.FirmName = strings.TrimSpace(in.FirmName)
		if email := strings.TrimSpace(in.NotifyEmail); email != "" {
			st.NotifyEmail = email
		}
		if in.Local != nil {
			v := *in.Local
			st.LocalEnabled = &v
		}
	})
	if err != nil {
		return 0, err
	}
	e.Evidence("start-over", true, fmt.Sprintf("generation %d issued (b2=%s); prior generations retained until expiry", n, in.B2.Mode))
	return n, nil
}
