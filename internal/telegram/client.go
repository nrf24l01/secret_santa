// Package telegram wraps the Telegram Bot API transport.
package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"santa/internal/logx"
)

// Button is one inline keyboard button.
type Button struct {
	Text string
	Data string
}

// InlineKeyboard is a grid of buttons.
type InlineKeyboard [][]Button

// Client wraps the bot API with safe defaults.
type Client struct {
	api    *bot.Bot
	token  string
	apiURL string
	http   *http.Client
	log    *slog.Logger
}

// New builds a client against the configured API base URL.
func New(token, apiURL string, log *slog.Logger) (*Client, error) {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	httpClient := &http.Client{Timeout: 90 * time.Second}
	api, err := bot.New(token,
		bot.WithServerURL(apiURL),
		bot.WithSkipGetMe(),
		bot.WithHTTPClient(30*time.Second, httpClient),
		bot.WithErrorsHandler(func(err error) {
			log.Warn("telegram.api.error", logx.Event("telegram.api.error"), logx.Component("telegram"), slog.String("error_kind", logx.SafeErr(err)))
		}),
	)
	if err != nil {
		return nil, fmt.Errorf("telegram: client: %w", err)
	}
	return &Client{api: api, token: token, apiURL: apiURL, http: httpClient, log: log}, nil
}

// getUpdatesResponse is the raw getUpdates API envelope.
type getUpdatesResponse struct {
	OK     bool            `json:"ok"`
	Result []models.Update `json:"result"`
	Err    struct {
		Description string `json:"description"`
		RetryAfter  int    `json:"retry_after"`
	} `json:"parameters,omitempty"`
	Description string `json:"description,omitempty"`
	ErrorCode   int    `json:"error_code,omitempty"`
}

// GetUpdates is a minimal controlled long-polling call with an explicit
// offset, so acknowledgement stays under our control (spec section 14).
func (c *Client) GetUpdates(ctx context.Context, offset int64, timeout time.Duration) ([]models.Update, error) {
	body := struct {
		Offset         int64    `json:"offset"`
		Timeout        int      `json:"timeout"`
		AllowedUpdates []string `json:"allowed_updates"`
	}{Offset: offset, Timeout: int(timeout.Seconds()), AllowedUpdates: []string{"message", "callback_query"}}
	buf, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint("getUpdates"), bytes.NewReader(buf))
	if err != nil {
		return nil, fmt.Errorf("telegram: getUpdates: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("telegram: getUpdates: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, fmt.Errorf("telegram: getUpdates: %w", err)
	}
	var envelope getUpdatesResponse
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, fmt.Errorf("telegram: getUpdates: bad response")
	}
	if !envelope.OK {
		return nil, fmt.Errorf("telegram: getUpdates: api error %d", envelope.ErrorCode)
	}
	return envelope.Result, nil
}

// endpoint builds an API URL without exposing the token anywhere else.
func (c *Client) endpoint(method string) string {
	return strings.TrimSuffix(c.apiURL, "/") + "/bot" + c.token + "/" + method
}

// SendMessage sends an HTML message, splitting long content into parts.
// It returns the Telegram message ID of the last part.
func (c *Client) SendMessage(ctx context.Context, chatID int64, html string, kb InlineKeyboard) (int64, error) {
	parts := SplitHTML(html, maxMessageLen)
	var lastID int64
	for i, part := range parts {
		params := &bot.SendMessageParams{
			ChatID:             chatID,
			Text:               part,
			ParseMode:          models.ParseModeHTML,
			LinkPreviewOptions: &models.LinkPreviewOptions{IsDisabled: boolPtr(true)},
		}
		if i == len(parts)-1 && kb != nil {
			rows := make([][]models.InlineKeyboardButton, 0, len(kb))
			for _, row := range kb {
				buttons := make([]models.InlineKeyboardButton, 0, len(row))
				for _, b := range row {
					buttons = append(buttons, models.InlineKeyboardButton{Text: b.Text, CallbackData: b.Data})
				}
				rows = append(rows, buttons)
			}
			params.ReplyMarkup = models.InlineKeyboardMarkup{InlineKeyboard: rows}
		}
		msg, err := c.api.SendMessage(ctx, params)
		if err != nil {
			return lastID, fmt.Errorf("telegram: send: %w", err)
		}
		if msg != nil {
			lastID = int64(msg.ID)
		}
	}
	return lastID, nil
}

