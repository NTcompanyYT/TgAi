package main

import (
	"sync"
	"time"
)

const (
	cleanupEvery = 30 * time.Minute
	contextTTL   = 2 * time.Hour
	rpmWindow    = 1 * time.Minute
)

type chatKey struct {
	chatID   int64
	threadID int
}

type memEntry struct {
	userLine string
	botResp  string
}

type chatMemory struct {
	entries  []memEntry
	lastUsed time.Time
}

type store struct {
	memMu    sync.Mutex
	contexts map[chatKey]*chatMemory

	rpmMu   sync.Mutex
	userRPM map[int64][]time.Time

	maxMessages int
	maxRunes    int
	rpmLimit    int
}

func newStore(rpmLimit, maxMessages, maxRunes int) *store {
	s := &store{
		contexts:    make(map[chatKey]*chatMemory),
		userRPM:     make(map[int64][]time.Time),
		rpmLimit:    rpmLimit,
		maxMessages: maxMessages,
		maxRunes:    maxRunes,
	}
	go s.cleanupLoop()
	return s
}

func (s *store) checkRPM(userID int64) bool {
	now := time.Now()

	s.rpmMu.Lock()
	defer s.rpmMu.Unlock()

	times := s.userRPM[userID]

	valid := times[:0]
	for _, t := range times {
		if now.Sub(t) < rpmWindow {
			valid = append(valid, t)
		}
	}

	if len(valid) >= s.rpmLimit {
		s.userRPM[userID] = valid
		return false
	}

	s.userRPM[userID] = append(valid, now)
	return true
}

// getMessages returns structured multi-turn user/assistant messages for a chat or forum topic.
func (s *store) getMessages(chatID int64, threadID int) []chatMessage {
	s.memMu.Lock()
	defer s.memMu.Unlock()

	mem, ok := s.contexts[chatKey{chatID: chatID, threadID: threadID}]
	if !ok || len(mem.entries) == 0 {
		return nil
	}

	msgs := make([]chatMessage, 0, len(mem.entries)*2)
	for _, e := range mem.entries {
		msgs = append(msgs,
			chatMessage{Role: "user", Content: e.userLine},
			chatMessage{Role: "assistant", Content: e.botResp},
		)
	}
	return msgs
}

func (s *store) saveMessage(chatID int64, threadID int, userLine, botResp string) {
	s.memMu.Lock()
	defer s.memMu.Unlock()

	key := chatKey{chatID: chatID, threadID: threadID}
	mem := s.contexts[key]
	if mem == nil {
		mem = &chatMemory{
			entries: make([]memEntry, 0, s.maxMessages),
		}
		s.contexts[key] = mem
	}
	mem.lastUsed = time.Now()

	mem.entries = append(mem.entries, memEntry{
		userLine: truncate(userLine, s.maxRunes),
		botResp:  truncate(botResp, s.maxRunes),
	})

	if len(mem.entries) > s.maxMessages {
		copy(mem.entries, mem.entries[len(mem.entries)-s.maxMessages:])
		mem.entries = mem.entries[:s.maxMessages]
	}
}

func (s *store) clearChat(chatID int64, threadID int) {
	s.memMu.Lock()
	defer s.memMu.Unlock()
	delete(s.contexts, chatKey{chatID: chatID, threadID: threadID})
}

func (s *store) cleanupLoop() {
	ticker := time.NewTicker(cleanupEvery)
	defer ticker.Stop()
	for range ticker.C {
		s.cleanup()
	}
}

func (s *store) cleanup() {
	now := time.Now()

	s.memMu.Lock()
	for key, mem := range s.contexts {
		if now.Sub(mem.lastUsed) > contextTTL {
			delete(s.contexts, key)
		}
	}
	s.memMu.Unlock()

	s.rpmMu.Lock()
	for id, times := range s.userRPM {
		valid := times[:0]
		for _, t := range times {
			if now.Sub(t) < rpmWindow {
				valid = append(valid, t)
			}
		}
		if len(valid) == 0 {
			delete(s.userRPM, id)
		} else {
			s.userRPM[id] = valid
		}
	}
	s.rpmMu.Unlock()
}

func truncate(s string, n int) string {
	if n <= 0 {
		return s
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "..."
}
