package engine

import (
	"fmt"
	"strings"
	"time"

	"github.com/KisaesDevLab/Vibe-Backup/internal/resticw"
	"github.com/KisaesDevLab/Vibe-Backup/internal/state"
)

// EffectiveSchedule is the calendar and local keep policy in force: the
// operator's overrides from state.json, else the installer/env defaults.
type EffectiveSchedule struct {
	BackupAt    string `json:"backupAt"`
	DrillDay    int    `json:"drillDay"`
	KeepDaily   int    `json:"keepDaily"`
	KeepWeekly  int    `json:"keepWeekly"`
	KeepMonthly int    `json:"keepMonthly"`
	// B2RetentionDays is fixed (D-3/D-5) — shown read-only.
	B2RetentionDays int `json:"b2RetentionDays"`
	// ChangedAt: windows due before this moment don't fire.
	ChangedAt time.Time `json:"changedAt,omitzero"`
}

// Retention is the local GFS policy.
func (s EffectiveSchedule) Retention() resticw.Retention {
	return resticw.Retention{Daily: s.KeepDaily, Weekly: s.KeepWeekly, Monthly: s.KeepMonthly}
}

// DefaultSchedule is what applies with no operator override.
func (e *Engine) DefaultSchedule() EffectiveSchedule {
	at := e.Cfg.BackupAt
	if _, err := time.Parse("15:04", at); err != nil {
		at = "01:30"
	}
	return EffectiveSchedule{
		BackupAt:        at,
		DrillDay:        clampDrillDay(e.Cfg.DrillDay),
		KeepDaily:       resticw.KeepDaily,
		KeepWeekly:      resticw.KeepWeekly,
		KeepMonthly:     resticw.KeepMonthly,
		B2RetentionDays: b2RetentionDays,
	}
}

func clampDrillDay(d int) int {
	if d < 1 {
		return 1
	}
	if d > 28 {
		return 28
	}
	return d
}

// EffectiveSchedule merges state overrides over the defaults. The
// scheduler calls it on every tick, so changes apply without a restart.
func (e *Engine) EffectiveSchedule() EffectiveSchedule {
	s := e.DefaultSchedule()
	o := e.Store.View().Schedule
	if o.BackupAt != "" {
		s.BackupAt = o.BackupAt
	}
	if o.DrillDay != 0 {
		s.DrillDay = clampDrillDay(o.DrillDay)
	}
	if o.KeepDaily != 0 {
		s.KeepDaily = o.KeepDaily
	}
	if o.KeepWeekly != nil {
		s.KeepWeekly = *o.KeepWeekly
	}
	if o.KeepMonthly != nil {
		s.KeepMonthly = *o.KeepMonthly
	}
	s.ChangedAt = o.ChangedAt
	return s
}

// ScheduleInput is the operator's edit. Fields are all required (the UI
// sends the full form); Reset restores every default.
type ScheduleInput struct {
	BackupAt    string
	DrillDay    int
	KeepDaily   int
	KeepWeekly  int
	KeepMonthly int
	Reset       bool
}

// SetSchedule validates and persists the schedule and local keep counts.
// B2 retention is not editable: compliance Object Lock can't be shortened
// and B2 is never pruned (D-3/D-5).
func (e *Engine) SetSchedule(in ScheduleInput) (EffectiveSchedule, error) {
	now := time.Now().UTC()
	if in.Reset {
		err := e.Store.Mutate(func(st *state.State, _ *state.Secrets) error {
			st.Schedule = state.Schedule{ChangedAt: now}
			return nil
		})
		return e.EffectiveSchedule(), err
	}
	at := strings.TrimSpace(in.BackupAt)
	t, err := time.Parse("15:04", at)
	if err != nil {
		return EffectiveSchedule{}, fmt.Errorf("enter the backup time as hours:minutes on a 24-hour clock, like 01:30 or 22:00")
	}
	at = t.Format("15:04")
	if in.DrillDay < 1 || in.DrillDay > 28 {
		return EffectiveSchedule{}, fmt.Errorf("choose a drill day from 1 to 28, so it happens every month")
	}
	if in.KeepDaily < 1 || in.KeepDaily > 365 {
		return EffectiveSchedule{}, fmt.Errorf("keep between 1 and 365 daily local backups")
	}
	if in.KeepWeekly < 0 || in.KeepWeekly > 520 {
		return EffectiveSchedule{}, fmt.Errorf("keep between 0 and 520 weekly local backups")
	}
	if in.KeepMonthly < 0 || in.KeepMonthly > 120 {
		return EffectiveSchedule{}, fmt.Errorf("keep between 0 and 120 monthly local backups")
	}
	w, m := in.KeepWeekly, in.KeepMonthly
	err = e.Store.Mutate(func(st *state.State, _ *state.Secrets) error {
		st.Schedule = state.Schedule{
			BackupAt: at, DrillDay: in.DrillDay,
			KeepDaily: in.KeepDaily, KeepWeekly: &w, KeepMonthly: &m,
			ChangedAt: now,
		}
		return nil
	})
	if err != nil {
		return EffectiveSchedule{}, err
	}
	e.Evidence("schedule-changed", true, fmt.Sprintf("backup %s, drill day %d, local keep %d/%d/%d", at, in.DrillDay, in.KeepDaily, w, m))
	return e.EffectiveSchedule(), nil
}
