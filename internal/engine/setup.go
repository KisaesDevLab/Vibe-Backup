package engine

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/KisaesDevLab/Vibe-Backup/internal/b2"
	"github.com/KisaesDevLab/Vibe-Backup/internal/kit"
	"github.com/KisaesDevLab/Vibe-Backup/internal/state"
)

// SetupInput is the wizard's three-field form (plus the master key pair
// that is used once and discarded).
type SetupInput struct {
	FirmName    string
	ApplianceID string
	// B2 master key — held only for the duration of Setup. Empty both =
	// local-only mode (plan §10.3): allowed, persistently warned about.
	B2MasterKeyID string
	B2MasterKey   string
	// B2Bucket + B2KeyID/B2Key adopt the firm's existing bucket with their
	// own application key — no master key, nothing created. Takes precedence
	// over the master-key flow.
	B2Bucket string
	B2KeyID  string
	B2Key    string
	// B2AllowDelete accepts a key that can delete (web-UI keys always can).
	B2AllowDelete bool
	// Local, when non-nil, sets the local-target switch (nil keeps the
	// current/legacy behaviour: on exactly when VIBE_BACKUP_LOCAL_REPO is set).
	Local *bool
	// NotifyEmail receives failure alerts. Optional but nagged about.
	NotifyEmail string
	// B2APIBase overrides the endpoint in tests.
	B2APIBase string
}

// Setup runs BK-5 + BK-6: provision the firm's B2, create the first
// generation, generate the passphrase and verification code, and leave the
// gate at kit-issued. Backups start only after ConfirmKit.
//
// Re-running Setup before the first kit is confirmed replaces the
// unconfirmed generation (it never held data) under a NEW number, so a kit
// that was already printed can never be confused with the new one.
func (e *Engine) Setup(ctx context.Context, in SetupInput) error {
	if strings.TrimSpace(in.FirmName) == "" {
		return fmt.Errorf("setup: firm name is required — it appears on the Recovery Kit")
	}
	st := e.Store.View()
	if activeGeneration(&st) != nil {
		return fmt.Errorf("setup: already configured and active; use \"Start over\" or change Backblaze settings instead")
	}
	b2in := B2Input{Mode: B2ModeNone, AllowDelete: in.B2AllowDelete, APIBase: in.B2APIBase}
	switch {
	case strings.TrimSpace(in.B2Bucket) != "":
		b2in.Mode, b2in.Bucket, b2in.KeyID, b2in.Key = B2ModeExisting, in.B2Bucket, in.B2KeyID, in.B2Key
	case in.B2MasterKeyID != "" || in.B2MasterKey != "":
		b2in.Mode, b2in.KeyID, b2in.Key = B2ModeProvision, in.B2MasterKeyID, in.B2MasterKey
	}
	if in.Local != nil && *in.Local {
		if err := e.checkLocalAvailable(); err != nil {
			return fmt.Errorf("setup: %w", err)
		}
	}
	if b2in.Mode == B2ModeNone && !e.localEffective(&st, in.Local) {
		return fmt.Errorf("setup: no B2 account and no local repository path — there is nowhere to put a backup")
	}
	prov, err := e.resolveB2(ctx, b2in, in.FirmName)
	if err != nil {
		return err
	}
	_, err = e.issueGeneration(func(_ *state.State, _ *state.Secrets) (state.Generation, state.GenSecrets, error) {
		g, gs := genFromProvisioned(prov)
		return g, gs, nil
	}, true, func(st *state.State) {
		st.FirmName = in.FirmName
		st.ApplianceID = applianceID(in.ApplianceID)
		st.NotifyEmail = strings.TrimSpace(in.NotifyEmail)
		if in.Local != nil {
			v := *in.Local
			st.LocalEnabled = &v
		}
	})
	return err
}

// genFromProvisioned turns provisioning output into a generation's B2
// fields and secrets (zero values for local-only).
func genFromProvisioned(prov *b2.Provisioned) (state.Generation, state.GenSecrets) {
	if prov == nil {
		return state.Generation{}, state.GenSecrets{}
	}
	return state.Generation{
			B2Bucket:         prov.Bucket.Name,
			B2AccountID:      prov.AccountID,
			B2KeyID:          prov.ApplianceKey.KeyID,
			B2KeyCanDelete:   prov.DeleteCapable,
			KitKeyIsWriteKey: prov.RestoreKey.KeyID == prov.ApplianceKey.KeyID,
		}, state.GenSecrets{
			B2AppKey:     prov.ApplianceKey.Key,
			RestoreKeyID: prov.RestoreKey.KeyID,
			RestoreKey:   prov.RestoreKey.Key,
		}
}

