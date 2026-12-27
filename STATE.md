# State

## 2026-12-26 — the drill waits until ParadeDB is really up

The temporary database answered on its socket about 3 seconds before its
first-time setup was over, then restarted, and the drill failed. It is now
asked over TCP. `E2E_PG_IMAGE` runs `test/e2e/run.sh` on another image. All
checks pass on paradedb/paradedb:0.23.2-pg16, drill and T1 restore included.
Not tried: a BM25 index, or a real appliance.

## 2026-12-24 — console key, and a summary for Vibe QMS

Branch `feat/console-key-and-summary`. `internal/server/access.go` holds
both. The appliance side (making the keys, sending the header) is a branch
in Vibe-Appliance. Until that is merged and the app is re-rendered, no key
is set and nothing changes.

## 2026-12-06 — post-setup management (owner override of design rule 1)

Owner asked for B2 changes after setup (immediate need: a key was
replaced), target switches, editable schedule/local retention, and a
guarded start over. Decided entry in QUESTIONS.md; branch
`feat/backup-management` (not pushed).

- **Per-generation B2 credentials.** Account id, bucket, write key id
  (state) and write key + restore key (secrets.json, keyed by generation)
  now live on each generation. `state.Open` migrates the old top-level
  fields onto every B2 generation (they all shared one key before),
  handling state.json and secrets.json independently (Mutate is not
  atomic across the two) and persisting at once. Backup, drill, restore,
  health probe, kit and status all read the generation's own credentials.
  `ExpireOldPassphrases` drops passphrase AND keys together, only past
  90+30 days after retirement.
- **B2 key-only swap** (`POST /api/b2/change` mode `key-only`): setup's
  rules (Object Lock bucket, no delete without override, same account)
  plus a real write+list probe (`b2.ProbeWriteList`, object under
  `vibe-backup-probe/`, outside every genN prefix). Applies to every
  unexpired generation that shared the old key. Because the
  existing-bucket setup prints the SAME key on the kit, the swap tries the
  kit's restore key: rejected → `KitStale`, persistent warning + "issue a
  new kit" action. A pending kit carrying the old key is re-keyed and its
  six-word code changes.
- **New generation for B2** (`mode new-generation`: different bucket or
  account, or a fresh kit in the same bucket) and **start over**
  (`POST /api/start-over`, typed "start over"; B2 keep/existing/
  provision/none; local choice; firm name) both issue a new generation
  behind the gate. A pending unconfirmed generation is replaced under a new
  number; annual rotation still refuses to stack.
- **Targets**: local switch (`POST /api/targets/local`) — env
  `VIBE_BACKUP_LOCAL_REPO` wins, else the fixed appliance mount
  `/var/lib/vibe-backup-local`; turning on runs `restic init` for the
  active generation with its passphrase. B2 pause (`POST /api/targets/b2`)
  needs typed "no off-site backups" and a working local target; keys are
  kept so B2 snapshots stay restorable. Last good copy per destination in
  status.
- **Schedule** (`POST /api/schedule`): backup time, drill day 1-28, local
  keep daily ≥1/weekly/monthly; in state.json over env defaults; re-read
  every scheduler tick; a window already past at change time doesn't fire
  immediately. B2 retention shown read-only.
- **Restore by generation**: `?generation=N` on snapshots/file restore,
  `generation` in module restore; local preferred but falls back to B2
  when local has no snapshots (fresh local target) — the drill too.
- **Bugs fixed on the way:** backups refused whenever `Gate != active`, so
  a pending rotation kit STOPPED backups despite D-4's documented
  behaviour (now: any confirmed kit opens the gate); re-running setup
  before confirmation appended a second "generation 1" (secret-key
  collision); ConfirmKit only retired index len-2; scheduler rewrote
  state.json every 30 s via ExpireOldPassphrases.
- **Verified:** go vet + go test (all packages; new tests for migration,
  key swap + refusals + stale kit, new-bucket rotation keeping the old
  generation restorable with its own credentials, local on/off, schedule
  validation + scheduler pickup, start over, no secrets in /api/status,
  server-side typed confirmations); e2e extended and passing (start over
  local-only, backup while kit pending lands in gen 1, gen 2 after
  confirm, T0 restore from retired gen 1); image 33.7 MB.
- **Not verified:** nothing touched live Backblaze. The write probe now
  also gates first-time setup — check it on live B2 first: the docs
  (read 2026-12-06) document v4 paths and accept POST+JSON; the v2 path
  used here was not confirmed. The UI was syntax-checked, not clicked
  through. Replacing a pending unconfirmed generation deliberately drops
  its secrets (it never received a byte).

