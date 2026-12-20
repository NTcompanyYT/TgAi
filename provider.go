package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// ─── Config Types ─────────────────────────────────────────────────────────────

type geminiErrorArray []struct {
	Error struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Status  string `json:"status"`
	} `json:"error"`
}

type modelConfig struct {
	Name                string `yaml:"name"`
	RPM                 int    `yaml:"rpm"`
	RPD                 int    `yaml:"rpd"`
	ReasoningEffort     string `yaml:"reasoning_effort"`
	DeepReasoningEffort string `yaml:"deep_reasoning_effort"`
	Fast                bool   `yaml:"fast"`
}

type providerConfig struct {
	Endpoint string        `yaml:"endpoint"`
	KeyEnv   string        `yaml:"key_env"`
	Models   []modelConfig `yaml:"models"`
	Free     bool          `yaml:"free"`
}

type routeMode int

const (
	modeNormal routeMode = iota
	modeFast
	modeDeep
)

// ─── API Types ────────────────────────────────────────────────────────────────

type chatRequest struct {
	Model           string        `json:"model"`
	Messages        []chatMessage `json:"messages"`
	Stream          bool          `json:"stream,omitempty"`
	ReasoningEffort string        `json:"reasoning_effort,omitempty"`
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatResponse struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
		Code    any    `json:"code"`
	} `json:"error"`
}