// issueGeneration appends a new generation behind the activation gate:
// fresh passphrase, fresh six-word code, fresh B2 prefix (gen<N>), the B2
// wiring build returns, gate back to kit-issued. The ACTIVE generation
// keeps receiving backups until the new kit is confirmed (D-4).
//
// A pending (unconfirmed) generation either blocks (supersede=false — the
// annual rotation never stacks) or is replaced (supersede=true — setup,
// B2 change, start over). A replaced pending generation never received a
// byte (backups only go to confirmed generations), so dropping its
// secrets loses nothing; its number is never reused, so a kit already
// printed for it cannot be mistaken for the new one.
func (e *Engine) issueGeneration(build func(*state.State, *state.Secrets) (state.Generation, state.GenSecrets, error), supersede bool, extra func(*state.State)) (int, error) {
	pass := kit.NewPassphrase()
	code := kit.NewVerificationCode()
	now := time.Now().UTC()
	var number int
	err := e.Store.Mutate(func(st *state.State, sec *state.Secrets) error {
		next := 1
		if last := st.CurrentGeneration(); last != nil {
			next = last.Number + 1
			if last.KitConfirmedAt.IsZero() {
				if !supersede {
					return fmt.Errorf("generation %d is already pending confirmation", last.Number)
				}
				sec.DropGen(last.Number)
				st.Generations = st.Generations[:len(st.Generations)-1]
			}
		}
		gen, gs, err := build(st, sec)
		if err != nil {
			return err
		}
		gen.Number = next
		gen.CreatedAt = now
		gen.KitConfirmedAt, gen.RetiredAt, gen.KitStale, gen.B2KeyChangedAt = time.Time{}, time.Time{}, false, time.Time{}
		gen.B2Prefix = ""
		if gen.B2Bucket != "" {
			gen.B2Prefix = fmt.Sprintf("gen%d", next)
			sec.SetGen(next, gs)
		}
		st.Generations = append(st.Generations, gen)
		st.VerificationCode = code
		st.Gate = state.GateKitIssued
		sec.Passphrases[fmt.Sprint(next)] = pass
		if extra != nil {
			extra(st)
		}
		number = next
		return nil
	})
	return number, err
}

// applianceID resolves the ID printed on the Recovery Kit: the caller's
// value (appliance mode passes the licensing ID), else the installer env,
// else a generated one — the standalone UI asks the operator for nothing
// (design rule 1), but a kit must never print a blank ID.
func applianceID(fromInput string) string {
	if v := strings.TrimSpace(fromInput); v != "" {
		return v
	}
	if v := strings.TrimSpace(os.Getenv("VIBE_BACKUP_APPLIANCE_ID")); v != "" {
		return v
	}
	b := make([]byte, 4)
	rand.Read(b)
	return "vb-" + hex.EncodeToString(b)
}

// KitData assembles the printable kit for the generation awaiting
// confirmation (or, during annual re-confirmation, the active one).
func (e *Engine) KitData() (*kit.Data, error) {
	st := e.Store.View()
	sec := e.Store.SecretsView()
	if len(st.Generations) == 0 {
		return nil, fmt.Errorf("kit: setup has not run")
	}
	gen := st.Generations[len(st.Generations)-1]
	pass := sec.Passphrases[fmt.Sprint(gen.Number)]
	if pass == "" {
		return nil, fmt.Errorf("kit: no passphrase stored for generation %d", gen.Number)
	}
	d := &kit.Data{
		FirmName:     st.FirmName,
		ApplianceID:  st.ApplianceID,
		Generation:   gen.Number,
		IssuedDate:   gen.CreatedAt.Format("2006-01-02"),
		Passphrase:   pass,
		B2Bucket:     gen.B2Bucket,
		B2Prefix:     gen.B2Prefix,
		RestoreKeyID: sec.Gen(gen.Number).RestoreKeyID,
		RestoreKey:   sec.Gen(gen.Number).RestoreKey,
		Verification: st.VerificationCode,
	}
	if gen.B2Bucket == "" {
		d.LocalOnly = true
	}
	return d, nil
}

// ConfirmKit is the activation gate (BK-6): the operator proves the kit
// left the screen and reached paper (or a safe) by typing the six words.
func (e *Engine) ConfirmKit(typedCode string, custodians []string) error {
	return e.Store.Mutate(func(st *state.State, sec *state.Secrets) error {
		if st.Gate == state.GateUnconfigured {
			return fmt.Errorf("confirm: setup has not run")
		}
		if !kit.CodeMatches(st.VerificationCode, typedCode) {
			return fmt.Errorf("confirm: that is not the activation code printed on the kit — check the six words and try again")
		}
		now := time.Now().UTC()
		cur := &st.Generations[len(st.Generations)-1]
		cur.KitConfirmedAt = now
		// Retire every earlier generation the moment its successor is live
		// (D-4): from here they only expire. Their passphrases and B2 keys
		// stay in secrets until they fully expire, so restores within the
		// 90-day window work with each generation's own credentials.
		for i := 0; i < len(st.Generations)-1; i++ {
			g := &st.Generations[i]
			if !g.KitConfirmedAt.IsZero() && g.RetiredAt.IsZero() {
				g.RetiredAt = now
			}
		}
		st.Gate = state.GateActive
		for _, c := range custodians {
			if strings.TrimSpace(c) != "" {
				st.Custodians = append(st.Custodians, state.Custodian{Name: strings.TrimSpace(c), RecordedAt: now})
			}
		}
		return nil
	})
}

