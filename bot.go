package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	tgMaxBodySize        = 10 * 1024 * 1024 // 10 MB
	tgAPITimeout         = 30 * time.Second
	maxImageSize         = 15 * 1024 * 1024 // 15 MB
	maxWebhookBody       = 1 * 1024 * 1024  // 1 MB
	tgMaxText            = 4096
	tgMaxRichText        = 32768
	privateDraftInterval = 700 * time.Millisecond
	groupEditInterval    = 1800 * time.Millisecond
	groupInitialDelay    = 1200 * time.Millisecond
)

// ─── Telegram Types ───────────────────────────────────────────────────────────

// flexInt64 accepts both JSON integers and quoted numeric strings.
type flexInt64 int64

func (f *flexInt64) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	if trimmed[0] == '"' && trimmed[len(trimmed)-1] == '"' {
		trimmed = trimmed[1 : len(trimmed)-1]
	}
	v, err := strconv.ParseInt(string(trimmed), 10, 64)
	if err != nil {
		return err
	}
	*f = flexInt64(v)
	return nil
}

type update struct {
	UpdateID                 int                       `json:"update_id"`
	Message                  *message                  `json:"message,omitempty"`
	StoppedMessageGeneration *messageGenerationStopped `json:"stopped_message_generation,omitempty"`
}

type messageGenerationStopped struct {
	Chat            chat      `json:"chat"`
	MessageThreadID int       `json:"message_thread_id,omitempty"`
	DraftID         flexInt64 `json:"draft_id"`
}

type message struct {
	MessageID       int      `json:"message_id"`
	MessageThreadID int      `json:"message_thread_id,omitempty"`
	From            *user    `json:"from,omitempty"`
	Chat            chat     `json:"chat"`
	Text            string   `json:"text,omitempty"`
	Caption         string   `json:"caption,omitempty"`
	Entities        []entity `json:"entities,omitempty"`
	ReplyToMessage  *message `json:"reply_to_message,omitempty"`
}

type user struct {
	ID        int64  `json:"id"`
	IsBot     bool   `json:"is_bot"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name,omitempty"`
	Username  string `json:"username,omitempty"`
}

type chat struct {
	ID   int64  `json:"id"`
	Type string `json:"type"`
}

type entity struct {
	Type   string `json:"type"`
	Offset int    `json:"offset"`
	Length int    `json:"length"`
}

type apiResponse struct {
	OK          bool            `json:"ok"`
	Result      json.RawMessage `json:"result,omitempty"`
	ErrorCode   int             `json:"error_code,omitempty"`
	Description string          `json:"description,omitempty"`
}

type getMeResult struct {
	ID       int64  `json:"id"`
	IsBot    bool   `json:"is_bot"`
	Username string `json:"username"`
}

type sentMessageResult struct {
	MessageID int `json:"message_id"`
}

// ─── Telegram Client ──────────────────────────────────────────────────────────

type tgClient struct {
	token    string
	baseURL  string
	username string
	http     *http.Client
}

