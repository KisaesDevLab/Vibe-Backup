package engine

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KisaesDevLab/Vibe-Backup/internal/config"
	"github.com/KisaesDevLab/Vibe-Backup/internal/health"
	"github.com/KisaesDevLab/Vibe-Backup/internal/resticw"
	"github.com/KisaesDevLab/Vibe-Backup/internal/state"
)

// ---- fake Backblaze: stateful keys, buckets, uploads ----

type fakeKey struct {
	secret, account string
	caps            []string
	bucketID        string // restricted to one bucket, like every key the wizard mints
}

type fakeB2 struct {
	mu         sync.Mutex
	srv        *httptest.Server
	keys       map[string]fakeKey
	locked     map[string]bool // bucket name -> Object Lock enabled
	uploads    map[string]bool // file names written
	failUpload bool
	n          int
}

var noDelete = []string{"listBuckets", "listFiles", "readFiles", "writeFiles"}

func newFakeB2(t *testing.T) *fakeB2 {
	t.Helper()
	f := &fakeB2{keys: map[string]fakeKey{}, locked: map[string]bool{}, uploads: map[string]bool{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeB2) addKey(id, secret, account string, caps ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(caps) == 0 {
		caps = noDelete
	}
	f.keys[id] = fakeKey{secret: secret, account: account, caps: caps}
}

func (f *fakeB2) revoke(id string) { f.mu.Lock(); delete(f.keys, id); f.mu.Unlock() }

func (f *fakeB2) setBucket(name string, locked bool) {
	f.mu.Lock()
	f.locked[name] = locked
	f.mu.Unlock()
}

func errJSON(w http.ResponseWriter, code int, c string) {
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]any{"status": code, "code": c, "message": c})
}

func (f *fakeB2) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if strings.HasPrefix(r.URL.Path, "/upload/") {
		if r.Header.Get("Authorization") != "upload-token" || r.Header.Get("X-Bz-Content-Sha1") == "" {
			errJSON(w, 401, "bad_auth_token")
			return
		}
		if f.failUpload {
			errJSON(w, 403, "storage_cap_exceeded")
			return
		}
		f.uploads[r.Header.Get("X-Bz-File-Name")] = true
		json.NewEncoder(w).Encode(map[string]any{"fileName": r.Header.Get("X-Bz-File-Name")})
		return
	}
	op := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
	if op == "b2_authorize_account" {
		raw, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(r.Header.Get("Authorization"), "Basic "))
		id, secret, _ := strings.Cut(string(raw), ":")
		k, ok := f.keys[id]
		if !ok || k.secret != secret {
			errJSON(w, 401, "unauthorized")
			return
		}
		allowed := map[string]any{"capabilities": k.caps}
		if k.bucketID != "" {
			allowed["bucketId"] = k.bucketID
			allowed["bucketName"] = strings.TrimPrefix(k.bucketID, "id-")
		}
		json.NewEncoder(w).Encode(map[string]any{
			"accountId": k.account, "authorizationToken": "tok-" + id, "apiUrl": f.srv.URL,
			"allowed": allowed,
		})
		return
	}
	var body map[string]any
	json.NewDecoder(r.Body).Decode(&body)
	switch op {
	case "b2_list_buckets":
		// Real Backblaze: a bucket-restricted key must name its bucket.
		if k, ok := f.keys[strings.TrimPrefix(r.Header.Get("Authorization"), "tok-")]; ok && k.bucketID != "" {
			id, _ := body["bucketId"].(string)
			name, _ := body["bucketName"].(string)
			if id != k.bucketID && "id-"+name != k.bucketID {
				errJSON(w, 401, "unauthorized")
				return
			}
		}
		var out []any
		for name, lock := range f.locked {
			if n, _ := body["bucketName"].(string); n != "" && n != name {
				continue
			}
			out = append(out, map[string]any{"bucketId": "id-" + name, "bucketName": name,
				"fileLockConfiguration": map[string]any{"value": map[string]any{"isFileLockEnabled": lock}}})
		}
		json.NewEncoder(w).Encode(map[string]any{"buckets": out})
	case "b2_get_upload_url":
		json.NewEncoder(w).Encode(map[string]any{"bucketId": body["bucketId"], "uploadUrl": f.srv.URL + "/upload/" + body["bucketId"].(string), "authorizationToken": "upload-token"})
	case "b2_list_file_names":
		prefix, _ := body["prefix"].(string)
		var files []any
		for name := range f.uploads {
			if strings.HasPrefix(name, prefix) {
				files = append(files, map[string]any{"fileName": name})
			}
		}
		json.NewEncoder(w).Encode(map[string]any{"files": files})
	case "b2_create_bucket":
		name := body["bucketName"].(string)
		f.locked[name] = true
		json.NewEncoder(w).Encode(map[string]any{"bucketId": "id-" + name, "bucketName": name,
			"fileLockConfiguration": map[string]any{"value": map[string]any{"isFileLockEnabled": true}}})
	case "b2_create_key":
		f.n++
		id := fmt.Sprintf("minted-%d", f.n)
		caps := []string{}
		for _, c := range body["capabilities"].([]any) {
			caps = append(caps, c.(string))
		}
		bid, _ := body["bucketId"].(string)
		f.keys[id] = fakeKey{secret: "S-" + id, account: body["accountId"].(string), caps: caps, bucketID: bid}
		json.NewEncoder(w).Encode(map[string]any{"applicationKeyId": id, "applicationKey": "S-" + id, "keyName": body["keyName"], "capabilities": caps})
	default:
		errJSON(w, 400, "bad_request")
	}
}

