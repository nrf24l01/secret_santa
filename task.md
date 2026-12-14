# Secret Santa Telegram Bot — Implementation Task

**Version:** 1.1  
**Deliverable:** Complete, tested, deployable application, not a design document or prototype.  
**Stack:** Go, SQLite, Telegram Bot API, Docker Compose.  
**User interface language:** Russian. This specification and developer documentation are in English.

## 0. Instructions for the implementation agent

Implement the application described in this document in the target repository. If the repository already contains code, inspect it first and preserve unrelated changes. If it is empty, initialize a Go module and create the project from scratch.

- Treat the requirements marked MUST as acceptance criteria. Examples illustrate behavior; do not hardcode their dates, names, IDs, or counts.
- Implement the actual application, migrations, tests, Russian templates, example configuration, Dockerfile, Compose file, and README. Do not stop after generating a plan, scaffolding, mock handlers, or TODOs.
- Keep the implementation small, idiomatic, and maintainable. Prefer standard-library components and well-maintained dependencies. Do not introduce external infrastructure or unnecessary abstraction layers.
- Pin dependency versions in `go.mod` and commit `go.sum`. Check the actual APIs of the selected dependencies instead of inventing methods.
- Use dependency injection where useful for tests (clock, Telegram transport, randomness, repository boundaries). Avoid global mutable state.
- Run formatting, tests, race detection, vet, and build. Exercise the Docker deployment if the environment supports it. Never claim a check passed if it was not run.
- At completion, report implemented features, significant decisions, test results, deployment instructions, and any remaining limitations. Do not silently omit requirements.

## 1. Product scope

Build a Telegram bot for organizing Secret Santa. Users join via `/start`, optionally submit wishes, wait for the administrator to start the game, and receive the identity and current wishes of the person they will give a present to. They receive subsequent wish changes as diffs and can communicate with that recipient anonymously. They can also contact their own Santa and mark their gift as ready.

The bot MUST support:

- One global game at a time; no parallel games, rooms, organizations, group-specific games, or invitations required.
- Registration deadline and gift-giving deadline, both configured in the bot by administrators.
- Manual draw initiation using `/start_game`; closing registration never automatically starts the draw.
- One incoming and one outgoing assignment per participant; no self-assignments and no reciprocal pairs.
- Administrator notifications on new registrations, withdrawals, and rejoins.
- A separate super-admin role with private, directional, per-participant assignment allowlists; the draw must obey every configured restriction.
- Optional, versioned wishlists that remain editable after the draw until the game ends.
- Full current recipient wishlist in the initial assignment message and subsequent change notifications to the correct giver.
- Two independent, bidirectional communication channels for every participant: their recipient and their own Santa.
- Persistent game state, notifications, conversations, and input sessions.
- Concise, natural Russian messages, with all bot-visible text and button captions externalized into templates.
- Structured, privacy-preserving application logging.

Private Telegram chats only. No web frontend, Redis, PostgreSQL, message broker, or external scheduler. One application process and one SQLite database are sufficient.

## 2. Technology and deployment constraints

| Component | Requirement |
|---|---|
| Language | Go |
| Telegram library | `github.com/go-telegram/bot`, or an equivalent adapter if needed for reliable update acknowledgement |
| Transport | Long polling with a configurable Bot API base URL |
| Storage | SQLite, `modernc.org/sqlite` (pure Go) |
| Migrations | Goose, embedded or bundled with the executable |
| Templates | Go `text/template` with controlled HTML escaping |
| Configuration | YAML |
| Logs | `log/slog`, structured JSON to stdout |
| Async delivery | SQLite transactional outbox |
| Tests | Go `testing`, mock Telegram HTTP server, temporary SQLite database |
| Deployment | One Docker Compose service |

Use a current supported Go toolchain available in the implementation environment. Do not add a dependency merely to replace a few lines of simple standard-library code.

## 3. Configuration

The YAML configuration MUST contain exactly these application settings:

```yaml
telegram:
  token: "BOT_TOKEN"
  api_url: "https://api.telegram.org"
admins:
  - 123456789
  - 987654321
super_admins:
  - 112233445
```

- `telegram.token`: bot token.
- `telegram.api_url`: base URL of the official or self-hosted Telegram Bot API, including a reverse proxy if required. The adapter must build the correct API endpoint without hardcoding the public host elsewhere.
- `admins`: ordinary administrator Telegram user IDs, represented as signed 64-bit integers. May be empty.
- `super_admins`: super-admin Telegram user IDs, represented as signed 64-bit integers. Require at least one valid super-admin. Super-admins inherit every ordinary admin permission. Deduplicate within each list and across the union for notifications; overlap grants the higher role. No role changes through Telegram. Reject invalid or non-positive IDs.

No game settings, assignment restrictions, log-level settings, timezone, limits, or other application configuration keys may be added. Use internal defaults for technical parameters. All game settings are managed through Telegram and persisted in SQLite.

Fixed container paths:

```text
/app/config.yaml
/app/templates/
/data/santa.db
```

Validate YAML strictly, reject unknown keys and invalid values, check the database and migrations, load the timezone database, and validate the full template set at startup. The API URL must be an absolute HTTP(S) URL with a host; reject credentials, fragments, and query components. Do not make the URL a user-editable setting in the bot.

Never log the token, raw configuration, full Telegram request URL, or credentials in HTTP errors. Configuration errors must identify the offending field without printing secrets. Exit nonzero on fatal initialization failures.

## 4. Roles and authorization

**Participant:** join/decline, withdraw while registration is open, view and edit own wishes, view own assignment, receive wishlist diffs, communicate in authorized channels, mark own gift ready.

**Administrator:** all participant capabilities if registered, plus create/configure games, manage registration, list/filter participants, exclude or reinstate participants before the draw, initiate draw, broadcast announcements, view readiness and delivery statistics, retry failed notifications, reload templates, finish/cancel the game.

**Super-admin:** inherits all administrator capabilities and exclusively manages, views, and validates directional assignment allowlists for the current game. Ordinary admins may initiate a compliant draw but cannot read or modify restrictions, invoke detailed diagnostics, or bypass the solver. No role-management UI and no manual assignment/reroll endpoint.

- Authorize using the Telegram user ID from the trusted update, never username, display name, chat text, or a callback-supplied ID.
- Check permissions on every administrative command, callback, and resumed input session.
- Ignore group/channel updates; do not disclose game information outside private chats.
- Validate game scope, resource ownership, operation state, and deadline for every action, including stale callback buttons.
- Neither administrators nor super-admins may view the committed assignment graph or private conversation contents via the bot interface. An admin who participates can see their own recipient like any participant. Super-admins can see configured restrictions, which may logically reveal some assignments (especially singleton lists); do not claim anonymity against a super-admin who can infer the result from restrictions. Never show constraints to participants or ordinary admins.
- The server/database operator is trusted and could technically inspect stored assignments and conversations. Do not claim cryptographic anonymity against that operator.

## 5. Game state machine and settings

States:

| State | Meaning |
|---|---|
| `DRAFT` | Game exists but registration has not opened |
| `REGISTRATION` | Registration is open |
| `WAITING` | Registration is closed; waiting for manual draw |
| `ACTIVE` | Draw completed; gift preparation and messaging enabled |
| `FINISHED` | Game completed |
| `CANCELLED` | Game cancelled or never started before gift deadline |

Transitions:

```text
DRAFT -> REGISTRATION -> WAITING -> ACTIVE -> FINISHED
          ^                |
          +---- reopen ----+
REGISTRATION -> ACTIVE (early draw with confirmation)
Any non-terminal state -> CANCELLED
```

The database MUST enforce at most one non-terminal game (e.g. partial unique index on a constant). Terminal games are retained in storage. A new game is possible only after the previous game has finished or been cancelled. No automatic transfer of participants and no game selection UI.

### 5.1 Settings

| Setting | Required before opening registration | Editable after draw |
|---|---|---|
| Game title (default: Тайный Санта) | Yes | Yes |
| Registration deadline | Yes | No |
| Gift-giving deadline | Yes | Yes, future values only |
| IANA timezone (default UTC) | Yes | Yes |
| Gift budget, free text | No | Yes |
| Additional rules, free text | No | Yes |