func newTGClient(token string) (*tgClient, error) {
	if token == "" {
		return nil, fmt.Errorf("telegram token is empty")
	}

	c := &tgClient{
		token:   token,
		baseURL: "https://api.telegram.org/bot" + token,
		http: &http.Client{
			Timeout: tgAPITimeout,
			Transport: &http.Transport{
				DialContext: (&net.Dialer{
					Timeout:   10 * time.Second,
					KeepAlive: 30 * time.Second,
				}).DialContext,
				TLSHandshakeTimeout:   10 * time.Second,
				ResponseHeaderTimeout: 15 * time.Second,
				MaxIdleConns:          100,
				MaxIdleConnsPerHost:   20,
				IdleConnTimeout:       90 * time.Second,
				ForceAttemptHTTP2:     true,
			},
			CheckRedirect: func(r *http.Request, via []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}

	me, err := c.getMe()
	if err != nil {
		return nil, fmt.Errorf("validate token: %w", err)
	}
	c.username = me.Username

	slog.Info("telegram ready", "username", c.username)
	return c, nil
}

func (c *tgClient) do(method string, payload any) (json.RawMessage, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal: %w", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), tgAPITimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.baseURL+"/"+method, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("new request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "TgAi/2.0")

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("http: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, tgMaxBodySize))
	if err != nil {
		return nil, fmt.Errorf("read: %w", err)
	}

	var ar apiResponse
	if err := json.Unmarshal(respBody, &ar); err != nil {
		return nil, fmt.Errorf("unmarshal: %w", err)
	}
	if !ar.OK {
		return nil, fmt.Errorf("api error %d: %s", ar.ErrorCode, ar.Description)
	}
	return ar.Result, nil
}

func (c *tgClient) getMe() (*getMeResult, error) {
	result, err := c.do("getMe", struct{}{})
	if err != nil {
		return nil, err
	}
	var me getMeResult
	return &me, json.Unmarshal(result, &me)
}

func (c *tgClient) setWebhook(webhookURL, secretToken string) error {
	payload := map[string]any{
		"url":                  webhookURL,
		"allowed_updates":      []string{"message", "stopped_message_generation"},
		"drop_pending_updates": true,
		"max_connections":      100,
	}
	if secretToken != "" {
		payload["secret_token"] = secretToken
	}
	_, err := c.do("setWebhook", payload)
	if err != nil {
		return fmt.Errorf("setWebhook: %w", err)
	}
	slog.Info("webhook set", "url", webhookURL, "secret_enabled", secretToken != "")
	return nil
}

func (c *tgClient) setMyCommands() error {
	_, err := c.do("setMyCommands", map[string]any{
		"commands": []map[string]string{
			{"command": "deep", "description": "Deep reasoning answer on strongest models"},
			{"command": "fast", "description": "Quick answer on fastest models"},
			{"command": "image", "description": "Generate an image from a prompt"},
			{"command": "clear", "description": "Clear conversation memory in this chat"},
		},
	})
	return err
}

func (c *tgClient) sendMessage(chatID int64, threadID int, text string, replyToID int) error {
	if text == "" {
		return nil
	}

	chunks := splitRunes(text, tgMaxText)
	for i, chunk := range chunks {
		payload := map[string]any{
			"chat_id": chatID,
			"text":    chunk,
		}
		if threadID > 0 {
			payload["message_thread_id"] = threadID
		}
		if i == 0 && replyToID > 0 {
			payload["reply_parameters"] = map[string]int{"message_id": replyToID}
		}
		if _, err := c.do("sendMessage", payload); err != nil {
			return err
		}
	}
	return nil
}

// sendEphemeralNotice sends a user-only ephemeral notice in groups (Bot API 10.3+),
// falling back to a normal reply if ephemeral delivery is not supported.
func (c *tgClient) sendEphemeralNotice(chatID int64, threadID int, userID int64, text string, replyToID int) error {
	if text == "" {
		return nil
	}
	if chatID < 0 && userID > 0 {
		payload := map[string]any{
			"chat_id": chatID,
			"text":    truncate(text, tgMaxText),
			"ephemeral_message_parameters": map[string]any{
				"receiver_user_id": userID,
			},
		}
		if threadID > 0 {
			payload["message_thread_id"] = threadID
		}
		if replyToID > 0 {
			payload["reply_parameters"] = map[string]int{"message_id": replyToID}
		}
		if _, err := c.do("sendMessage", payload); err == nil {
			return nil
		}
	}
	return c.sendMessage(chatID, threadID, text, replyToID)
}

func buildRichPayload(markdown string) map[string]any {
	runes := []rune(markdown)
	if len(runes) > tgMaxRichText {
		markdown = string(runes[:tgMaxRichText])
	}
	rm := map[string]any{
		"markdown": markdown,
	}
	if isPredominantlyRTL(markdown) {
		rm["is_rtl"] = true
	}
	return rm
}

func (c *tgClient) sendRichMessage(chatID int64, threadID int, markdown string, replyToID int) (int, error) {
	if markdown == "" {
		return 0, nil
	}

	payload := map[string]any{
		"chat_id":      chatID,
		"rich_message": buildRichPayload(markdown),
	}
	if threadID > 0 {
		payload["message_thread_id"] = threadID
	}
	if replyToID > 0 {
		payload["reply_parameters"] = map[string]int{"message_id": replyToID}
	}

	res, err := c.do("sendRichMessage", payload)
	if err != nil {
		return 0, err
	}
	var sent sentMessageResult
	_ = json.Unmarshal(res, &sent)
	return sent.MessageID, nil
}

func (c *tgClient) editRichMessage(chatID int64, messageID int, markdown string) error {
	if markdown == "" || messageID <= 0 {
		return nil
	}

	payload := map[string]any{
		"chat_id":      chatID,
		"message_id":   messageID,
		"rich_message": buildRichPayload(markdown),
	}

	_, err := c.do("editMessageText", payload)
	if err != nil && strings.Contains(strings.ToLower(err.Error()), "message is not modified") {
		return nil
	}
	return err
}

// sendRichMessageDraft streams a live rich preview in private chats (Bot API 10.1/10.3+).
func (c *tgClient) sendRichMessageDraft(chatID int64, threadID int, draftID int64, markdown string) error {
	if markdown == "" || draftID == 0 {
		return nil
	}

	payload := map[string]any{
		"chat_id":      chatID,
		"draft_id":     draftID,
		"rich_message": buildRichPayload(markdown),
		"can_stop":     true,
		"keep_on_stop": true,
	}
	if threadID > 0 {
		payload["message_thread_id"] = threadID
	}

	_, err := c.do("sendRichMessageDraft", payload)
	return err
}

func (c *tgClient) sendChatAction(chatID int64, threadID int, action string) error {
	payload := map[string]any{
		"chat_id": chatID,
		"action":  action,
	}
	if threadID > 0 {
		payload["message_thread_id"] = threadID
	}
	_, err := c.do("sendChatAction", payload)
	return err
}

func (c *tgClient) sendPhotoBytes(chatID int64, threadID int, filename string, data []byte, caption string, replyToID int) error {
	if len(data) == 0 {
		return fmt.Errorf("empty photo data")
	}

	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	_ = w.WriteField("chat_id", strconv.FormatInt(chatID, 10))
	if threadID > 0 {
		_ = w.WriteField("message_thread_id", strconv.Itoa(threadID))
	}
	if caption != "" {
		_ = w.WriteField("caption", truncate(caption, 1024))
	}
	if replyToID > 0 {
		rp, _ := json.Marshal(map[string]int{"message_id": replyToID})
		_ = w.WriteField("reply_parameters", string(rp))
	}
	part, err := w.CreateFormFile("photo", filename)
	if err != nil {
		return err
	}
	if _, err := part.Write(data); err != nil {
		return err
	}
	_ = w.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.baseURL+"/sendPhoto", &body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", w.FormDataContentType())

	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, tgMaxBodySize))
	var ar apiResponse
	if err := json.Unmarshal(respBody, &ar); err != nil {
		return err
	}
	if !ar.OK {
		return fmt.Errorf("api error %d: %s", ar.ErrorCode, ar.Description)
	}
	return nil
}

