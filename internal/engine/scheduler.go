package engine

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/KisaesDevLab/Vibe-Backup/internal/b2"
	"github.com/KisaesDevLab/Vibe-Backup/internal/state"
)

// Schedule runs the calendar. Defaults come from the installer env; since
// 2026-12-06 the operator may override the backup time and drill day in
// the UI (state.json). The effective calendar is re-read on every tick,
// so edits apply without a restart:
//
//   - daily backup at the effective backup time, firm-local
//   - monthly restore drill on the effective day at 03:00
//   - daily generation-rotation check (annual rollover, D-4)
//   - B2 account health probe every 6 hours (BK-11)
//
// It ticks every 30s and uses recorded history to fire once per due
// window, so restarts don't double-run and missed windows (host asleep)
// fire on the next tick.
func (e *Engine) Schedule(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			e.tick(ctx, time.Now())
		}
	}
}

func (e *Engine) tick(ctx context.Context, now time.Time) {
	st := e.Store.View()
	if ActiveGeneration(&st) == nil {
		return // nothing runs before first activation
	}
	local := now.In(e.Cfg.Location)
	sched := e.EffectiveSchedule()

	// Daily backup. A window that was already past when the operator
	// changed the schedule doesn't fire — moving 01:30 to 10:00 at 14:00
	// means tomorrow at 10:00, not "right now".
	if backupDue(&st, sched, local) {
		log.Printf("scheduler: daily backup window (%s) — running", sched.BackupAt)
		if _, err := e.RunBackup(ctx); err != nil {
			log.Printf("scheduler: backup failed: %v", err)
		}
	}

	// Monthly drill.
	if drillDue(&st, sched, local) {
		log.Printf("scheduler: monthly drill window — running")
		rec := e.RunDrill(ctx)
		if !rec.OK {
			log.Printf("scheduler: DRILL FAILED: %s", rec.Error)
		}
	}

	// Rotation check, once a day is plenty — piggyback on the hour.
	if local.Minute() == 0 && RotationDue(&st, now) {
		log.Printf("scheduler: generation is 12 months old — issuing rotation kit")
		if err := e.Rotate(ctx); err != nil {
			log.Printf("scheduler: rotation: %v", err)
		}
	}

	// B2 health, every 6h — the active generation's write key.
	if g := ActiveGeneration(&st); g.HasB2() && !g.B2Off && now.Sub(st.LastB2HealthOK) > 6*time.Hour && now.Sub(st.LastB2HealthCheck) > 15*time.Minute {
		e.CheckB2Health(ctx)
	}

	// Silence watchdog (BK-11): the alert email for "backups have gone
	// quiet" — fires when the daily failure alert couldn't (process
	// wedged, scheduler starved, clock chaos), and repeats daily via the
	// alert cooldown until backups are healthy again.
	if silenceAlertDue(&st, 26*time.Hour, now) {
		e.Alert("backup-silence", "Vibe Backup: no completed backup in over 26 hours",
			"The appliance has not completed a backup in more than a day.\n\nIf the appliance is running, open the console's Backup page — it will name the problem. If the appliance is off or unreachable, that is the problem.")
	}

	// Housekeeping.
	e.ExpireOldPassphrases(now)
}

