// Package config resolves the sidecar's runtime configuration from the
// environment. Every knob has a default; env overrides exist for the
// appliance installer and for tests. Since 2026-12-06 (owner decision,
// QUESTIONS.md) the schedule, local GFS keep counts, and the local/B2
// target switches are ALSO operator-editable in the UI; those overrides
// live in state.json and win over the env defaults here.
package config

import (
	"os"
	"time"
)

// DefaultLocalRepo is where the appliance bind-mounts the local backup
// folder inside the container.
const DefaultLocalRepo = "/var/lib/vibe-backup-local"

type Config struct {
	// Addr is the HTTP listen address for the API/UI.
	Addr string
	// ConsoleKey is what the appliance's console sends with each request.
	// Empty = nobody is asked for it (standalone installs).
	ConsoleKey string
	// SummaryKey turns on the summary for Vibe QMS, on SummaryAddr.
	SummaryKey  string
	SummaryAddr string
	// StateDir holds state.json, secrets, staging, and drill scratch. Must
	// be volume-backed — losing it loses the activation gate and generation
	// bookkeeping (recoverable from the kit, but noisy).
	StateDir string
	// DockerHost is the Docker API endpoint — in production a socket proxy,
	// never the raw socket (see docs/socket-proxy.md for required endpoints).
	DockerHost string
	// LocalRepoDir is the local restic repository path from
	// VIBE_BACKUP_LOCAL_REPO (standalone installs). When set it wins over
	// LocalRepoFixed, and — unless the operator has flipped the switch in
	// the UI — local backups are on.
	LocalRepoDir string
	// LocalRepoFixed is the in-container path the appliance bind-mounts a
	// host folder at. Used when LocalRepoDir is empty; local backups there
	// are off until the operator turns them on.
	LocalRepoFixed string
	// PGContainer is the ParadeDB container name for exec-based dumps.
	PGContainer string
	// ExtraPaths are host paths mounted into the sidecar to capture
	// non-module state: compose file, caddy_data, env files (§3 items 2/3/4/6).
	ExtraPaths []string
	// ApplianceManifest, when set, points at the meta-installer's
	// installed-modules list and enables the appliance-mode cross-check.
	ApplianceManifest string
	// BackupAt is the daily backup time, firm-local ("01:30").
	BackupAt string
	// DrillDay is the day-of-month for the restore drill (default; the
	// operator can override it, clamped to 1-28).
	DrillDay int
	// Location is the firm's timezone.
	Location *time.Location
	// PingURL, when set, receives a GET after every successful backup —
	// the dead-man's-switch outbound signal (BK-11).
	PingURL string
	// B2API overrides the Backblaze endpoint (tests only).
	B2API string
}

func FromEnv() Config {
	loc := time.Local
	if tz := os.Getenv("VIBE_BACKUP_TZ"); tz != "" {
		if l, err := time.LoadLocation(tz); err == nil {
			loc = l
		}
	}
	cfg := Config{
		Addr:              getenv("VIBE_BACKUP_ADDR", ":4000"),
		ConsoleKey:        os.Getenv("VIBE_BACKUP_CONSOLE_KEY"),
		SummaryKey:        os.Getenv("VIBE_BACKUP_SUMMARY_KEY"),
		SummaryAddr:       getenv("VIBE_BACKUP_SUMMARY_ADDR", ":4001"),
		StateDir:          getenv("VIBE_BACKUP_STATE_DIR", "/var/lib/vibe-backup"),
		DockerHost:        getenv("DOCKER_HOST", "unix:///var/run/docker.sock"),
		LocalRepoDir:      os.Getenv("VIBE_BACKUP_LOCAL_REPO"),
		LocalRepoFixed:    DefaultLocalRepo,
		PGContainer:       getenv("VIBE_BACKUP_PG_CONTAINER", "paradedb"),
		ApplianceManifest: os.Getenv("VIBE_BACKUP_APPLIANCE_MANIFEST"),
		BackupAt:          getenv("VIBE_BACKUP_AT", "01:30"),
		DrillDay:          1,
		Location:          loc,
		PingURL:           os.Getenv("VIBE_BACKUP_PING_URL"),
		B2API:             os.Getenv("VIBE_BACKUP_B2_API"),
	}
	if p := os.Getenv("VIBE_BACKUP_EXTRA_PATHS"); p != "" {
		cfg.ExtraPaths = splitNonEmpty(p, ':')
	}
	return cfg
}

func getenv(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func splitNonEmpty(s string, sep rune) []string {
	var out []string
	cur := ""
	for _, r := range s {
		if r == sep {
			if cur != "" {
				out = append(out, cur)
			}
			cur = ""
			continue
		}
		cur += string(r)
	}
	if cur != "" {
		out = append(out, cur)
	}
	return out
}