// ---- helpers ----

func mgmtEngine(t *testing.T, f *fakeB2) *Engine {
	t.Helper()
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{StateDir: t.TempDir(), Location: time.UTC, BackupAt: "01:30", DrillDay: 1, LocalRepoFixed: t.TempDir()}
	if f != nil {
		cfg.B2API = f.srv.URL
	}
	return &Engine{Cfg: cfg, Store: store}
}

// fakeRestic installs a shell-script restic that logs each call's args and
// RESTIC_PASSWORD (alpine has /bin/sh; there is no real restic in CI tests).
func fakeRestic(t *testing.T, e *Engine) string {
	t.Helper()
	dir := t.TempDir()
	logf := filepath.Join(dir, "calls.log")
	bin := filepath.Join(dir, "restic")
	script := "#!/bin/sh\necho \"$* PW=$RESTIC_PASSWORD\" >> " + logf + "\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	e.Restic = &resticw.Runner{Bin: bin}
	return logf
}

func setupExisting(t *testing.T, e *Engine, bucket, keyID, key string) {
	t.Helper()
	if err := e.Setup(context.Background(), SetupInput{FirmName: "Firm", B2Bucket: bucket, B2KeyID: keyID, B2Key: key}); err != nil {
		t.Fatal(err)
	}
	if err := e.ConfirmKit(e.Store.View().VerificationCode, nil); err != nil {
		t.Fatal(err)
	}
}

func mustErr(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("want error containing %q, got %v", want, err)
	}
}

// ---- feature 1a: key-only swap ----

func TestKeyOnlySwap(t *testing.T) {
	f := newFakeB2(t)
	f.setBucket("firm-bkt", true)
	f.addKey("K1", "s1", "acct")
	f.addKey("K2", "s2", "acct")
	e := mgmtEngine(t, f)
	setupExisting(t, e, "firm-bkt", "K1", "s1")
	if len(f.uploads) != 1 {
		t.Fatalf("setup must run one write probe, got %v", f.uploads)
	}
	for name := range f.uploads {
		if !strings.HasPrefix(name, "vibe-backup-probe/") {
			t.Fatalf("probe must land outside every genN prefix: %s", name)
		}
	}

	res, err := e.ChangeB2Key(context.Background(), "K2", "s2", false)
	if err != nil {
		t.Fatal(err)
	}
	st, sec := e.Store.View(), e.Store.SecretsView()
	if len(st.Generations) != 1 || st.Gate != state.GateActive {
		t.Fatalf("key-only must not issue a generation or touch the gate: %+v", st)
	}
	g := st.Generations[0]
	if g.B2KeyID != "K2" || sec.Gen(1).B2AppKey != "s2" || g.B2KeyChangedAt.IsZero() {
		t.Fatalf("key not swapped: %+v / %+v", g, sec.Gen(1))
	}
	// The kit printed K1; K1 still works → not stale, but warned.
	if res.KitStale || g.KitStale || !strings.Contains(res.KitNote, "still uses the old key") {
		t.Fatalf("kit note wrong: %+v", res)
	}
	if sec.Gen(1).RestoreKeyID != "K1" {
		t.Fatal("the confirmed kit's restore key must not be rewritten (it is what is on paper)")
	}
	if len(st.B2Changes) != 1 || st.B2Changes[0].Mode != "key-only" || st.B2Changes[0].NewKeyID != "K2" {
		t.Fatalf("change not recorded: %+v", st.B2Changes)
	}
	_, remote, _ := e.Repos()
	if remote.Env["B2_ACCOUNT_ID"] != "K2" || remote.Env["B2_ACCOUNT_KEY"] != "s2" {
		t.Fatalf("backups must use the new key: %+v", remote.Env)
	}
}

func TestKeyOnlySwapDetectsStaleKit(t *testing.T) {
	f := newFakeB2(t)
	f.setBucket("firm-bkt", true)
	f.addKey("K1", "s1", "acct")
	f.addKey("K2", "s2", "acct")
	e := mgmtEngine(t, f)
	setupExisting(t, e, "firm-bkt", "K1", "s1")
	f.revoke("K1") // the firm deleted the old key in Backblaze

	res, err := e.ChangeB2Key(context.Background(), "K2", "s2", false)
	if err != nil {
		t.Fatal(err)
	}
	st := e.Store.View()
	if !res.KitStale || !st.Generations[0].KitStale {
		t.Fatalf("a rejected kit key must mark the kit stale: %+v", res)
	}
	hs := health.Evaluate(st, false, time.Now())
	found := false
	for _, w := range hs.Warnings {
		found = found || strings.Contains(w, "Recovery Kit carries a Backblaze key that no longer works")
	}
	if !found {
		t.Fatalf("stale kit must be a persistent warning: %+v", hs)
	}

	// The fix: a new kit in the SAME bucket with the new key.
	n, err := e.NewB2Generation(context.Background(), B2Input{Mode: B2ModeExisting, Bucket: "firm-bkt", KeyID: "K2", Key: "s2"})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.ConfirmKit(e.Store.View().VerificationCode, nil); err != nil {
		t.Fatal(err)
	}
	st = e.Store.View()
	if g := ActiveGeneration(&st); g.Number != n || g.KitStale || g.B2Prefix != fmt.Sprintf("gen%d", n) {
		t.Fatalf("new kit must be active and fresh: %+v", g)
	}
	if kd, _ := e.KitData(); kd.RestoreKeyID != "K2" {
		t.Fatalf("new kit must print the new key, got %q", kd.RestoreKeyID)
	}
}

