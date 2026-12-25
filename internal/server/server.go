// Package server is the self-contained UI + API of BK-10. In appliance
// mode the console proxies to it (BK-10a) and proves itself with a key
// (access.go); standalone it sits behind whatever ingress the deployment
// uses. It signs nobody in itself — never expose it directly to a network without an
// authenticating proxy in front (documented in docs/operator-quickstart.md).
package server

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"log"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/KisaesDevLab/Vibe-Backup/internal/engine"
	"github.com/KisaesDevLab/Vibe-Backup/internal/health"
	"github.com/KisaesDevLab/Vibe-Backup/internal/kit"
	"github.com/KisaesDevLab/Vibe-Backup/internal/state"
)

//go:embed static
var staticFS embed.FS

type Server struct {
	Engine  *engine.Engine
	Version string
	// ConsoleKey, when set, is needed for everything but the health check.
	ConsoleKey string

	// busy serializes long operations: one backup/drill/restore at a time.
	busy sync.Mutex
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /api/ping", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /api/health", s.handleHealth)
	mux.HandleFunc("GET /api/status", s.handleStatus)
	mux.HandleFunc("POST /api/setup", s.handleSetup)
	mux.HandleFunc("GET /api/kit.pdf", s.handleKitPDF)
	mux.HandleFunc("POST /api/kit/confirm", s.handleKitConfirm)
	mux.HandleFunc("POST /api/notify/email", s.handleNotifyEmail)
	mux.HandleFunc("POST /api/notify/test", s.handleNotifyTest)
	mux.HandleFunc("POST /api/backup/run", s.handleBackupRun)
	mux.HandleFunc("POST /api/drill/run", s.handleDrillRun)
	mux.HandleFunc("GET /api/snapshots", s.handleSnapshots)
	mux.HandleFunc("GET /api/restore/file", s.handleRestoreFile)
	mux.HandleFunc("POST /api/restore/module", s.handleRestoreModule)
	mux.HandleFunc("GET /api/evidence", s.handleEvidence)
	// Post-setup management (owner decision 2026-12-06).
	mux.HandleFunc("POST /api/b2/test", s.handleB2Test)
	mux.HandleFunc("POST /api/b2/change", s.handleB2Change)
	mux.HandleFunc("POST /api/targets/local", s.handleTargetLocal)
	mux.HandleFunc("POST /api/targets/b2", s.handleTargetB2)
	mux.HandleFunc("POST /api/schedule", s.handleSchedule)
	mux.HandleFunc("POST /api/start-over", s.handleStartOver)

	sub, _ := fs.Sub(staticFS, "static")
	mux.Handle("GET /", http.FileServerFS(sub))
	return s.guard(jsonOnlyPOST(mux))
}

// b2RetentionDays is fixed by compliance-mode Object Lock (D-3/D-5).
const b2RetentionDays = 90

