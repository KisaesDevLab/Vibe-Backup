package server

import (
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"strings"
	"time"

	"github.com/KisaesDevLab/Vibe-Backup/internal/state"
)

// ConsoleKeyHeader carries the key the appliance's console adds to every
// request it passes on. Not Authorization: that one is the operator's own
// sign-in to the console, which this app must never see.
const ConsoleKeyHeader = "X-Vibe-Console-Key"

// MinKey is the shortest key accepted. A shorter one is a mistake.
const MinKey = 32

// sameKey takes as long for a wrong key as for a right one, whatever its length.
func sameKey(got, want string) bool {
	a, b := sha256.Sum256([]byte(got)), sha256.Sum256([]byte(want))
	return len(want) >= MinKey && subtle.ConstantTimeCompare(a[:], b[:]) == 1
}

// guard lets only the console in. Without a key set it changes nothing, for
// standalone installs behind their own proxy and for appliances from before
// the console had a key. A key that is too short keeps everyone out: the
// backups still run, and nothing is open by mistake.
func (s *Server) guard(next http.Handler) http.Handler {
	if s.ConsoleKey == "" {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The appliance's health probe has no key, and these two say nothing.
		if r.Method == http.MethodGet && (r.URL.Path == "/api/ping" || r.URL.Path == "/api/health") {
			next.ServeHTTP(w, r)
			return
		}
		if !sameKey(r.Header.Get(ConsoleKeyHeader), s.ConsoleKey) {
			jsonOut(w, http.StatusUnauthorized, map[string]string{"error": "Open Vibe Backup from the appliance's console."})
			return
		}
		next.ServeHTTP(w, r)
	})
}

// SummaryHandler serves the few facts Vibe QMS shows beside the firm's
// security plan, and nothing else. It has its own key and its own port, so
// that whoever holds the key cannot reach anything that restores. Dates,
// counts and yes or no only: never a firm's, person's, bucket's or file's name.
func (s *Server) SummaryHandler(key string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/qms-summary", func(w http.ResponseWriter, r *http.Request) {
		got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || !sameKey(got, key) {
			jsonOut(w, http.StatusUnauthorized, map[string]string{"error": "wrong key"})
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		jsonOut(w, 200, map[string]any{
			"app": "backup", "version": s.Version, "contract": 1,
			"at":    time.Now().UTC().Format(time.RFC3339),
			"facts": summaryFacts(s.Engine.Store.View()),
		})
	})
	return mux
}

// summaryFacts always has every field. One with nothing to say is null.
func summaryFacts(st state.State) map[string]any {
	facts := map[string]any{"lastBackupOk": nil, "lastRestoreTest": nil, "keyHolders": len(st.Custodians)}
	local, offsite := false, false
	for i := len(st.LastBackups) - 1; i >= 0; i-- {
		b := st.LastBackups[i]
		if !b.OK {
			continue
		}
		facts["lastBackupOk"] = b.At.UTC().Format(time.RFC3339)
		// Where the last good one went, not what is switched on.
		for _, d := range b.Destinations {
			local, offsite = local || d == "local", offsite || d == "b2"
		}
		break
	}
	facts["copies"] = map[string]bool{"local": local, "offsite": offsite}
	// Setup refuses a bucket without compliance-mode Object Lock (D-3).
	lock := map[string]any{"on": offsite, "days": nil}
	if offsite {
		lock["days"] = b2RetentionDays
	}
	facts["offsiteLocked"] = lock
	if n := len(st.LastDrills); n > 0 {
		d := st.LastDrills[n-1]
		facts["lastRestoreTest"] = map[string]any{"at": d.At.UTC().Format(time.RFC3339), "passed": d.OK}
	}
	return facts
}