func TestKeyOnlySwapRefusals(t *testing.T) {
	f := newFakeB2(t)
	f.setBucket("firm-bkt", true)
	f.addKey("K1", "s1", "acct")
	f.addKey("KDEL", "sd", "acct", append([]string{"deleteFiles"}, noDelete...)...)
	f.addKey("KRO", "sr", "acct", "listBuckets", "listFiles", "readFiles")
	f.addKey("KOTHER", "so", "acct-2")
	f.addKey("KOK", "sk", "acct")
	e := mgmtEngine(t, f)
	setupExisting(t, e, "firm-bkt", "K1", "s1")
	ctx := context.Background()

	mustErr(t, func() error { _, err := e.ChangeB2Key(ctx, "KDEL", "sd", false); return err }(), "deleteFiles")
	mustErr(t, func() error { _, err := e.ChangeB2Key(ctx, "KRO", "sr", false); return err }(), "writeFiles")
	mustErr(t, func() error { _, err := e.ChangeB2Key(ctx, "KOTHER", "so", false); return err }(), "different Backblaze account")
	mustErr(t, func() error { _, err := e.ChangeB2Key(ctx, "K9", "nope", false); return err }(), "not accepted")

	f.mu.Lock()
	f.failUpload = true
	f.mu.Unlock()
	mustErr(t, func() error { _, err := e.ChangeB2Key(ctx, "KOK", "sk", false); return err }(), "could not write")
	f.mu.Lock()
	f.failUpload = false
	f.mu.Unlock()

	f.setBucket("firm-bkt", false) // lock reported off
	mustErr(t, func() error { _, err := e.ChangeB2Key(ctx, "KOK", "sk", false); return err }(), "Object Lock DISABLED")
	f.setBucket("firm-bkt", true)

	if g := e.Store.View().Generations[0]; g.B2KeyID != "K1" || e.Store.SecretsView().Gen(1).B2AppKey != "s1" {
		t.Fatalf("refused changes must leave the old key in place: %+v", g)
	}

	// The explicit override accepts a delete-capable key and records it.
	if _, err := e.ChangeB2Key(ctx, "KDEL", "sd", true); err != nil {
		t.Fatal(err)
	}
	st := e.Store.View()
	if g := st.Generations[0]; g.B2KeyID != "KDEL" || !g.B2KeyCanDelete {
		t.Fatalf("override not recorded: %+v", g)
	}
}

// After a swap made the kit stale, the annual rotation and a start over
// that keeps the bucket must print the CURRENT key, not the dead one.
func TestClonedKitPrintsCurrentKey(t *testing.T) {
	for _, via := range []string{"rotate", "start-over-keep"} {
		f := newFakeB2(t)
		f.setBucket("firm-bkt", true)
		f.addKey("K1", "s1", "acct")
		f.addKey("K2", "s2", "acct")
		e := mgmtEngine(t, f)
		setupExisting(t, e, "firm-bkt", "K1", "s1")
		f.revoke("K1")
		if res, err := e.ChangeB2Key(context.Background(), "K2", "s2", false); err != nil || !res.KitStale {
			t.Fatalf("%s: swap: %+v %v", via, res, err)
		}
		var err error
		if via == "rotate" {
			err = e.Rotate(context.Background())
		} else {
			_, err = e.StartOver(context.Background(), StartOverInput{Confirm: StartOverPhrase, FirmName: "Firm", B2: B2Input{Mode: B2ModeKeep}})
		}
		if err != nil {
			t.Fatalf("%s: %v", via, err)
		}
		kd, _ := e.KitData()
		if kd.RestoreKeyID != "K2" || kd.RestoreKey != "s2" {
			t.Fatalf("%s: new kit must print the current key, got %q", via, kd.RestoreKeyID)
		}
		if err := e.ConfirmKit(e.Store.View().VerificationCode, nil); err != nil {
			t.Fatal(err)
		}
		st := e.Store.View()
		if g := ActiveGeneration(&st); g.KitStale || g.Number != 2 {
			t.Fatalf("%s: fresh kit expected: %+v", via, g)
		}
	}
}

// Going straight to "new kit" with the same bucket and a new key (old key
// revoked) must move the CURRENT generation to the new key as well.
func TestNewKitSameBucketAlsoSwapsCurrentKey(t *testing.T) {
	f := newFakeB2(t)
	f.setBucket("firm-bkt", true)
	f.addKey("K1", "s1", "acct")
	f.addKey("K2", "s2", "acct")
	e := mgmtEngine(t, f)
	setupExisting(t, e, "firm-bkt", "K1", "s1")
	f.revoke("K1")
	if _, err := e.NewB2Generation(context.Background(), B2Input{Mode: B2ModeExisting, Bucket: "firm-bkt", KeyID: "K2", Key: "s2"}); err != nil {
		t.Fatal(err)
	}
	_, remote, _ := e.Repos()
	if remote.URL != "b2:firm-bkt:gen1" || remote.Env["B2_ACCOUNT_ID"] != "K2" {
		t.Fatalf("pending period must back up gen 1 with the new key: %+v", remote)
	}
	if err := e.ConfirmKit(e.Store.View().VerificationCode, nil); err != nil {
		t.Fatal(err)
	}
	_, old, err := e.ReadRepos(1)
	if err != nil || old.Env["B2_ACCOUNT_ID"] != "K2" || old.Env["B2_ACCOUNT_KEY"] != "s2" {
		t.Fatalf("retired gen 1 must read with the working key: %+v %v", old, err)
	}
}