// jsonOnlyPOST refuses a POST unless it says it carries JSON. A page on
// another site can make a browser send a form POST (text/plain bodies can
// be shaped into valid JSON) but cannot set Content-Type: application/json
// without a CORS preflight, which this server never answers. The UI sends
// the header on every call. Defence in depth: the appliance console also
// refuses cross-site requests before proxying here.
func jsonOnlyPOST(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
			if ct != "application/json" {
				jsonErr(w, http.StatusUnsupportedMediaType, fmt.Errorf("send this request with Content-Type: application/json"))
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func jsonOut(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func jsonErr(w http.ResponseWriter, code int, err error) {
	jsonOut(w, code, map[string]string{"error": err.Error()})
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	jsonOut(w, 200, map[string]string{"status": "ok", "version": s.Version})
}

func (s *Server) handleStatus(w http.ResponseWriter, _ *http.Request) {
	jsonOut(w, 200, s.status())
}

// status assembles GET /api/status. It must never carry a secret: no
// application key, restore key, or passphrase — key IDs only.
func (s *Server) status() map[string]any {
	st := s.Engine.Store.View()
	lt := s.Engine.LocalTarget()
	hs := health.Evaluate(st, lt.Enabled, time.Now())
	if lt.Enabled && lt.SameDiskAsState {
		// Not a health problem (it still protects against mistakes), so no
		// level change — just say what the copy does not protect against.
		hs.Warnings = append(hs.Warnings, "The local backup folder is on the appliance's own disk (no separate drive is mounted there). It helps undo mistakes, but if this disk fails the local copy is lost with it. Mount a USB drive or NAS share at the local folder to fix this.")
	}
	out := map[string]any{
		"health":     hs,
		"firmName":   st.FirmName,
		"gate":       st.Gate,
		"custodians": st.Custodians,
		"backups":    tail(st.LastBackups, 10),
		"drills":     tailDrills(st.LastDrills, 6),
	}
	out["applianceId"] = st.ApplianceID
	out["notify"] = map[string]any{
		"email":          st.NotifyEmail,
		"mailerReady":    s.Engine.Notify != nil,
		"pingConfigured": s.Engine.Cfg.PingURL != "",
	}
	out["b2"] = b2Status(&st)
	out["targets"] = targetsStatus(&st, lt)
	out["schedule"] = map[string]any{
		"effective":       s.Engine.EffectiveSchedule(),
		"defaults":        s.Engine.DefaultSchedule(),
		"b2RetentionNote": "Backblaze copies are kept 90 days and can't be shortened: compliance-mode Object Lock is what stops ransomware or a stolen key from deleting them.",
	}
	out["generations"] = generationsStatus(&st)
	return out
}

func b2Status(st *state.State) map[string]any {
	out := map[string]any{"configured": false, "retentionDays": b2RetentionDays}
	gen := engine.ActiveGeneration(st)
	if gen.HasB2() {
		out["configured"] = true
		out["bucket"] = gen.B2Bucket
		out["prefix"] = gen.B2Prefix
		out["keyId"] = gen.B2KeyID
		out["accountId"] = gen.B2AccountID
		out["keyCanDelete"] = gen.B2KeyCanDelete
		out["keyChangedAt"] = gen.B2KeyChangedAt
		out["off"] = gen.B2Off
		out["kitStale"] = gen.KitStale
	}
	out["lastHealthOk"] = st.LastB2HealthOK
	out["lastHealthProblem"] = st.LastB2HealthProblem
	if last := st.CurrentGeneration(); last != nil && last.KitConfirmedAt.IsZero() && (gen == nil || last.Number != gen.Number) {
		out["pending"] = map[string]any{"generation": last.Number, "bucket": last.B2Bucket, "keyId": last.B2KeyID}
	}
	changes := st.B2Changes
	if len(changes) > 5 {
		changes = changes[len(changes)-5:]
	}
	out["changes"] = changes
	return out
}

func targetsStatus(st *state.State, lt engine.LocalTargetInfo) map[string]any {
	lastOK := map[string]time.Time{}
	for _, r := range st.LastBackups {
		if !r.OK {
			continue
		}
		for _, d := range r.Destinations {
			lastOK[d] = r.At
		}
	}
	gen := engine.ActiveGeneration(st)
	return map[string]any{
		"local": map[string]any{
			"enabled": lt.Enabled, "available": lt.Available, "path": lt.Path, "source": lt.Source,
			"sameDiskAsState": lt.SameDiskAsState,
			"lastSuccess":     lastOK["local"],
		},
		"b2": map[string]any{
			"enabled":     gen.HasB2() && !gen.B2Off,
			"configured":  gen.HasB2(),
			"lastSuccess": lastOK["b2"],
		},
		"noOffsitePhrase": engine.NoOffsitePhrase,
		"startOverPhrase": engine.StartOverPhrase,
	}
}

func generationsStatus(st *state.State) []map[string]any {
	now := time.Now()
	var out []map[string]any
	for i := len(st.Generations) - 1; i >= 0; i-- {
		g := st.Generations[i]
		status := "pending"
		switch {
		case engine.Expired(&g, now):
			status = "expired"
		case !g.RetiredAt.IsZero():
			status = "retired"
		case !g.KitConfirmedAt.IsZero():
			status = "active"
		}
		out = append(out, map[string]any{
			"number": g.Number, "status": status, "createdAt": g.CreatedAt,
			"kitConfirmedAt": g.KitConfirmedAt, "retiredAt": g.RetiredAt, "expiresAt": engine.ExpiresAt(&g),
			"bucket": g.B2Bucket, "prefix": g.B2Prefix, "keyId": g.B2KeyID,
			"restorable": status == "active" || status == "retired",
		})
	}
	return out
}

func (s *Server) handleSetup(w http.ResponseWriter, r *http.Request) {
	var in struct {
		FirmName    string `json:"firmName"`
		ApplianceID string `json:"applianceId"`
		B2KeyID     string `json:"b2KeyId"`
		B2Key       string `json:"b2Key"`
		B2Bucket    string `json:"b2Bucket"`
		AllowDelete bool   `json:"b2AllowDelete"`
		NotifyEmail string `json:"notifyEmail"`
		Local       *bool  `json:"local"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		jsonErr(w, 400, err)
		return
	}
	err := s.Engine.Setup(r.Context(), engine.SetupInput{
		Local:         in.Local,
		FirmName:      in.FirmName,
		ApplianceID:   in.ApplianceID,
		B2MasterKeyID: in.B2KeyID,
		B2MasterKey:   in.B2Key,
		B2Bucket:      in.B2Bucket,
		B2KeyID:       in.B2KeyID,
		B2Key:         in.B2Key,
		B2AllowDelete: in.AllowDelete,
		NotifyEmail:   in.NotifyEmail,
		B2APIBase:     s.Engine.Cfg.B2API,
	})
	if err != nil {
		jsonErr(w, 400, err)
		return
	}
	jsonOut(w, 200, map[string]string{"next": "download the Recovery Kit at /api/kit.pdf, then confirm its activation code"})
}

func (s *Server) handleKitPDF(w http.ResponseWriter, _ *http.Request) {
	st := s.Engine.Store.View()
	// The kit downloads while a kit awaits confirmation (first setup or
	// rotation). Once active, re-download requires an explicit rotation —
	// the PDF is the master key and doesn't hang around as a casual file.
	if st.Gate != state.GateKitIssued {
		jsonErr(w, 403, fmt.Errorf("no kit is awaiting confirmation; the kit is only downloadable during activation (issue a rotation to re-key)"))
		return
	}
	d, err := s.Engine.KitData()
	if err != nil {
		jsonErr(w, 500, err)
		return
	}
	pdf, err := kit.RenderPDF(d)
	if err != nil {
		jsonErr(w, 500, err)
		return
	}
	w.Header().Set("Content-Type", "application/pdf")
	// The kit holds the master key: never let a browser or proxy keep a copy.
	w.Header().Set("Cache-Control", "no-store, private")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=vibe-recovery-kit-gen%d.pdf", d.Generation))
	w.Write(pdf)
}

func (s *Server) handleKitConfirm(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Code       string   `json:"code"`
		Custodians []string `json:"custodians"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		jsonErr(w, 400, err)
		return
	}
	if err := s.Engine.ConfirmKit(in.Code, in.Custodians); err != nil {
		jsonErr(w, 400, err)
		return
	}
	s.Engine.Evidence("kit-confirmed", true, "activation gate passed")
	jsonOut(w, 200, map[string]string{"status": "active"})
}

func (s *Server) handleNotifyEmail(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Email string `json:"email"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		jsonErr(w, 400, err)
		return
	}
	email := strings.TrimSpace(in.Email)
	if email != "" && (!strings.Contains(email, "@") || strings.ContainsAny(email, " \r\n")) {
		jsonErr(w, 400, fmt.Errorf("that doesn't look like an email address"))
		return
	}
	err := s.Engine.Store.Mutate(func(st *state.State, _ *state.Secrets) error {
		st.NotifyEmail = email
		return nil
	})
	if err != nil {
		jsonErr(w, 500, err)
		return
	}
	jsonOut(w, 200, map[string]string{"email": email})
}

// handleNotifyTest sends a test alert immediately (no cooldown) so the
// operator can prove the pipeline before they need it.
func (s *Server) handleNotifyTest(w http.ResponseWriter, r *http.Request) {
	st := s.Engine.Store.View()
	if s.Engine.Notify == nil {
		jsonErr(w, 400, fmt.Errorf("no mail server is configured on this appliance (VIBE_BACKUP_SMTP_HOST) — ask whoever installed Vibe to set one, or rely on the console and dead-man ping"))
		return
	}
	if st.NotifyEmail == "" {
		jsonErr(w, 400, fmt.Errorf("set a notification email first"))
		return
	}
	err := s.Engine.Notify.Send(st.NotifyEmail, "Vibe Backup: test alert",
		"This is a test of Vibe Backup's failure alerts. If you are reading it, alerts for failed backups, failed restore drills, and Backblaze account problems will reach this address.\n\nNothing is wrong.")
	if err != nil {
		jsonErr(w, 500, fmt.Errorf("test email failed: %w", err))
		return
	}
	s.Engine.Evidence("alert-email-test", true, st.NotifyEmail)
	jsonOut(w, 200, map[string]string{"sent": st.NotifyEmail})
}

func (s *Server) handleBackupRun(w http.ResponseWriter, r *http.Request) {
	if !s.busy.TryLock() {
		jsonErr(w, 409, fmt.Errorf("another backup, drill, or restore is already running"))
		return
	}
	defer s.busy.Unlock()
	rec, err := s.Engine.RunBackup(r.Context())
	if err != nil {
		jsonErr(w, 500, err)
		return
	}
	jsonOut(w, 200, rec)
}

func (s *Server) handleDrillRun(w http.ResponseWriter, r *http.Request) {
	if !s.busy.TryLock() {
		jsonErr(w, 409, fmt.Errorf("another backup, drill, or restore is already running"))
		return
	}
	defer s.busy.Unlock()
	rec := s.Engine.RunDrill(r.Context())
	code := 200
	if !rec.OK {
		code = 500
	}
	jsonOut(w, code, rec)
}

func (s *Server) handleSnapshots(w http.ResponseWriter, r *http.Request) {
	snaps, err := s.Engine.ListSnapshots(r.Context(), genParam(r.URL.Query().Get("generation")))
	if err != nil {
		jsonErr(w, 500, err)
		return
	}
	jsonOut(w, 200, snaps)
}

func (s *Server) handleRestoreFile(w http.ResponseWriter, r *http.Request) {
	snap := r.URL.Query().Get("snapshot")
	path := r.URL.Query().Get("path")
	if snap == "" || path == "" {
		jsonErr(w, 400, fmt.Errorf("snapshot and path are required"))
		return
	}
	data, err := s.Engine.RestoreFile(r.Context(), genParam(r.URL.Query().Get("generation")), snap, path)
	if err != nil {
		jsonErr(w, 500, err)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", "attachment; filename="+filepath.Base(path))
	w.Write(data)
}

func (s *Server) handleRestoreModule(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Snapshot string `json:"snapshot"`
		Module   string `json:"module"`
		// Confirm must equal the module name, typed by a human (§6 T1).
		Confirm string `json:"confirm"`
		// Generation to restore from; 0 = active.
		Generation int `json:"generation"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		jsonErr(w, 400, err)
		return
	}
	if strings.TrimSpace(in.Confirm) != in.Module || in.Module == "" {
		jsonErr(w, 400, fmt.Errorf("type the module name exactly (%q) to confirm this restore — it will replace the module's current data", in.Module))
		return
	}
	if !s.busy.TryLock() {
		jsonErr(w, 409, fmt.Errorf("another backup, drill, or restore is already running"))
		return
	}
	defer s.busy.Unlock()
	res, err := s.Engine.RestoreModule(r.Context(), in.Generation, in.Snapshot, in.Module)
	if err != nil {
		jsonErr(w, 500, err)
		return
	}
	jsonOut(w, 200, res)
}

func (s *Server) handleEvidence(w http.ResponseWriter, _ *http.Request) {
	raw, err := os.ReadFile(filepath.Join(s.Engine.Cfg.StateDir, "evidence.jsonl"))
	if err != nil {
		jsonOut(w, 200, []any{})
		return
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) > 200 {
		lines = lines[len(lines)-200:]
	}
	var out []json.RawMessage
	for _, l := range lines {
		if strings.TrimSpace(l) != "" {
			out = append(out, json.RawMessage(l))
		}
	}
	jsonOut(w, 200, out)
}

// genParam parses ?generation=N (empty/invalid = 0 = active).
func genParam(v string) int {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// b2Body is the shared JSON shape for B2 test/change/start-over.
type b2Body struct {
	// Mode: "key-only" | "new-generation" (change); "existing" |
	// "provision" | "keep" | "none" (start over); test accepts all.
	Mode        string `json:"mode"`
	Bucket      string `json:"b2Bucket"`
	KeyID       string `json:"b2KeyId"`
	Key         string `json:"b2Key"`
	AllowDelete bool   `json:"b2AllowDelete"`
}

// input maps the body to an engine B2Input. For new-generation the bucket
// decides: a name means existing-bucket adoption, none means a master key
// that provisions a new locked bucket (the same rule as setup).
func (b b2Body) input() engine.B2Input {
	in := engine.B2Input{Mode: b.Mode, Bucket: strings.TrimSpace(b.Bucket), KeyID: b.KeyID, Key: b.Key, AllowDelete: b.AllowDelete}
	if b.Mode == "new-generation" || b.Mode == "new-bucket" {
		in.Mode = engine.B2ModeProvision
		if in.Bucket != "" {
			in.Mode = engine.B2ModeExisting
		}
	}
	return in
}

func (s *Server) handleB2Test(w http.ResponseWriter, r *http.Request) {
	var in b2Body
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		jsonErr(w, 400, err)
		return
	}
	res, err := s.Engine.TestB2(r.Context(), in.input())
	if err != nil {
		jsonErr(w, 400, err)
		return
	}
	jsonOut(w, 200, res)
}

func (s *Server) handleB2Change(w http.ResponseWriter, r *http.Request) {
	var in b2Body
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		jsonErr(w, 400, err)
		return
	}
	switch in.Mode {
	case "key-only":
		res, err := s.Engine.ChangeB2Key(r.Context(), in.KeyID, in.Key, in.AllowDelete)
		if err != nil {
			jsonErr(w, 400, err)
			return
		}
		jsonOut(w, 200, res)
	case "new-generation", "new-bucket":
		n, err := s.Engine.NewB2Generation(r.Context(), in.input())
		if err != nil {
			jsonErr(w, 400, err)
			return
		}
		jsonOut(w, 200, map[string]any{"generation": n, "next": "download the new Recovery Kit, print it, and type its activation code; backups continue on the current generation until then"})
	default:
		jsonErr(w, 400, fmt.Errorf("mode must be \"key-only\" or \"new-generation\""))
	}
}

func (s *Server) handleTargetLocal(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		jsonErr(w, 400, err)
		return
	}
	// Turning local on runs restic init — don't race a backup.
	if !s.busy.TryLock() {
		jsonErr(w, 409, fmt.Errorf("a backup, drill, or restore is running — try again when it finishes"))
		return
	}
	defer s.busy.Unlock()
	if err := s.Engine.SetLocal(r.Context(), in.Enabled); err != nil {
		jsonErr(w, 400, err)
		return
	}
	jsonOut(w, 200, map[string]bool{"enabled": in.Enabled})
}

