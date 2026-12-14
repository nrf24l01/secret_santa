# Secret Santa Telegram Bot Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Complete Secret Santa Telegram bot per `task.md` (spec v1.1) — Go, SQLite, transactional outbox, Russian UI, Docker Compose.

**Architecture:** Single process. `cmd/bot/main.go` wires config → logging → sqlite (goose migrations, embedded) → template bundle → outbox worker → scheduler → telegram poller. Handlers call services; services own transactions and enqueue notifications (transactional outbox); a bounded worker pool delivers via the Telegram client. Assignment is a single directed Hamiltonian cycle (fast path: Fisher–Yates shuffle; constrained path: randomized bounded backtracking with preflight checks).

**Tech Stack:** Go 1.24+ (module `santa`), `github.com/go-telegram/bot v1.32.0` (`WithServerURL` for custom API URL, `WithInitialOffset` for durable cursor), `modernc.org/sqlite v1.64.0`, `github.com/pressly/goose/v3` (embedded migrations), `gopkg.in/yaml.v3`, `log/slog`, Go `text/template`, `time/tzdata` embedded fallback.

**Spec:** `/home/Technik12345/vscodeprojects/secret_santa/task.md` (all section references below point there).

## Global Constraints

- Config keys exactly: `telegram.token`, `telegram.api_url`, `admins[]`, `super_admins[]` (int64). Strict YAML, reject unknown keys/invalid values; never log token. (§3)
- Fixed paths: `/app/config.yaml`, `/app/templates/`, `/data/santa.db`. Local dev: `./config.yaml`, `./templates/`, `./data/santa.db` (overridable via env `SANTA_CONFIG`, `SANTA_TEMPLATES`, `SANTA_DB`).
- Wish/chat/announcement text max 2000 code points; chat rate 10 msgs / rolling 60 s; session TTL 30 min; solver budget 5 s / 1,000,000 expansions; min 3 participants; 10 delivery retries; outbox worker bounded.
- All user-visible strings in `templates/` (Russian, informal ты for participants); admin wording neutral; no emojis/exclamations. User text is data, never template source (SSTI prevention, §12).
- SQLite WAL, FKs on, busy timeout, single write connection; UTC epoch-millis integers; Telegram IDs int64. (§13)
- Never log: token, full API URLs, wish/chat text, assignment pairs, rule owners/members, raw payloads. (§16.3)
- Deadline enforcement against the clock in every handler; scheduler only triggers notifications/transitions. (§5)
- Authorize by Telegram user ID from the update; re-check actor/state/deadlines on every callback. (§4)
- Internal defaults only; no extra YAML keys. Package layout per §17.

## Review Focus

1. **User text as template source** — a wish containing `{{ .Token }}` must render literally; test renders fixture inputs through every template with fuzz strings (§12.1, §20.1).
2. **Giver identity leakage** — inbound anonymous message DTO must carry only display name; test that no Telegram ID/username/link appears in rendered output or logs for the chat path (§9.2, §16.3).
3. **Solver infeasibility vs search-limit confusion** — a timeout must never be reported as infeasible; exhaustive-comparison test on small random graphs (§7.3).
4. **Late registration / messaging after deadline** — handlers check persisted deadlines against clock even if scheduler hasn't run; test with clock override (§5).
5. **Duplicate update replay after restart** — processed_updates cursor advances only after commit; duplicate registration click produces one event; test with mock Telegram server (§14).

---

### Task 1: Module, config, clock

**Files:**
- Create: `go.mod`, `cmd/bot/main.go` (minimal), `internal/config/config.go`, `internal/config/config_test.go`, `internal/clock/clock.go`, `config.example.yaml`, `.gitignore`

**Interfaces (produces):**
- `config.Load(path string) (Config, error)` — strict YAML (`yaml.v3` KnownFields), fields `Telegram{Token, APIURL}`, `Admins []int64`, `SuperAdmins []int64`; dedups lists; rejects non-positive IDs, empty token, non-absolute URL / credentials / fragment / query in API URL; error mentions field name only.
- `clock.Clock interface { Now() time.Time }` + `clock.Real`, `clock.Fake` (mutable, with `Set(t)` and `Advance(d)`).

