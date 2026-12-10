package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type conversation struct {
	mu           sync.Mutex
	gate         chan struct{}
	inUse        int
	threadID     string
	authID       string
	messages     []chatMessage
	systemPrompt string
	lastUsed     atomic.Int64
}

func (c *conversation) touch() {
	c.lastUsed.Store(time.Now().UnixNano())
}

func (c *conversation) idle() time.Duration {
	n := c.lastUsed.Load()
	if n == 0 {
		return 0
	}
	return time.Since(time.Unix(0, n))
}

func (c *conversation) reset() {
	c.threadID = ""
	c.authID = ""
	c.messages = nil
	c.systemPrompt = ""
}

func (c *conversation) delta(msgs []chatMessage) ([]chatMessage, bool) {
	if c.threadID == "" || len(c.messages) == 0 {
		return nil, false
	}
	if len(msgs) <= len(c.messages) {
		return nil, false
	}
	for i := range c.messages {
		if !chatMessagesEqual(c.messages[i], msgs[i]) {
			return nil, false
		}
	}
	return msgs[len(c.messages):], true
}

func chatMessagesEqual(left, right chatMessage) bool {
	if !strings.EqualFold(strings.TrimSpace(left.Role), strings.TrimSpace(right.Role)) ||
		contentText(left.Content) != contentText(right.Content) ||
		strings.TrimSpace(left.ToolCallID) != strings.TrimSpace(right.ToolCallID) ||
		len(left.ToolCalls) != len(right.ToolCalls) {
		return false
	}
	for index := range left.ToolCalls {
		leftCall, rightCall := left.ToolCalls[index], right.ToolCalls[index]
		if strings.TrimSpace(leftCall.ID) != strings.TrimSpace(rightCall.ID) ||
			strings.TrimSpace(leftCall.Type) != strings.TrimSpace(rightCall.Type) ||
			strings.TrimSpace(leftCall.Function.Name) != strings.TrimSpace(rightCall.Function.Name) ||
			normalizeArgumentString(leftCall.Function.Arguments) != normalizeArgumentString(rightCall.Function.Arguments) {
			return false
		}
	}
	if (left.FunctionCall == nil) != (right.FunctionCall == nil) {
		return false
	}
	if left.FunctionCall != nil &&
		(strings.TrimSpace(left.FunctionCall.Name) != strings.TrimSpace(right.FunctionCall.Name) ||
			normalizeArgumentString(left.FunctionCall.Arguments) != normalizeArgumentString(right.FunctionCall.Arguments)) {
		return false
	}
	return true
}

func normalizeArgumentString(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return "{}"
	}
	return value
}

type conversationStore struct {
	mu      sync.Mutex
	entries map[string]*conversation
	ttl     time.Duration
	max     int
}

func newConversationStore(ttl time.Duration, maxEntries int) *conversationStore {
	if ttl <= 0 {
		ttl = 30 * time.Minute
	}
	if maxEntries < 1 {
		maxEntries = 256
	}
	return &conversationStore{
		entries: make(map[string]*conversation),
		ttl:     ttl,
		max:     maxEntries,
	}
}

// acquire locks one conversation for the duration of a request. Store lock is
// released before locking the conversation so one busy chat never blocks others.
func (s *conversationStore) acquire(key string) *conversation {
	return s.acquireContext(context.Background(), key)
}

func (s *conversationStore) acquireContext(ctx context.Context, key string) *conversation {
	s.mu.Lock()
	for k, c := range s.entries {
		if c.inUse == 0 && c.idle() > s.ttl {
			delete(s.entries, k)
		}
	}
	c := s.entries[key]
	if c == nil {
		if len(s.entries) >= s.max {
			var oldestKey string
			var oldest time.Time
			for candidateKey, candidate := range s.entries {
				if candidate.inUse != 0 {
					continue
				}
				used := time.Unix(0, candidate.lastUsed.Load())
				if oldestKey == "" || used.Before(oldest) {
					oldestKey, oldest = candidateKey, used
				}
			}
			if oldestKey != "" {
				delete(s.entries, oldestKey)
			}
		}
		c = &conversation{}
		c.gate = make(chan struct{}, 1)
		c.touch()
		s.entries[key] = c
	}
	c.inUse++
	s.mu.Unlock()

	select {
	case c.gate <- struct{}{}:
		c.touch()
		return c
	case <-ctx.Done():
		s.mu.Lock()
		c.inUse--
		s.mu.Unlock()
		return nil
	}
}

func (s *conversationStore) release(c *conversation) {
	if c == nil {
		return
	}
	<-c.gate
	s.mu.Lock()
	c.touch()
	c.inUse--
	s.mu.Unlock()
}

func conversationKey(authID string, headers http.Header, msgs []chatMessage, fullSystemPrompt, model, cacheKey string) string {
	for _, header := range []string{"session_id", "conversation_id", "X-Session-Id", "X-Conversation-Id", "X-Thread-Id"} {
		if value := headerValue(headers, header); value != "" {
			return "h:" + authID + "\x00" + model + "\x00" + value
		}
	}
	if cacheKey != "" {
		return "k:" + authID + "\x00" + model + "\x00" + cacheKey
	}
	h := sha256.New()
	h.Write([]byte(authID))
	h.Write([]byte{0})
	h.Write([]byte(model))
	h.Write([]byte{0})
	h.Write([]byte(fullSystemPrompt))
	for _, m := range msgs {
		role := strings.ToLower(strings.TrimSpace(m.Role))
		if role == "system" || role == "developer" {
			continue
		}
		h.Write([]byte{0})
		h.Write([]byte(role))
		h.Write([]byte{0})
		h.Write([]byte(contentText(m.Content)))
		return "c:" + hex.EncodeToString(h.Sum(nil))
	}
	for _, m := range msgs {
		h.Write([]byte{0})
		h.Write([]byte(m.Role))
		h.Write([]byte(contentText(m.Content)))
	}
	return "c:" + hex.EncodeToString(h.Sum(nil))
}

func hasExplicitConversationKey(headers http.Header, cacheKey string) bool {
	if strings.TrimSpace(cacheKey) != "" {
		return true
	}
	for _, header := range []string{"session_id", "conversation_id", "X-Session-Id", "X-Conversation-Id", "X-Thread-Id"} {
		if headerValue(headers, header) != "" {
			return true
		}
	}
	return false
}

func headerValue(headers http.Header, name string) string {
	for key, values := range headers {
		if strings.EqualFold(key, name) && len(values) > 0 {
			return strings.TrimSpace(values[0])
		}
	}
	return ""
}