// A pending (unconfirmed) kit that carries the replaced key is re-keyed
// and gets a fresh activation code — an old printout can't be confirmed.
func TestKeyOnlySwapRekeysPendingKit(t *testing.T) {
	f := newFakeB2(t)
	f.setBucket("firm-bkt", true)
	f.addKey("K1", "s1", "acct")
	f.addKey("K2", "s2", "acct")
	e := mgmtEngine(t, f)
	setupExisting(t, e, "firm-bkt", "K1", "s1")
	if err := e.Rotate(context.Background()); err != nil {
		t.Fatal(err)
	}
	oldCode := e.Store.View().VerificationCode
	if _, err := e.ChangeB2Key(context.Background(), "K2", "s2", false); err != nil {
		t.Fatal(err)
	}
	st, sec := e.Store.View(), e.Store.SecretsView()
	if st.VerificationCode == oldCode {
		t.Fatal("pending kit's activation code must change")
	}
	if st.Generations[1].B2KeyID != "K2" || sec.Gen(2).RestoreKeyID != "K2" || sec.Gen(2).B2AppKey != "s2" {
		t.Fatalf("pending generation not re-keyed: %+v %+v", st.Generations[1], sec.Gen(2))
	}
	if e.ConfirmKit(oldCode, nil) == nil {
		t.Fatal("the old printout's code must no longer confirm")
	}
}

// ---- feature 1b: new bucket / account through a new generation ----

func TestNewBucketGenerationKeepsOldRestorable(t *testing.T) {
	f := newFakeB2(t)
	f.setBucket("firm-bkt", true)
	f.setBucket("new-bkt", true)
	f.addKey("K1", "s1", "acct")
	f.addKey("KN", "sn", "acct-2")
	e := mgmtEngine(t, f)
	setupExisting(t, e, "firm-bkt", "K1", "s1")
	ctx := context.Background()

	n, err := e.NewB2Generation(ctx, B2Input{Mode: B2ModeExisting, Bucket: "new-bkt", KeyID: "KN", Key: "sn"})
	if err != nil {
		t.Fatal(err)
	}
	st := e.Store.View()
	if n != 2 || st.Gate != state.GateKitIssued {
		t.Fatalf("new generation must go behind the gate: n=%d gate=%s", n, st.Gate)
	}
	// Until the kit is confirmed, gen 1 keeps backing up with its own key.
	if !BackupsAllowed(&st) {
		t.Fatal("a pending kit must not stop backups on the confirmed generation")
	}
	_, remote, _ := e.Repos()
	if remote.URL != "b2:firm-bkt:gen1" || remote.Env["B2_ACCOUNT_ID"] != "K1" {
		t.Fatalf("pre-confirmation backups must go to gen 1: %+v", remote)
	}
	if kd, _ := e.KitData(); kd.B2Bucket != "new-bkt" || kd.RestoreKeyID != "KN" || kd.Generation != 2 {
		t.Fatalf("new kit wrong: %+v", kd)
	}

	if err := e.ConfirmKit(e.Store.View().VerificationCode, nil); err != nil {
		t.Fatal(err)
	}
	_, remote, _ = e.Repos()
	if remote.URL != "b2:new-bkt:gen2" || remote.Env["B2_ACCOUNT_ID"] != "KN" || remote.Env["B2_ACCOUNT_KEY"] != "sn" {
		t.Fatalf("after confirmation backups go to gen 2 with its key: %+v", remote)
	}
	// The retired generation reads with ITS OWN credentials.
	_, old, err := e.ReadRepos(1)
	if err != nil {
		t.Fatal(err)
	}
	if old.URL != "b2:firm-bkt:gen1" || old.Env["B2_ACCOUNT_ID"] != "K1" || old.Env["B2_ACCOUNT_KEY"] != "s1" {
		t.Fatalf("retired generation must restore with its own credentials: %+v", old)
	}
	st = e.Store.View()
	if st.Generations[0].RetiredAt.IsZero() || st.Generations[0].B2AccountID != "acct" || st.Generations[1].B2AccountID != "acct-2" {
		t.Fatalf("lifecycle/accounts wrong: %+v", st.Generations)
	}

	// Inside the window nothing is dropped; past it, everything is.
	e.ExpireOldPassphrases(time.Now().Add(100 * 24 * time.Hour))
	if e.Store.SecretsView().Gen(1).B2AppKey == "" || e.Store.SecretsView().Passphrases["1"] == "" {
		t.Fatal("secrets dropped inside the expiry window")
	}
	e.ExpireOldPassphrases(time.Now().Add(121 * 24 * time.Hour))
	if _, ok := e.Store.SecretsView().Gens["1"]; ok || e.Store.SecretsView().Passphrases["1"] != "" {
		t.Fatal("expired generation's secrets must be dropped")
	}
	if e.Store.SecretsView().Gen(2).B2AppKey != "sn" {
		t.Fatal("active generation's secrets must survive expiry housekeeping")
	}
}

