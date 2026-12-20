package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/mbriggs/fleet/internal/fleet"
)

const (
	maxTelegramLen       = 3900
	maxOutboundChunks    = 5
	maxCallbackTextChars = 200
	maxResponseBytes     = 4 * 1024 * 1024
	parseModeHTML        = "HTML"
)

// Client is an authenticated Telegram Bot API client locked to one numeric DM user/chat ID.
type Client struct {
	http          *http.Client
	token         string
	apiBase       string
	allowedUserID int64
}

// PollBatch holds the monotonic next_offset (including rejected updates) and verified inbound events.
type PollBatch struct {
	NextOffset *int64
	Updates    []VerifiedUpdate
}

// InboundKind discriminates verified Telegram inbound events.
type InboundKind int

const (
	InboundCallbackAnswer InboundKind = iota + 1
	InboundReplyToMessage
	InboundSlashCommand
	InboundFreeformMessage
)

// InboundEvent is a verified inbound Telegram event after strict sender and private-DM filtering.
type InboundEvent struct {
	Kind              InboundKind
	CallbackID        string
	QuestionID        fleet.QuestionID
	OptionIndex       int
	ReplyToExternalID string
	Command           string
	Args              string
	Text              string
}

// VerifiedUpdate pairs an InboundEvent with its monotonic Telegram update_id.
type VerifiedUpdate struct {
	UpdateID int64
	Event    InboundEvent
}

// NewClient constructs a validated Telegram Bot API client.
func NewClient(token string, allowedUserID int64, apiBaseURL string) (*Client, error) {
	if allowedUserID <= 0 {
		return nil, fleet.ConfigErr("telegram.allowed_user_id must be a positive numeric Telegram user ID")
	}
	cleanToken, err := validateBotToken(token)
	if err != nil {
		return nil, err
	}
	cleanBase, err := validateAPIBaseURL(apiBaseURL)
	if err != nil {
		return nil, err
	}

	transport := &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 40 * time.Second,
		IdleConnTimeout:       90 * time.Second,
	}
	httpClient := &http.Client{
		Transport: transport,
		Timeout:   45 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("redirects are disabled for Telegram API")
		},
	}

	return &Client{
		http:          httpClient,
		token:         cleanToken,
		apiBase:       cleanBase,
		allowedUserID: allowedUserID,
	}, nil
}

// AllowedUserID returns the single allowlisted Telegram DM user ID.
func (c *Client) AllowedUserID() int64 {
	return c.allowedUserID
}

func (c *Client) endpoint(method string) string {
	return fmt.Sprintf("%s/bot%s/%s", c.apiBase, c.token, method)
}

func (c *Client) redact(text string) string {
	out := text
	if c.token != "" {
		out = strings.ReplaceAll(out, c.token, "<REDACTED>")
	}
	for {
		idx := strings.Index(out, "/bot")
		if idx < 0 {
			break
		}
		after := out[idx+4:]
		segLen := strings.IndexAny(after, "/ \t\r\n")
		if segLen < 0 {
			segLen = len(after)
		}
		if segLen == 0 || after[:segLen] == "<REDACTED>" {
			break
		}
		out = out[:idx+4] + "<REDACTED>" + after[segLen:]
	}
	return out
}

func (c *Client) decodeBoundedJSON(resp *http.Response, label string, dst any) error {
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return fleet.InternalErr(c.redact(fmt.Sprintf("reading %s: %v", label, err)), nil)
	}
	if len(data) > maxResponseBytes {
		return fleet.InternalErr(fmt.Sprintf("telegram %s response exceeded %d bytes", label, maxResponseBytes), nil)
	}
	if err := json.Unmarshal(data, dst); err != nil {
		return fleet.InternalErr(c.redact(fmt.Sprintf("decoding %s: %v", label, err)), nil)
	}
	return nil
}