// ─── Worker Pool ──────────────────────────────────────────────────────────────

type pool struct {
	jobs    chan update
	handler func(update)
	wg      sync.WaitGroup
	once    sync.Once
}

func newPool(workers, queueSize int, handler func(update)) *pool {
	p := &pool{
		jobs:    make(chan update, queueSize),
		handler: handler,
	}
	for range workers {
		p.wg.Add(1)
		go p.worker()
	}
	slog.Info("pool started", "workers", workers, "queue", queueSize)
	return p
}

func (p *pool) submit(u update) {
	select {
	case p.jobs <- u:
	default:
		slog.Warn("queue full, dropping update", "update_id", u.UpdateID)
	}
}

func (p *pool) stop() {
	p.once.Do(func() {
		close(p.jobs)
		p.wg.Wait()
	})
}

func (p *pool) worker() {
	defer p.wg.Done()
	for u := range p.jobs {
		p.safe(u)
	}
}

func (p *pool) safe(u update) {
	defer func() {
		if r := recover(); r != nil {
			buf := make([]byte, 4096)
			n := runtime.Stack(buf, false)
			slog.Error("panic recovered",
				"panic", r,
				"stack", string(buf[:n]),
				"update_id", u.UpdateID,
			)
		}
	}()
	p.handler(u)
}