func (s *Server) handleTargetB2(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Enabled bool   `json:"enabled"`
		Confirm string `json:"confirm"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		jsonErr(w, 400, err)
		return
	}
	if err := s.Engine.SetB2Enabled(in.Enabled, in.Confirm); err != nil {
		jsonErr(w, 400, err)
		return
	}
	jsonOut(w, 200, map[string]bool{"enabled": in.Enabled})
}

func (s *Server) handleSchedule(w http.ResponseWriter, r *http.Request) {
	var in struct {
		BackupAt    string `json:"backupAt"`
		DrillDay    int    `json:"drillDay"`
		KeepDaily   int    `json:"keepDaily"`
		KeepWeekly  int    `json:"keepWeekly"`
		KeepMonthly int    `json:"keepMonthly"`
		Reset       bool   `json:"reset"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		jsonErr(w, 400, err)
		return
	}
	eff, err := s.Engine.SetSchedule(engine.ScheduleInput{BackupAt: in.BackupAt, DrillDay: in.DrillDay,
		KeepDaily: in.KeepDaily, KeepWeekly: in.KeepWeekly, KeepMonthly: in.KeepMonthly, Reset: in.Reset})
	if err != nil {
		jsonErr(w, 400, err)
		return
	}
	jsonOut(w, 200, eff)
}