func TestNewGenerationViaMasterKey(t *testing.T) {
	f := newFakeB2(t)
	f.setBucket("firm-bkt", true)
	f.addKey("K1", "s1", "acct")
	f.addKey("MASTER", "m", "acct", "listBuckets", "writeBuckets", "writeKeys", "listFiles", "readFiles", "writeFiles", "deleteFiles")
	e := mgmtEngine(t, f)
	setupExisting(t, e, "firm-bkt", "K1", "s1")
	res, err := e.TestB2(context.Background(), B2Input{Mode: B2ModeProvision, KeyID: "MASTER", Key: "m"})
	if err != nil || !res.OK {
		t.Fatalf("master key test: %+v %v", res, err)
	}
	if _, err := e.NewB2Generation(context.Background(), B2Input{Mode: B2ModeProvision, KeyID: "MASTER", Key: "m"}); err != nil {
		t.Fatal(err)
	}
	st, sec := e.Store.View(), e.Store.SecretsView()
	g := st.Generations[1]
	if !strings.HasPrefix(g.B2Bucket, "vibe-backup-firm-") || g.B2KeyID == "MASTER" || sec.Gen(2).RestoreKeyID == "" {
		t.Fatalf("master flow wrong: %+v %+v", g, sec.Gen(2))
	}
	raw, _ := json.Marshal(sec)
	if strings.Contains(string(raw), `"m"`) || strings.Contains(string(raw), "MASTER") {
		t.Fatal("the master key must never be persisted")
	}
}

// Changing B2 while a kit is pending replaces the pending generation under
// a NEW number; the annual rotation never stacks.
func TestPendingGenerationSuperseded(t *testing.T) {
	f := newFakeB2(t)
	f.setBucket("firm-bkt", true)
	f.setBucket("b2", true)
	f.setBucket("b3", true)
	f.addKey("K1", "s1", "acct")
	e := mgmtEngine(t, f)
	setupExisting(t, e, "firm-bkt", "K1", "s1")
	ctx := context.Background()
	if _, err := e.NewB2Generation(ctx, B2Input{Mode: B2ModeExisting, Bucket: "b2", KeyID: "K1", Key: "s1"}); err != nil {
		t.Fatal(err)
	}
	mustErr(t, e.Rotate(ctx), "pending")
	n, err := e.NewB2Generation(ctx, B2Input{Mode: B2ModeExisting, Bucket: "b3", KeyID: "K1", Key: "s1"})
	if err != nil {
		t.Fatal(err)
	}
	st, sec := e.Store.View(), e.Store.SecretsView()
	if n != 3 || len(st.Generations) != 2 || st.Generations[1].Number != 3 || st.Generations[1].B2Prefix != "gen3" {
		t.Fatalf("superseded pending generation: n=%d %+v", n, st.Generations)
	}
	if sec.Passphrases["2"] != "" || sec.Passphrases["1"] == "" {
		t.Fatal("only the never-confirmed generation's secrets may go")
	}
}

func TestSetupRerunBeforeConfirmDoesNotCollide(t *testing.T) {
	e := mgmtEngine(t, nil)
	e.Cfg.LocalRepoDir = t.TempDir()
	ctx := context.Background()
	if err := e.Setup(ctx, SetupInput{FirmName: "A"}); err != nil {
		t.Fatal(err)
	}
	if err := e.Setup(ctx, SetupInput{FirmName: "B"}); err != nil {
		t.Fatal(err)
	}
	st := e.Store.View()
	if len(st.Generations) != 1 || st.Generations[0].Number != 2 || st.FirmName != "B" {
		t.Fatalf("re-run setup: %+v", st.Generations)
	}
	if e.Store.SecretsView().Passphrases["1"] != "" {
		t.Fatal("the replaced unconfirmed generation's passphrase must go")
	}
	if err := e.ConfirmKit(st.VerificationCode, nil); err != nil {
		t.Fatal(err)
	}
	mustErr(t, e.Setup(ctx, SetupInput{FirmName: "C"}), "Start over")
}

// ---- feature 2: targets ----