Administrators can enter absolute date/time (`DD.MM.YYYY HH:MM`) or relative duration (`30m`, `12h`, `3d`, `7d`). Display the timezone when requesting and confirming absolute dates. Reject ambiguous/nonexistent local times at DST transitions or explicitly request an unambiguous offset. Store UTC timestamps consistently; timezone changes affect display only, not the actual instants.

Gift deadline MUST be strictly later than registration deadline. When opening/reopening registration, its deadline must be in the future. Reopening or extending registration after it has closed is permitted before the draw, but requires a future deadline. Manual closure does not automatically alter the configured deadline.

After the draw, notify all participants of material setting changes (gift deadline, budget, rules, title if relevant); show the old and new gift deadlines. Before the draw, notify registered participants of registration deadline changes.

At registration deadline: close registration, freeze self-service membership, notify participants and admins, wait for manual draw. At gift deadline: automatically finish an active game; cancel a game that never started. Admins may finish an active game earlier or cancel any non-terminal game after confirmation.

All relevant handlers MUST enforce deadlines directly against the clock and persisted settings; a delayed scheduler must not allow late registration or messaging. Use transactions to serialize state transitions and membership changes.

## 6. Registration

### 6.1 User flow

`/start` opens the current menu. For an eligible unregistered user while registration is open:

```text
Тайный Санта

Регистрация до 20 декабря, 18:00.
Вручение подарков до 28 декабря, 18:00.
Бюджет: 1500 ₽.

Участвуешь?

[Участвую] [Не участвую]
```

Omit unset optional fields. On acceptance, register immediately, enqueue admin notifications transactionally, then prompt for wishes:

```text
Ты в списке.

Что бы ты хотел получить в подарок?
Можно добавить ссылки или указать, что не стоит дарить.

[Пропустить]
```

Wishes are optional. Skipping, abandoning the input session, or restarting the bot must not undo registration. On refusal, do not register; allow a later change of mind while registration is open. On repeated `/start`, open the appropriate current menu without duplicate registrations or notifications.

A registered user can withdraw during `REGISTRATION` before its deadline after confirmation. A withdrawn user can rejoin; retain their previous wishlist. Administratively excluded users cannot rejoin until reinstated by an admin. Admin exclusion/reinstatement is allowed before draw (including `WAITING`); all membership operations must be disabled after draw.

For unregistered users after closure: `Регистрация закончилась.` If no current game exists: `Сейчас игры нет.` A previous participant may view their most recent finished game's own assignment until a new current game takes precedence; never apply old buttons to a new game.

### 6.2 Administrator notifications

Every configured ordinary administrator and super-admin (deduplicated union) gets a separate notification immediately queued on a successful new registration, withdrawal, or rejoin. An administrator must have started a private chat with the bot to be reachable by Telegram; handle inaccessible admin chats as delivery failures without rolling back registration.

```text
Новый участник

Александр Иванов (@alex)
Всего участников: 17.

[Карточка участника] [Список участников]
```

For rejoin: `Александр Иванов снова участвует.` For withdrawal: `Александр Иванов отказался от участия.` Include updated counts. Record transition-specific idempotency keys so an actual later rejoin is not suppressed by an earlier notification. Duplicate clicks do not create duplicate events.

## 7. Draw and assignment

### 7.1 Invariants and directional allowlists

Minimum participant count: three. Each registered participant gives exactly one gift and receives exactly one gift. No self-assignment, no reciprocal pairs, no omitted participants. Preserve the existing requirement of **one connected directed cycle** through every eligible participant.

For every participant `P`, a super-admin may independently configure two allowlists for the current game:

| Setting | Meaning |
|---|---|
| `allowed_recipients(P)` (outgoing) | P may give a gift only to one of these users. |
| `allowed_givers(P)` (incoming) | Only one of these users may give a gift to P. |

Each direction has an explicit mode, `UNRESTRICTED` or `ALLOWLIST`. Unrestricted is the default and includes all otherwise eligible participants except self. An allowlist contains exactly the selected users; new registrations are not automatically added. An empty explicit allowlist permits nobody and makes a draw involving that participant infeasible; the UI must warn and require confirmation. Clearing a restriction means switching to `UNRESTRICTED`, not saving an empty list. A singleton list is a hard restriction, not a preference.

A directed edge `G -> R` is legal if and only if:

```text
G and R are currently REGISTERED in the same game
AND G != R
AND (G.outgoing_mode == UNRESTRICTED OR R in G.allowed_recipients)
AND (R.incoming_mode == UNRESTRICTED OR G in R.allowed_givers)
```

Both ends must agree. Changing an outgoing list must not implicitly change any incoming list, or vice versa. A user appearing in an allowlist is not required to be chosen unless the constraints force that outcome. Never interpret these lists as undirected relationships or registration/access allowlists.

Example: A's outgoing list is {B, C}; A's incoming list is {D, E}. B permits only D to give to B. Therefore A -> B is forbidden, while A -> C is legal if C permits A. A valid full cycle is A -> C -> D -> B -> E -> A, assuming all unspecified directions are unrestricted. A receives from E, which is on A's incoming list. Both ends of every edge are checked.

Restrictions are per game, persisted in SQLite, keyed by immutable participant IDs, never by mutable usernames. Only users with a participant record in the current game can be selected; existing registered participants are the selectable default. Restrictions involving withdrawn/excluded participants are retained but inactive until reinstatement/rejoin. Do not silently remove or expand an allowlist when a listed user leaves. Warn the super-admin about stale entries and evaluate against the actual registered roster. New games start without restrictions. No parallel-game functionality.

### 7.2 Super-admin management and validation

