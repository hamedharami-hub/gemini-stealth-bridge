package server

import (
	"strings"
	"time"

	"github.com/azrinaldi/gemini-stealth-bridge/internal/gemini"
)

func firstUserText(messages []map[string]any) string {
	for _, m := range messages {
		if m == nil {
			continue
		}
		role, _ := m["role"].(string)
		if role != "user" {
			continue
		}
		if s, ok := m["content"].(string); ok && strings.TrimSpace(s) != "" {
			return s
		}
		if arr, ok := m["content"].([]any); ok {
			var parts []string
			for _, pAny := range arr {
				p, _ := pAny.(map[string]any)
				if p == nil {
					continue
				}
				if t, ok := p["text"].(string); ok && strings.TrimSpace(t) != "" {
					parts = append(parts, t)
				}
			}
			if len(parts) > 0 {
				return strings.Join(parts, " ")
			}
		}
	}
	return ""
}

func (s *Server) shouldRenameNow(cid string) bool {
	if cid == "" {
		return false
	}
	s.titledMu.Lock()
	defer s.titledMu.Unlock()
	now := time.Now()
	if at, ok := s.titledAt[cid]; ok && now.Sub(at) < 5*time.Second {
		return false
	}
	if s.titledAt == nil {
		s.titledAt = make(map[string]time.Time)
	}
	s.titledAt[cid] = now
	if len(s.titledAt) > 2048 {
		for k := range s.titledAt {
			delete(s.titledAt, k)
			if len(s.titledAt) <= 1024 {
				break
			}
		}
	}
	return true
}

func (s *Server) maybeAutoTitle(account *AccountState, cid string, messages []map[string]any) {
	if account == nil || cid == "" {
		return
	}
	title := gemini.DeriveConversationTitle(firstUserText(messages))
	if title == "" {
		return
	}
	if !s.shouldRenameNow(cid) {
		return
	}
	if c, ok := s.clientFor(account).(*gemini.AccountClient); ok && c != nil {
		c.RenameConversationAsync(cid, title)
	}
}