## 2026-08-30 (later) — Filer stripped; setup-field audit

User confirmed Vibe Filer doesn't exist (plan-only module: no repo, no
appliance registry entry). All Filer code removed: ProvisionFilerBucket,
FilerCapabilities, ProtectFilerBucket/SetLifecycle, state/secret fields,
wizard checkbox, API field, status row, tests. Reinstate from v0.3.0
history if a document-bucket module ever ships. The plan's BK-2b twelve-
module roster also overstates reality — reconcile against the real org
inventory when the fan-out starts.

Setup-field audit (user suspected a missing entry): B2 needs only the
master key pair — account id/endpoint derive from authorize, bucket
name is generated, restic env (B2_ACCOUNT_ID/KEY) comes from stored
provisioning output. The genuinely missing piece was applianceId:
accepted by the API, printed on the kit, but never collected by the UI —
standalone kits would have printed blank. Fixed zero-decisions style:
input → VIBE_BACKUP_APPLIANCE_ID env (installer/licensing id) →
generated "vb-xxxxxxxx"; shown in the status card; manifest env updated.

## 2026-08-30 — BK-10a prep: manifest schema-compliance + prefix-agnostic UI

Two defects found while starting the appliance-side integration:

- `.appliance/manifest.json` did NOT validate against the appliance's
  `console/manifest.schema.json` (jsonschema, `additionalProperties:
  false`): top-level `note` is not an allowed property (the sanctioned
  slot is `_doc`) and `description` exceeded maxLength 200 (209). The
  a5107d9 claim of matching "the shape the loader actually validates"
  held for the runtime loader but not for the federation e2e schema
  gate that runs on every vendored manifest. Fixed: `note` → `_doc`,
  description trimmed to 181. Vendor-verbatim is now actually true.
- The UI used absolute paths (`fetch("/api/...")`, `href="/api/kit.pdf"`),
  which break behind the console's authenticated proxy prefix
  (`/admin/apps/vibe-backup/`) — requests would escape the prefix into
  the console's own routes. Now relative: `api()` strips a leading
  slash, the kit link is `api/kit.pdf`. Works identically standalone
  (page at `/`) and proxied (page at any `<prefix>/`).

Appliance-side BK-10a (vendored manifest, apps/vibe-backup.yml overlay
with the socket proxy, env template, console proxy route) proceeds in
Vibe-Appliance.

## 2026-08-30 — failure-notification plumbing (BK-11 push path)

Answered "do we have notification on backup failure": previously
pull-only (console card) plus an unprovisioned ping URL. Now: SMTP
alert emails (internal/notify — stdlib net/smtp, STARTTLS + implicit-TLS
465, header-injection guard) sent on backup failure, drill failure, and
B2 suspended/unauthorized transitions; a scheduler silence watchdog
(26h since last good backup or activation); 22h per-kind cooldown
persisted in state.LastAlerts; failed sends don't consume the cooldown.
Wizard collects the alert email; Alert settings in the UI (change +
"Send test alert" via /api/notify/email, /api/notify/test). SMTP config
is installer env (VIBE_BACKUP_SMTP_*, manifest updated), never
operator-typed. docs/deadman-endpoint.md specs the hosted silence
service (Kisaes infra, future) — the sidecar's ping side already works
with any healthchecks-style URL today. Alerts are best-effort: a broken
mailer never breaks a backup.

## 2026-08-29 (Q&A session) — all open questions decided

All eight QUESTIONS.md items resolved with the user (answers + cross-repo
actions recorded there). Code changes that followed: LICENSE replaced
with stock PolyForm Internal Use 1.0.0 (suite-canonical text, TRC's
form); drill B2 check now a rotating tenth (`subsetForDrill`, new
`state.DrillCounter`); wizard gained `provisionFilerBucket` — creates
the Filer document bucket (locked from birth, lifecycle rules, no-delete
key) in the same authorized pass, stored in state/secrets, shown in the
status card. Local-only + Filer is refused (Filer's bucket is inherently
off-site). Nightly schedule and the documented socket-proxy allowlist
confirmed as-is.

## 2026-08-29 (later) — full build-out, BK-1 through BK-13

**What exists now:** a working backup system, proven end-to-end by
`test/e2e/run.sh` against real Docker + restic + Postgres: activation
gate → backup (label discovery, contract parsing, fatal-secret gating,
exec-based pg_dump, volume capture, pairing seal, restic to local repo,
GFS prune) → drill (restore, pairing verify, ephemeral DB on the live
network, decrypt canary with restored KEK, repo check) → T0 file and T1
module restore with typed confirmation + reconciliation checklist →
evidence log. PHASES.md has per-phase status; starred items list exactly
what still needs a live B2 account, real ParadeDB image, clean-Ubuntu
rehearsal, or a human.

