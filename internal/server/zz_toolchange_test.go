package server

import (
	"testing"

	"github.com/azrinaldi/gemini-stealth-bridge/internal/prompt"
)

func TestContinuationSurvivesToolSetChange(t *testing.T) {
	const acct, model = "acct", "gemini-4-neon"

	toolsA := []map[string]any{{
		"type":     "function",
		"function": map[string]any{"name": "read_file", "parameters": map[string]any{"type": "object"}},
	}}
	toolsB := []map[string]any{
		{"type": "function", "function": map[string]any{"name": "read_file", "parameters": map[string]any{"type": "object"}}},
		{"type": "function", "function": map[string]any{"name": "web_search", "parameters": map[string]any{"type": "object"}}},
	}

	sys := map[string]any{"role": "system", "content": "You are an AI agent."}
	user1 := map[string]any{"role": "user", "content": "Review the proxy architecture"}
	reply := map[string]any{"role": "assistant", "content": "It pools HTTP/2 sessions."}

	history1 := []map[string]any{sys, user1, reply}
	keyA := prompt.HashHistoryWithTools(acct, model, history1, toolsA, nil)
	keyNoTools := prompt.HashHistoryIgnoringTools(acct, model, history1)
	if keyA == keyNoTools {
		t.Fatal("exact and tool-independent keys must differ when tools are present")
	}

	user2 := map[string]any{"role": "user", "content": "What is the failure mode?"}
	history2 := []map[string]any{sys, user1, reply, user2}

	hB := prompt.NewHistoryHasher(history2, toolsB, nil)
	exactHit := false
	for split := hB.Len() - 1; split >= 2; split-- {
		if hB.HashPrefix(acct, model, split) == keyA {
			exactHit = true
		}
	}
	if exactHit {
		t.Fatal("precondition failed: exact key should not match after a tool change")
	}

	srv, _ := newTestHarness(false, true)
	srv.saveSessionContinuation(acct, model, []map[string]any{sys, user1}, toolsA, nil, reply["content"], nil, "cid_1", "rid_1", "rcid_1", "ctx_1")
	key, meta, split := srv.consumeSessionCacheForGeneration(acct, model, hB)
	if key == "" || len(meta) == 0 || split != 3 {
		t.Fatalf("expected tool-independent SessionCache hit at split=3, got key=%q len(meta)=%d split=%d", key, len(meta), split)
	}
}

func TestContinuationSurvivesToolsRemoved(t *testing.T) {
	const acct, model = "acct", "gemini-4-neon"
	sys := map[string]any{"role": "system", "content": "sys"}
	user1 := map[string]any{"role": "user", "content": "hello"}
	reply := map[string]any{"role": "assistant", "content": "hi"}

	keyNoTools := prompt.HashHistoryIgnoringTools(acct, model, []map[string]any{sys, user1, reply})

	user2 := map[string]any{"role": "user", "content": "next"}
	h := prompt.NewHistoryHasher([]map[string]any{sys, user1, reply, user2}, nil, nil)
	found := false
	for split := h.Len() - 1; split >= 2; split-- {
		if h.HashPrefixNoTools(acct, model, split) == keyNoTools {
			found = true
		}
	}
	if !found {
		t.Fatal("conversation lost when tools disappeared")
	}
}
