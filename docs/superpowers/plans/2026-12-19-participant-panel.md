# Participant panel implementation plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:executing-plans to implement this plan task-by-task.

**Goal:** Keep participant interactions in one usable Telegram message.

**Architecture:** Read conversations by assignment and use the existing transactional notification queue. Record only the current panel reference and view in an additive SQLite table, serialize post-commit edits with delivery refreshes.

**Tech Stack:** Go, SQLite, Goose, Telegram Bot API, Russian text templates.

**Spec:** [Approved interaction](../specs/2026-12-19-participant-panel-design.md)

## Global Constraints

No redraw, queue reset, bulk cleanup or production database access. Maintain legacy callbacks and session payloads. One vertical button per row. Push once.

## Review Focus

1. Pending incoming text must stay hidden even via reply.
2. Old buttons and pending deliveries must work after restart.
3. Failed edits must preserve input until the replacement succeeds.
4. Long conversations must keep every entry accessible.
5. Delivery after navigation must not replace the menu.

### Task 1: Conversation boundaries

- [ ] Add hidden-message, bidirectional and cross-channel assertions to `internal/service/chat/service_test.go`. Run `go test ./internal/service/chat` and observe failure.
- [ ] Update `internal/service/chat/service.go` History and reply authorization; expose notification timing and quoted text. Test and commit.

### Task 2: Working message

- [ ] Exercise reuse, replacement and cleanup with Telegram IDs in `internal/telegram/handlers/chatstatus_test.go`. Run `go test ./internal/telegram/handlers`.
- [ ] Add `migrations/00005_participant_panels.sql`, input IDs in `internal/telegram/router.go`, DeleteMessage in `internal/telegram/client.go`, and post-commit lifecycle in `internal/telegram/handlers/panel.go`. Connect menu and wishlist templates. Test and commit.

### Task 3: Conversation UI and delivery

- [ ] Extend the handler flow for restart, paging, sender controls, terminal delivery and navigation. Verify it fails before wiring.
- [ ] Implement `internal/telegram/handlers/conversation.go`, connect `admin.go`, `registration.go`, `user.go`, `internal/messages` and `templates/ru`. Use the same view to refresh delivery in `cmd/bot/main.go` and `internal/worker/outbox.go`.
- [ ] Verify `tests/integration_test.go` with real queued delivery and the previous database version. Run build, vet, all tests and race tests. Review and commit. Push main and verify the exact CI run.