Expose a private `/superadmin` dashboard and `/assignment_rules` menu (also reachable from the super-admin's ordinary admin dashboard). Provide paginated participant selection, name/username search, a participant detail page and independent controls for both directions: view current mode and selection, switch to unrestricted, select/deselect users, save atomically, cancel, and clear after confirmation. Support editing a full list without losing selection across pages. Do not expose hidden restrictions in ordinary admin cards, commands, notifications, or participant-facing messages. Callback data uses opaque identifiers or short internal IDs and must be role-, actor-, game- and session-checked on every request. Never treat a supplied callback ID as authority.

Example Russian UI (all text/buttons external templates):

```text
Ограничения: Александр (@alex)

Кому может дарить: Анна, Дмитрий
Кто может дарить ему: Иван, Мария

[Кому может дарить]
[Кто может дарить]
[Проверить распределение]
[Назад]
```

Allow edits only before the committed draw (`DRAFT`, `REGISTRATION`, `WAITING`), before the gift deadline. Editing in DRAFT is useful only if participant records already exist; do not create phantom participants to populate lists. The database, not the current menu, is authoritative. Concurrent edit sessions must carry the constraint revision; reject stale saves and reload current values instead of overwriting newer edits. Every effective change increments the game constraint version and creates a privacy-preserving audit record in the same transaction. No-op saves do not increment the version. Never notify the affected participant or list members of rule changes. Do not render user names or search input as template source; use escaped template data, including in super-admin screens and errors (SSTI prevention).

Provide a read-only `Проверить распределение` action, based on the current roster and rules. Report one of: feasible, proven infeasible, or search limit reached (unknown). For super-admins show useful diagnostics such as participants with no legal incoming/outgoing edges, conflicting singleton constraints, missing candidates after withdrawal, and matching/graph failures. Do not show a candidate complete assignment or a sample draw, and do not persist a preview as the actual draw. Ordinary admins see only generic failure status, e.g. `Не удалось подобрать распределение. Обратись к суперадминистратору.` Distinguish an exhausted search budget from proven infeasibility in safe status messages. A feasible preview is not a reservation and must be revalidated at draw time.

### 7.3 Draw algorithm and feasibility

- **Unrestricted fast path:** preserve unbiased Fisher–Yates using `crypto/rand`, then connect consecutive participants in one cycle. O(n) time and space. Handle randomness failure.
- **Constrained path:** build the directed graph of legal edges using the intersection rule in section 7.1. Find a Hamiltonian directed cycle covering every registered participant exactly once. A perfect bipartite matching alone is insufficient: it can contain disconnected cycles or reciprocal pairs. Do not weaken the single-cycle requirement.
- Preflight checks: minimum roster, nonzero in/out degree for every vertex, strong connectivity, and a perfect matching of outgoing/incoming copies of the graph (e.g. Hopcroft–Karp). These are necessary but not sufficient. A proven failed necessary condition means infeasible.
- Implement randomized bounded complete search (e.g. backtracking over a path anchored at one vertex, randomized candidate order with constraint-aware pruning, and explicit closure to the anchor only after all vertices are visited). Equivalent exact constraint solver is acceptable if lightweight and compatible with the deployment constraints. Use `crypto/rand` for candidate randomization; injectable deterministic randomness for tests. The constrained solver need not sample uniformly across all feasible cycles; document that it is randomized, not necessarily uniform. Never describe first-found randomized search as uniform sampling.
- Prune only when a necessary condition cannot be met. Avoid premature cycle closure, repeated vertices, and reciprocal edges. Preserve correctness even with singleton lists and overlapping restrictions. If complete search exhausts all possibilities, return `INFEASIBLE`; if time/node budget or cancellation stops the search, return `SEARCH_LIMIT` or `CANCELLED`, never falsely claim infeasibility. No unbounded retry-until-valid loops. Directed Hamiltonian cycle feasibility is NP-complete, so do not claim the constrained path is O(n) or guaranteed to solve arbitrary 1000-user constraints within a fixed budget.
- Default internal search limit: 5 seconds and 1,000,000 search expansions per request, whichever occurs first; allow adjustment of these internal constants based on testing, not new YAML settings. Include graph construction and preflight checks in the context deadline. Limit concurrent solver operations to one per game/process, keep the bot responsive, and do not persist or send partial results. The 1000-user target applies to the unrestricted fast path and ordinary operations; document constrained benchmark results and limitations.
- Validate the candidate independently before persistence: exact participant set, one outgoing and one incoming edge per participant, no self-edges, no reciprocal pairs, one connected cycle, and every edge permitted by both directional restrictions. No fallback to unrestricted draw, forced pairing, dropping participants, or silently changing restrictions when infeasible or timed out.

### 7.4 Initiation and transaction boundary

`/start_game` and the admin panel show a confirmation with participant count, number with/without wishes, and gift deadline. Explain that membership becomes immutable. If registration is open, explicitly indicate that starting closes it early. Do not display rule details to ordinary admins.

On confirmation, revalidate actor, game ID, current state, actual participant count, and deadlines. If the roster/settings/constraint version changed materially since confirmation, show an updated confirmation rather than silently proceeding.

Take a consistent snapshot of the eligible roster, game state/settings, and constraint version in a short database transaction. Run the potentially expensive solver outside the write transaction using this snapshot, a bounded context, and a per-game single-flight guard. On success, acquire a write transaction and recheck actor, state, deadlines, exact roster (including membership version), and constraint/settings version. If any relevant value changed, discard the candidate and require fresh confirmation; never commit a stale result. Read the latest wishlist revisions at commit time, so concurrent wishlist edits do not make initial wishes stale. Revalidate all candidate edges against the current constraints before committing.

Atomically close registration if necessary, freeze membership and rules, persist all assignments, snapshot the recipient's latest wishlist revision (or absence), enqueue initial notifications, schedule gift reminders, transition to `ACTIVE`, and record an audit event. Never perform Telegram HTTP calls or expensive search inside the write transaction. Roll back everything on failure. Competing draw requests can commit only once, including after process restart.

On infeasibility, timeout, cancellation, or solver failure: do not create any assignments or initial notifications, do not transition to ACTIVE, and do not close registration merely because a draw was attempted. Normal deadline processing still applies. Provide safe diagnostics to the initiating admin and a private super-admin notification that rules need review (no assignment data). A new attempt is allowed only before a successful commit. After a successful commit, constraints and assignments are immutable; no rerolls, no manual overrides.

### 7.5 Initial participant notification

```text
Ты даришь подарок: Александр Иванов (@alex).

Пожелания:
Книга по электронике.
Чёрный чай.
Не дарить сладкое.

Вручение до 28 декабря, 18:00.
Бюджет: 1500 ₽.

[Пожелания получателя] [Написать получателю]
[Мои пожелания] [Главное меню]
```

If no wishes: `Пожеланий пока нет.` The full text is required in the initial assignment, not merely a link or button. Include gift deadline and optional budget. Display the recipient's actual name and optional username; if no username, a Telegram profile link by ID is optional where supported, with a safe fallback.

The giver must never receive the identity of their own Santa. `/recipient` retrieves the persisted assignment and latest wishes without requiring the original notification.

Admins receive draw statistics: number of participants/assignments, queued/delivered/failed delivery counts. Immediately after draw, counts must reflect that messages are queued, not pretend that delivery has completed. Provide an updated delivery summary or accessible status page. Delivery failure never rolls back the draw or changes assignments.

## 8. Wishlists and diffs

### 8.1 Content and revisions

Plain text, multiline lists, and links. Optional. Maximum 2000 Unicode code points. Allow an active participant to view, replace, or delete their own wishlist in `REGISTRATION`, `WAITING`, and `ACTIVE` before the gift deadline. Reject edits after game completion/cancellation.

Store an append-only revision per actual change, with monotonically increasing revision number and full text. Normalize CRLF/CR to LF consistently. Do not modify the rest of the text arbitrarily. Saving identical normalized text is a no-op. Deleting creates an empty revision; deleting an already empty wishlist is a no-op. A never-created wishlist can be represented as revision zero/absence.

```text
Твои пожелания

Книга по электронике.
Чёрный чай.

[Изменить] [Удалить] [Назад]
```

Prompt for replacement text; show current wishes. Confirm deletion. User input is data, never a template or formatting source. Prevent SSTI by never parsing user text or re-rendering interpolated output; escape HTML separately.

### 8.2 Routing and rendering

Before draw: store revisions only, no giver notification. After draw: each actual change produces a notification for the participant who gives to the wishlist owner (`assignments.receiver_id = owner_participant_id`), NOT the person to whom the owner gives. Restrict lookup to the current game.

For newly added wishes, send full new text. For changes, send a readable diff. For removal, notify that wishes were removed. All variants have a button for latest full wishes.

```text
Александр: изменения пожеланий

  Книга по электронике.
- Чёрный чай.
+ Зелёный чай.
+ Настольная игра.
  Не дарить сладкое.

[Все пожелания]
```

Use line-based diff with bounded context (e.g. 2 unchanged lines on each side); optional word-level refinement is acceptable but not required. Use `+`, `-`, and space prefixes; render in Telegram `<pre>` with escaped text. Do not rely on syntax coloring. For single-line text, show the old and new lines. For very large diffs, split into safe numbered chunks or present a concise change notice plus the full new text if lossless diff delivery is impossible. Do not silently truncate changed content.

Persist revision and outbox event in the same transaction. Use immutable old/new revision references or snapshots. Serialize concurrent edits to prevent duplicate revision numbers and lost updates. Initial assignment and diffs share an ordered delivery stream; no diff may be delivered before the initial assignment in that stream. On permanent failure, expose the problem and allow recovery by sending the full latest wishlist as a clearly labeled resynchronization, not a misleading orphan diff.

The wishlist owner must not learn the identity of their giver through delivery confirmations, callback data, logs, or errors.

## 9. Anonymous messaging

Each assignment is a separate bidirectional conversation. For `A -> B -> C -> A`, B has an incoming conversation with A (B's anonymous Santa) and an outgoing conversation with C (B's recipient). These must never be conflated.

### 9.1 User actions

- `Написать получателю`: compose a message to the user's assigned recipient.
- `Написать Тайному Санте`: compose to the user's own giver, without learning that giver's identity. This can be initiated without a prior question.
- `Ответить`: reply to a particular received message in its original conversation.
- `Переписки`: view recent messages in either channel separately, paginated in chronological order.

Giver receives an input prompt:

```text
Сообщение для Александра.
Получатель не увидит, кто его отправил.

[Отмена]
```

Recipient receives:

```text
Сообщение от Тайного Санты

Какой размер футболки ты носишь?

[Ответить]
```

Giver receives the reply:

```text
Сообщение от Александра

Обычно ношу L.

[Ответить]
```

A queued message is acknowledged as queued (`Сообщение в очереди.`). Only confirm delivery after Telegram accepts the send (`Сообщение отправлено.`). Do not claim that the human read it. On permanent failure, send a generic failure notice to the sender without revealing hidden identity.

### 9.2 Routing and security

- Active game only, before gift deadline. Validate actor membership and assignment ownership at compose time and again when saving.
- Reply callback contains an opaque internal message reference (not Telegram user IDs); resolve the stored message server-side, ensure the actor was its recipient, ensure its assignment belongs to the current active game, and derive the counterpart from that assignment.
- Persist message and delivery event atomically. Validate that both sender and recipient are the endpoints of the assignment, and any `reply_to` belongs to the same conversation.
- Send a new message as the bot with `sendMessage`; never forward the original message or reuse original message entities/metadata.
- Anonymous sender DTO must not include giver name, username, Telegram ID, profile links, or a full user object. Hidden identity must not appear in reply payloads or error text.
- No attachments, contacts, locations, voice, or forwarded media. Plain text and links only. Disable link previews. User-provided text may itself reveal identity; the bot does not guarantee anonymity against deliberate self-disclosure or external tracking links.
- Maximum message length: 2000 Unicode code points. Rate limit: 10 accepted outgoing chat messages per user per rolling 60 seconds, across both channels. Enforce atomically and persist enough state to survive restarts (e.g. query indexed message timestamps). Rate limiting must not reveal counterpart identity.
- Render using fixed trusted templates with escaped DTO text. Never interpret message text as template source; prevent SSTI and HTML injection.
- Administrators cannot read conversations via the bot or inspect their private delivery payloads. Application logs must not contain conversation contents or giver/recipient pairs.

## 10. Gift readiness, deadlines, and reminders

Participants can toggle their own gift-ready status during `ACTIVE`, before gift deadline. Store readiness and its timestamp. Do not notify the recipient automatically. Administrators can see aggregate counts and individual readiness, never assignments. Ready is not the same as delivered.

Reminder schedule:

| Event | Audience |
|---|---|
| Registration deadline - 24h / - 1h | Registered participants |
| Registration closed | Registered participants and admins |
| Gift deadline - 7d / - 3d / - 24h / - 3h | Active participants whose gifts are not ready |
| Gift deadline reached | Participants and admins |

Do not schedule thresholds already elapsed when the schedule is created. If the bot was down, process mandatory deadline transitions on recovery and skip obsolete reminders; at most one relevant catch-up reminder if needed. Recompute pending schedules when relevant settings change. Cancel obsolete events and check schedule version and state before processing and delivery. Recheck gift readiness immediately before reminder delivery. Do not send gift reminders before the draw.

```text
До вручения подарков осталось 3 дня.

Твой получатель — Александр.

[Пожелания получателя] [Подарок готов]
```

Persist scheduled events. Processing an event and creating its notifications must be atomic and idempotent. Separate registration and gift schedule revisions, or otherwise ensure changing one deadline does not duplicate reminders for the other. On completion/cancellation, stop mutations and anonymous messaging. Cancel obsolete pending reminders and private chat/wishlist delivery events according to state; never deliver an old game's assignments to a new game. Inform affected senders generically when a queued message cannot be delivered due to game closure. Historical records remain stored.

## 11. User and administrator UX

Use inline keyboards for all core workflows. `/start` opens the appropriate menu and cancels outstanding input. `/cancel` cancels input. `/help` shows commands. `Назад` navigates back. Confirm destructive actions. Prefer editing the current menu message when possible, but send notifications separately. If edit is impossible, send a new menu. Answer callback queries promptly. Never let a callback from a prior game modify the current game.

User menu during registration: own wishes, edit wishes, rules, withdraw. During waiting: same except withdraw. During active game:

```text
Тайный Санта

Ты даришь подарок: Александр (@alex).
Вручение до 28 декабря, 18:00.
Бюджет: 1500 ₽.
Подарок пока не готов.

[Пожелания получателя]
[Написать получателю] [Написать Тайному Санте]
[Переписки]
[Мои пожелания] [Изменить пожелания]
[Подарок готов]
[Правила игры]
```

Terminal state: show that the game ended; own assignment remains readable for a finished game as described in section 6. No editing or messaging.

### 11.1 Admin dashboard

`/admin`: no current game -> create button. Draft -> settings and open registration. Registration/waiting -> status, registration/gift deadlines, counts, participants, settings, close/reopen as appropriate, start game, broadcast, cancel. Active -> participant count, wishlist count, ready count, assignment delivery counts, gift deadline, participants, settings, delivery issues, broadcast, finish/cancel.

Participant list: paginate up to 10 per page with stable ordering. Filters: all, registered, withdrawn, excluded, with/without wishes, ready/not ready, failed assignment delivery. Individual card: display name, username, Telegram ID, registration time, status, current wishes, readiness; exclusion/reinstatement only before draw. No counterpart identity displayed. Only super-admins receive the additional assignment-rule management entry point; ordinary admins cannot access rule details even through direct commands or crafted callbacks.

Announcements: input plain text, preview, confirm, enqueue for current registered participants. Treat even admin announcement text and game settings as untrusted template data. No admin-provided template code or raw HTML. Avoid SSTI by rendering them through fixed trusted templates with proper escaping.

Delivery management: show safe aggregate counts and per-recipient assignment failures, attempt counts, sanitized error classification, last attempt, and retry action. For anonymous messages and wishlist notifications, do not expose routing or payload details to administrators; use aggregate operational counts or opaque retry actions that cannot reveal pairs. Retrying never changes assignments. No raw outbox inspection UI.

### 11.2 Commands

| User command | Purpose |
|---|---|
| `/start` | Current menu |
| `/join` | Join |
| `/leave` | Withdraw |
| `/wish` | Edit wishes |
| `/my_wish` | Own wishes |
| `/recipient` | Assigned recipient and current wishes |
| `/ask` | Write to recipient |
| `/santa` | Write to own Santa |
| `/chats` | Conversation history |
| `/status` | Game status |
| `/ready` | Gift readiness menu |
| `/cancel` | Cancel input |
| `/help` | Help |

| Admin command | Purpose |
|---|---|
| `/admin` | Dashboard |
| `/create_game` | Create game |
| `/settings` | Configure game |
| `/open_registration` | Open/reopen registration |
| `/close_registration` | Close registration |
| `/extend_registration` | Change registration deadline |
| `/users` | Participants |
| `/kick` | Exclude participant |
| `/stats` | Statistics |
| `/start_game` | Confirm/start draw |
| `/broadcast` | Announce |
| `/retry_notifications` | Retry failed delivery |
| `/reload_templates` | Reload trusted local templates |
| `/finish_game` | Finish active game |
| `/cancel_game` | Cancel non-terminal game |

| Super-admin command | Purpose |
|---|---|
| `/superadmin` | Private super-admin dashboard |
| `/assignment_rules` | Manage directional allowlists |
| `/check_assignment_rules` | Validate feasibility without starting a draw |

Expose ordinary command descriptions to users and use private admin-specific command scopes where supported. Use a separate private command scope for super-admin commands where supported. Authorization is independent of command visibility. Descriptions must be loaded from templates, not hardcoded.

## 12. External message templates

ALL user-visible strings MUST be external files: texts, titles, button captions (including dynamic captions), command descriptions, validation errors, callback alerts, empty states, status labels, confirmation prompts, notification texts, date formats, count/pluralization forms, diff labels, and delivery status messages. Internal logs and technical error codes are not UI strings and need not be templated.

Suggested layout (extend to cover every implemented scenario):

```text
templates/
  manifest.yaml
  ru/
    common/{buttons,errors,statuses,commands,formats}.yaml
    user/{menu,help,rules,no_game}.tmpl
    registration/{invitation,registered,declined,leave_confirm,withdrawn,closed}.tmpl
    wishlist/{input,current,saved,added,changed,deleted,diff,resync}.tmpl
    game/{assignment,waiting,deadline_changed,settings_changed,gift_ready,gift_not_ready,finished,cancelled}.tmpl
    chat/{compose_to_recipient,compose_to_santa,incoming_from_santa,incoming_from_recipient,history,queued,sent,delivery_failed}.tmpl
    admin/{dashboard,settings,participants,participant,participant_joined,participant_left,participant_rejoined,draw_confirm,draw_result,statistics,broadcast_preview,broadcast,delivery_failed,templates_reloaded}.tmpl
    superadmin/{dashboard,participant_rules,rule_picker,rule_confirm,rule_saved,stale_edit,feasible,infeasible,search_limit,draw_blocked}.tmpl
    reminders/{registration,gift_deadline}.tmpl
```

### 12.1 Rendering contract

Use a fixed registry of template IDs mapped to strongly typed, minimal DTOs. Prefer Go `text/template` with Telegram HTML `ParseMode` and an explicit, centrally enforced escaping strategy. Templates are trusted operator-provided source files, whereas all data passed into them is untrusted. Do not confuse HTML escaping with prevention of SSTI.

Example `game/assignment.tmpl`:

```html
Ты даришь подарок: <b>{{ escape .RecipientName }}</b>{{ if .RecipientUsername }} (@{{ escape .RecipientUsername }}){{ end }}.

<b>Пожелания</b>
{{ if .Wishlist }}{{ escape .Wishlist }}{{ else }}Пожеланий пока нет.{{ end }}

Вручение до {{ date .GiftDeadline .Timezone }}.
{{ if .Budget }}Бюджет: {{ escape .Budget }}.{{ end }}
```

Example `wishlist/changed.tmpl`:

```html
<b>{{ escape .RecipientName }}: изменения пожеланий</b>

<pre>{{ escape .Diff }}</pre>
```

Example `chat/incoming_from_santa.tmpl`:

```html
<b>Сообщение от Тайного Санты</b>

{{ escape .Text }}
```

Example button catalog:

```yaml
join: "Участвую"
decline: "Не участвую"
chat_recipient: "Написать получателю"
chat_santa: "Написать Тайному Санте"
chat_reply: "Ответить"
confirm: "Подтвердить"
cancel: "Отмена"
back: "Назад"
```

The renderer must enforce that untrusted fields are escaped in text contexts, and that dynamic URL attributes (if any) use separately validated, escaped URLs. Prefer automated validation of allowed template actions or a pre-escaped typed view model to relying on every author remembering `escape`. Do not double-escape. Button labels and command descriptions are plain text, not HTML.

Only trusted files in the fixed template directory may be parsed. Never call `Parse` with input, database payloads, announcements, or any interpolated output; never concatenate data into template source or execute a second rendering pass. Template IDs are internal constants, not arbitrary paths. Reject path traversal and unexpected symlinks. No editing template source via Telegram, including administrators. Expose only pure formatting helpers (date, escaping, pluralization); no shell, filesystem, network, environment, dynamic parsing, or service objects in templates. Pass DTOs of primitive values rather than configuration, repositories, clients, or objects with dangerous methods. A wish containing `{{ .Token }}` must display literally, not execute. These requirements apply to every renderer and every notification type.

### 12.2 Loading and hot reload

On startup, load manifest, require all expected IDs/labels, parse all templates, check functions and data contracts, and render fixtures covering optional branches. Validate Telegram-compatible markup and maximum lengths where possible. Use `missingkey=error` where applicable. Reject invalid initial templates and fail startup.

`/reload_templates` is admin-only and takes no path or source input. Build and validate an entirely new immutable template bundle, then atomically swap it. Keep the old bundle on any failure. A render operation uses one consistent bundle even during reload, including its captions and helper formats. Cache compiled templates. Log reload success/failure without printing arbitrary template contents. The templates are bundled in the image and optionally overridden by a read-only bind mount; no recompilation necessary.

### 12.3 Copy style

Natural, concise Russian. Use informal `ты` with participants and neutral wording with admins. No artificial enthusiasm, decorative emojis, excessive exclamation marks, bureaucratic success phrases, filler, or gender assumptions based on names.

| Avoid | Prefer |
|---|---|
| Поздравляем! Вы успешно зарегистрированы! | Ты в списке. |
| Ваши пожелания успешно обновлены! | Пожелания сохранены. |
| Ожидайте волшебного момента жеребьёвки! | Жеребьёвка ещё не прошла. |
| Упс! Что-то пошло не так! | Не удалось отправить сообщение. |
| Ваш таинственный даритель отправил послание! | Сообщение от Тайного Санты |

## 13. Database schema and integrity

Use SQLite WAL, foreign keys enabled on every connection, busy timeout, explicit transactions, bounded connections, and parameterized SQL. Serialize conflicting writes (e.g. single write connection or correctly managed immediate transactions). Use consistent UTC integer epoch timestamps or a single canonical UTC datetime format. Telegram IDs are int64. Include migrations, CHECK constraints, indexes, and foreign keys. Schema below is a contract for required information; equivalent normalized names/layout are acceptable.

| Table | Required fields |
|---|---|
| `users` | `id`, `telegram_id` unique, `username` nullable, `display_name`, `created_at`, `updated_at` |
| `games` | `id`, `title`, `status`, `timezone`, nullable `registration_deadline`, nullable `gift_deadline` (only draft/early cancellation), `budget`, `rules`, schedule versions, `constraint_version`, roster/settings revision or equivalent snapshot fingerprint, `created_by`, timestamps, `started_at`, `finished_at` |
| `participants` | `id`, `game_id`, `user_id`, `status`, `gift_ready`, `gift_ready_at`, `registered_at`, `updated_at`, membership transition version |
| `assignment_rule_modes` | `game_id`, `participant_id`, `direction` (`INCOMING`/`OUTGOING`), `mode` (`UNRESTRICTED`/`ALLOWLIST`), timestamps; unique per game/participant/direction; missing row means unrestricted |
| `assignment_rule_members` | `game_id`, `participant_id`, `direction`, `allowed_participant_id`; unique per game/participant/direction/allowed participant; FK to rule mode and same-game participant |
| `assignments` | `id`, `game_id`, `giver_id`, `receiver_id`, nullable initial wishlist revision reference, `created_at` |
| `wishlist_revisions` | `id`, `participant_id`, `revision`, `content`, `created_at` |
| `chat_messages` | `id`, `assignment_id`, `sender_participant_id`, `recipient_participant_id`, nullable `reply_to_id`, `content`, `created_at`, delivery state/timestamp |
| `notifications` | `id`, nullable `game_id`, `telegram_chat_id`, `type`, `template_id`, `payload`, unique `idempotency_key`, nullable `stream_key`, `sequence`, `status`, `attempts`, `next_attempt_at`, `lease_until`, `telegram_message_id`, sanitized `last_error`, timestamps |
| `scheduled_events` | `id`, `game_id`, `event_type`, `schedule_version`, `scheduled_at`, `status`, `processed_at` |
| `user_sessions` | `user_id` primary key, nullable `game_id`, `state`, typed/versioned `payload`, `expires_at`, `updated_at` |
| `processed_updates` | `update_id` primary key, `processed_at` |
| `audit_log` | `id`, `actor_telegram_id` nullable for system events, nullable `game_id`, `action`, safe `metadata`, `created_at` |

Participant statuses: `REGISTERED`, `WITHDRAWN`, `EXCLUDED`. Notification statuses: `PENDING`, `PROCESSING`, `SENT`, `FAILED`, `CANCELLED`. Enforce valid states with constraints or equivalent robust validation.

Mandatory constraints:

- At most one non-terminal game (partial unique index).
- `UNIQUE(game_id, user_id)` on participants.
- `UNIQUE(game_id, giver_id)` and `UNIQUE(game_id, receiver_id)` on assignments; `CHECK(giver_id <> receiver_id)`.
- Rule owner and allowed member are distinct participants of the same game, enforced by composite foreign keys or equivalent DB constraints; enforce valid direction/mode and unique memberships. An explicit empty allowlist must remain distinguishable from unrestricted. Clear list members when switching to unrestricted; enforce mode/member consistency transactionally. Freeze rules after the draw and retain historical rules only for storage, not a cross-game UI. Index owner/direction and allowed member lookups.
- Assignment endpoints are participants of the same game, enforced using composite foreign keys or equivalent DB constraints. Initial wishlist revision belongs to the recipient.
- `UNIQUE(participant_id, revision)` on wishlist revisions.
- Chat sender/recipient must be distinct endpoints of the same assignment; replies belong to that assignment. Enforce transactional application checks and DB constraints wherever practical.
- Unique event identity per game, event type and relevant schedule revision; unique logical outbox event identity and unique stream sequence when provided.
- Index participant lists, reverse assignment lookup, latest wishlist revision, chat history and rate-limit lookup, due outbox entries, due scheduled events, session expiry, and processed update cleanup.

Assignments and wish revisions are immutable after insertion. Store no tokens in DB. Use migrations rather than ad hoc schema creation. Restrict DB files to the service user; document that database backups include private content and must be protected. Retention of completed games is intentional; periodically prune expired input sessions and old deduplication records safely.

## 14. Persistent input sessions and update handling

Store FSM state in SQLite, keyed by user, scoped to a game, with a default TTL of 30 minutes. Example states:

```text
IDLE
AWAITING_WISHLIST
AWAITING_CHAT_TO_RECIPIENT
AWAITING_CHAT_TO_SANTA
AWAITING_CHAT_REPLY
ADMIN_AWAITING_GAME_TITLE
ADMIN_AWAITING_REGISTRATION_DEADLINE
ADMIN_AWAITING_GIFT_DEADLINE
ADMIN_AWAITING_TIMEZONE
ADMIN_AWAITING_BUDGET
ADMIN_AWAITING_RULES
ADMIN_AWAITING_BROADCAST
SUPERADMIN_EDIT_ASSIGNMENT_RULE
SUPERADMIN_SEARCH_PARTICIPANT
```

Process commands before free text. `/start` and `/cancel` clear pending input. Other compose actions explicitly replace or cancel previous input. State must survive restart, but not cross game boundaries, expire into a different scenario, or bypass authorization. Validate session payload against a typed schema, not arbitrary template data. Serialize updates that mutate the same user's FSM.

Deduplicate Telegram updates transactionally with their business side effects. Long polling must not acknowledge an update as processed before its required durable state change or outbox event is committed. Verify the selected Telegram library's polling/offset behavior; if needed implement a minimal controlled polling adapter with durable cursor/acknowledgement. When processing concurrently, advance the acknowledged offset only past contiguous durably handled updates. Duplicates after restart are expected and must be safe. Invalid or permanently unsupported updates may be acknowledged with no side effects; temporary failures must not silently lose valid updates.

## 15. Transactional outbox and delivery

Every important business change and its notification rows are committed in the same transaction. Store immutable typed DTO snapshots or references to immutable records and use internal `template_id` values. Never parse persisted payloads as template source. No network calls in business transactions.

Use a bounded worker pool and durable claim leases. Claim eligible messages transactionally, send outside the transaction, then record success/failure. Recover expired `PROCESSING` leases after restart. Avoid two workers sending the same live lease; choose a request timeout shorter than lease or renew the lease. Senders must respect cancellation and graceful shutdown.

- Retry transient network/timeouts/5xx errors with exponential backoff and jitter; default maximum 10 attempts. Respect Telegram 429 `retry_after` and rate limits across workers; avoid busy loops.
- Classify invalid payload, inaccessible chat, or blocked bot as permanent where appropriate. Store only sanitized error category/code, not raw request/response containing secrets or text.
- Preserve order within a logical stream (assignment -> wishlist revisions; each conversation's messages). Use durable stream sequence and prevent overtaking pending/processing/failed predecessors. A failure in one stream must not block other users. For a terminal failed predecessor, provide explicit retry or resync/skip behavior; never leave a stream silently stuck forever.
- If a message requires multiple Telegram sends, persist per-part progress and keep ordering until all parts are delivered. A permanent partial failure must be visible to delivery management.
- Revalidate relevance before sending (game status, schedule version, readiness). Do not send stale actionable callbacks for cancelled/old games.
- Telegram does not guarantee exactly-once `sendMessage`. Use at-least-once delivery attempts with durable deduplication of business events and bounded retries; a crash between remote acceptance and DB commit can produce duplicate messages. Do not promise guaranteed delivery to unreachable users or exactly-once delivery. Never rerun the draw or business transition as a retry mechanism.
- Track initial assignment delivery, failed notification counts and manual retries. A successful response means Telegram accepted the message, not that a person read it.

## 16. Structured logging and operational diagnostics

Logging is a required feature, not optional debug output. Use `log/slog` with JSON handler to stdout, UTC timestamps, INFO default level, and standard levels DEBUG/INFO/WARN/ERROR. Keep runtime configuration limited to section 3; do not add a log-level key or external logging infrastructure. DEBUG instrumentation may be exercised programmatically in tests. Docker handles log capture/rotation.

### 16.1 Common fields

Use stable, machine-readable event names and typed fields. Where applicable include:

| Field | Purpose |
|---|---|
| `time`, `level`, `msg` | Standard slog fields |
| `event` | Stable event identifier, e.g. `game.draw.completed` |
| `component` | `app`, `telegram`, `game`, `registration`, `wishlist`, `chat`, `outbox`, `scheduler`, `templates`, `database` |
| `operation_id` | Random or opaque correlation identifier for one operation |
| `game_id` | Internal game identifier when safe |
| `update_id`, `update_type` | Telegram update correlation for non-sensitive operations only |
| `duration_ms` | Operation latency, numeric |
| `attempt`, `retry_in_ms` | Delivery attempt and scheduled delay |
| `error_code`, `error_kind` | Sanitized, bounded diagnostic classification |
| `http_status`, `telegram_error_code` | Numeric transport/API results, if applicable |
| `notification_type` | Non-sensitive category, without counterpart information |
| `count`, `pending_count`, `failed_count` | Aggregate operational counts |

Use a child logger with the component attached; pass context through service boundaries. For regular registration/admin operations, an internal user/actor ID may be logged where necessary, but sensitive operations must use a stricter allowlist. Do not log full objects or arbitrary `error.Error()` values from network, template, or SQL libraries.

### 16.2 Required events

| Area | Events / data | Level |
|---|---|---|
| Lifecycle | `app.starting`, `app.ready`, `app.shutdown.started`, `app.shutdown.completed`, build version, startup/shutdown duration | INFO |
| Configuration | `config.validation_failed`, field name and safe reason, never values | ERROR |
| DB | `database.opened`, `database.migrations.applied`, schema version, migration duration; `database.operation_failed`, safe error class | INFO/ERROR |
| Telegram polling | `telegram.poll.started`, `telegram.poll.failed`, retry delay, recovery after failure; update processing duration at DEBUG for non-sensitive updates | INFO/WARN/DEBUG |
| Game | `game.created`, `game.state.changed`, `game.deadline.changed`, old/new states and deadlines, actor ID for admin operations | INFO |
| Registration | `registration.joined`, `registration.withdrawn`, `registration.rejoined`, `registration.excluded`, aggregate roster size | INFO |
| Draw | `game.draw.started`, `game.draw.completed`, `game.draw.rejected`, `game.draw.search_limit`, participant/assignment count, solver result category and duration only, no assignment data | INFO/WARN |
| Assignment rules | `assignment_rules.updated`, `assignment_rules.validation.completed`, `assignment_rules.validation.failed`, `assignment_rules.stale_edit`; safe game ID, constraint version, aggregate counts, duration and outcome only | INFO/WARN |
| Wishlist | `wishlist.updated`, `wishlist.unchanged`, aggregate counts or isolated safe operational metadata; no text, owner-to-giver links, or recipient IDs | DEBUG/INFO |
| Anonymous chat | `chat.queued`, `chat.rate_limited`, `chat.delivery_failed`, aggregate or isolated opaque operational metadata only | DEBUG/WARN |
| Outbox | `outbox.claimed`, `outbox.sent`, `outbox.retry_scheduled`, `outbox.failed`, `outbox.lease_recovered`, `outbox.cancelled` | DEBUG/INFO/WARN/ERROR |
| Scheduler | `scheduler.event.processed`, `scheduler.event.skipped`, `scheduler.event.failed`, event type, schedule version, timing | DEBUG/INFO/WARN |
| Templates | `templates.loaded`, `templates.reload.succeeded`, `templates.reload.failed`, count/version, safe template ID and error category | INFO/ERROR |
| Authorization | `auth.denied`, stale/invalid callback rejection with safe action code, no raw payload | WARN or rate-limited DEBUG |
| Health summaries | `app.operational_summary`, current game state, participant count, queue depth, oldest pending age, recent delivery error count | INFO |

Emit periodic operational summaries at an internal default interval of 60 seconds, or when state materially changes. Avoid logging every successful polling request at INFO. Rate-limit repeated identical network errors and abuse events; emit recovery and aggregate suppression counts. Permanent outbox failures and terminal game transitions must be visible without DEBUG.

### 16.3 Privacy and redaction

MUST NOT log:

- Bot token, raw YAML, headers, full API URLs (token may appear in the path), raw Telegram request/response bodies, or credentials.
- Wish contents, diffs, anonymous chat text, announcements, game rules, or arbitrary user input.
- Assignment pairs, recipient names/usernames, or data allowing the assignment graph to be reconstructed. Never log rule owner/member IDs, incoming/outgoing allowlist contents, candidate edges, candidate solutions, singleton pairings, graph diagnostics naming participants, or raw rule callback data at any level. Detailed rule diagnostics belong exclusively in authorized super-admin responses.
- Raw callback/session/outbox payloads, private DTOs, SQL arguments, or full template render errors containing values.
- Both endpoints of a chat or a sensitive correlation identifier that links sender-side and recipient-side events.

For chat and wishlist delivery, omit sender/receiver IDs, assignment ID, chat ID, Telegram message ID, update ID, and shared cross-side correlation identifiers from logs. Use aggregate metrics or opaque attempt identifiers not logged with identity elsewhere. Do not expose private routing through admin delivery diagnostics. These restrictions apply at DEBUG too. Disable verbose third-party HTTP logging, or wrap it with equivalent sanitization. Structured JSON escaping plus bounded controlled fields must prevent log injection via newlines/control characters. Redaction should happen before data reaches the logger, not only via token regex substitution.

Example safe records (illustrative):

```json
{"level":"INFO","event":"game.draw.completed","component":"game","game_id":12,"count":24,"duration_ms":18}
{"level":"WARN","event":"outbox.retry_scheduled","component":"outbox","notification_type":"WISHLIST_CHANGED","attempt":2,"retry_in_ms":15000,"error_kind":"rate_limit"}
{"level":"INFO","event":"app.operational_summary","component":"app","game_id":12,"pending_count":4,"failed_count":1,"oldest_pending_age_ms":9000}
```

Separate durable audit records (administrative actions, state transitions, deadline changes, membership exclusions, draw initiation) from application logs. Audit records must not include private message content or distribution. For rule mutations store actor, game, action, revision, safe aggregate change counts and timestamp, not allowlist members or candidate edges; the rule tables are the authoritative current data. Do not use logs as the authoritative source of business state.

Test logs using a captured JSON handler: inject a fake token, malicious input, raw API errors containing URLs, wishlist/chat text, and identifying values. Assert that forbidden content never appears at any level. Test event names, required safe fields, retry/failure visibility, and one lifecycle summary. No public metrics endpoint or additional logging service is required.

## 17. Project structure and separation of concerns

Suggested layout (adapt to an existing repository if appropriate):

```text
secret-santa/
  cmd/bot/main.go
  internal/
    app/
    config/
    domain/
    telegram/{client,handlers,middleware,keyboards,callbacks}/
    service/{game,registration,draw,assignmentrules,wishlist,chat,gift,notification,admin}/
    repository/sqlite/
    messages/{renderer,loader,registry,functions,types}.go
    diff/
    scheduler/
    worker/
    session/
    clock/
  migrations/
  templates/
  tests/
  config.example.yaml
  Dockerfile
  compose.yaml
  go.mod
  go.sum
  README.md
```

Telegram handlers handle transport, authorization, parsing, and rendering. Application services own business rules and transactional orchestration. Repositories own SQL. The messages package owns trusted templates and safe rendering. Scheduler owns durable timed transitions. Worker owns delivery. Keep dependencies directional and do not perform Telegram network calls in repositories or business transactions. Use typed domain errors that map to localized template IDs at the transport boundary; never display raw internal errors.

## 18. Non-functional requirements

- Target one game with up to 1000 participants and up to 20 administrators including super-admins; see section 7.3 for bounded constrained solver limitations. Ordinary local operations should target <100 ms excluding external network requests. Treat this as a performance target, not a measured result until benchmarked.
- Target typical RSS below 128 MiB; container limit 256 MiB, one CPU. Use bounded queues, worker pools, and SQLite connections; no goroutine per participant or unbounded task creation. Mass sending follows Telegram limits.
- All network I/O has timeouts and context cancellation. Support SIGTERM/SIGINT: stop polling, finish/rollback in-flight DB transactions, stop scheduler, finish bounded in-flight delivery or leave recoverable leases, close DB. Ensure shutdown order prevents workers accessing closed resources.
- Treat every user/admin input as untrusted. Bound lengths for text, names, rules, title, budget, callback data, and date parsing. Use parameterized queries, ownership checks, safe HTML rendering, no dynamic user-controlled template parsing, and safe structured errors.
- Respect Telegram message size, callback data size (64 bytes), supported HTML markup, and rate limits. Split long messages by content-aware boundaries, preserving Unicode and valid markup; never split already escaped HTML inside tags or entities. Include buttons on appropriate parts. Bound pagination and callback data. Answer callback queries promptly. Disable link previews for private user content.
- Handle no-username users and user profile changes. Persist latest profile from trusted updates. Never use username as identity.
- Implement atomicity for registration vs closure/draw, concurrent draws, wishlist edit vs draw, concurrent revisions, message vs game end, scheduler vs deadline updates, template reload vs render, and duplicate updates. Test actual concurrent DB operations, not just mocks.

## 19. Container deployment

Provide a multi-stage Dockerfile with a minimal runtime image, non-root user, CA certificates, timezone database, bundled default templates, and no secret configuration or compiler/source code in the runtime image. Ensure `/data` is writable by the runtime user (including SQLite WAL and SHM files). Support graceful shutdown and correct signal forwarding. Do not expose ports.

Example `compose.yaml`:

```yaml
services:
  santa:
    build: .
    restart: unless-stopped
    read_only: true
    volumes:
      - ./config.yaml:/app/config.yaml:ro
      - santa-data:/data
      # Optional override of the bundled template set:
      # - ./templates:/app/templates:ro
    tmpfs:
      - /tmp
    mem_limit: 256m
    cpus: 1.0
    cap_drop:
      - ALL
    security_opt:
      - no-new-privileges:true
    stop_grace_period: 30s
    logging:
      driver: json-file
      options:
        max-size: "10m"
        max-file: "3"
volumes:
  santa-data:
```

Run one instance only per token and database. Do not mount real credentials in the repository or bake them into images. Include `.gitignore` and `.dockerignore` for local secrets and data. Document copying `config.example.yaml` to `config.yaml`, how administrators start private chats, running `docker compose up -d --build`, viewing logs (`docker compose logs -f santa`), template overrides and reload, SQLite-safe backup/restore (including consistency with WAL), and upgrading the service. Document that private database content must not be shared publicly.

## 20. Testing and verification

Use deterministic clocks, injectable randomness for unit tests, real temporary SQLite databases, and a mock Telegram HTTP server. Test HTTP request paths against the custom API base URL without contacting the public endpoint. Do not require a real bot token for automated tests.

### 20.1 Unit and property tests

- Unrestricted draw for sizes 3 through 1000 and random permutations; uniqueness of givers/receivers, same member set, no self-pairs, no reciprocal pairs, one cycle, error for fewer than 3, randomness failure handling.
- Directional allowlist intersection, independent inbound/outbound restrictions, default unrestricted vs explicit empty vs singleton, self/cross-game rejection, no automatic expansion for new members, withdrawn members, conflicting singleton lists, zero-degree graphs, Hall-deficient graphs, matching with only disjoint cycles, a strongly connected graph with a perfect matching but no Hamiltonian cycle (include a verified fixture), feasible sparse/dense graphs, timeout/cancellation distinct from infeasible, independent final candidate validation. Compare solver feasibility against exhaustive enumeration for small random graphs (e.g. n=3..7) with ample deterministic search budget; never accept an illegal cycle.
- Date and duration parsing, timezone and DST edge cases, deadline boundaries, legal and illegal state transitions, scheduling and rescheduling.
- Diff on empty/single-line/multiline text, deletions, additions, replacement, unchanged input, Unicode, max-length values, line ending normalization, and large output.
- Callback validation, FSM expiry, role checks, rate limiting, template loading and rendering, safe chunking, and delivery retry classification.
- Template fuzz tests with arbitrary user/admin strings. Include explicit cases such as:

```text
{{ .Token }}
{{ . }}
{{ printf "%v" . }}
{{ template "admin/dashboard" . }}
{{ call .Execute }}
<script>alert(1)</script>
</pre><b>Injected</b>
```

All must be displayed literally where relevant; no execution as template source, no access to secrets, no HTML injection. Test malformed templates and reload rollback separately. Verify all branches of templates, including optional empty values and localization. Ensure anonymous-message DTOs contain no hidden sender data.

### 20.2 Integration tests

- Create game, enforce single non-terminal game, validate settings and deadlines, open/close/reopen registration.
- Register, notify ordinary admins and super-admins once each even with overlapping role IDs, duplicate updates and repeated clicks, withdraw/rejoin, exclusion/reinstatement, unregistered users after deadline, unreachable admins.
- Super-admin can manage both directions independently through paginated menus; ordinary admin and participant cannot read or modify rules using commands, callbacks, stale or resumed sessions. Check revision conflicts, rule persistence after restart, stale members, explicit empty lists, fresh game without rules, no leakage via UI, notifications, logs or audit metadata.
- Constrained draw respects both directions and single-cycle invariant, even when initiated by an ordinary admin; infeasible/timeout leaves assignments and state untouched; preview never persists a solution; changes to membership, rules, settings, or deadline during search invalidate the snapshot; successful draw freezes rule edits; concurrent draws cannot commit twice.
- Close registration by clock, reject late registration even before scheduler runs, reject draw with <3 participants, start early with confirmation, concurrent draw requests, atomic rollback after injected failure.
- Initial assignment contains full latest wishes and gift deadline; no duplicate assignments; restart preserves assignments; delivery failure does not alter draw.
- Concurrent wishlist updates and draw; initial notification precedes diff; multiple revisions arrive in order; delete/re-add; identical save is a no-op; permanently failed predecessor recovery; long diff splitting.
- For A -> B -> C -> A: A writes B anonymously; B replies to A; B writes C; C replies to B; B initiates contact with A; wishlist change by B notifies A and not C. No giver identity in inbound anonymous messages, UI, callbacks, diagnostics or log correlation. Reject unauthorized history/reply access and stale callbacks. Test rate limits.
- FSM persists across restart; expired session and prior-game session are rejected; duplicate update side effects are prevented, polling cursor advances only after durable processing.
- Outbox retry, 429 with `retry_after`, expired lease recovery, permanent failure, independent streams, multipart progress, privacy-preserving admin diagnostics, and manual retry.
- Readiness toggle, reminder suppression, deadline changes, no duplicate schedule events, missed reminders after downtime, automatic finish/cancellation, create a new game without transferring participants.
- Reload valid templates while rendering concurrently; reject invalid or missing templates, preserve old bundle; reject untrusted template path/input.
- Capture JSON logs and assert required events and safe fields; verify token, private content, raw URL, raw callback, and sensitive identity data are absent even with simulated API errors and DEBUG enabled.

### 20.3 Concurrency and quality checks

Run at minimum:

```bash
gofmt -w .
go test ./...
go test -race ./...
go vet ./...
go build ./cmd/bot
```

If available, run `docker compose config`, build the image, and smoke-test startup against a mock API. Use a throwaway configuration and temporary data. Report checks not run and why. Add focused regression tests for any discovered bug. Do not claim security or performance guarantees beyond what was actually tested.

## 21. Acceptance checklist

- [ ] Complete Go application, migrations, tests, Dockerfile, Compose, Russian templates, example config, and README are present.
- [ ] Application config contains only bot token, Bot API URL, ordinary admin IDs and super-admin IDs; all game settings and assignment restrictions are managed in Telegram.
- [ ] Custom Telegram API base URL works; no tokens in logs or source control.
- [ ] One non-terminal global game enforced by DB; sequential games supported, no parallel game UX.
- [ ] Admin sets registration and gift deadlines, and registration closes automatically without starting the draw.
- [ ] `/start` prompts eligible users for participation; registration is durable and optional wishes do not block joining.
- [ ] All configured admins receive queued notification on each real membership event; duplicate actions are idempotent.
- [ ] Admin can list/filter/manage participants and launch the draw with `/start_game`.
- [ ] Each participant gives and receives exactly one gift in a single directed cycle; no self-assignment or reciprocal pairs; committed distribution cannot be rerolled.
- [ ] Only super-admins can view/edit per-game directional allowlists; outgoing and incoming constraints are independent, persistent and enforced conjunctively.
- [ ] Constrained draw and preview distinguish feasible, proven infeasible and search-limit outcomes; no silent relaxation, partial assignment, stale snapshot commit, or rule changes after draw.
- [ ] Rule details and candidate assignments are absent from ordinary admin/participant UI, notifications, application logs and audit metadata; authorization and template safety tests cover super-admin workflows.
- [ ] Initial assignment notification includes full current recipient wishes; subsequent changes notify the correct giver with a diff, addition, or deletion notice.
- [ ] Wish revisions are durable and notifications ordered relative to initial assignment.
- [ ] Anonymous messaging works in both independent channels, including replies, user-initiated messages, and history; no identity leakage via application-controlled data.
- [ ] Readiness, reminders, gift deadline changes, automatic finish, cancellation, and next game work.
- [ ] Durable FSM, scheduler, and outbox survive restarts; transient delivery failures retry and permanent failures are visible without invalidating assignments.
- [ ] All UI strings and button captions externalized; concise Russian copy; trusted template hot reload works and rolls back on error.
- [ ] User/admin data is never parsed as template source; SSTI and HTML-injection regression tests pass. SQL is parameterized and callbacks are authorization-checked.
- [ ] Structured JSON logs cover lifecycle, DB, Telegram, game, registration, draw, wishlist, chat, delivery, scheduler, template reload and operational summaries; secrets and private routing/content are excluded at all levels.
- [ ] Application runs as a single non-root Docker service with persistent SQLite storage and graceful shutdown.
- [ ] All required tests, race detector, vet, and build pass, or any unavailable checks are explicitly reported with reasons.

## 22. Suggested implementation order

1. Foundation: configuration, migrations, app wiring, logging/redaction, Telegram adapter, template renderer, FSM, outbox, clock and testing harness.
2. Game management: state machine, settings, admin UX, deadline scheduler.
3. Registration: membership, admin notifications, participant lists, wishlist input and versioning.
4. Draw: super-admin role and directional rule management, legal-edge graph, unrestricted fast path, bounded constrained cycle solver, preview/diagnostics, snapshot revalidation, atomic commit, assignment notifications and read access.
5. Wishlist changes: diff generation, ordered delivery, resynchronization.
6. Anonymous chat: two independent channels, replies, history, rate limiting, safe DTOs and diagnostics.
7. Gift readiness, reminders, terminal transitions and sequential games.
8. Hardening: concurrent integration tests, security regression tests, logging privacy tests, template reload, restart/retry behavior, resource checks.
9. Delivery: Docker, README, example config, complete localization and verification report.

## 23. Definition of done

A super-admin can manage and validate both directional allowlists before the draw, and no administrator can bypass them. An administrator can run the entire event—from creation and configuring both deadlines to registration, draw, communication, and completion—using only Telegram. A participant can join, submit/edit wishes, receive their assigned recipient's wishes and later diffs, and communicate with their recipient and own Santa without the bot revealing their Santa's identity. No external infrastructure beyond Telegram Bot API is needed. The service is recoverable after process restart and provides useful structured diagnostics without disclosing sensitive content. No mandatory feature is left as a stub.

### Design decisions and assumptions

The agreed defaults are: one directed cycle, explicit incoming/outgoing per-game allowlists defaulting to unrestricted, no silent relaxation, a bounded constrained solver (5 seconds / 1,000,000 expansions by default), minimum 3 participants, optional wishes, maximum 2000 code points per wishlist/chat message, 10 chat messages per rolling minute, 30-minute input session TTL, 10 delivery retry attempts for transient errors, 1000-participant target, 256 MiB container limit, UTC default timezone, and automatic game completion at the gift deadline. The bot's UI remains Russian even though this implementation task is English. Only the `super_admins` role list is added to the previous application configuration; no additional keys are introduced for technical defaults, assignment constraints or logging. The implementation agent may adjust internal performance-oriented defaults if testing demonstrates a need, but must document the change and preserve the specified product behavior.