// CheckB2Health probes the account with the ACTIVE generation's own write
// key and stores the classification.
func (e *Engine) CheckB2Health(ctx context.Context) {
	st := e.Store.View()
	sec := e.Store.SecretsView()
	g := ActiveGeneration(&st)
	if !g.HasB2() || g.B2KeyID == "" {
		return
	}
	gs := sec.Gen(g.Number)
	h := b2.New(e.Cfg.B2API).CheckHealth(ctx, g.B2KeyID, gs.B2AppKey)

	// The printed kit's restore key: a firm that deletes it in Backblaze
	// (no key swap here) would otherwise learn only in a disaster that the
	// paper kit can't reach B2. Only Backblaze refusing the kit key's own
	// sign-in (401) marks the kit stale — an outage, a suspended account or
	// a refused later call says nothing about the key itself, and a stale
	// flag only clears by printing a new kit.
	kitRejected := false
	if gs.RestoreKeyID != "" && !g.KitConfirmedAt.IsZero() && !g.KitStale {
		kitRejected = b2.KeyRejected(b2.New(e.Cfg.B2API).Authorize(ctx, gs.RestoreKeyID, gs.RestoreKey))
	}

	e.Store.Mutate(func(st *state.State, _ *state.Secrets) error {
		st.LastB2HealthCheck = time.Now().UTC()
		if h.OK {
			st.LastB2HealthOK = time.Now().UTC()
			st.LastB2HealthProblem = ""
		} else {
			st.LastB2HealthProblem = h.Problem
		}
		if kitRejected {
			if cur := st.Generation(g.Number); cur != nil {
				cur.KitStale = true
			}
		}
		return nil
	})
	if kitRejected {
		e.Evidence("kit-key-rejected", false, fmt.Sprintf("generation %d: Backblaze rejects the restore key printed on the Recovery Kit (%s)", g.Number, gs.RestoreKeyID))
		e.Alert("kit-stale", "Vibe Backup: your printed Recovery Kit no longer works",
			"Backblaze rejects the key printed on your Recovery Kit — it was probably deleted in the Backblaze console. Backups still run, but the paper kit can no longer restore from Backblaze after a disaster.\n\nFix: open the console's Backup page, Backblaze B2 section, issue a new Recovery Kit, print it, and confirm it with its six-word code.")
	}
	if !h.OK {
		e.Evidence("b2-health", false, h.Problem+": "+h.Detail)
		switch h.Problem {
		case "suspended":
			e.Alert("b2-suspended", "Vibe Backup: your Backblaze account appears SUSPENDED",
				"Off-site backups are failing because the firm's Backblaze account is not accepting uploads — usually an expired payment card.\n\nFix: log in at backblaze.com and update the payment method. Backups resume automatically.")
		case "unauthorized":
			e.Alert("b2-unauthorized", "Vibe Backup: the Backblaze key was rejected",
				"The appliance's storage key was refused by Backblaze — it may have been revoked in the Backblaze console.\n\nOff-site backups are stopped until this is fixed; local backups continue if configured. Fix: open the console's Backup page, Backblaze B2 section, and enter a replacement key.")
		}
	}
}

// backupDue: today's window has passed, it was not already past when the
// schedule was last changed, and no attempt has been made since it opened.
func backupDue(st *state.State, sched EffectiveSchedule, local time.Time) bool {
	due, ok := parseDaily(sched.BackupAt, local)
	if !ok || !local.After(due) || due.Before(sched.ChangedAt) {
		return false
	}
	last, has := lastAttempt(st.LastBackups)
	return !has || last.Before(due)
}

// drillDue: the same rule for this month's drill day at 03:00.
func drillDue(st *state.State, sched EffectiveSchedule, local time.Time) bool {
	due := time.Date(local.Year(), local.Month(), clampDrillDay(sched.DrillDay), 3, 0, 0, 0, local.Location())
	if !local.After(due) || due.Before(sched.ChangedAt) {
		return false
	}
	last, has := lastDrillAttempt(st.LastDrills)
	return !has || last.Before(due)
}

func parseDaily(hhmm string, local time.Time) (time.Time, bool) {
	t, err := time.Parse("15:04", hhmm)
	if err != nil {
		return time.Time{}, false
	}
	return time.Date(local.Year(), local.Month(), local.Day(), t.Hour(), t.Minute(), 0, 0, local.Location()), true
}

func lastAttempt(runs []state.RunRecord) (time.Time, bool) {
	if len(runs) == 0 {
		return time.Time{}, false
	}
	return runs[len(runs)-1].At, true
}

func lastDrillAttempt(drills []state.DrillRecord) (time.Time, bool) {
	if len(drills) == 0 {
		return time.Time{}, false
	}
	return drills[len(drills)-1].At, true
}
