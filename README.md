# Тайный Санта — Telegram Bot

Secret Santa bot for Telegram: participants join, submit wishes, receive an
anonymous assignment, and exchange anonymous messages with their recipient
and their own Santa. Administrators run the whole event lifecycle from
private chats; super-admins can additionally constrain the draw with
directional allowlists.

- UI language: Russian
- Stack: Go, SQLite (pure Go driver), Telegram long polling, Docker Compose
- One process, one SQLite database, no external infrastructure

## Features

- One global game at a time (`DRAFT → REGISTRATION → WAITING → ACTIVE → FINISHED`, `CANCELLED` from any non-terminal state).
- Registration and gift deadlines configured in the bot (absolute `DD.MM.YYYY HH:MM` or relative `30m`, `12h`, `3d`, `7d`).
- Optional versioned wishlists editable until the game ends; the giver receives full wishes initially and readable diffs afterwards.
- `/start_game` draw: single directed cycle, no self-assignments, no reciprocal pairs, minimum 3 participants.
- Directional assignment allowlists (super-admin only): who a participant may give to and who may give to them. The draw obeys every restriction or refuses — no silent relaxation.
- Two independent anonymous channels per participant (own Santa, own recipient) with replies, history, rate limiting (10 messages / 60 s).
- Deadline reminders and automatic finish at the gift deadline.
- Durable persistence: sessions, scheduler, and delivery queue (transactional outbox) survive restarts; failed deliveries are retried with backoff and visible to admins.
- All user-visible strings live in `templates/` (hot-reloadable with `/reload_templates`).

## Configuration

Copy the example and fill in your values:

```bash
cp config.example.yaml config.yaml
```

```yaml
telegram:
  token: "BOT_TOKEN"
  api_url: "https://api.telegram.org"   # or a self-hosted Bot API server
admins:        # ordinary administrators (Telegram user IDs)
  - 123456789
super_admins:  # super-admins; inherit all admin permissions
  - 112233445
```

Only these keys exist. All game settings are managed through Telegram and
stored in SQLite. The token is never logged.

## Deployment

```bash
docker compose pull
docker compose up -d
docker compose logs -f santa
```

Requirements:

- `config.yaml` next to `compose.yaml` (mounted read-only at `/app/config.yaml`).
- Data is stored in the named volume `santa-data` at `/data/santa.db`.
- Start a private chat with the bot (press Start) as every administrator —
  Telegram does not allow bots to message users first.
- One instance per token and database.

To override the bundled Russian texts, mount your own directory:

```yaml
    volumes:
      - ./templates:/app/templates:ro
```

Then run `/reload_templates` as an administrator (invalid files keep the
previous set). If using a bind mount, update the manifest and templates
together before upgrading: `chat.history` now includes the input prompt
and delivery status, and the keyboard has new navigation and timing keys.

## Commands

Participants: `/start`, `/join`, `/leave`, `/wish`, `/my_wish`, `/recipient`,
`/ask`, `/santa`, `/chats`, `/status`, `/cancel`, `/help`.

`/start` brings the working message to the bottom of the private chat.
`/ask` opens the recipient thread, `/santa` opens the Santa thread, and
`/chats` lets you pick one. Each opens on the latest page. The bot removes
processed input after saving it and displaying the result. If Telegram
refuses deletion, the original message stays in the chat.

Outgoing messages are scheduled 15–30 minutes ahead. The sender can send
immediately, add an hour or take an added hour back. Incoming messages
appear in history only after Telegram accepts delivery.

Administrators: `/admin`, `/create_game`, `/settings`, `/open_registration`,
`/close_registration`, `/extend_registration`, `/users`, `/kick`, `/stats`,
`/start_game`, `/broadcast`, `/retry_notifications`, `/reload_templates`,
`/finish_game`, `/cancel_game`.

Super-admins (in addition): `/superadmin`, `/assignment_rules`,
`/check_assignment_rules`.

## Backup and upgrade

- Backup: stop the service (`docker compose stop santa`), copy
  `/data/santa.db` together with `santa.db-wal`/`santa.db-shm` if present,
  then start again. Do not copy only the main file while WAL is active.
- Upgrade: `docker compose pull` then `docker compose up -d`. Migrations run
  automatically on startup. The participant panel upgrade adds a UI bookmark
  table; keep the existing volume and continue the current draw.
- **Privacy**: the database contains assignments, wishes, and anonymous
  messages in plain text. The operator can read them; never share backups
  publicly. Anonymity is against other participants, not against the server
  operator.

## Local development

```bash
go test ./...        # full test suite
go test -race ./...
go vet ./...
go build ./cmd/bot
```

Environment overrides: `SANTA_CONFIG` (default `config.yaml`),
`SANTA_TEMPLATES` (default `templates/`), `SANTA_DB` (default `data/santa.db`).

## CI/CD

`.github/workflows/ci.yml` runs on every push to `main`, on pull requests
targeting `main`, and manually via `workflow_dispatch`:

1. **Test** — gofmt check, build, vet, `go test ./...`, `go test -race ./...`, compose validation.
2. **Build and push** (push/manual only, after tests pass) — the image is
   published to GHCR as
   [`ghcr.io/nrf24l01/secret_santa`](https://github.com/nrf24l01?tab=packages)
   with a moving `latest` tag and an immutable `<short-sha>` tag for
   rollback. PR runs never publish.

To deploy a specific commit, reference its SHA tag in `compose.yaml`:

## Deploying the prebuilt image

`compose.yaml` pulls the CI-published image — no local build required:

```bash
docker compose pull
docker compose up -d
```

To pin a specific commit (rollback), use its immutable SHA tag:

```yaml
services:
  santa:
    image: ghcr.io/nrf24l01/secret_santa:<short-sha>
```

To build locally instead, comment `image:` and uncomment `build: .` in
`compose.yaml`.


## Limitations

- The constrained solver (with allowlists) is randomized and bounded
  (5 seconds / 1,000,000 expansions); it distinguishes proven infeasibility
  from search-limit exhaustion but does not sample uniformly.
- Telegram delivery is at-least-once; a crash between remote acceptance and
  the local commit can duplicate a message.
- Group chats are ignored; the bot works in private chats only.