func (s *Server) handleStartOver(w http.ResponseWriter, r *http.Request) {
	var in struct {
		b2Body
		Confirm          string `json:"confirm"`
		FirmName         string `json:"firmName"`
		NotifyEmail      string `json:"notifyEmail"`
		Local            *bool  `json:"local"`
		ConfirmNoOffsite string `json:"confirmNoOffsite"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		jsonErr(w, 400, err)
		return
	}
	n, err := s.Engine.StartOver(r.Context(), engine.StartOverInput{
		Confirm: in.Confirm, FirmName: in.FirmName, NotifyEmail: in.NotifyEmail,
		B2: in.b2Body.input(), Local: in.Local, ConfirmNoOffsite: in.ConfirmNoOffsite,
	})
	if err != nil {
		jsonErr(w, 400, err)
		return
	}
	jsonOut(w, 200, map[string]any{"generation": n, "next": "download the new Recovery Kit, print it, and type its activation code; backups continue on the current generation until then"})
}

func tail(rs []state.RunRecord, n int) []state.RunRecord {
	if len(rs) > n {
		rs = rs[len(rs)-n:]
	}
	out := make([]state.RunRecord, len(rs))
	copy(out, rs)
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out
}

func tailDrills(rs []state.DrillRecord, n int) []state.DrillRecord {
	if len(rs) > n {
		rs = rs[len(rs)-n:]
	}
	out := make([]state.DrillRecord, len(rs))
	copy(out, rs)
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out
}

// Serve runs until ctx is done.
func Serve(ctx context.Context, addr string, h http.Handler) error {
	srv := &http.Server{Addr: addr, Handler: h}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(shutdownCtx)
	}()
	log.Printf("vibe-backup listening on %s", addr)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		return err
	}
	return nil
}