- [ ] Step 1: Failing tests: unknown key rejected; non-positive admin rejected; token never appears in error text; `api_url` with fragment/query/userinfo rejected; missing super-admin rejected; dedup of overlapping role IDs.
- [ ] Step 2: Run `go test ./internal/config/` → fail (package missing).
- [ ] Step 3: Implement config + clock; minimal `main.go` that loads config from `SANTA_CONFIG` (default `config.yaml`) and exits nonzero on error.
- [ ] Step 4: Tests pass; `go build ./cmd/bot`.
- [ ] Step 5: Commit `feat: config, clock, module skeleton`.

### Task 2: Database + migrations

**Files:**
- Create: `internal/db/db.go`, `internal/db/db_test.go`, `migrations/00001_init.sql` (embedded via `embed`)

**Interfaces (produces):**
- `db.Open(path string) (*sql.DB, error)` — WAL, `_pragma=foreign_keys(1)`, `_pragma=busy_timeout(5000)`, max 1 write conn (pool: 2 idle, bounded open), runs goose up; logs `database.opened`, `database.migrations.applied` (schema version, duration) via injected `*slog.Logger`.
- Full schema per §13 table contract in one migration: `users`, `games` (status CHECK, partial unique index on non-terminal constant, schedule versions, constraint_version, roster fingerprint), `participants` (status CHECK, UNIQUE(game_id,user_id)), `assignment_rule_modes` (UNIQUE game/participant/direction), `assignment_rule_members` (composite FKs same-game, distinct), `assignments` (UNIQUE(game_id,giver_id)/(game_id,receiver_id), CHECK giver<>receiver, composite FKs same game), `wishlist_revisions` (UNIQUE(participant_id,revision)), `chat_messages` (FKs distinct endpoints same assignment), `notifications` (idempotency_key UNIQUE, stream_key+sequence, statuses), `scheduled_events` (UNIQUE game/type/schedule_version), `user_sessions`, `processed_updates`, `audit_log`; indexes per §13.

- [ ] Step 1: Test: open temp DB twice (idempotent migration), insert legal game, attempt second non-terminal game → constraint violation; assignment self-edge rejected; rule member cross-game FK rejected.
- [ ] Step 2: `go test ./internal/db/` → fail.
- [ ] Step 3: Implement db.go + migration SQL.
- [ ] Step 4: Tests pass.
- [ ] Step 5: Commit `feat: sqlite schema and migrations`.

### Task 3: Logging + redaction

**Files:**
- Create: `internal/logx/logx.go`, `internal/logx/logx_test.go`

**Interfaces (produces):**
- `logx.New(w io.Writer, level slog.Level) *slog.Logger` — JSON handler, UTC, source off.
- `logx.Child(l, component string) *slog.Logger`; stable event-name helper (`logx.Event("game.draw.completed")` is just `slog.String("event", ...)` usage convention).
- `logx.SafeErr(err error) string` — maps known error types to bounded categories (`network`, `rate_limit`, `bad_payload`, `chat_blocked`, `db_busy`, …) without raw error text.

- [ ] Step 1: Test: JSON output has `time`/`level`/`msg`/`event`/`component`; error text containing token/URL/user input does not leak when passed through `SafeErr` classification paths; newlines escaped.
- [ ] Step 2–4: red→green.
- [ ] Step 5: Commit `feat: structured logging helpers`.

### Task 4: Template engine

**Files:**
- Create: `internal/messages/loader.go`, `internal/messages/registry.go`, `internal/messages/render.go`, `internal/messages/functions.go`, `internal/messages/types.go`, `internal/messages/messages_test.go`, `templates/manifest.yaml`, `templates/ru/` (skeleton set; content filled per feature tasks)

