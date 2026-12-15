package telegram

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/go-telegram/bot/models"

	"santa/internal/logx"
)

// UpdateHandler processes one raw Telegram update.
type UpdateHandler func(ctx context.Context, u models.Update) error

// ErrPermanent marks updates that can never succeed (unknown template,
// malformed callback, stale reference). They are acknowledged without side
// effects instead of stalling the polling cursor (spec section 14).
var ErrPermanent = errors.New("permanent update failure")

// Permanent wraps err as a permanent update failure.
func Permanent(err error) error {
	return fmt.Errorf("%w: %v", ErrPermanent, err)
}

// Poller fetches updates by long polling and hands them to the handler.
// The acknowledged offset only advances past updates whose handler returned
// nil, so a failed handler triggers redelivery.
type Poller struct {
	api     *Client
	handler func(ctx context.Context, update models.Update) error
	log     *slog.Logger
}

// NewPoller builds a poller around the client.
func NewPoller(api *Client, handler func(ctx context.Context, update models.Update) error, log *slog.Logger) *Poller {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Poller{api: api, handler: handler, log: log}
}

// Run blocks until ctx is cancelled, polling with a durable-safe offset.
func (p *Poller) Run(ctx context.Context) {
	p.log.Info("telegram.poll.started", logx.Event("telegram.poll.started"), logx.Component("telegram"))
	offset := int64(0)
	failures := 0
	for {
		if ctx.Err() != nil {
			p.log.Info("app.shutdown.started", logx.Event("telegram.poll.stopped"), logx.Component("telegram"))
			return
		}
		pollCtx, cancel := context.WithTimeout(ctx, 35*time.Second)
		updates, err := p.api.GetUpdates(pollCtx, offset, 25*time.Second)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			failures++
			delay := time.Duration(failures*failures) * time.Second
			if delay > 30*time.Second {
				delay = 30 * time.Second
			}
			p.log.Warn("telegram.poll.failed",
				logx.Event("telegram.poll.failed"), logx.Component("telegram"),
				slog.String("error_kind", logx.SafeErr(err)),
				slog.Int64("retry_in_ms", delay.Milliseconds()))
			select {
			case <-ctx.Done():
				return
			case <-time.After(delay):
			}
			continue
		}
		if failures > 0 {
			p.log.Info("telegram.poll.recovered", logx.Event("telegram.poll.recovered"), logx.Component("telegram"), slog.Int("suppressed", failures))
			failures = 0
		}
		stop := false
		for _, u := range updates {
			if err := p.handler(ctx, u); err != nil {
				if errors.Is(err, ErrPermanent) {
					// Acknowledge permanently failed updates so the cursor
					// advances; only transient failures stall redelivery.
					p.log.Warn("auth.denied",
						logx.Event("update.rejected"), logx.Component("telegram"),
						slog.String("error_kind", logx.SafeErr(err)))
					offset = u.ID + 1
					continue
				}
				p.log.Warn("telegram.update.failed",
					logx.Event("telegram.update.failed"), logx.Component("telegram"),
					slog.String("error_kind", logx.SafeErr(err)))
				stop = true
				break
			}
			offset = u.ID + 1
		}
		if stop {
			select {
			case <-ctx.Done():
				return
			case <-time.After(300 * time.Millisecond):
			}
		}
	}
}