// GetMe validates credentials and returns the bot username.
func (c *Client) GetMe(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint("getMe"), nil)
	if err != nil {
		return "", fleet.InternalErr(c.redact(fmt.Sprintf("telegram getMe request: %v", err)), nil)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return "", fleet.InternalErr(c.redact(fmt.Sprintf("telegram getMe failed: %v", err)), nil)
	}
	defer func() { _ = resp.Body.Close() }()
	var parsed tgAPIResponse[tgUser]
	if err := c.decodeBoundedJSON(resp, "getMe", &parsed); err != nil {
		return "", err
	}
	if !parsed.OK {
		desc := c.redact(nonEmptyOr(parsed.Description, "unknown"))
		return "", fleet.InternalErr("telegram getMe error: "+desc, nil)
	}
	if parsed.Result != nil && parsed.Result.Username != "" {
		return parsed.Result.Username, nil
	}
	return "bot", nil
}

// SendMessage converts Markdown to Telegram HTML and delivers it in balanced UTF-16 chunks.
func (c *Client) SendMessage(ctx context.Context, text string) ([]string, error) {
	return c.sendHTML(ctx, MarkdownToTelegramHTML(text), nil)
}

// SendNotification delivers a notification formatted as Telegram HTML.
func (c *Client) SendNotification(ctx context.Context, agentID *fleet.AgentID, body string) ([]string, error) {
	return c.sendHTML(ctx, FormatNotificationHTML(agentID, body), nil)
}

// SendQuestion delivers a fleet ask question with optional inline keyboard buttons.
func (c *Client) SendQuestion(ctx context.Context, questionID fleet.QuestionID, agentID *fleet.AgentID, body string, options []string) ([]string, error) {
	html := FormatQuestionHTML(agentID, body)
	var markup *inlineKeyboardMarkup
	if len(options) > 0 {
		rows := make([][]inlineKeyboardButton, 0, len(options))
		for idx, opt := range options {
			rows = append(rows, []inlineKeyboardButton{{
				Text:         fleet.ClipChars(opt, 64),
				CallbackData: fmt.Sprintf("ask:%s:%d", questionID.String(), idx),
			}})
		}
		markup = &inlineKeyboardMarkup{InlineKeyboard: rows}
	}
	return c.sendHTML(ctx, html, markup)
}