**Key implementation decisions this session:**
- Dumps and restores exec INSIDE the DB container (no pg client in the
  sidecar): version pairing by construction, smaller image.
- Own minimal Docker API client (stdlib, API floor v1.44) instead of the
  official SDK; hijacked-connection exec streaming with stdcopy demux.
- restic built from source at v0.18.1 (module-checksummed) and
  upx-compressed: image 33 MB vs the 60 MB BK-1 budget; CI enforces.
- "Write-only" B2 key = list/read/write, NO delete (restic needs read);
  provisioning refuses buckets without Object Lock and keys granted any
  delete capability; `VerifyCannotDelete` is the runtime red-team.
- Plan §4.2's "socket proxy CONTAINERS:1 only" is not implementable with
  the plan's own hook/dump/drill requirements — the honest endpoint
  allowlist and threat assessment live in docs/socket-proxy.md.
- Scheduler is fixed calendar (daily 01:30 backup, monthly day-1 drill,
  annual rotation, 6h B2 health), env-overridable for installers only.
- Rotation appends a pending generation; the OLD generation keeps
  backing up until the new kit passes the same activation gate.

**Environment quirks (Windows dev box):** run e2e via Git Bash
(`bash test/e2e/run.sh`); it sets MSYS_NO_PATHCONV, reads container
state via `docker cp` (scratch image has no shell), and never asks
native curl to write to /dev/null.

**Next:** BK-2b fan-out (12 module contracts, gated on the e2e-style
canary), BK-2c in Vibe-Connect, BK-10a console proxy in Vibe-Appliance,
live-B2 verification of BK-5/7, ParadeDB round-trip, and the BK-9
clean-Ubuntu rehearsal.

## 2026-08-29 — BK-0 scaffold

**Done this session:**
- `git init`, repo scaffold, CLAUDE.md, tracking files seeded from build plan §9/§10.
- Language: **Go** (stdlib only so far). Chosen because BK-1's < 60 MB image criterion plus the restic static binary effectively rule out a Node runtime, restic itself is Go, and a single static binary suits the scratch/non-root sidecar model. The rest of the suite is TypeScript/pnpm — this repo deliberately diverges.
- License: PolyForm Internal Use 1.0.0, body taken from Vibe-Appliance's LICENSE per BK-0 "license alignment with base appliance"; Definitions and Additional-terms sections adapted to Vibe Backup (restic BSD-2-Clause noted; no-warranty-of-recovery clause added). Note: Vibe-Tax-Research-Chat's LICENSE uses stock PolyForm text (with "Internal Business Use") while the appliance's has a noncompete-style "Internal Use Limitation" — divergence logged in QUESTIONS.md.
- Naming (plan §10.2): cleared. Code search of Vibe-Connect for "vault" returns zero hits; the Vaultwarden reference lives in Sentinel. "Vibe Backup" stands.
- Manifest entry: `.appliance/manifest.json` mirroring Vibe-Tax-Research-Chat's shape (schemaVersion 1, slug `vibe-backup`, image `ghcr.io/kisaesdevlab/vibe-backup`, port 4000, health/ping endpoints the scaffold binary actually serves). `userFacing: false` until BK-10. Field semantics not yet verified against the appliance's manifest loader — do that in BK-10a.
- CI: `ci.yml` (vet/test/build + single-platform Docker smoke build) and `release.yml` (multi-arch amd64+arm64 GHCR publish, tag scheme and conventions copied from Vibe-Tax-Research-Chat's release.yml, including the latest-only-from-semver-tags rule).
- Binary: `cmd/vibe-backup` serves `/api/health` and `/api/ping` and reports version; honest about being a scaffold.

**Environment notes:**
- Dev box is Windows; Go is NOT installed locally — build and test via Docker or rely on CI.
- `gh` authenticated as KisaesDevLab; Docker 29.x available.

**BK-0 exit criterion verified:** repo at https://github.com/KisaesDevLab/Vibe-Backup (public), tag v0.1.0; ci + both release runs green; `ghcr.io/kisaesdevlab/vibe-backup:latest` published multi-arch (amd64 + arm64), local image 8.2 MB.

**Next:** BK-1 — restic static binary + CA certs into the runtime image, image-size gate (< 60 MB) in CI.