// ─── Bot ──────────────────────────────────────────────────────────────────────

type bot struct {
	tg            *tgClient
	router        *providerRouter
	store         *store
	adminID       int64
	streamEnabled bool

	draftSeq      atomic.Int64
	activeMu      sync.Mutex
	activeStreams map[int64]context.CancelFunc
}

func newBot(tg *tgClient, router *providerRouter, store *store, adminID int64, streamEnabled bool) *bot {
	b := &bot{
		tg:            tg,
		router:        router,
		store:         store,
		adminID:       adminID,
		streamEnabled: streamEnabled,
		activeStreams: make(map[int64]context.CancelFunc),
	}
	b.draftSeq.Store(time.Now().Unix())
	return b
}

func (b *bot) registerStream(draftID int64, cancel context.CancelFunc) {
	b.activeMu.Lock()
	b.activeStreams[draftID] = cancel
	b.activeMu.Unlock()
}

func (b *bot) unregisterStream(draftID int64) {
	b.activeMu.Lock()
	delete(b.activeStreams, draftID)
	b.activeMu.Unlock()
}

func (b *bot) cancelStream(draftID int64) {
	b.activeMu.Lock()
	cancel, ok := b.activeStreams[draftID]
	b.activeMu.Unlock()
	if ok {
		slog.Info("user stopped message generation", "draft_id", draftID)
		cancel()
	}
}

func (b *bot) handleUpdate(u update) {
	if u.StoppedMessageGeneration != nil {
		b.cancelStream(int64(u.StoppedMessageGeneration.DraftID))
		return
	}

	msg := u.Message
	if msg == nil || msg.From == nil {
		return
	}

	cmd, args := parseCommand(msg, b.tg.username)
	switch cmd {
	case "start", "help":
		b.handleHelp(msg)
		return
	case "clear", "reset":
		b.store.clearChat(msg.Chat.ID, msg.MessageThreadID)
		_ = b.tg.sendEphemeralNotice(msg.Chat.ID, msg.MessageThreadID, msg.From.ID,
			"Memory cleared for this chat.", msg.MessageID)
		return
	case "status":
		if b.adminID != 0 && msg.From.ID == b.adminID {
			report := b.router.statusReport()
			if _, err := b.tg.sendRichMessage(msg.Chat.ID, msg.MessageThreadID, report, msg.MessageID); err != nil {
				_ = b.tg.sendMessage(msg.Chat.ID, msg.MessageThreadID, report, msg.MessageID)
			}
		}
		return
	case "image":
		b.handleImage(msg, args)
		return
	case "deep":
		b.handleAI(msg, args, modeDeep)
		return
	case "fast":
		b.handleAI(msg, args, modeFast)
		return
	}

	if msg.Text == "" {
		return
	}

	isPrivate := msg.Chat.Type == "private"
	isReplyToBot := msg.ReplyToMessage != nil &&
		msg.ReplyToMessage.From != nil &&
		strings.EqualFold(msg.ReplyToMessage.From.Username, b.tg.username)
	isMention := containsMentionFold(msg.Text, b.tg.username)

	if !isPrivate && !isReplyToBot && !isMention {
		return
	}

	txt := removeMentionFold(msg.Text, b.tg.username)
	b.handleAI(msg, txt, modeNormal)
}