func (c *Client) sendHTML(ctx context.Context, html string, markup *inlineKeyboardMarkup) ([]string, error) {
	chunks := SplitTelegramHTML(html, maxTelegramLen, maxOutboundChunks)
	lastIdx := len(chunks) - 1
	ids := make([]string, 0, len(chunks))
	for idx, chunk := range chunks {
		var chunkMarkup *inlineKeyboardMarkup
		if idx == lastIdx {
			chunkMarkup = markup
		}
		payload := sendMessagePayload{
			ChatID:      c.allowedUserID,
			Text:        chunk,
			ParseMode:   parseModeHTML,
			ReplyMarkup: chunkMarkup,
		}
		id, err := c.postSendMessage(ctx, payload)
		if err != nil {
			return ids, err
		}
		if id != "" {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// AnswerCallback sends toast feedback for a Telegram inline keyboard callback query.
func (c *Client) AnswerCallback(ctx context.Context, callbackQueryID, text string) error {
	body, err := json.Marshal(map[string]string{
		"callback_query_id": callbackQueryID,
		"text":              fleet.ClipChars(text, maxCallbackTextChars),
	})
	if err != nil {
		return fleet.InternalErr(err.Error(), nil)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint("answerCallbackQuery"), bytes.NewReader(body))
	if err != nil {
		return fleet.InternalErr(c.redact(fmt.Sprintf("answerCallbackQuery request: %v", err)), nil)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return fleet.InternalErr(c.redact(fmt.Sprintf("answerCallbackQuery failed: %v", err)), nil)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fleet.InternalErr(fmt.Sprintf("answerCallbackQuery HTTP %d", resp.StatusCode), nil)
	}
	return nil
}

// PollUpdates performs long-polling getUpdates and classifies verified private-DM events.
func (c *Client) PollUpdates(ctx context.Context, offset int64, timeoutSecs int) (PollBatch, error) {
	u, err := url.Parse(c.endpoint("getUpdates"))
	if err != nil {
		return PollBatch{}, fleet.InternalErr(c.redact(err.Error()), nil)
	}
	q := u.Query()
	q.Set("offset", strconv.FormatInt(offset, 10))
	q.Set("timeout", strconv.Itoa(timeoutSecs))
	q.Set("allowed_updates", `["message","callback_query"]`)
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return PollBatch{}, fleet.InternalErr(c.redact(fmt.Sprintf("telegram getUpdates request: %v", err)), nil)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return PollBatch{}, fleet.InternalErr(c.redact(fmt.Sprintf("telegram getUpdates failed: %v", err)), nil)
	}
	defer func() { _ = resp.Body.Close() }()
	var parsed tgAPIResponse[[]tgUpdate]
	if err := c.decodeBoundedJSON(resp, "getUpdates", &parsed); err != nil {
		return PollBatch{}, err
	}
	if !parsed.OK {
		desc := c.redact(nonEmptyOr(parsed.Description, "unknown"))
		return PollBatch{}, fleet.InternalErr("telegram getUpdates error: "+desc, nil)
	}
	var raw []tgUpdate
	if parsed.Result != nil {
		raw = *parsed.Result
	}
	return c.classifyBatch(raw), nil
}

func (c *Client) classifyBatch(raw []tgUpdate) PollBatch {
	var nextOffset *int64
	var updates []VerifiedUpdate
	for _, u := range raw {
		candidate := u.UpdateID + 1
		if nextOffset == nil || candidate > *nextOffset {
			v := candidate
			nextOffset = &v
		}
		if verified, ok := c.classifyUpdate(u); ok {
			updates = append(updates, verified)
		}
	}
	return PollBatch{NextOffset: nextOffset, Updates: updates}
}

func (c *Client) classifyUpdate(u tgUpdate) (VerifiedUpdate, bool) {
	if u.CallbackQuery != nil {
		ev, ok := c.classifyCallback(*u.CallbackQuery)
		if !ok {
			return VerifiedUpdate{}, false
		}
		return VerifiedUpdate{UpdateID: u.UpdateID, Event: ev}, true
	}
	if u.Message != nil {
		ev, ok := c.classifyMessage(*u.Message)
		if !ok {
			return VerifiedUpdate{}, false
		}
		return VerifiedUpdate{UpdateID: u.UpdateID, Event: ev}, true
	}
	return VerifiedUpdate{}, false
}

func (c *Client) classifyCallback(cb tgCallbackQuery) (InboundEvent, bool) {
	if cb.From.ID != c.allowedUserID || (cb.From.IsBot != nil && *cb.From.IsBot) {
		return InboundEvent{}, false
	}
	if cb.Message == nil {
		return InboundEvent{}, false
	}
	if cb.Message.Chat.ID != c.allowedUserID {
		return InboundEvent{}, false
	}
	if cb.Message.Chat.Type != "" && cb.Message.Chat.Type != "private" {
		return InboundEvent{}, false
	}
	qid, idx, ok := parseAskCallback(cb.Data)
	if !ok {
		return InboundEvent{}, false
	}
	return InboundEvent{
		Kind:        InboundCallbackAnswer,
		CallbackID:  cb.ID,
		QuestionID:  qid,
		OptionIndex: idx,
	}, true
}

func (c *Client) classifyMessage(msg tgMessage) (InboundEvent, bool) {
	if msg.From == nil {
		return InboundEvent{}, false
	}
	if msg.From.ID != c.allowedUserID ||
		(msg.From.IsBot != nil && *msg.From.IsBot) ||
		msg.Chat.ID != c.allowedUserID {
		return InboundEvent{}, false
	}
	if msg.Chat.Type != "" && msg.Chat.Type != "private" {
		return InboundEvent{}, false
	}
	if len(msg.ForwardOrigin) > 0 && string(msg.ForwardOrigin) != "null" {
		return InboundEvent{}, false
	}
	if msg.ForwardDate != nil {
		return InboundEvent{}, false
	}
	text := strings.TrimSpace(msg.Text)
	if text == "" {
		return InboundEvent{}, false
	}
	if msg.ReplyToMessage != nil {
		return InboundEvent{
			Kind:              InboundReplyToMessage,
			ReplyToExternalID: strconv.FormatInt(msg.ReplyToMessage.MessageID, 10),
			Text:              text,
		}, true
	}
	if strings.HasPrefix(text, "/") {
		cmd, args := splitSlashCommand(text)
		return InboundEvent{
			Kind:    InboundSlashCommand,
			Command: cmd,
			Args:    args,
		}, true
	}
	return InboundEvent{
		Kind: InboundFreeformMessage,
		Text: text,
	}, true
}

func splitSlashCommand(text string) (string, string) {
	rest := strings.TrimPrefix(text, "/")
	idx := strings.IndexFunc(rest, unicode.IsSpace)
	rawCmd := rest
	args := ""
	if idx >= 0 {
		rawCmd = rest[:idx]
		args = strings.TrimSpace(rest[idx:])
	}
	if at := strings.IndexByte(rawCmd, '@'); at >= 0 {
		rawCmd = rawCmd[:at]
	}
	return strings.ToLower(rawCmd), args
}

type entityParseError struct {
	description string
}

func (e entityParseError) Error() string {
	return "telegram sendMessage error: " + e.description
}

func (c *Client) postSendMessage(ctx context.Context, payload sendMessagePayload) (string, error) {
	id, err := c.postSendMessageOnce(ctx, payload)
	if err == nil {
		return id, nil
	}
	var ep entityParseError
	if errors.As(err, &ep) && payload.ParseMode != "" {
		slog.Warn("telegram rejected HTML entities; retrying chunk as plain text", "error", ep.description)
		fallback := sendMessagePayload{
			ChatID:      payload.ChatID,
			Text:        StripTelegramHTML(payload.Text),
			ParseMode:   "",
			ReplyMarkup: payload.ReplyMarkup,
		}
		fallbackID, fbErr := c.postSendMessageOnce(ctx, fallback)
		if fbErr != nil {
			var ep2 entityParseError
			if errors.As(fbErr, &ep2) {
				return "", fleet.InternalErr(ep2.Error(), nil)
			}
			return "", fbErr
		}
		return fallbackID, nil
	}
	if errors.As(err, &ep) {
		return "", fleet.InternalErr(ep.Error(), nil)
	}
	return "", err
}

func (c *Client) postSendMessageOnce(ctx context.Context, payload sendMessagePayload) (string, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", fleet.InternalErr(err.Error(), nil)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint("sendMessage"), bytes.NewReader(raw))
	if err != nil {
		return "", fleet.InternalErr(c.redact(fmt.Sprintf("telegram sendMessage request: %v", err)), nil)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return "", fleet.InternalErr(c.redact(fmt.Sprintf("telegram sendMessage failed: %v", err)), nil)
	}
	defer func() { _ = resp.Body.Close() }()
	var parsed tgAPIResponse[tgSentMessage]
	if err := c.decodeBoundedJSON(resp, "sendMessage", &parsed); err != nil {
		return "", err
	}
	if !parsed.OK {
		desc := c.redact(nonEmptyOr(parsed.Description, "unknown"))
		if isEntityParseError(parsed.ErrorCode, desc) {
			return "", entityParseError{description: desc}
		}
		return "", fleet.InternalErr("telegram sendMessage error: "+desc, nil)
	}
	if parsed.Result == nil {
		return "", nil
	}
	return strconv.FormatInt(parsed.Result.MessageID, 10), nil
}

func validateBotToken(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > 256 {
		return "", fleet.ConfigErr("Telegram bot token must be non-empty and at most 256 bytes")
	}
	for _, r := range trimmed {
		if unicode.IsSpace(r) || unicode.IsControl(r) || r == '/' || r == '?' || r == '#' || r == '@' {
			return "", fleet.ConfigErr("Telegram bot token contains invalid URL characters")
		}
	}
	return trimmed, nil
}

func validateAPIBaseURL(raw string) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(raw), "/")
	if base == "" {
		return "https://api.telegram.org", nil
	}
	if strings.HasPrefix(base, "https://") ||
		strings.HasPrefix(base, "http://127.0.0.1:") ||
		base == "http://127.0.0.1" ||
		strings.HasPrefix(base, "http://localhost:") ||
		base == "http://localhost" ||
		strings.HasPrefix(base, "http://[::1]:") ||
		base == "http://[::1]" {
		return base, nil
	}
	return "", fleet.ConfigErr(fmt.Sprintf("telegram.api_base_url '%s' must use https:// (or loopback http:// for local testing)", base))
}