func TestLocalTargetOnOff(t *testing.T) {
	f := newFakeB2(t)
	f.setBucket("firm-bkt", true)
	f.addKey("K1", "s1", "acct")
	e := mgmtEngine(t, f)
	logf := fakeRestic(t, e)
	setupExisting(t, e, "firm-bkt", "K1", "s1")
	ctx := context.Background()

	if lt := e.LocalTarget(); lt.Enabled || lt.Source != "fixed" || !lt.Available {
		t.Fatalf("fixed mount, no env: local starts off: %+v", lt)
	}
	if err := e.SetLocal(ctx, true); err != nil {
		t.Fatal(err)
	}
	calls, _ := os.ReadFile(logf)
	pass := e.Store.SecretsView().Passphrases["1"]
	want := "--repo " + filepath.Join(e.Cfg.LocalRepoFixed, "gen1") + " --json init PW=" + pass
	if !strings.Contains(string(calls), want) {
		t.Fatalf("local init must use the current generation's repo and passphrase\nwant %q\ngot  %q", want, calls)
	}
	local, remote, _ := e.Repos()
	if local == nil || remote == nil {
		t.Fatal("both targets should be on")
	}

	// B2 off needs the typed phrase.
	mustErr(t, e.SetB2Enabled(false, "yes"), NoOffsitePhrase)
	if err := e.SetB2Enabled(false, "No Off-Site  Backups"); err != nil {
		t.Fatal(err)
	}
	local, remote, _ = e.Repos()
	if local == nil || remote != nil {
		t.Fatal("B2 off: local only")
	}
	hs := health.Evaluate(e.Store.View(), true, time.Now())
	if !strings.Contains(hs.OffsiteCopy, "PAUSED") || hs.Level == health.OK {
		t.Fatalf("B2 off must warn persistently: %+v", hs)
	}
	// B2 snapshots stay readable while paused.
	if _, r, err := e.ReadRepos(0); err != nil || r == nil {
		t.Fatal("paused B2 must stay restorable")
	}
	mustErr(t, e.SetLocal(ctx, false), "only place")
	if err := e.SetB2Enabled(true, ""); err != nil {
		t.Fatal(err)
	}
	if err := e.SetLocal(ctx, false); err != nil {
		t.Fatal(err)
	}
	mustErr(t, e.SetB2Enabled(false, NoOffsitePhrase), "local backup folder first")

	// Not mounted → plain-sentence refusal.
	e.Cfg.LocalRepoFixed = filepath.Join(t.TempDir(), "missing")
	mustErr(t, e.SetLocal(ctx, true), "not connected")
}

func TestLocalTargetEnvWins(t *testing.T) {
	e := mgmtEngine(t, nil)
	env := t.TempDir()
	e.Cfg.LocalRepoDir = env
	lt := e.LocalTarget()
	if lt.Path != env || lt.Source != "env" || !lt.Enabled {
		t.Fatalf("env path must win and default on (legacy): %+v", lt)
	}
	off := false
	e.Store.Mutate(func(st *state.State, _ *state.Secrets) error { st.LocalEnabled = &off; return nil })
	if e.LocalTarget().Enabled {
		t.Fatal("the operator's switch overrides the legacy default")
	}
}

// ---- feature 3: schedule ----

func TestScheduleValidation(t *testing.T) {
	e := mgmtEngine(t, nil)
	bad := map[string]ScheduleInput{
		"time":    {BackupAt: "25:00", DrillDay: 1, KeepDaily: 14},
		"text":    {BackupAt: "1am", DrillDay: 1, KeepDaily: 14},
		"day0":    {BackupAt: "01:30", DrillDay: 0, KeepDaily: 14},
		"day29":   {BackupAt: "01:30", DrillDay: 29, KeepDaily: 14},
		"daily0":  {BackupAt: "01:30", DrillDay: 1, KeepDaily: 0},
		"weekly-": {BackupAt: "01:30", DrillDay: 1, KeepDaily: 1, KeepWeekly: -1},
		"monthly": {BackupAt: "01:30", DrillDay: 1, KeepDaily: 1, KeepMonthly: 500},
	}
	for name, in := range bad {
		if _, err := e.SetSchedule(in); err == nil {
			t.Fatalf("%s: must be refused", name)
		}
	}
	if s := e.EffectiveSchedule(); s.BackupAt != "01:30" || s.KeepDaily != 14 || s.KeepWeekly != 8 || s.KeepMonthly != 3 || s.B2RetentionDays != 90 {
		t.Fatalf("defaults wrong: %+v", s)
	}
	s, err := e.SetSchedule(ScheduleInput{BackupAt: "9:05", DrillDay: 15, KeepDaily: 30, KeepWeekly: 0, KeepMonthly: 12})
	if err != nil {
		t.Fatal(err)
	}
	if s.BackupAt != "09:05" || s.DrillDay != 15 || s.KeepDaily != 30 || s.KeepWeekly != 0 || s.KeepMonthly != 12 {
		t.Fatalf("effective after set: %+v", s)
	}
	if r := s.Retention(); r != (resticw.Retention{Daily: 30, Weekly: 0, Monthly: 12}) {
		t.Fatalf("prune policy: %+v", r)
	}
	if s, _ := e.SetSchedule(ScheduleInput{Reset: true}); s.BackupAt != "01:30" || s.KeepDaily != 14 {
		t.Fatalf("reset: %+v", s)
	}
	// An env default outside 1-28 is clamped.
	e.Cfg.DrillDay = 31
	if e.DefaultSchedule().DrillDay != 28 {
		t.Fatal("drill day default must clamp to 28")
	}
}