func (b *bot) handleHelp(msg *message) {
	helpText := fmt.Sprintf(
		"## @%s\n\n"+
			"Send a message directly here or mention `@%s` / reply to me in a group.\n\n"+
			"- `/deep <question>` — Deep reasoning on top models\n"+
			"- `/fast <question>` — Quick response on fast models\n"+
			"- `/image <prompt>` — Generate an image\n"+
			"- `/clear` — Reset conversation memory in this chat",
		b.tg.username, b.tg.username,
	)
	if _, err := b.tg.sendRichMessage(msg.Chat.ID, msg.MessageThreadID, helpText, msg.MessageID); err != nil {
		_ = b.tg.sendMessage(msg.Chat.ID, msg.MessageThreadID, helpText, msg.MessageID)
	}
}

func (b *bot) handleAI(msg *message, rawText string, mode routeMode) {
	txt := sanitize(strings.TrimSpace(rawText))
	if txt == "" {
		_ = b.tg.sendEphemeralNotice(msg.Chat.ID, msg.MessageThreadID, msg.From.ID,
			"Please include a message or question.", msg.MessageID)
		return
	}

	if !b.store.checkRPM(msg.From.ID) {
		_ = b.tg.sendEphemeralNotice(msg.Chat.ID, msg.MessageThreadID, msg.From.ID,
			"Rate limit reached. Please wait a moment.", msg.MessageID)
		return
	}

	userName := displayName(msg.From)
	userTurn := buildUserTurn(msg, userName, txt, b.tg.username)
	history := b.store.getMessages(msg.Chat.ID, msg.MessageThreadID)

	slog.Info("request",
		"user_id", msg.From.ID,
		"chat_id", msg.Chat.ID,
		"chat_type", msg.Chat.Type,
		"mode", mode,
		"text_len", len(txt),
	)

	timeout := 150 * time.Second
	if mode == modeDeep {
		timeout = 240 * time.Second
	}
	reqCtx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	// Run typing indicator in background until first streamed chunk or completion.
	typingCtx, stopTyping := context.WithCancel(reqCtx)
	go b.keepTyping(typingCtx, msg.Chat.ID, msg.MessageThreadID)
	defer stopTyping()

	var (
		onChunk    func(string)
		draftID    int64
		groupMsgID int
		streamMu   sync.Mutex
		lastFlush  time.Time
		lastSent   string
		startedAt  = time.Now()
	)

	isPrivate := msg.Chat.Type == "private"

	if b.streamEnabled && isPrivate {
		draftID = b.draftSeq.Add(1)
		if draftID == 0 {
			draftID = b.draftSeq.Add(1)
		}
		b.registerStream(draftID, cancel)
		defer b.unregisterStream(draftID)

		onChunk = func(acc string) {
			streamMu.Lock()
			defer streamMu.Unlock()

			now := time.Now()
			if acc == lastSent {
				return
			}
			if !lastFlush.IsZero() && now.Sub(lastFlush) < privateDraftInterval {
				return
			}
			if lastFlush.IsZero() && utf8.RuneCountInString(acc) < 16 {
				return
			}

			stopTyping()
			lastFlush = now
			lastSent = acc
			if err := b.tg.sendRichMessageDraft(msg.Chat.ID, msg.MessageThreadID, draftID, acc); err != nil {
				slog.Debug("draft update failed", "err", err)
			}
		}
	} else if b.streamEnabled && !isPrivate {
		onChunk = func(acc string) {
			streamMu.Lock()
			defer streamMu.Unlock()

			now := time.Now()
			if acc == lastSent {
				return
			}
			if groupMsgID == 0 {
				if now.Sub(startedAt) < groupInitialDelay || utf8.RuneCountInString(acc) < 60 {
					return
				}
				stopTyping()
				id, err := b.tg.sendRichMessage(msg.Chat.ID, msg.MessageThreadID, acc+" ▍", msg.MessageID)
				if err != nil {
					slog.Debug("initial group stream message failed", "err", err)
					return
				}
				groupMsgID = id
				lastFlush = now
				lastSent = acc
				return
			}

			if now.Sub(lastFlush) < groupEditInterval {
				return
			}
			lastFlush = now
			lastSent = acc
			if err := b.tg.editRichMessage(msg.Chat.ID, groupMsgID, acc+" ▍"); err != nil {
				slog.Debug("group stream edit failed", "err", err)
			}
		}
	}

	answer, modelUsed, err := b.router.generate(reqCtx, history, userTurn, mode, onChunk)
	stopTyping()

	if err != nil {
		// If the user explicitly pressed Telegram's Stop button and we have partial output, persist it.
		if errors.Is(err, context.Canceled) && answer != "" {
			slog.Info("persisting stopped partial response", "model", modelUsed)
			b.store.saveMessage(msg.Chat.ID, msg.MessageThreadID, userTurn, answer)
			b.deliverFinal(msg, groupMsgID, answer)
			return
		}

		slog.Error("generate failed", "err", err)
		if groupMsgID > 0 && answer != "" {
			_ = b.tg.editRichMessage(msg.Chat.ID, groupMsgID, answer)
			return
		}
		b.sendError(msg, err)
		return
	}

	slog.Info("response ready", "model", modelUsed, "chars", utf8.RuneCountInString(answer))
	b.store.saveMessage(msg.Chat.ID, msg.MessageThreadID, userTurn, answer)
	b.deliverFinal(msg, groupMsgID, answer)
}

