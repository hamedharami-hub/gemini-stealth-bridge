package server

import (
	"context"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/azrinaldi/gemini-stealth-bridge/internal/config"
	"github.com/azrinaldi/gemini-stealth-bridge/internal/gemini"
)

func smartAutoModels() []gemini.ModelInfo {
	return []gemini.ModelInfo{
		{
			ModelName:      "gemini-adapts-to-your-needs",
			DisplayName:    "Auto",
			ModelID:        "8c46e95b1a07cecc",
			ThinkingLevels: nil,
		},
		{
			ModelName:      "gemini-4-hydrogen",
			DisplayName:    "Everyday help",
			Description:    "4 Hydrogen",
			ModelID:        "1111111111111111",
			ThinkingLevels: []string{"low", "medium", "high"},
		},
		{
			ModelName:      "gemini-4-neon",
			DisplayName:    "Deeper analysis",
			Description:    "4 Neon",
			ModelID:        "2222222222222222",
			ThinkingLevels: []string{"low", "medium", "high"},
		},
	}
}

func smartAutoSampleTools() []any {
	return []any{
		map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        "web_search",
				"description": "Search the web",
				"parameters": map[string]any{
					"type":       "object",
					"properties": map[string]any{"query": map[string]any{"type": "string"}},
					"required":   []any{"query"},
				},
			},
		},
	}
}

func newSmartAutoServer(t *testing.T, accounts []*AccountState, mutate func(*config.Config)) *Server {
	t.Helper()
	cfg := config.Load()
	cfg.HomeDir = t.TempDir()
	cfg.RejectDowngrade = true
	cfg.DefaultThinking = 4 // medium, to verify SmartAutoEffort=low overrides default on promoted Auto
	cfg.SmartAutoToolsModel = "gemini-4-hydrogen"
	cfg.SmartAutoEffort = "low"
	cfg.SmartAutoLongBytes = 20000
	cfg.DispatchPaceInterval = 0
	cfg.SubstitutionRetryDelay = 0
	if mutate != nil {
		mutate(&cfg)
	}
	srv := New(cfg)
	t.Cleanup(srv.FlushSessionCacheNow)
	srv.mu.Lock()
	srv.accounts = accounts
	srv.mu.Unlock()
	return srv
}

func TestSmartAutoPromotesToolsAndLongPromptsNotTitlesOrShortPlain(t *testing.T) {
	var seenMu sync.Mutex
	var seenModels []string
	var seenThink []int

	client := &mockUpstream{
		streamFn: func(ctx context.Context, p string, opts gemini.StreamOptions, onFrame func(update *gemini.LineParseResult) error) (*gemini.StreamResponse, error) {
			seenMu.Lock()
			seenModels = append(seenModels, opts.Model.ModelName)
			seenThink = append(seenThink, opts.ThinkingLevel)
			seenMu.Unlock()
			_ = onFrame(&gemini.LineParseResult{
				CID:             "c1",
				RID:             "r1",
				AnsweredModelID: opts.Model.ModelID,
				Frames:          []gemini.Frame{makeFrame("ok", "", true, opts.Model.ModelID)},
			})
			return &gemini.StreamResponse{Status: 200, CID: "c1", RID: "r1"}, nil
		},
	}

	acct := &AccountState{ID: "pro1", Models: smartAutoModels(), Client: client}
	srv := newSmartAutoServer(t, []*AccountState{acct}, nil)

	// 1. Auto + tools -> promoted to gemini-4-hydrogen at effort=low (level 1).
	rec1 := httptest.NewRecorder()
	srv.HandleChat(context.Background(), rec1, map[string]any{
		"model":    "gemini-adapts-to-your-needs",
		"messages": []any{map[string]any{"role": "user", "content": "بررسی کن"}},
		"tools":    smartAutoSampleTools(),
	}, AuthScope{OK: true})
	if rec1.Code != 200 {
		t.Fatalf("case 1: expected 200, got %d: %s", rec1.Code, rec1.Body.String())
	}

	// 2. Auto + tools + explicit reasoning_effort=high -> promoted, honors caller effort=high (level 2).
	rec2 := httptest.NewRecorder()
	srv.HandleChat(context.Background(), rec2, map[string]any{
		"model":            "gemini-adapts-to-your-needs",
		"reasoning_effort": "high",
		"messages":         []any{map[string]any{"role": "user", "content": "تحلیل عمیق کن"}},
		"tools":            smartAutoSampleTools(),
	}, AuthScope{OK: true})
	if rec2.Code != 200 {
		t.Fatalf("case 2: expected 200, got %d: %s", rec2.Code, rec2.Body.String())
	}

	// 3. Auto + short plain message (no tools, < 20KB) -> stays on gemini-adapts-to-your-needs.
	rec3 := httptest.NewRecorder()
	srv.HandleChat(context.Background(), rec3, map[string]any{
		"model":    "gemini-adapts-to-your-needs",
		"messages": []any{map[string]any{"role": "user", "content": "سلام، خلاصه کن"}},
	}, AuthScope{OK: true})
	if rec3.Code != 200 {
		t.Fatalf("case 3: expected 200, got %d: %s", rec3.Code, rec3.Body.String())
	}

	// 4. Auto + lightweight title request -> stays on Auto even if tools were accidentally attached.
	rec4 := httptest.NewRecorder()
	srv.HandleChat(context.Background(), rec4, map[string]any{
		"model":    "gemini-adapts-to-your-needs",
		"messages": []any{map[string]any{"role": "user", "content": "Generate a concise 3-6 word title for this conversation: hello"}},
		"tools":    smartAutoSampleTools(),
	}, AuthScope{OK: true})
	if rec4.Code != 200 {
		t.Fatalf("case 4: expected 200, got %d: %s", rec4.Code, rec4.Body.String())
	}

	// 5. Auto + long tool-less analytical prompt (>= 20KB) -> promoted to gemini-4-hydrogen.
	rec5 := httptest.NewRecorder()
	srv.HandleChat(context.Background(), rec5, map[string]any{
		"model":    "gemini-adapts-to-your-needs",
		"messages": []any{map[string]any{"role": "user", "content": strings.Repeat("document analysis content ", 900)}},
	}, AuthScope{OK: true})
	if rec5.Code != 200 {
		t.Fatalf("case 5: expected 200, got %d: %s", rec5.Code, rec5.Body.String())
	}

	// 6. Explicit gemini-4-neon -> never touched by smart-auto.
	rec6 := httptest.NewRecorder()
	srv.HandleChat(context.Background(), rec6, map[string]any{
		"model":    "gemini-4-neon",
		"messages": []any{map[string]any{"role": "user", "content": "hello"}},
		"tools":    smartAutoSampleTools(),
	}, AuthScope{OK: true})
	if rec6.Code != 200 {
		t.Fatalf("case 6: expected 200, got %d: %s", rec6.Code, rec6.Body.String())
	}

	wantModels := []string{
		"gemini-4-hydrogen",
		"gemini-4-hydrogen",
		"gemini-adapts-to-your-needs",
		"gemini-adapts-to-your-needs",
		"gemini-4-hydrogen",
		"gemini-4-neon",
	}
	wantThink := []int{1, 2, 1, 1, 1, 4}
	for i := range wantModels {
		if seenModels[i] != wantModels[i] {
			t.Errorf("case %d: model = %q, want %q", i+1, seenModels[i], wantModels[i])
		}
		if seenThink[i] != wantThink[i] {
			t.Errorf("case %d: thinkingLevel = %d, want %d", i+1, seenThink[i], wantThink[i])
		}
	}
}