// SendPhoto sends an image identified by a Telegram file ID with an
// optional HTML caption (may be empty).
func (c *Client) SendPhoto(ctx context.Context, chatID int64, fileID, caption string, kb InlineKeyboard) (int64, error) {
	params := &bot.SendPhotoParams{
		ChatID:    chatID,
		Photo:     &models.InputFileString{Data: fileID},
		Caption:   caption,
		ParseMode: models.ParseModeHTML,
	}
	if kb != nil {
		rows := make([][]models.InlineKeyboardButton, 0, len(kb))
		for _, row := range kb {
			buttons := make([]models.InlineKeyboardButton, 0, len(row))
			for _, b := range row {
				buttons = append(buttons, models.InlineKeyboardButton{Text: b.Text, CallbackData: b.Data})
			}
			rows = append(rows, buttons)
		}
		params.ReplyMarkup = models.InlineKeyboardMarkup{InlineKeyboard: rows}
	}
	msg, err := c.api.SendPhoto(ctx, params)
	if err != nil {
		return 0, fmt.Errorf("telegram: send photo: %w", err)
	}
	if msg == nil {
		return 0, nil
	}
	return int64(msg.ID), nil
}

// EditMessage replaces the text (and reply keyboard) of a previously sent
// bot message.
func (c *Client) EditMessage(ctx context.Context, chatID, msgID int64, html string, kb InlineKeyboard) error {
	params := &bot.EditMessageTextParams{
		ChatID:             chatID,
		MessageID:          int(msgID),
		Text:               html,
		ParseMode:          models.ParseModeHTML,
		LinkPreviewOptions: &models.LinkPreviewOptions{IsDisabled: boolPtr(true)},
	}
	if kb != nil {
		rows := make([][]models.InlineKeyboardButton, 0, len(kb))
		for _, row := range kb {
			buttons := make([]models.InlineKeyboardButton, 0, len(row))
			for _, b := range row {
				buttons = append(buttons, models.InlineKeyboardButton{Text: b.Text, CallbackData: b.Data})
			}
			rows = append(rows, buttons)
		}
		params.ReplyMarkup = models.InlineKeyboardMarkup{InlineKeyboard: rows}
	}
	_, err := c.api.EditMessageText(ctx, params)
	if err != nil {
		// Editing to identical text is a Telegram-side 400; harmless.
		if strings.Contains(err.Error(), "message is not modified") {
			return nil
		}
		return fmt.Errorf("telegram: edit message: %w", err)
	}
	return nil
}

// DeleteMessage removes a processed private input or superseded panel.
func (c *Client) DeleteMessage(ctx context.Context, chatID, msgID int64) error {
	_, err := c.api.DeleteMessage(ctx, &bot.DeleteMessageParams{ChatID: chatID, MessageID: int(msgID)})
	return err
}

// AnswerCallback answers a callback query.
func (c *Client) AnswerCallback(ctx context.Context, callbackID, text string) error {
	_, err := c.api.AnswerCallbackQuery(ctx, &bot.AnswerCallbackQueryParams{
		CallbackQueryID: callbackID,
		Text:            text,
	})
	if err != nil {
		return fmt.Errorf("telegram: answer callback: %w", err)
	}
	return nil
}

// CommandScopeSet is one command scope with its commands.
type CommandScopeSet struct {
	Scope    string
	Commands []BotCommand
}

// BotCommand is one published command.
type BotCommand struct {
	Command     string
	Description string
}