func (b *bot) deliverFinal(msg *message, existingGroupMsgID int, answer string) {
	if existingGroupMsgID > 0 {
		if err := b.tg.editRichMessage(msg.Chat.ID, existingGroupMsgID, answer); err == nil {
			return
		} else {
			slog.Warn("final rich edit failed, sending new message", "err", err)
		}
	}

	if _, err := b.tg.sendRichMessage(msg.Chat.ID, msg.MessageThreadID, answer, msg.MessageID); err != nil {
		slog.Warn("rich message failed, falling back to plain text", "err", err)
		if err := b.tg.sendMessage(msg.Chat.ID, msg.MessageThreadID, answer, msg.MessageID); err != nil {
			slog.Error("send message failed", "err", err)
		}
	}
}

func (b *bot) keepTyping(ctx context.Context, chatID int64, threadID int) {
	_ = b.tg.sendChatAction(chatID, threadID, "typing")
	ticker := time.NewTicker(4 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_ = b.tg.sendChatAction(chatID, threadID, "typing")
		}
	}
}

func (b *bot) handleImage(msg *message, prompt string) {
	prompt = sanitize(strings.TrimSpace(prompt))
	if prompt == "" {
		_ = b.tg.sendEphemeralNotice(msg.Chat.ID, msg.MessageThreadID, msg.From.ID,
			"Please provide an image description.\nExample: /image a futuristic city at sunset",
			msg.MessageID)
		return
	}

	if !b.store.checkRPM(msg.From.ID) {
		_ = b.tg.sendEphemeralNotice(msg.Chat.ID, msg.MessageThreadID, msg.From.ID,
			"Rate limit reached. Please wait a moment.",
			msg.MessageID)
		return
	}

	slog.Info("image request", "user_id", msg.From.ID, "prompt", prompt)
	go func() {
		_ = b.tg.sendChatAction(msg.Chat.ID, msg.MessageThreadID, "upload_photo")
	}()

	encoded := url.PathEscape(prompt)
	imageURL := fmt.Sprintf(
		"https://image.pollinations.ai/prompt/%s?width=1024&height=1024&nologo=true&seed=%d",
		encoded, time.Now().UnixNano(),
	)

	data, filename, err := fetchImage(imageURL)
	if err != nil {
		slog.Error("fetch image failed", "err", err)
		_ = b.tg.sendEphemeralNotice(msg.Chat.ID, msg.MessageThreadID, msg.From.ID,
			"Failed to generate image. Please try again.",
			msg.MessageID)
		return
	}

	caption := prompt
	if err := b.tg.sendPhotoBytes(msg.Chat.ID, msg.MessageThreadID, filename, data, caption, msg.MessageID); err != nil {
		slog.Error("send photo failed", "err", err)
		_ = b.tg.sendEphemeralNotice(msg.Chat.ID, msg.MessageThreadID, msg.From.ID,
			"Failed to send image. Please try again.",
			msg.MessageID)
	}
}