type chatStreamChunk struct {
	Choices []struct {
		Delta struct {
			Content string `json:"content"`
		} `json:"delta"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
		Code    any    `json:"code"`
	} `json:"error"`
}

// ─── Rate Tracker & Circuit Breaker ──────────────────────────────────────────

type rateTracker struct {
	mu             sync.Mutex
	rpmLimit       int
	rpmRequests    []time.Time
	rpdLimit       int
	rpdRequests    []time.Time
	cooldownUntil  time.Time
	consecutive429 int
}

func newRateTracker(rpm, rpd int) *rateTracker {
	return &rateTracker{
		rpmLimit: rpm,
		rpdLimit: rpd,
	}
}

func (r *rateTracker) allow() bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.rpmLimit == 0 || r.rpdLimit == 0 {
		return false
	}

	now := time.Now()
	if now.Before(r.cooldownUntil) {
		return false
	}

	rpmCut := now.Add(-time.Minute)
	fresh := r.rpmRequests[:0]
	for _, t := range r.rpmRequests {
		if t.After(rpmCut) {
			fresh = append(fresh, t)
		}
	}
	r.rpmRequests = fresh

	rpdCut := now.Add(-24 * time.Hour)
	freshD := r.rpdRequests[:0]
	for _, t := range r.rpdRequests {
		if t.After(rpdCut) {
			freshD = append(freshD, t)
		}
	}
	r.rpdRequests = freshD

	if len(r.rpmRequests) >= r.rpmLimit {
		return false
	}
	if len(r.rpdRequests) >= r.rpdLimit {
		return false
	}

	r.rpmRequests = append(r.rpmRequests, now)
	r.rpdRequests = append(r.rpdRequests, now)
	return true
}

func (r *rateTracker) markRateLimited(errStr string) time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.consecutive429++
	lower := strings.ToLower(errStr)

	cooldown := 65 * time.Second
	if strings.Contains(lower, "per_day") ||
		strings.Contains(lower, "per day") ||
		strings.Contains(lower, "daily") ||
		r.consecutive429 >= 3 {
		cooldown = 30 * time.Minute
	}

	r.cooldownUntil = time.Now().Add(cooldown)
	return cooldown
}

func (r *rateTracker) markSuccess() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.consecutive429 = 0
}

func (r *rateTracker) status() (rpmLeft, rpdLeft int, cooldown time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()

	now := time.Now()

	usedRPM := 0
	cut := now.Add(-time.Minute)
	for _, t := range r.rpmRequests {
		if t.After(cut) {
			usedRPM++
		}
	}

	usedRPD := 0
	cutD := now.Add(-24 * time.Hour)
	for _, t := range r.rpdRequests {
		if t.After(cutD) {
			usedRPD++
		}
	}

	if now.Before(r.cooldownUntil) {
		cooldown = time.Until(r.cooldownUntil).Round(time.Second)
	}

	return r.rpmLimit - usedRPM, r.rpdLimit - usedRPD, cooldown
}

// ─── Model Entry ──────────────────────────────────────────────────────────────

type modelEntry struct {
	endpoint            string
	key                 string
	name                string
	reasoningEffort     string
	deepReasoningEffort string
	fast                bool
	tracker             *rateTracker
	client              *http.Client
}

func (e *modelEntry) effortFor(mode routeMode) string {
	if mode == modeDeep && e.deepReasoningEffort != "" {
		return e.deepReasoningEffort
	}
	return e.reasoningEffort
}

func buildCompletionsURL(endpoint string) string {
	base := strings.TrimRight(endpoint, "/")
	if strings.HasSuffix(base, "/chat/completions") {
		return base
	}
	return base + "/chat/completions"
}

func (e *modelEntry) generate(
	ctx context.Context,
	messages []chatMessage,
	effort string,
	onChunk func(accumulated string),
) (string, error) {
	stream := onChunk != nil

	reqPayload := chatRequest{
		Model:           e.name,
		Messages:        messages,
		Stream:          stream,
		ReasoningEffort: effort,
	}

	body, err := json.Marshal(reqPayload)
	if err != nil {
		return "", fmt.Errorf("marshal: %w", err)
	}

	url := buildCompletionsURL(e.endpoint)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("new request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+e.key)
	req.Header.Set("User-Agent", "TgAi/2.0")
	if stream {
		req.Header.Set("Accept", "text/event-stream")
	}

	resp, err := e.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("http: %w", err)
	}
	defer resp.Body.Close()

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if resp.StatusCode >= 400 || !stream || !strings.Contains(ct, "text/event-stream") {
		respBody, err := io.ReadAll(io.LimitReader(resp.Body, 10*1024*1024))
		if err != nil {
			return "", fmt.Errorf("read body: %w", err)
		}
		return parseNonStreamResponse(e.name, resp.StatusCode, respBody)
	}

	return parseStreamResponse(ctx, e.name, resp.Body, onChunk)
}

func parseNonStreamResponse(modelName string, statusCode int, respBody []byte) (string, error) {
	trimmed := bytes.TrimSpace(respBody)

	// Google sometimes returns errors as a JSON array instead of an object.
	if len(trimmed) > 0 && trimmed[0] == '[' {
		var errArr geminiErrorArray
		if jerr := json.Unmarshal(trimmed, &errArr); jerr == nil && len(errArr) > 0 {
			ge := errArr[0].Error
			return "", fmt.Errorf("api error [%d/%s]: %s", ge.Code, ge.Status, ge.Message)
		}
		return "", fmt.Errorf("unexpected array response (status %d)", statusCode)
	}

	var cr chatResponse
	if err := json.Unmarshal(trimmed, &cr); err != nil {
		if statusCode >= 400 {
			return "", fmt.Errorf("http %d: %s", statusCode, truncate(string(trimmed), 200))
		}
		return "", fmt.Errorf("unmarshal: %w", err)
	}

	if cr.Error != nil {
		return "", fmt.Errorf("api error [%v]: %s", cr.Error.Code, cr.Error.Message)
	}
	if statusCode >= 400 {
		return "", fmt.Errorf("http %d from %s", statusCode, modelName)
	}
	if len(cr.Choices) == 0 {
		return "", fmt.Errorf("empty response from %s", modelName)
	}

	text := strings.TrimSpace(cr.Choices[0].Message.Content)
	if text == "" {
		return "", fmt.Errorf("empty content from %s", modelName)
	}
	return text, nil
}

func parseStreamResponse(
	ctx context.Context,
	modelName string,
	body io.Reader,
	onChunk func(accumulated string),
) (string, error) {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 64*1024), 2*1024*1024)

	var sb strings.Builder

	for scanner.Scan() {
		if ctx.Err() != nil {
			return strings.TrimSpace(sb.String()), ctx.Err()
		}

		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, ":") {
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}

		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" {
			continue
		}
		if payload == "[DONE]" {
			break
		}

		var chunk chatStreamChunk
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			continue
		}
		if chunk.Error != nil {
			return strings.TrimSpace(sb.String()), fmt.Errorf("api error [%v]: %s", chunk.Error.Code, chunk.Error.Message)
		}
		if len(chunk.Choices) > 0 && chunk.Choices[0].Delta.Content != "" {
			sb.WriteString(chunk.Choices[0].Delta.Content)
			if onChunk != nil {
				onChunk(sb.String())
			}
		}
	}

	if err := scanner.Err(); err != nil {
		if ctx.Err() != nil {
			return strings.TrimSpace(sb.String()), ctx.Err()
		}
		return strings.TrimSpace(sb.String()), fmt.Errorf("stream read: %w", err)
	}

	text := strings.TrimSpace(sb.String())
	if text == "" {
		return "", fmt.Errorf("empty content from %s", modelName)
	}
	return text, nil
}

// ─── HTTP Client ──────────────────────────────────────────────────────────────

func newHTTPClient() *http.Client {
	return &http.Client{
		// Per-request timeout is enforced via context so long SSE streams are not killed.
		Timeout: 0,
		Transport: &http.Transport{
			DialContext: (&net.Dialer{
				Timeout:   10 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 90 * time.Second,
			MaxIdleConns:          100,
			MaxIdleConnsPerHost:   20,
			IdleConnTimeout:       90 * time.Second,
			ForceAttemptHTTP2:     true,
		},
		CheckRedirect: func(r *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// ─── Router ───────────────────────────────────────────────────────────────────

type providerRouter struct {
	models []*modelEntry
	system string
}

func newProviderRouter(cfgs []providerConfig, system string) (*providerRouter, error) {
	if len(cfgs) == 0 {
		return nil, fmt.Errorf("no providers configured")
	}

	client := newHTTPClient()
	models := make([]*modelEntry, 0)

	for _, cfg := range cfgs {
		key := os.Getenv(cfg.KeyEnv)
		if key == "" {
			slog.Warn("provider key not set, skipping", "key_env", cfg.KeyEnv)
			continue
		}

		for _, m := range cfg.Models {
			if m.RPM == 0 || m.RPD == 0 {
				slog.Info("model disabled, skipping", "model", m.Name)
				continue
			}
			models = append(models, &modelEntry{
				endpoint:            cfg.Endpoint,
				key:                 key,
				name:                m.Name,
				reasoningEffort:     m.ReasoningEffort,
				deepReasoningEffort: m.DeepReasoningEffort,
				fast:                m.Fast,
				tracker:             newRateTracker(m.RPM, m.RPD),
				client:              client,
			})
			slog.Info("model loaded",
				"model", m.Name,
				"rpm", m.RPM,
				"rpd", m.RPD,
				"effort", m.ReasoningEffort,
				"fast", m.Fast,
			)
		}
	}

	if len(models) == 0 {
		return nil, fmt.Errorf("no models available")
	}

	return &providerRouter{models: models, system: system}, nil
}

func (r *providerRouter) orderedModels(mode routeMode) []*modelEntry {
	if mode != modeFast {
		return r.models
	}

	ordered := make([]*modelEntry, 0, len(r.models))
	for _, m := range r.models {
		if m.fast {
			ordered = append(ordered, m)
		}
	}
	for _, m := range r.models {
		if !m.fast {
			ordered = append(ordered, m)
		}
	}
	return ordered
}

func (r *providerRouter) generate(
	ctx context.Context,
	history []chatMessage,
	userPrompt string,
	mode routeMode,
	onChunk func(accumulated string),
) (string, string, error) {
	messages := make([]chatMessage, 0, len(history)+2)
	messages = append(messages, chatMessage{Role: "system", Content: r.system})
	messages = append(messages, history...)
	messages = append(messages, chatMessage{Role: "user", Content: userPrompt})

	candidates := r.orderedModels(mode)
	var lastErr error
	attempted := 0

	for _, m := range candidates {
		if !m.tracker.allow() {
			rpmLeft, rpdLeft, cd := m.tracker.status()
			slog.Info("model unavailable, skipping",
				"model", m.name,
				"rpm_left", rpmLeft,
				"rpd_left", rpdLeft,
				"cooldown", cd.String(),
			)
			continue
		}

		attempted++
		effort := m.effortFor(mode)
		slog.Info("trying model", "model", m.name, "attempt", attempted, "effort", effort)

		partial := ""
		var wrappedOnChunk func(string)
		if onChunk != nil {
			wrappedOnChunk = func(acc string) {
				partial = acc
				onChunk(acc)
			}
		}

		text, err := m.generate(ctx, messages, effort, wrappedOnChunk)
		if err == nil {
			m.tracker.markSuccess()
			if attempted > 1 {
				slog.Info("fallback succeeded", "model", m.name)
			}
			return text, m.name, nil
		}

		// If caller canceled (e.g. user pressed Stop), return partial output immediately.
		if ctx.Err() != nil {
			if text != "" {
				return text, m.name, ctx.Err()
			}
			return partial, m.name, ctx.Err()
		}

		// Do not retry on another model if partial tokens were already streamed to the user.
		if partial != "" {
			return partial, m.name, err
		}

		lastErr = err
		slog.Warn("model failed", "model", m.name, "err", err)

		if isQuotaError(err.Error()) {
			cd := m.tracker.markRateLimited(err.Error())
			slog.Info("quota error, cooling down model", "model", m.name, "cooldown", cd.String())
			continue
		}

		if isMalformedError(err.Error()) {
			slog.Info("malformed response, next model", "model", m.name)
			continue
		}

		if !isRetryable(err.Error()) {
			slog.Error("non-retryable error, trying next model", "model", m.name)
			continue
		}

		wait := backoff(attempted)
		slog.Info("backoff", "wait", wait)
		select {
		case <-ctx.Done():
			return "", "", ctx.Err()
		case <-time.After(wait):
		}
	}

	if attempted == 0 {
		return "", "", fmt.Errorf("all models are rate limited")
	}
	return "", "", fmt.Errorf("all models failed: %w", lastErr)
}

func (r *providerRouter) statusReport() string {
	var sb strings.Builder
	sb.WriteString("## Model Status\n\n")
	sb.WriteString("| Model | RPM Left | RPD Left | Cooldown |\n")
	sb.WriteString("|---|---|---|---|\n")
	for _, m := range r.models {
		rpmLeft, rpdLeft, cd := m.tracker.status()
		cdStr := "Ready"
		if cd > 0 {
			cdStr = cd.String()
		}
		sb.WriteString(fmt.Sprintf("| `%s` | %d | %d | %s |\n", m.name, rpmLeft, rpdLeft, cdStr))
	}
	return sb.String()
}

func isQuotaError(errStr string) bool {
	lower := strings.ToLower(errStr)
	for _, p := range []string{
		"quota", "rate", "limit",
		"exhausted", "exceeded",
		"resource", "429",
	} {
		if strings.Contains(lower, p) {
			return true
		}
	}
	return false
}

func isMalformedError(errStr string) bool {
	lower := strings.ToLower(errStr)
	for _, p := range []string{
		"unmarshal", "array", "empty response",
		"empty content",
	} {
		if strings.Contains(lower, p) {
			return true
		}
	}
	return false
}

func isRetryable(errStr string) bool {
	lower := strings.ToLower(errStr)
	for _, p := range []string{
		"timeout", "deadline", "overloaded",
		"503", "502", "500", "eof", "reset",
	} {
		if strings.Contains(lower, p) {
			return true
		}
	}
	return false
}

func backoff(attempt int) time.Duration {
	base := time.Second
	maxWait := 12 * time.Second
	d := base * (1 << min(attempt, 4))
	if d > maxWait {
		d = maxWait
	}
	jitter := time.Duration(rand.Int64N(int64(d / 2)))
	return d + jitter
}