// RotationDue reports whether the active generation is older than 12
// months (D-4) — or was flagged for off-cycle rotation.
func RotationDue(st *state.State, now time.Time) bool {
	gen := activeGeneration(st)
	if gen == nil {
		return false
	}
	// A pending (unconfirmed) newer generation means rotation already
	// started; don't stack another.
	if st.Generations[len(st.Generations)-1].Number != gen.Number {
		return false
	}
	return now.Sub(gen.CreatedAt) >= 365*24*time.Hour
}

// Rotate begins generation N+1 (BK-7a): fresh passphrase, fresh prefix in
// the same bucket with the same keys, new kit through the same activation
// gate. The old generation keeps receiving backups until the new kit is
// confirmed, so a procrastinating operator degrades nothing.
func (e *Engine) Rotate(ctx context.Context) error {
	_, err := e.issueGeneration(func(st *state.State, sec *state.Secrets) (state.Generation, state.GenSecrets, error) {
		cur := activeGeneration(st)
		if cur == nil {
			return state.Generation{}, state.GenSecrets{}, fmt.Errorf("rotate: no active generation")
		}
		return cloneForNewKit(cur, sec.Gen(cur.Number))
	}, false, nil)
	if err != nil {
		if strings.Contains(err.Error(), "pending") {
			return fmt.Errorf("rotate: %w", err)
		}
		return err
	}
	e.Evidence("rotation-issued", true, "new generation kit issued; awaiting confirmation")
	return nil
}

// cloneB2 copies a generation's B2 wiring (not its lifecycle fields).
func cloneB2(g *state.Generation) state.Generation {
	return state.Generation{
		B2Bucket:         g.B2Bucket,
		B2AccountID:      g.B2AccountID,
		B2KeyID:          g.B2KeyID,
		B2KeyCanDelete:   g.B2KeyCanDelete,
		B2Off:            g.B2Off,
		KitKeyIsWriteKey: g.KitKeyIsWriteKey,
	}
}

// cloneForNewKit prepares a new kit in the same bucket with the same keys
// (annual rotation, start over "keep"). The new kit must print a key that
// works TODAY: where the kit key is the write key (existing-bucket setups)
// it prints the CURRENT write key, not one a swap replaced. A separate
// read-only restore key that Backblaze has rejected can't be repaired by
// cloning, so that is refused with the fix.
func cloneForNewKit(cur *state.Generation, gs state.GenSecrets) (state.Generation, state.GenSecrets, error) {
	g := cloneB2(cur)
	if cur.HasB2() && cur.KitKeyIsWriteKey {
		gs.RestoreKeyID, gs.RestoreKey = cur.B2KeyID, gs.B2AppKey
	} else if cur.KitStale {
		return state.Generation{}, state.GenSecrets{}, fmt.Errorf("the restore key printed on the current kit no longer works — issue the new kit with a working key (Backblaze B2 section → \"Issue a new Recovery Kit\")")
	}
	return g, gs, nil
}

// ExpireOldPassphrases drops passphrases AND B2 keys for generations
// retired more than RetentionDays+30 ago — their repositories are empty by
// then (D-5). This is the only place an active-or-retired generation's
// secrets are ever removed.
func (e *Engine) ExpireOldPassphrases(now time.Time) error {
	st := e.Store.View()
	sec := e.Store.SecretsView()
	due := false
	for _, g := range st.Generations {
		n := fmt.Sprint(g.Number)
		_, hasPass := sec.Passphrases[n]
		_, hasKeys := sec.Gens[n]
		if Expired(&g, now) && (hasPass || hasKeys) {
			due = true
		}
	}
	if !due {
		return nil
	}
	return e.Store.Mutate(func(st *state.State, sec *state.Secrets) error {
		for _, g := range st.Generations {
			if Expired(&g, now) {
				sec.DropGen(g.Number)
			}
		}
		return nil
	})
}

// Expired reports whether a retired generation is past its restore window.
func Expired(g *state.Generation, now time.Time) bool {
	return !g.RetiredAt.IsZero() && now.Sub(g.RetiredAt) > (b2RetentionDays+30)*24*time.Hour
}

// ExpiresAt is when a retired generation leaves its restore window.
func ExpiresAt(g *state.Generation) time.Time {
	if g.RetiredAt.IsZero() {
		return time.Time{}
	}
	return g.RetiredAt.Add((b2RetentionDays + 30) * 24 * time.Hour)
}

const b2RetentionDays = 90