// SetCommandSets publishes all command scopes. Scope values: "default" or
// "chat:<telegram_id>" (per-chat scopes keep admin commands out of user
// menus; authorization is enforced independently of visibility).
func (c *Client) SetCommandSets(ctx context.Context, sets []CommandScopeSet) error {
	for _, s := range sets {
		var scope models.BotCommandScope
		if strings.HasPrefix(s.Scope, "chat:") {
			id, err := strconv.ParseInt(strings.TrimPrefix(s.Scope, "chat:"), 10, 64)
			if err != nil {
				return fmt.Errorf("telegram: bad chat scope %q", s.Scope)
			}
			scope = &models.BotCommandScopeChat{ChatID: id}
		} else {
			scope = &models.BotCommandScopeDefault{}
		}
		cmds := make([]models.BotCommand, 0, len(s.Commands))
		for _, cmd := range s.Commands {
			cmds = append(cmds, models.BotCommand{Command: cmd.Command, Description: cmd.Description})
		}
		if _, err := c.api.SetMyCommands(ctx, &bot.SetMyCommandsParams{Scope: scope, Commands: cmds}); err != nil {
			return fmt.Errorf("telegram: set commands: %w", err)
		}
	}
	return nil
}

// SetCommands publishes command descriptions for a scope.
func (c *Client) SetCommands(ctx context.Context, scope models.BotCommandScope, cmds []models.BotCommand) error {
	_, err := c.api.SetMyCommands(ctx, &bot.SetMyCommandsParams{
		Commands: cmds,
		Scope:    scope,
	})
	if err != nil {
		return fmt.Errorf("telegram: set commands: %w", err)
	}
	return nil
}

const maxMessageLen = 4096

func boolPtr(b bool) *bool { return &b }

// SplitHTML splits an HTML message into parts of at most limit runes,
// breaking on newlines outside tags and keeping tags balanced per part.
func SplitHTML(s string, limit int) []string {
	if len([]rune(s)) <= limit || len([]rune(html.UnescapeString(s))) <= limit {
		return []string{s}
	}
	var parts []string
	var cur strings.Builder
	var openTags []string
	runes := []rune(s)
	i := 0
	count := 0
	insideTag := false
	tagStart := -1
	for i < len(runes) {
		r := runes[i]
		if r == '<' {
			insideTag = true
			tagStart = i
			i++
			continue
		}
		if insideTag {
			if r == '>' {
				tag := string(runes[tagStart : i+1])
				if strings.HasPrefix(tag, "</") {
					if len(openTags) > 0 {
						openTags = openTags[:len(openTags)-1]
					}
				} else if !strings.HasSuffix(tag, "/>") {
					name := extractTagName(tag)
					if name != "" {
						openTags = append(openTags, tag)
					}
				}
				cur.WriteString(tag)
				insideTag = false
				count++
				i++
				continue
			}
			i++
			continue
		}
		if r == '\n' && count+openTagRunes(openTags) >= limit-8 {
			// Close open tags, flush part, reopen on the next part.
			for j := len(openTags) - 1; j >= 0; j-- {
				cur.WriteString("</" + extractTagName(openTags[j]) + ">")
			}
			parts = append(parts, cur.String())
			cur.Reset()
			for _, t := range openTags {
				cur.WriteString(t)
			}
			count = openTagRunes(openTags)
			i++
			continue
		}
		cur.WriteRune(r)
		count++
		i++
	}
	if cur.Len() > 0 {
		parts = append(parts, cur.String())
	}
	return parts
}

func extractTagName(tag string) string {
	inner := strings.TrimSuffix(strings.TrimPrefix(tag, "</"), ">")
	inner = strings.TrimSpace(inner)
	name := ""
	for _, r := range inner {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' {
			name += string(r)
		} else {
			break
		}
	}
	return name
}

func openTagRunes(tags []string) int {
	n := 0
	for _, t := range tags {
		n += len([]rune(t))
	}
	return n
}