**Interfaces (produces):**
- `messages.Bundle` — immutable; `messages.Load(dir string) (*Bundle, error)` parses `manifest.yaml` (template IDs → file paths, button catalog, command descriptions, plural forms), parses all templates with funcs `escape`, `date`, `plural`, `missingkey=error`; validates by rendering embedded fixtures covering optional branches; rejects path traversal/symlinks.
- `(*Bundle).Render(id string, data any) (string, error)` — Telegram HTML, escaped by the `escape` func inside templates (templates call `escape` on untrusted fields; registry fixture test asserts escaping).
- `(*Bundle).Button(key string) string`, `(*Bundle).CmdDescription(id string) string`.
- Atomic swap for reload: `messages.Atomic` wrapper with `Load()`, `Get() *Bundle`.
- DTO structs in `types.go` (primitive fields only) for assignment, wishlist diff, chat, admin, superadmin templates.

- [ ] Step 1: Tests: valid dir loads and renders fixture; wish text `{{ .Token }}` renders literally; `<script>` escaped; unknown template ID / missing file / malformed template → error; reload swap keeps old bundle on failure; concurrent render during swap is race-clean.
- [ ] Step 2–4: red→green.
- [ ] Step 5: Commit `feat: template bundle loader, renderer, hot reload`.

### Task 5: Telegram adapter + update pipeline

**Files:**
- Create: `internal/telegram/client.go`, `internal/telegram/client_test.go`, `internal/telegram/poller.go`, `internal/telegram/router.go`, `internal/telegram/router_test.go`

**Interfaces (produces):**
- `telegram.Client` — wraps `*bot.Bot`; `SendMessage(ctx, chatID int64, html string, kb *InlineKeyboard) error` with `ParseMode=HTML`, `DisableWebPagePreview=true`, splitting >4096-char renders on content-aware boundaries (spec §18); `AnswerCallback(ctx, cbID, text string)`; `SetCommands(ctx, scopes)` from bundle descriptions; built with `bot.New(token, bot.WithServerURL(cfg.APIURL), bot.WithHTTPClient(...custom timeout client...))`.
- `telegram.UpdateEnvelope` — parsed minimal view: update ID, chat ID, from user (id, username, display name), text, callback data+ID.
- `router.Router` — dispatch by command/callback prefix; persists `users` profile upsert; ignores non-private chats; `processed_updates` dedup insert committed with side effects in the same transaction (router takes a `Handler func(ctx, *UpdateEnvelope) error` from app wiring; cursor/offset advance only after handler commits).

- [ ] Step 1: Test with `httptest` mock Telegram server: `SendMessage` hits `<base>/bot<token>/sendMessage`; token absent from error strings; message >4096 splits; poller acks update only after durable dedup record (simulate duplicate update → handler runs once).
- [ ] Step 2–4: red→green.
- [ ] Step 5: Commit `feat: telegram client, poller, update router`.

### Task 6: Outbox + delivery worker

**Files:**
- Create: `internal/worker/outbox.go`, `internal/worker/outbox_test.go`, `internal/repository/notifications.go`