// The scheduler reads the schedule on every tick: a change applies with
// no restart, and a window already past at change time does not fire.
func TestSchedulerPicksUpChanges(t *testing.T) {
	e := mgmtEngine(t, nil)
	day := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	st := state.State{LastBackups: []state.RunRecord{{At: day.Add(-22 * time.Hour), OK: true}}} // yesterday 02:00

	at := func(h, m int) time.Time { return day.Add(time.Duration(h)*time.Hour + time.Duration(m)*time.Minute) }
	if backupDue(&st, e.EffectiveSchedule(), at(1, 0)) {
		t.Fatal("01:00 is before the 01:30 default")
	}
	if !backupDue(&st, e.EffectiveSchedule(), at(1, 31)) {
		t.Fatal("01:31 must be due under the default")
	}

	// Change to 22:00 (changed at 00:30) — 01:31 is no longer due, 22:01 is.
	e.Store.Mutate(func(s *state.State, _ *state.Secrets) error {
		s.Schedule = state.Schedule{BackupAt: "22:00", ChangedAt: at(0, 30)}
		return nil
	})
	if backupDue(&st, e.EffectiveSchedule(), at(1, 31)) {
		t.Fatal("new time must replace the old one without a restart")
	}
	if !backupDue(&st, e.EffectiveSchedule(), at(22, 1)) {
		t.Fatal("22:01 must be due after the change")
	}

	// Change at 14:00 to 10:00: today's 10:00 already passed → not now.
	e.Store.Mutate(func(s *state.State, _ *state.Secrets) error {
		s.Schedule = state.Schedule{BackupAt: "10:00", ChangedAt: at(14, 0)}
		return nil
	})
	if backupDue(&st, e.EffectiveSchedule(), at(14, 1)) {
		t.Fatal("a window already past at change time must not fire immediately")
	}
	if !backupDue(&st, e.EffectiveSchedule(), day.Add(24*time.Hour+10*time.Hour+time.Minute)) {
		t.Fatal("it must fire at the new time tomorrow")
	}

	// Drill day override.
	e.Store.Mutate(func(s *state.State, _ *state.Secrets) error {
		s.Schedule = state.Schedule{DrillDay: 10}
		return nil
	})
	d := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	if drillDue(&st, e.EffectiveSchedule(), d) {
		t.Fatal("day 9 is before the day-10 drill")
	}
	if !drillDue(&st, e.EffectiveSchedule(), d.Add(24*time.Hour)) {
		t.Fatal("day 10 after 03:00 must be due")
	}
}

// ---- feature 4: start over ----

func TestStartOverKeepsOldGenerations(t *testing.T) {
	f := newFakeB2(t)
	f.setBucket("firm-bkt", true)
	f.setBucket("other-bkt", true)
	f.addKey("K1", "s1", "acct")
	f.addKey("K2", "s2", "acct")
	e := mgmtEngine(t, f)
	fakeRestic(t, e)
	setupExisting(t, e, "firm-bkt", "K1", "s1")
	ctx := context.Background()

	_, err := e.StartOver(ctx, StartOverInput{Confirm: "please", FirmName: "New Name", B2: B2Input{Mode: B2ModeKeep}})
	mustErr(t, err, StartOverPhrase)

	n, err := e.StartOver(ctx, StartOverInput{Confirm: "Start Over", FirmName: "New Name LLP", B2: B2Input{Mode: B2ModeExisting, Bucket: "other-bkt", KeyID: "K2", Key: "s2"}})
	if err != nil {
		t.Fatal(err)
	}
	st := e.Store.View()
	if n != 2 || st.FirmName != "New Name LLP" || st.Gate != state.GateKitIssued || !BackupsAllowed(&st) {
		t.Fatalf("start over: n=%d %+v", n, st)
	}
	if err := e.ConfirmKit(st.VerificationCode, nil); err != nil {
		t.Fatal(err)
	}

	// Local-only start over: needs local on and the no-off-site phrase.
	_, err = e.StartOver(ctx, StartOverInput{Confirm: StartOverPhrase, FirmName: "X", B2: B2Input{Mode: B2ModeNone}})
	mustErr(t, err, "nowhere")
	on := true
	_, err = e.StartOver(ctx, StartOverInput{Confirm: StartOverPhrase, FirmName: "X", B2: B2Input{Mode: B2ModeNone}, Local: &on})
	mustErr(t, err, NoOffsitePhrase)
	n, err = e.StartOver(ctx, StartOverInput{Confirm: StartOverPhrase, FirmName: "X", B2: B2Input{Mode: B2ModeNone}, Local: &on, ConfirmNoOffsite: NoOffsitePhrase})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.ConfirmKit(e.Store.View().VerificationCode, nil); err != nil {
		t.Fatal(err)
	}

	st, sec := e.Store.View(), e.Store.SecretsView()
	if len(st.Generations) != 3 || n != 3 {
		t.Fatalf("all generations kept: %+v", st.Generations)
	}
	for _, g := range st.Generations[:2] {
		if g.RetiredAt.IsZero() || sec.Passphrases[fmt.Sprint(g.Number)] == "" || sec.Gen(g.Number).B2AppKey == "" {
			t.Fatalf("generation %d must be retired but keep its secrets: %+v", g.Number, g)
		}
	}
	for gen, want := range map[int]string{1: "b2:firm-bkt:gen1", 2: "b2:other-bkt:gen2"} {
		_, r, err := e.ReadRepos(gen)
		if err != nil || r.URL != want {
			t.Fatalf("gen %d restorable at %s: %+v %v", gen, want, r, err)
		}
	}
	local, remote, _ := e.Repos()
	if remote != nil || local == nil || !strings.HasSuffix(local.URL, "gen3") {
		t.Fatalf("gen 3 is local only: %+v %+v", local, remote)
	}
	if kd, _ := e.KitData(); !kd.LocalOnly {
		t.Fatal("local-only kit")
	}
}