func parseAskCallback(data string) (fleet.QuestionID, int, bool) {
	rest, ok := strings.CutPrefix(data, "ask:")
	if !ok {
		return "", 0, false
	}
	sep := strings.LastIndexByte(rest, ':')
	if sep <= 0 {
		return "", 0, false
	}
	qid, err := fleet.ParseQuestionID(rest[:sep])
	if err != nil {
		return "", 0, false
	}
	idx, err := strconv.Atoi(rest[sep+1:])
	if err != nil || idx < 0 {
		return "", 0, false
	}
	return qid, idx, true
}

func isEntityParseError(code *int64, desc string) bool {
	if code != nil && *code != 400 {
		return false
	}
	return strings.Contains(strings.ToLower(desc), "parse entities")
}

func nonEmptyOr(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
}

type sendMessagePayload struct {
	ChatID      int64                 `json:"chat_id"`
	Text        string                `json:"text"`
	ParseMode   string                `json:"parse_mode,omitempty"`
	ReplyMarkup *inlineKeyboardMarkup `json:"reply_markup,omitempty"`
}

type inlineKeyboardMarkup struct {
	InlineKeyboard [][]inlineKeyboardButton `json:"inline_keyboard"`
}

type inlineKeyboardButton struct {
	Text         string `json:"text"`
	CallbackData string `json:"callback_data"`
}