**Interfaces (produces):**
- `worker.Outbox` — `Enqueue(tx, Notification)` (used inside business transactions via repo); bounded worker pool (4) with lease claim (`lease_until`, expired-lease recovery), send outside tx via injected `telegram.Client`, retries: transient → backoff+jitter, max 10; 429 → respect `retry_after`; permanent (`chat_blocked`, `bad_payload`) → FAILED visible; order via `stream_key`+`sequence` (don't overtake pending/processing predecessor); revalidates relevance (game status, schedule version) before send; graceful shutdown finishes/leaves leases.
- Repo: `ClaimBatch(ctx, limit)`, `MarkSent/MarkFailed/MarkRetry`, `CountByStatus(gameID)`.
- Cancellation of notifications by game/state: `CancelForGame`.

- [ ] Step 1: Test against mock Telegram server: queued → SENT with telegram_message_id; 500 → retry with growing delay (fake clock); 429 with retry_after honored; permanent 400/403 → FAILED after 1 attempt; stream ordering (seq 2 not sent before seq 1 while pending); lease recovery after restart simulation.
- [ ] Step 2–4: red→green.
- [ ] Step 5: Commit `feat: transactional outbox worker`.

### Task 7: Game service (state machine, settings, scheduler)

**Files:**
- Create: `internal/domain/game.go`, `internal/service/game/service.go`, `internal/service/game/settings.go`, `internal/service/game/timeparse.go`, `internal/service/game/timeparse_test.go`, `internal/service/game/game_test.go`, `internal/scheduler/scheduler.go`, `internal/scheduler/scheduler_test.go`, `internal/repository/games.go`

**Interfaces (produces):**
- Domain: `GameStatus` enum (DRAFT/REGISTRATION/WAITING/ACTIVE/FINISHED/CANCELLED), `Game` struct, participant status enum.
- `game.Service` — `Create(adminID, title)`, `OpenRegistration`, `CloseRegistration`, `ExtendRegistration`, `SetSetting(deadline/budget/rules/title/timezone)`, `Finish`, `Cancel`; every mutation in a tx with state-check and audit row; settings-change notifications enqueued (pre-draw: registration deadline changes; post-draw: gift deadline/budget/rules/title). Deadline parse: `DD.MM.YYYY HH:MM` absolute (game tz, DST-ambiguity rejected) or relative `30m|12h|3d|7d`; gift deadline strictly > registration deadline; reopen needs future deadline.
- `scheduler.S` — scans due `scheduled_events` every 30 s (internal default), processes atomically+idempotently (schedule_version, state recheck), schedules registration/gift reminders per §10 skipping elapsed thresholds, recomputes on deadline change, auto-finish/cancel at gift deadline, catch-up after downtime.
- `game.Service.DeadlineCheck(now)` used by handlers directly (§5).

- [ ] Step 1: Tests: state transition legality (illegal ones error); partial unique index blocks second non-terminal game; deadline parse cases incl. DST ambiguous reject; gift deadline ordering; scheduler skips elapsed thresholds and doesn't duplicate after deadline change (schedule_version bump); auto-cancel of never-started game at gift deadline.
- [ ] Step 2–4: red→green.
- [ ] Step 5: Commit `feat: game state machine, settings, deadline scheduler`.

### Task 8: Sessions (FSM)

**Files:**
- Create: `internal/session/store.go`, `internal/session/store_test.go`, `internal/repository/sessions.go`

**Interfaces (produces):**
- `session.Store` — typed states enum per §14; `Get(userID)`, `Set(userID, state, payload, gameID)` (TTL 30 min), `Clear(userID)`; payload typed per state (string field + validation), expiry and cross-game rejection enforced at read.
- [ ] Step 1: Tests: persist across reopen, expiry, cross-game rejection, clear-on-cancel.
- [ ] Step 2–4: red→green.
- [ ] Step 5: Commit `feat: persistent input sessions`.

### Task 9: Registration

**Files:**
- Create: `internal/service/registration/service.go`, `internal/service/registration/service_test.go`, `internal/repository/participants.go`, `internal/repository/users.go`

**Interfaces (produces):**
- `registration.Service` — `Join`, `Decline`, `Withdraw`, `Rejoin`, `Exclude`, `Reinstate`, `CountRegistered`; deadline checked against clock; withdrawn→rejoin retains wishlist; excluded cannot rejoin; membership ops rejected after draw; each transition enqueues deduplicated admin notifications (idempotency key per transition type) in same tx; admin chat unreachable → delivery failure, no rollback (covered by outbox).
- [ ] Step 1: Tests: join/decline/rejoin/withdraw flows vs state+deadline; duplicate join idempotent; exclusion blocks rejoin; admin notifications queued once per event (overlapping admin+super-admin lists dedup); late join rejected with expired deadline even if scheduler pending.
- [ ] Step 2–4: red→green.
- [ ] Step 5: Commit `feat: registration flow and admin notifications`.

### Task 10: Wishlist

**Files:**
- Create: `internal/diff/diff.go`, `internal/diff/diff_test.go`, `internal/service/wishlist/service.go`, `internal/service/wishlist/service_test.go`, `internal/repository/wishlist.go`

**Interfaces (produces):**
- `diff.Lines(old, new string) string` — line-based, `+`/`-`/space prefixes, 2 lines context, single-line → old/new lines, bounded output with split helper returning chunks (lossless).
- `wishlist.Service` — `Get`, `Save(participantID, text)` (normalize CRLF/CR→LF, 2000 cp, identical → no-op no new revision, delete → empty revision), append-only revisions; post-draw change → enqueue notification to giver (reverse assignment lookup) with stream_key ordered after initial assignment; pre-draw → revision only. Long diffs → numbered chunks.
- [ ] Step 1: Diff tests per §20.1 (empty/single/multiline/add/delete/replace/unchanged/unicode/CRLF/max-length); service tests: no-op save, concurrent serialized revisions (two goroutines, both persist distinct revisions), notification routed to giver not receiver-of-gift, order after initial assignment (stream sequence).
- [ ] Step 2–4: red→green.
- [ ] Step 5: Commit `feat: wishlist revisions and diff notifications`.

### Task 11: Draw solver

**Files:**
- Create: `internal/service/draw/cycle.go`, `internal/service/draw/solver.go`, `internal/service/draw/validate.go`, `internal/service/draw/draw_test.go`, `internal/repository/assignments.go`, `internal/repository/rules.go`

**Interfaces (produces):**
- `draw.Edge allowed(giver, receiver, rules) bool` (§7.1 intersection rule).
- `draw.FastPath(n int, rnd *rand.Rand) []int` — Fisher–Yates with `crypto/rand`, connect consecutive in cycle.
- `draw.Solver` — preflight (≥3, nonzero degrees, strong connectivity, Hopcroft–Karp perfect matching), randomized bounded backtracking anchored at one vertex, closure only after all visited; result enum `OK|INFEASIBLE|SEARCH_LIMIT|CANCELLED`; limits 5 s / 1e6 expansions; injectable `rnd` + clock + context cancellation; single-flight per game (mutex).
- `draw.Validate(cycle, participants, rules) error` — independent revalidation (exact set, in/out=1, no self/reciprocal, single connected cycle, all edges legal).
- Repo: rule read helpers (modes+members), assignment insert.

- [ ] Step 1: Tests per §20.1: fast path n=3..1000 (set equality, uniqueness, no self/reciprocal, single cycle — cycle check helper); deterministic rnd; error <3; direction intersection incl. §7.1 example; empty explicit allowlist → 0 in/out degree; Hall-deficient; disjoint-cycles-only matching; strongly-connected+perfect-matching-but-no-Hamiltonian fixture (verified by exhaustive enumeration); feasibility equivalence with exhaustive enumeration for n=3..7 random graphs; timeout → SEARCH_LIMIT not INFEASIBLE; validate rejects illegal cycle.
- [ ] Step 2–4: red→green.
- [ ] Step 5: Commit `feat: draw solver with directional constraints`.

### Task 12: Assignment rules (super-admin)

**Files:**
- Create: `internal/service/rules/service.go`, `internal/service/rules/service_test.go`

**Interfaces (produces):**
- `rules.Service` — `SetDirection(gameID, participantID, dir, mode, members)` atomic; switching UNRESTRICTED clears members; empty allowlist saved only after confirm; changes restricted to pre-draw states (DRAFT/REGISTRATION/WAITING) before gift deadline; frozen after draw; constraint_version++ + audit row in same tx on effective change (no-op save → no bump); revision token for edit sessions → stale save rejected; independent per direction; rules of withdrawn members retained inactive; audit metadata has counts only.
- [ ] Step 1: Tests: direction independence; version bump vs no-op; stale revision rejected; frozen after draw; same-game/distinct FK enforcement; empty-vs-unrestricted distinction; no notification enqueued.
- [ ] Step 2–4: red→green.
- [ ] Step 5: Commit `feat: assignment rule management`.

### Task 13: Draw orchestration (snapshot → solve → commit)

**Files:**
- Create: `internal/service/draw/orchestrate.go`, `internal/service/draw/orchestrate_test.go`

**Interfaces (produces):**
- `draw.Service.StartGame(actorID, confirmationFingerprint)` — §7.4: confirm shows count/wishes/deadline; tx snapshot of roster+state+constraint_version (+roster fingerprint); solve outside tx (bounded ctx, single-flight); commit tx rechecks actor/state/deadlines/roster-membership-version/constraint-version/settings-version, revalidates edges, reads latest wishlist revisions at commit, inserts assignments with initial revision refs, closes registration, freezes membership+rules, enqueues initial notifications + admin stats, schedules gift reminders, → ACTIVE, audit; roster/constraint change → require fresh confirmation; failure → nothing persisted, registration stays open, super-admin review notification; ordinary-admin draw may proceed (no rule details exposed); `/check_assignment_rules` preview → feasible/infeasible/search_limit with safe diagnostics for super-admins only.
- [ ] Step 1: Tests: successful draw per §7.4 contract (state, assignments, notifications queued incl. full wishes + deadline, stream order); concurrent StartGame commits once (two goroutines); constraint version change during solve → stale reject; infeasible → state unchanged, registration not closed; delivery failure doesn't roll back (outbox behavior); preview never persists.
- [ ] Step 2–4: red→green.
- [ ] Step 5: Commit `feat: draw orchestration and commit boundary`.

### Task 14: Anonymous chat

**Files:**
- Create: `internal/service/chat/service.go`, `internal/service/chat/service_test.go`, `internal/repository/chat.go`

**Interfaces (produces):**
- `chat.Service` — two channels via assignment (giver↔recipient): `SendToRecipient`, `SendToSanta`, `Reply(messageRef)`, `History(assignmentSide, page)`; reply ref opaque internal ID resolved server-side, actor must be stored recipient; 2000 cp; rate limit 10/60 s across both channels enforced atomically via indexed timestamps (persisted, restart-safe); message + delivery event in same tx; rendered via fixed templates with name-only DTO; failure notice generic (no identity); revalidate ACTIVE+deadline at compose and save.
- [ ] Step 1: Tests per §20.2 A→B→C→A scenario: B replies to A; B writes C; no giver identity in rendered DTO/callbacks/errors; rate limit blocks 11th message (concurrent-safe); reply to foreign conversation rejected; history unauthorized access rejected; message after game end rejected.
- [ ] Step 2–4: red→green.
- [ ] Step 5: Commit `feat: anonymous chat channels`.

### Task 15: Gift readiness, reminders, terminal transitions

**Files:**
- Create: `internal/service/gift/service.go`, `internal/service/gift/service_test.go`

**Interfaces (produces):**
- `gift.Service` — toggle ready (ACTIVE, pre-deadline), stores timestamp; reminder templates (§10 table) wired into scheduler events; readiness rechecked at delivery; aggregate stats for admins (no assignments); automatic finish at gift deadline (ACTIVE) / cancel (never started) via scheduler; finish/cancel commands stop mutations, cancel pending notifications/scheduled events, inform queued senders generically; new game after terminal state without participant transfer.
- [ ] Step 1: Tests: toggle + timestamp; reminder suppression when ready; no reminders pre-draw; no duplicates after deadline reschedule; auto-finish/cancel transitions; cancel cancels pending deliveries; next game fresh roster.
- [ ] Step 2–4: red→green.
- [ ] Step 5: Commit `feat: gift readiness, reminders, terminal transitions`.

### Task 16: Telegram handlers, menus, admin/super-admin UX, commands

**Files:**
- Create: `internal/telegram/handlers/user.go`, `internal/telegram/handlers/registration.go`, `internal/telegram/handlers/wishlist.go`, `internal/telegram/handlers/chat.go`, `internal/telegram/handlers/admin.go`, `internal/telegram/handlers/superadmin.go`, `internal/telegram/callbacks/callbacks.go`, `internal/telegram/keyboards/keyboards.go`, `internal/telegram/handlers/handlers_test.go`
- Modify: `cmd/bot/main.go` (full wiring)

**Interfaces (consumes):** all services from tasks 7–15, `messages.Bundle`, `telegram.Client`, `session.Store`.

**Produces:** full app. Handlers: authorize by ID, deadline/state checks, sessions for input flows, callback data = opaque IDs + role checks, answer callbacks promptly, edit message when possible, `/start`/`/cancel` clear input. Admin dashboard per §11.1 (participants paginated 10/page, filters, cards, broadcast preview+confirm, delivery aggregates + retry). Super-admin dashboard + rule editor (paginated picker, search session, per-direction screens, `Проверить распределение`). All §11.2 commands registered with scopes/descriptions from bundle. All template files + manifest entries for every rendered screen (Russian copy per §12.3).

- [ ] Step 1: Handler tests with mock client + fake services: `/start` menus per state incl. finished-game read-only assignment; duplicate registration clicks idempotent; expired session rejected; stale callback from prior game rejected; ordinary admin denied super-admin screens (direct command + crafted callback); `/reload_templates` hot reload + rollback; broadcast preview→confirm→enqueue; command descriptions from templates; template-render outputs for admin/superadmin fixtures match key strings (§6.1, §7.2, §11 examples).
- [ ] Step 2–4: red→green.
- [ ] Step 5: Commit `feat: full bot UX — user, admin, super-admin flows`.

### Task 17: Templates complete + fuzz/privacy tests

**Files:**
- Modify: `templates/**` (complete every template/button/command description per §12 layout), `internal/messages/fuzz_test.go`, `internal/logx/privacy_test.go`, `tests/integration_test.go`

**Interfaces (consumes):** entire app wired in tests.

- [ ] Step 1: Fuzz test: arbitrary user/admin strings through all templates render literally + escaped. Privacy log test: fake token, raw API error, wish text, assignment pair values inserted via fake services → captured JSON logs contain none of them at any level incl. DEBUG; required events present (§16.2 lifecycle/summary).
- [ ] Step 2: Integration tests (temp SQLite + mock Telegram): full lifecycle §20.2 — create→register(3+)→close→draw→chat→wish-diff→ready→finish; restart persistence (reopen DB, state survives, outbox resumes); concurrent wishlist-vs-draw; duplicate update replay; 429 handling end-to-end.
- [ ] Step 3: Run: `gofmt -w . && go vet ./... && go test ./... && go test -race ./... && go build ./cmd/bot` — all green.
- [ ] Step 4: Commit `test: privacy, fuzz, integration coverage`.

### Task 18: Deployment + README

**Files:**
- Create: `Dockerfile` (multi-stage, non-root, CA certs, tzdata, bundled templates, no source/secrets), `compose.yaml` (per §19 example), `.dockerignore`, `README.md` (setup, admin chat bootstrap, backup incl. WAL, template override+reload, upgrade, privacy warning per §19)

- [ ] Step 1: `docker compose config` valid; build image; smoke-test startup with throwaway config + mock API URL; `/data` writable; graceful SIGTERM stop logged.
- [ ] Step 2: Commit `feat: docker deployment and docs`.
- [ ] Step 3: Final report per §0 (features, decisions, test results, deployment, limitations).

## Self-review notes

- Spec §6.2 admin notification examples, §11 menu layouts → Task 16 templates/fixtures.
- §12.2 hot reload → Task 4 + Task 16 `/reload_templates`.
- §15 stream ordering → Task 6; multipart delivery → Client splitting in Task 5 + per-part progress noted in Task 6 tests (long-message path).
- §16.2 required log events covered by logx usage in services (Tasks 3,6,7,11,13) + privacy test (Task 17).
- Operational summary ticker (60 s) → Task 3/app wiring in Task 16 wiring step.