func TestSmartAutoPreflightFallbackWhenPromotedModelExhaustedOrAbsent(t *testing.T) {
	var calledModel string
	client := &mockUpstream{
		streamFn: func(ctx context.Context, p string, opts gemini.StreamOptions, onFrame func(update *gemini.LineParseResult) error) (*gemini.StreamResponse, error) {
			calledModel = opts.Model.ModelName
			_ = onFrame(&gemini.LineParseResult{
				CID:             "c1",
				RID:             "r1",
				AnsweredModelID: opts.Model.ModelID,
				Frames:          []gemini.Frame{makeFrame("fallback ok", "", true, opts.Model.ModelID)},
			})
			return &gemini.StreamResponse{Status: 200, CID: "c1", RID: "r1"}, nil
		},
	}

	// Account has Auto + 4 Hydrogen, and 4 Hydrogen is already preflight-exhausted.
	acct := &AccountState{
		ID:     "pro1",
		Models: smartAutoModels(),
		Client: client,
	}
	srv := newSmartAutoServer(t, []*AccountState{acct}, nil)
	srv.recordModelExhausted(acct, "gemini-4-hydrogen")

	rec := httptest.NewRecorder()
	srv.HandleChat(context.Background(), rec, map[string]any{
		"model":    "gemini-adapts-to-your-needs",
		"messages": []any{map[string]any{"role": "user", "content": "search docs"}},
		"tools":    smartAutoSampleTools(),
	}, AuthScope{OK: true})
	if rec.Code != 200 {
		t.Fatalf("expected seamless preflight fallback 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if calledModel != "gemini-adapts-to-your-needs" {
		t.Fatalf("expected preflight fallback to gemini-adapts-to-your-needs, got %q", calledModel)
	}
}

func TestSmartAutoRuntimeFallbackAcrossPoolAndResponsesParity(t *testing.T) {
	// Two Pro accounts: both substitute gemini-4-hydrogen on runtime -> must try
	// both on 4 Hydrogen, mark exhaustion, then seamlessly fall back to Auto and
	// succeed with HTTP 200 even when MaxAttempts == 2.
	makeSubClient := func(acctID string, log *[]string, mu *sync.Mutex) *mockUpstream {
		return &mockUpstream{
			streamFn: func(ctx context.Context, p string, opts gemini.StreamOptions, onFrame func(update *gemini.LineParseResult) error) (*gemini.StreamResponse, error) {
				mu.Lock()
				*log = append(*log, acctID+":"+opts.Model.ModelName)
				mu.Unlock()
				if opts.Model.ModelName == "gemini-4-hydrogen" {
					// Upstream silently substituted a different model ID.
					_ = onFrame(&gemini.LineParseResult{
						CID:             "c-sub",
						RID:             "r-sub",
						AnsweredModelID: "9999999999999999",
						Frames:          []gemini.Frame{makeFrame("sub", "", true, "9999999999999999")},
					})
					return &gemini.StreamResponse{Status: 200, CID: "c-sub", RID: "r-sub"}, nil
				}
				_ = onFrame(&gemini.LineParseResult{
					CID:             "c-auto",
					RID:             "r-auto",
					AnsweredModelID: opts.Model.ModelID,
					Frames:          []gemini.Frame{makeFrame("recovered via auto", "", true, opts.Model.ModelID)},
				})
				return &gemini.StreamResponse{Status: 200, CID: "c-auto", RID: "r-auto"}, nil
			},
		}
	}

	var mu sync.Mutex
	var chatCalls []string
	a1 := &AccountState{ID: "pro1", Models: smartAutoModels(), Client: makeSubClient("pro1", &chatCalls, &mu)}
	a2 := &AccountState{ID: "pro2", Models: smartAutoModels(), Client: makeSubClient("pro2", &chatCalls, &mu)}
	srv := newSmartAutoServer(t, []*AccountState{a1, a2}, func(c *config.Config) {
		c.MaxAttempts = 2
		c.MaxUpstreamAttempts = 2
	})

	recChat := httptest.NewRecorder()
	srv.HandleChat(context.Background(), recChat, map[string]any{
		"model":    "gemini-adapts-to-your-needs",
		"stream":   true,
		"messages": []any{map[string]any{"role": "user", "content": "run search"}},
		"tools":    smartAutoSampleTools(),
	}, AuthScope{OK: true})
	if recChat.Code != 200 || !strings.Contains(recChat.Body.String(), "recovered via auto") {
		t.Fatalf("expected chat runtime fallback 200, got %d: %s", recChat.Code, recChat.Body.String())
	}
	if len(chatCalls) != 3 || !strings.HasSuffix(chatCalls[0], ":gemini-4-hydrogen") ||
		!strings.HasSuffix(chatCalls[1], ":gemini-4-hydrogen") || !strings.HasSuffix(chatCalls[2], ":gemini-adapts-to-your-needs") {
		t.Fatalf("unexpected chat failover sequence: %v", chatCalls)
	}

	// Now verify /v1/responses parity on a pinned account.
	var respAttempts atomic.Int32
	var respModels []string
	p1 := &AccountState{
		ID:     "pinned",
		Models: smartAutoModels(),
		Client: &mockUpstream{
			streamFn: func(ctx context.Context, p string, opts gemini.StreamOptions, onFrame func(update *gemini.LineParseResult) error) (*gemini.StreamResponse, error) {
				respAttempts.Add(1)
				respModels = append(respModels, opts.Model.ModelName)
				if opts.Model.ModelName == "gemini-4-hydrogen" {
					_ = onFrame(&gemini.LineParseResult{
						CID:             "rc-sub",
						RID:             "rr-sub",
						AnsweredModelID: "9999999999999999",
						Frames:          []gemini.Frame{makeFrame("sub", "", true, "9999999999999999")},
					})
					return &gemini.StreamResponse{Status: 200, CID: "rc-sub", RID: "rr-sub"}, nil
				}
				_ = onFrame(&gemini.LineParseResult{
					CID:             "rc-auto",
					RID:             "rr-auto",
					AnsweredModelID: opts.Model.ModelID,
					Frames:          []gemini.Frame{makeFrame("responses auto ok", "", true, opts.Model.ModelID)},
				})
				return &gemini.StreamResponse{Status: 200, CID: "rc-auto", RID: "rr-auto"}, nil
			},
		},
	}
	srvResp := newSmartAutoServer(t, []*AccountState{p1}, func(c *config.Config) {
		c.MaxAttempts = 1
		c.MaxUpstreamAttempts = 1
	})
	recResp := httptest.NewRecorder()
	srvResp.HandleResponses(context.Background(), recResp, map[string]any{
		"model":  "gemini-adapts-to-your-needs",
		"stream": true,
		"input":  "search web",
		"tools": []any{
			map[string]any{
				"type":        "function",
				"name":        "web_search",
				"description": "Search the web",
				"parameters": map[string]any{
					"type":       "object",
					"properties": map[string]any{"query": map[string]any{"type": "string"}},
					"required":   []any{"query"},
				},
			},
		},
	}, AuthScope{OK: true, AccountID: "pinned"})
	if recResp.Code != 200 || !strings.Contains(recResp.Body.String(), "responses auto ok") {
		t.Fatalf("expected /v1/responses pinned fallback 200, got %d: %s", recResp.Code, recResp.Body.String())
	}
	if respAttempts.Load() != 2 || len(respModels) != 2 ||
		respModels[0] != "gemini-4-hydrogen" || respModels[1] != "gemini-adapts-to-your-needs" {
		t.Fatalf("unexpected /v1/responses fallback sequence: %v", respModels)
	}
}