func (b *bot) sendError(msg *message, err error) {
	e := strings.ToLower(err.Error())
	text := "Request failed.\n\n"
	switch {
	case strings.Contains(e, "timeout") || strings.Contains(e, "deadline"):
		text += "Response timed out. Try /fast or ask again."
	case strings.Contains(e, "rate") || strings.Contains(e, "quota") || strings.Contains(e, "429"):
		text += "High traffic right now. Please wait a moment and try again."
	case strings.Contains(e, "safety") || strings.Contains(e, "blocked"):
		text += "Content was blocked by model safety filters."
	default:
		text += "Please try again in a moment."
	}
	_ = b.tg.sendEphemeralNotice(msg.Chat.ID, msg.MessageThreadID, msg.From.ID, text, msg.MessageID)
}

func webhookHandler(secretToken string, submit func(update)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		if secretToken != "" {
			got := r.Header.Get("X-Telegram-Bot-Api-Secret-Token")
			if subtle.ConstantTimeCompare([]byte(got), []byte(secretToken)) != 1 {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
		}

		r.Body = http.MaxBytesReader(w, r.Body, maxWebhookBody)
		body, err := io.ReadAll(r.Body)
		if err != nil {
			slog.Warn("webhook read error", "err", err)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}

		var u update
		if err := json.Unmarshal(body, &u); err != nil {
			slog.Warn("webhook unmarshal error", "err", err)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}

		w.WriteHeader(http.StatusOK)
		submit(u)
	}
}

// ─── Image Fetch ──────────────────────────────────────────────────────────────

var imageClient = &http.Client{
	Timeout: 60 * time.Second,
	CheckRedirect: func(r *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return fmt.Errorf("too many redirects")
		}
		return nil
	},
}

func fetchImage(imageURL string) ([]byte, string, error) {
	req, err := http.NewRequest(http.MethodGet, imageURL, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0")

	resp, err := imageClient.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("image server: %s", resp.Status)
	}

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if !strings.HasPrefix(ct, "image/") {
		return nil, "", fmt.Errorf("unexpected content-type: %s", ct)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxImageSize+1))
	if err != nil {
		return nil, "", err
	}
	if len(data) > maxImageSize {
		return nil, "", fmt.Errorf("image too large")
	}

	filename := "image.jpg"
	switch {
	case strings.Contains(ct, "png"):
		filename = "image.png"
	case strings.Contains(ct, "webp"):
		filename = "image.webp"
	case strings.Contains(ct, "gif"):
		filename = "image.gif"
	}

	return data, filename, nil
}

// ─── Helpers ──────────────────────────────────────────────────────────────────

func displayName(u *user) string {
	if u == nil {
		return "User"
	}
	first := sanitize(u.FirstName)
	last := sanitize(u.LastName)
	name := strings.TrimSpace(first + " " + last)
	if name == "" {
		return fmt.Sprintf("user_%d", u.ID)
	}
	return name
}