type tgAPIResponse[T any] struct {
	OK          bool   `json:"ok"`
	Result      *T     `json:"result"`
	ErrorCode   *int64 `json:"error_code"`
	Description string `json:"description"`
}

type tgUser struct {
	ID       int64  `json:"id"`
	IsBot    *bool  `json:"is_bot"`
	Username string `json:"username"`
}

type tgChat struct {
	ID   int64  `json:"id"`
	Type string `json:"type"`
}

type tgSentMessage struct {
	MessageID int64 `json:"message_id"`
}

type tgUpdate struct {
	UpdateID      int64            `json:"update_id"`
	Message       *tgMessage       `json:"message"`
	CallbackQuery *tgCallbackQuery `json:"callback_query"`
}

type tgMessage struct {
	From           *tgUser         `json:"from"`
	Chat           tgChat          `json:"chat"`
	Text           string          `json:"text"`
	ReplyToMessage *tgReplyRef     `json:"reply_to_message"`
	ForwardOrigin  json.RawMessage `json:"forward_origin"`
	ForwardDate    *int64          `json:"forward_date"`
}

type tgReplyRef struct {
	MessageID int64 `json:"message_id"`
}

type tgCallbackQuery struct {
	ID      string     `json:"id"`
	From    tgUser     `json:"from"`
	Message *tgMessage `json:"message"`
	Data    string     `json:"data"`
}