func TestBackupGateWithPendingKit(t *testing.T) {
	st := state.State{Gate: state.GateKitIssued, Generations: []state.Generation{{Number: 1}}}
	if BackupsAllowed(&st) {
		t.Fatal("before the first confirmation, backups refuse")
	}
	st.Generations[0].KitConfirmedAt = time.Now()
	st.Generations = append(st.Generations, state.Generation{Number: 2})
	if !BackupsAllowed(&st) {
		t.Fatal("a pending second kit must not stop backups")
	}
}

// ---- Q4: local default on a separate disk ----

func TestLocalDefaultsOnForSeparateDisk(t *testing.T) {
	e := mgmtEngine(t, nil)
	orig := sameFS
	t.Cleanup(func() { sameFS = orig })

	// Same filesystem as the state folder (nothing mounted): off, flagged.
	sameFS = func(a, b string) (bool, error) { return true, nil }
	if lt := e.LocalTarget(); lt.Enabled || !lt.SameDiskAsState {
		t.Fatalf("bare folder on the boot disk must start off and be flagged: %+v", lt)
	}

	// A disk of its own mounted there: on by default, not flagged.
	sameFS = func(a, b string) (bool, error) { return false, nil }
	if lt := e.LocalTarget(); !lt.Enabled || lt.SameDiskAsState {
		t.Fatalf("separate writable disk must default on: %+v", lt)
	}

	// The operator's switch still wins.
	off := false
	e.Store.Mutate(func(st *state.State, _ *state.Secrets) error { st.LocalEnabled = &off; return nil })
	if e.LocalTarget().Enabled {
		t.Fatal("the operator's switch overrides the default")
	}

	// Not mounted at all: off.
	e.Store.Mutate(func(st *state.State, _ *state.Secrets) error { st.LocalEnabled = nil; return nil })
	e.Cfg.LocalRepoFixed = filepath.Join(t.TempDir(), "missing")
	if e.LocalTarget().Enabled {
		t.Fatal("a missing folder must not default on")
	}
}

// ---- Q1: the health probe also checks the printed kit's key ----

func TestHealthProbeFlagsDeletedKitKey(t *testing.T) {
	f := newFakeB2(t)
	f.setBucket("firm-bkt", true)
	f.addKey("K1", "s1", "acct")
	f.addKey("R1", "rs1", "acct")
	e := mgmtEngine(t, f)
	setupExisting(t, e, "firm-bkt", "K1", "s1")
	// Give the kit a separate read-only key, as master-key setups do.
	e.Store.Mutate(func(st *state.State, sec *state.Secrets) error {
		gs := sec.Gen(1)
		gs.RestoreKeyID, gs.RestoreKey = "R1", "rs1"
		sec.SetGen(1, gs)
		st.Generations[0].KitKeyIsWriteKey = false
		return nil
	})
	ctx := context.Background()

	e.CheckB2Health(ctx)
	st := e.Store.View()
	if st.Generations[0].KitStale || st.LastB2HealthProblem != "" || st.LastB2HealthCheck.IsZero() {
		t.Fatalf("working keys: no warning, attempt recorded: %+v", st)
	}

	f.revoke("R1") // the firm deleted the kit's key in Backblaze
	e.CheckB2Health(ctx)
	st = e.Store.View()
	if !st.Generations[0].KitStale {
		t.Fatal("a rejected kit key must mark the kit stale")
	}
	if st.LastB2HealthProblem != "" {
		t.Fatalf("the write key still works; health must stay OK: %q", st.LastB2HealthProblem)
	}
}

func TestHealthProbeKitKeyIsWriteKey(t *testing.T) {
	f := newFakeB2(t)
	f.setBucket("firm-bkt", true)
	f.addKey("K1", "s1", "acct")
	e := mgmtEngine(t, f)
	setupExisting(t, e, "firm-bkt", "K1", "s1")

	f.revoke("K1")
	e.CheckB2Health(context.Background())
	st := e.Store.View()
	if st.LastB2HealthProblem != "unauthorized" || !st.Generations[0].KitStale {
		t.Fatalf("one key for both: a rejected write key also stales the kit: %+v", st)
	}
}

func (f *fakeB2) restrict(id, bucket string) {
	f.mu.Lock()
	k := f.keys[id]
	k.bucketID = "id-" + bucket
	f.keys[id] = k
	f.mu.Unlock()
}

// Every key the wizard mints is restricted to the firm's bucket. Backblaze
// refuses to list all buckets with such a key (401); the health probe must
// list only its own bucket, report healthy and leave the kit alone.
func TestHealthProbeBucketRestrictedKeyIsHealthy(t *testing.T) {
	f := newFakeB2(t)
	f.setBucket("firm-bkt", true)
	f.setBucket("other-bkt", true)
	f.addKey("K1", "s1", "acct")
	f.restrict("K1", "firm-bkt")
	e := mgmtEngine(t, f)
	setupExisting(t, e, "firm-bkt", "K1", "s1")

	e.CheckB2Health(context.Background())
	st := e.Store.View()
	if st.LastB2HealthProblem != "" || st.LastB2HealthOK.IsZero() || st.Generations[0].KitStale {
		t.Fatalf("bucket-restricted key must read healthy with the kit untouched: problem=%q ok=%v stale=%v",
			st.LastB2HealthProblem, st.LastB2HealthOK, st.Generations[0].KitStale)
	}
}