func buildUserTurn(msg *message, userName, txt, botUsername string) string {
	var sb strings.Builder

	// Include quoted message context when replying to another user or an earlier message.
	if msg.ReplyToMessage != nil {
		quoted := strings.TrimSpace(msg.ReplyToMessage.Text)
		if quoted == "" {
			quoted = strings.TrimSpace(msg.ReplyToMessage.Caption)
		}
		quoted = sanitize(quoted)
		if quoted != "" {
			author := displayName(msg.ReplyToMessage.From)
			if msg.ReplyToMessage.From != nil && strings.EqualFold(msg.ReplyToMessage.From.Username, botUsername) {
				author = "Assistant"
			}
			sb.WriteString("[Replying to ")
			sb.WriteString(author)
			sb.WriteString(": ")
			sb.WriteString(truncate(quoted, 600))
			sb.WriteString("]\n")
		}
	}

	if msg.Chat.Type != "private" {
		sb.WriteString(userName)
		sb.WriteString(": ")
	}
	sb.WriteString(txt)
	return sb.String()
}

func sanitize(text string) string {
	if text == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(text))
	for _, r := range text {
		if !utf8.ValidRune(r) || r == 0 {
			continue
		}
		if r != '\n' && r != '\t' && r < 32 {
			continue
		}
		if r >= 0x1D400 && r <= 0x1D7FF {
			continue
		}
		b.WriteRune(r)
	}
	result := b.String()
	if !utf8.ValidString(result) {
		return ""
	}
	return result
}

func parseCommand(msg *message, botUsername string) (cmd, args string) {
	if msg.Text == "" {
		return "", ""
	}
	for _, e := range msg.Entities {
		if e.Type != "bot_command" || e.Offset != 0 {
			continue
		}
		runes := []rune(msg.Text)
		if e.Length > len(runes) {
			continue
		}
		full := strings.TrimPrefix(string(runes[:e.Length]), "/")
		if idx := strings.Index(full, "@"); idx != -1 {
			target := full[idx+1:]
			if botUsername != "" && !strings.EqualFold(target, botUsername) {
				return "", ""
			}
			full = full[:idx]
		}
		return strings.ToLower(full), strings.TrimSpace(string(runes[e.Length:]))
	}
	return "", ""
}

func containsMentionFold(text, username string) bool {
	if username == "" {
		return false
	}
	return strings.Contains(strings.ToLower(text), "@"+strings.ToLower(username))
}

func removeMentionFold(text, username string) string {
	if username == "" {
		return text
	}
	needle := "@" + strings.ToLower(username)
	lower := strings.ToLower(text)

	var sb strings.Builder
	sb.Grow(len(text))
	for {
		idx := strings.Index(lower, needle)
		if idx == -1 {
			sb.WriteString(text)
			break
		}
		sb.WriteString(text[:idx])
		text = text[idx+len(needle):]
		lower = lower[idx+len(needle):]
	}
	return sb.String()
}

func splitRunes(text string, limit int) []string {
	runes := []rune(text)
	if len(runes) <= limit {
		return []string{text}
	}
	chunks := make([]string, 0, (len(runes)/limit)+1)
	for len(runes) > limit {
		cut := limit
		for i := limit; i > limit-300 && i > 0; i-- {
			if runes[i-1] == '\n' {
				cut = i
				break
			}
		}
		chunks = append(chunks, string(runes[:cut]))
		runes = runes[cut:]
	}
	if len(runes) > 0 {
		chunks = append(chunks, string(runes))
	}
	return chunks
}

// isPredominantlyRTL ignores fenced code blocks so Persian replies with code still align RTL.
func isPredominantlyRTL(markdown string) bool {
	rtlCount := 0
	ltrCount := 0
	inCode := false

	for _, line := range strings.Split(markdown, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			inCode = !inCode
			continue
		}
		if inCode {
			continue
		}
		for _, r := range line {
			switch {
			case unicode.Is(unicode.Arabic, r) || unicode.Is(unicode.Hebrew, r):
				rtlCount++
			case unicode.Is(unicode.Latin, r):
				ltrCount++
			}
		}
	}
	return rtlCount > 0 && rtlCount >= ltrCount
}
