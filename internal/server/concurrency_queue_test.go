package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/azrinaldi/gemini-stealth-bridge/internal/config"
	"github.com/azrinaldi/gemini-stealth-bridge/internal/gemini"
	"github.com/azrinaldi/gemini-stealth-bridge/internal/prompt"
	"github.com/azrinaldi/gemini-stealth-bridge/internal/transport"
)

func TestConcurrencyBurstQueuesInsteadOf429(t *testing.T) {
	cfg := config.Load()
	cfg.HomeDir = t.TempDir()
	cfg.DispatchPaceInterval = 0
	cfg.AccountTokens = nil
	cfg.AccountStrategy = "lru"
	cfg.MaxConcurrentPerAccount = 2
	cfg.MaxRPMPerAccount = 100
	cfg.MaxQueueDepth = 12
	cfg.ConcurrencyWaitTimeout = 5 * time.Second
	srv := New(cfg)
	t.Cleanup(srv.FlushSessionCacheNow)

	var maxInFlightA1, curA1, servedA1 atomic.Int32
	var maxInFlightA2, curA2, servedA2 atomic.Int32

	makeUpstream := func(cur, maxSeen, served *atomic.Int32) *mockUpstream {
		return &mockUpstream{
			streamFn: func(ctx context.Context, _ string, _ gemini.StreamOptions, onFrame func(*gemini.LineParseResult) error) (*gemini.StreamResponse, error) {
				n := cur.Add(1)
				for {
					prev := maxSeen.Load()
					if n <= prev || maxSeen.CompareAndSwap(prev, n) {
						break
					}
				}
				defer cur.Add(-1)
				time.Sleep(45 * time.Millisecond)
				served.Add(1)
				_ = onFrame(&gemini.LineParseResult{
					CID: "c1", RID: "r1", AnsweredModelID: testModel.ModelID,
					Frames: []gemini.Frame{makeFrame("ok", "", true, testModel.ModelID)},
				})
				return &gemini.StreamResponse{Status: 200, CID: "c1", RID: "r1"}, nil
			},
		}
	}

	a1 := &AccountState{ID: "acct1", Email: "a1@example.com", Models: []gemini.ModelInfo{testModel}, Capacity: 2, ModelsAt: time.Now(), Client: makeUpstream(&curA1, &maxInFlightA1, &servedA1)}
	a2 := &AccountState{ID: "acct2", Email: "a2@example.com", Models: []gemini.ModelInfo{testModel}, Capacity: 2, ModelsAt: time.Now(), Client: makeUpstream(&curA2, &maxInFlightA2, &servedA2)}
	srv.SetAccounts([]*AccountState{a1, a2})

	const totalRequests = 12
	var wg sync.WaitGroup
	codes := make([]int, totalRequests)
	for i := range totalRequests {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			bodyBytes, _ := json.Marshal(map[string]any{
				"model":    testModel.ModelName,
				"messages": []any{map[string]any{"role": "user", "content": "hello"}},
			})
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(bodyBytes))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			codes[idx] = rec.Code
		}(i)
	}
	wg.Wait()

	for i, code := range codes {
		if code != http.StatusOK {
			t.Fatalf("request %d returned HTTP %d, expected 200 with concurrency queue", i, code)
		}
	}
	if maxInFlightA1.Load() > 2 || maxInFlightA2.Load() > 2 {
		t.Fatalf("exceeded MaxConcurrentPerAccount=2: maxA1=%d maxA2=%d", maxInFlightA1.Load(), maxInFlightA2.Load())
	}
	if servedA1.Load() == 0 || servedA2.Load() == 0 {
		t.Fatalf("expected both accounts to share burst load, got servedA1=%d servedA2=%d", servedA1.Load(), servedA2.Load())
	}
}

func TestLeastLoadedRoutingSpreadsMultiStreamLoad(t *testing.T) {
	for _, strategy := range []string{"lru", "rotate"} {
		t.Run(strategy, func(t *testing.T) {
			cfg := config.Load()
			cfg.HomeDir = t.TempDir()
			cfg.DispatchPaceInterval = 0
			cfg.AccountTokens = nil
			cfg.AccountStrategy = strategy
			cfg.MaxConcurrentPerAccount = 3
			cfg.MaxRPMPerAccount = 60
			srv := New(cfg)
	t.Cleanup(srv.FlushSessionCacheNow)

			a1 := &AccountState{ID: "heavy", Models: []gemini.ModelInfo{testModel}, Capacity: 2, ModelsAt: time.Now(), activeStreams: 2}
			a2 := &AccountState{ID: "light", Models: []gemini.ModelInfo{testModel}, Capacity: 2, ModelsAt: time.Now(), activeStreams: 1}
			srv.SetAccounts([]*AccountState{a1, a2})
			srv.setRotateCursor("heavy")

			got := srv.resolveChatAccount(srv.Accounts(), AuthScope{OK: true, Admin: true}, testModel.ModelName, nil)
			if got != a2 {
				t.Fatalf("strategy %s picked %v, want least-loaded account light", strategy, got)
			}
		})
	}
}

type uploadCountingMock struct {
	*mockUpstream
	uploads atomic.Int32
}

func (u *uploadCountingMock) UploadFile(ctx context.Context, data []byte, filename, contentType string) (gemini.UploadedFile, error) {
	u.uploads.Add(1)
	time.Sleep(40 * time.Millisecond)
	return gemini.UploadedFile{Path: "/upload/deduped", Filename: filename}, nil
}

func TestSingleFlightUploadDeduplicatesConcurrentAttachments(t *testing.T) {
	cfg := config.Load()
	cfg.HomeDir = t.TempDir()
	cfg.DispatchPaceInterval = 0
	cfg.AccountTokens = nil
	cfg.MaxConcurrentPerAccount = 6
	cfg.MaxRPMPerAccount = 60
	srv := New(cfg)
	t.Cleanup(srv.FlushSessionCacheNow)

	up := &uploadCountingMock{
		mockUpstream: clientFromFrames([]gemini.Frame{
			makeFrame("seen", "", true, testModel.ModelID),
		}),
	}
	a1 := &AccountState{ID: "acct1", Email: "a1@example.com", Models: []gemini.ModelInfo{testModel}, Capacity: 2, ModelsAt: time.Now(), Client: up}
	srv.SetAccounts([]*AccountState{a1})

	pngBytes := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 1, 2, 3, 4}
	dataURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(pngBytes)

	var wg sync.WaitGroup
	for range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := httptest.NewRecorder()
			srv.HandleChat(context.Background(), rec, map[string]any{
				"model": testModel.ModelName,
				"messages": []any{
					map[string]any{
						"role": "user",
						"content": []any{
							map[string]any{"type": "text", "text": "describe"},
							map[string]any{"type": "image_url", "image_url": map[string]any{"url": dataURL}},
						},
					},
				},
			}, AuthScope{OK: true, Admin: true})
			if rec.Code != http.StatusOK {
				t.Errorf("unexpected status %d: %s", rec.Code, rec.Body.String())
			}
		}()
	}
	wg.Wait()

	if got := up.uploads.Load(); got != 1 {
		t.Fatalf("expected single-flight upload deduplication to upload once, got %d uploads", got)
	}
}

func TestHistoryHasherHashWithAppendedMatchesFullHash(t *testing.T) {
	msgs := []map[string]any{
		{"role": "system", "content": "You are helpful."},
		{"role": "user", "content": "سلام"},
		{"role": "assistant", "content": "درود بر شما"},
		{"role": "user", "content": "ادامه بده"},
	}
	tools := []any{
		map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        "web_search",
				"description": "search",
				"parameters":  map[string]any{"type": "object"},
			},
		},
	}
	reply := map[string]any{"role": "assistant", "content": "پاسخ نهایی"}

	h := prompt.NewHistoryHasher(msgs, tools, "auto")
	incremental := h.HashWithAppended("hamed", "gemini-4-hydrogen", reply)
	full := prompt.HashHistoryWithTools("hamed", "gemini-4-hydrogen", append(append([]map[string]any{}, msgs...), reply), tools, "auto")
	if incremental != full {
		t.Fatalf("HashWithAppended mismatch:\n got: %s\nwant: %s", incremental, full)
	}

	if gemini.GeminiErrorReply("متأسفم، مشکلی پیش آمد. لطفاً دوباره امتحان کنید.") == "" {
		t.Fatal("expected Persian canned apology to be recognized by GeminiErrorReply")
	}
	if gemini.GeminiErrorReply("در این\u200cباره نمی\u200cتوانم کمکی کنم زیرا من فقط مدل زبان هستم.") == "" {
		t.Fatal("expected live Persian ZWNJ canned language-model refusal to be recognized by GeminiErrorReply")
	}
	if gemini.GeminiErrorReply("سلام! در ادامه تحلیل کامل گزارش مالی و نقاط قوت سیستم را به تفصیل بررسی می‌کنیم.") != "" {
		t.Fatal("unexpected false positive on genuine Persian reply")
	}
}

func TestWorkStealingPoolQueueNeverStallsBehindSlowAccount(t *testing.T) {
	cfg := config.Load()
	cfg.HomeDir = t.TempDir()
	cfg.DispatchPaceInterval = 0
	cfg.AccountTokens = nil
	cfg.AccountStrategy = "lru"
	cfg.MaxConcurrentPerAccount = 1
	cfg.MaxRPMPerAccount = 100
	cfg.MaxQueueDepth = 16
	cfg.ConcurrencyWaitTimeout = 5 * time.Second
	srv := New(cfg)
	t.Cleanup(srv.FlushSessionCacheNow)

	var slowActive, slowMax, slowServed atomic.Int32
	var fastActive, fastMax, fastServed atomic.Int32

	makeTimedUpstream := func(dur time.Duration, cur, maxSeen, served *atomic.Int32) *mockUpstream {
		return &mockUpstream{
			streamFn: func(ctx context.Context, _ string, _ gemini.StreamOptions, onFrame func(*gemini.LineParseResult) error) (*gemini.StreamResponse, error) {
				n := cur.Add(1)
				for {
					prev := maxSeen.Load()
					if n <= prev || maxSeen.CompareAndSwap(prev, n) {
						break
					}
				}
				defer cur.Add(-1)
				time.Sleep(dur)
				served.Add(1)
				_ = onFrame(&gemini.LineParseResult{
					CID: "c1", RID: "r1", AnsweredModelID: testModel.ModelID,
					Frames: []gemini.Frame{makeFrame("ok", "", true, testModel.ModelID)},
				})
				return &gemini.StreamResponse{Status: 200, CID: "c1", RID: "r1"}, nil
			},
		}
	}

	slow := &AccountState{ID: "slow", Email: "s@example.com", Models: []gemini.ModelInfo{testModel}, Capacity: 2, ModelsAt: time.Now(), Client: makeTimedUpstream(350*time.Millisecond, &slowActive, &slowMax, &slowServed)}
	fast := &AccountState{ID: "fast", Email: "f@example.com", Models: []gemini.ModelInfo{testModel}, Capacity: 2, ModelsAt: time.Now(), Client: makeTimedUpstream(20*time.Millisecond, &fastActive, &fastMax, &fastServed)}
	srv.SetAccounts([]*AccountState{slow, fast})

	start := time.Now()
	const nReq = 6
	var wg sync.WaitGroup
	for range nReq {
		wg.Add(1)
		go func() {
			defer wg.Done()
			bodyBytes, _ := json.Marshal(map[string]any{
				"model":    testModel.ModelName,
				"messages": []any{map[string]any{"role": "user", "content": "hi"}},
			})
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(bodyBytes))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Errorf("unexpected status %d", rec.Code)
			}
		}()
	}
	wg.Wait()
	elapsed := time.Since(start)

	if slowMax.Load() > 1 || fastMax.Load() > 1 {
		t.Fatalf("exceeded MaxConcurrentPerAccount=1: slowMax=%d fastMax=%d", slowMax.Load(), fastMax.Load())
	}
	// fast account (20ms) should steal all 5 remaining requests (~100ms) while slow runs 1 (350ms),
	// so total wall time is ~350-450ms instead of 5*350ms = 1750ms!
	if fastServed.Load() < 4 || elapsed > 800*time.Millisecond {
		t.Fatalf("work stealing failed: fastServed=%d slowServed=%d elapsed=%v", fastServed.Load(), slowServed.Load(), elapsed)
	}
}

func TestFallbackQueuesOntoBusyHealthyAccountInsteadOfDropping504(t *testing.T) {
	cfg := config.Load()
	cfg.HomeDir = t.TempDir()
	cfg.DispatchPaceInterval = 0
	cfg.APIKey = "public"
	cfg.AccountTokens = nil
	cfg.AccountStrategy = "lru"
	cfg.MaxConcurrentPerAccount = 1
	cfg.MaxRPMPerAccount = 20
	cfg.ConcurrencyWaitTimeout = 3 * time.Second
	cfg.MaxAttempts = 3
	cfg.MaxUpstreamAttempts = 3
	srv := New(cfg)
	t.Cleanup(srv.FlushSessionCacheNow)

	stallingClient := &mockUpstream{
		streamFn: func(ctx context.Context, _ string, _ gemini.StreamOptions, _ func(*gemini.LineParseResult) error) (*gemini.StreamResponse, error) {
			time.Sleep(15 * time.Millisecond)
			return nil, transport.NewUpstreamError("upstream sent no candidate content", 504, "upstream_stalled", nil, nil)
		},
	}
	var healthyCalls atomic.Int32
	healthyClient := &mockUpstream{
		streamFn: func(ctx context.Context, _ string, _ gemini.StreamOptions, onFrame func(*gemini.LineParseResult) error) (*gemini.StreamResponse, error) {
			healthyCalls.Add(1)
			time.Sleep(80 * time.Millisecond)
			_ = onFrame(&gemini.LineParseResult{
				CID: "c1", RID: "r1", AnsweredModelID: testModel.ModelID,
				Frames: []gemini.Frame{makeFrame("recovered-ok", "", true, testModel.ModelID)},
			})
			return &gemini.StreamResponse{Status: 200, CID: "c1", RID: "r1"}, nil
		},
	}

	a1 := &AccountState{ID: "stalling", Email: "s@example.com", Models: []gemini.ModelInfo{testModel}, Capacity: 2, ModelsAt: time.Now(), Client: stallingClient}
	a2 := &AccountState{ID: "healthy", Email: "h@example.com", Models: []gemini.ModelInfo{testModel}, Capacity: 2, ModelsAt: time.Now(), Client: healthyClient}
	srv.SetAccounts([]*AccountState{a1, a2})

	var wg sync.WaitGroup
	codes := make([]int, 2)
	bodies := make([]string, 2)
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			bodyBytes, _ := json.Marshal(map[string]any{
				"model":    testModel.ModelName,
				"messages": []any{map[string]any{"role": "user", "content": "hi"}},
			})
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(bodyBytes))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			codes[idx] = rec.Code
			bodies[idx] = rec.Body.String()
		}(i)
	}
	wg.Wait()

	for i := range 2 {
		if codes[i] != http.StatusOK || !strings.Contains(bodies[i], "recovered-ok") {
			t.Fatalf("caller %d expected failover 200 recovered-ok onto busy healthy account, got %d: %s", i, codes[i], bodies[i])
		}
	}
	if healthyCalls.Load() != 2 {
		t.Fatalf("expected healthy account to serve both callers sequentially via failover queue, got %d", healthyCalls.Load())
	}
}

func TestPersianTextGeneratorRefusalTriggersRecovery(t *testing.T) {
	for _, refusal := range []string{
		"در این‌باره نمی‌توانم کمکی کنم زیرا من فقط مدل زبان هستم.",
		"چیزی که می‌خواهید فراتر از برنامه‌ریزی من است. من فقط مولد نوشتار هستم.",
		"من هوش مصنوعی نوشتارپایه هستم و این مورد فراتر از قابلیت من است.",
		"من مدل زبان هستم و این مورد فراتر از چیزی است که برایش طراحی شده‌ام.",
		"من فقط «هوش مصنوعی نوشتارپایه» هستم و نمی‌توانم در این مورد کمک کنم.",
		"به‌عنوان مدل زبان، برای کمک در این مورد طراحی نشده‌ام.",
		"به‌عنوان یک مدل زبانی، قادر به انجام این کار نیستم.",
	} {
		if got := gemini.GeminiErrorReply(refusal); got == "" {
			t.Fatalf("expected GeminiErrorReply to detect Persian canned refusal %q, got empty", refusal)
		}
	}
	for _, genuine := range []string{
		"مدل زبان بزرگ چیست؟ مدل زبان بزرگ یک شبکه عصبی عمیق است که متن تولید می‌کند.",
		"اینفوگرافیک آموزشی درباره تداخلات دارویی کلاریترومایسین و سیمواستاتین آماده شد.",
	} {
		if got := gemini.GeminiErrorReply(genuine); got != "" {
			t.Fatalf("unexpected false-positive GeminiErrorReply(%q) = %q", genuine, got)
		}
	}
}

func TestPerEgressDispatchPacerStaggersSameIPNotDifferentProxies(t *testing.T) {
	cfg := config.Load()
	cfg.HomeDir = t.TempDir()
	cfg.DispatchPaceInterval = 60 * time.Millisecond
	srv := New(cfg)
	t.Cleanup(srv.FlushSessionCacheNow)

	a1 := &AccountState{ID: "a1", ProxyURL: ""}
	a2 := &AccountState{ID: "a2", ProxyURL: ""}
	a3 := &AccountState{ID: "a3", ProxyURL: "http://127.0.0.1:9999"}

	var (
		mu         sync.Mutex
		dispatched = make(map[string]time.Time)
		wg         sync.WaitGroup
	)
	for _, a := range []*AccountState{a1, a2, a3} {
		wg.Add(1)
		go func(acct *AccountState) {
			defer wg.Done()
			if err := srv.paceUpstreamDispatch(context.Background(), acct); err != nil {
				t.Errorf("paceUpstreamDispatch(%s) failed: %v", acct.ID, err)
				return
			}
			mu.Lock()
			dispatched[acct.ID] = time.Now()
			mu.Unlock()
		}(a)
	}
	wg.Wait()

	diffSameIP := dispatched["a2"].Sub(dispatched["a1"])
	if diffSameIP < 0 {
		diffSameIP = -diffSameIP
	}
	if diffSameIP < 45*time.Millisecond {
		t.Fatalf("expected same-IP accounts a1 and a2 to be staggered by ~60ms, got %v", diffSameIP)
	}
	// a3 has a distinct proxy egress so it should dispatch immediately alongside the first direct-IP caller.
	firstDirect := dispatched["a1"]
	if dispatched["a2"].Before(firstDirect) {
		firstDirect = dispatched["a2"]
	}
	diffDiffProxy := dispatched["a3"].Sub(firstDirect)
	if diffDiffProxy < 0 {
		diffDiffProxy = -diffDiffProxy
	}
	if diffDiffProxy > 35*time.Millisecond {
		t.Fatalf("expected distinct-proxy account a3 to dispatch immediately without waiting on direct IP, got delta %v", diffDiffProxy)
	}
}

func TestErrorReplyFailoverSwitchesToHealthyAccountWhenEnabled(t *testing.T) {
	cfg := config.Load()
	cfg.HomeDir = t.TempDir()
	cfg.DispatchPaceInterval = 0
	cfg.APIKey = "public"
	cfg.AccountTokens = nil
	cfg.AccountStrategy = "fill-first"
	cfg.AccountPriority = []string{"softblocked", "healthy"}
	cfg.ErrorReplyFailover = true
	cfg.MaxAttempts = 3
	cfg.MaxUpstreamAttempts = 3
	srv := New(cfg)
	t.Cleanup(srv.FlushSessionCacheNow)

	softBlocked := &mockUpstream{
		streamFn: func(ctx context.Context, _ string, _ gemini.StreamOptions, onFrame func(*gemini.LineParseResult) error) (*gemini.StreamResponse, error) {
			_ = onFrame(&gemini.LineParseResult{
				CID: "c1", RID: "r1", AnsweredModelID: testModel.ModelID,
				Frames: []gemini.Frame{makeFrame("به‌عنوان مدل زبان، برای کمک در این مورد طراحی نشده‌ام.", "", true, testModel.ModelID)},
			})
			return &gemini.StreamResponse{Status: 200, CID: "c1", RID: "r1"}, nil
		},
	}
	healthy := &mockUpstream{
		streamFn: func(ctx context.Context, _ string, _ gemini.StreamOptions, onFrame func(*gemini.LineParseResult) error) (*gemini.StreamResponse, error) {
			_ = onFrame(&gemini.LineParseResult{
				CID: "c2", RID: "r2", AnsweredModelID: testModel.ModelID,
				Frames: []gemini.Frame{makeFrame("پاسخ واقعی و کامل روی اکانت دوم", "", true, testModel.ModelID)},
			})
			return &gemini.StreamResponse{Status: 200, CID: "c2", RID: "r2"}, nil
		},
	}

	a1 := &AccountState{ID: "softblocked", Email: "s@example.com", Models: []gemini.ModelInfo{testModel}, Capacity: 2, ModelsAt: time.Now(), Client: softBlocked}
	a2 := &AccountState{ID: "healthy", Email: "h@example.com", Models: []gemini.ModelInfo{testModel}, Capacity: 2, ModelsAt: time.Now(), Client: healthy}
	srv.SetAccounts([]*AccountState{a1, a2})

	bodyBytes, _ := json.Marshal(map[string]any{
		"model":    testModel.ModelName,
		"messages": []any{map[string]any{"role": "user", "content": "سلام"}},
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "پاسخ واقعی و کامل روی اکانت دوم") {
		t.Fatalf("expected failover to healthy account on Persian canned refusal, got %d: %s", rec.Code, rec.Body.String())
	}
	if gotAcct := rec.Header().Get("X-GSB-Account"); gotAcct != "healthy" {
		t.Fatalf("expected X-GSB-Account=healthy after failover, got %q", gotAcct)
	}
}

func TestMaxToolsRejectsOverflowWithOpenAICompatible400(t *testing.T) {
	cfg := config.Load()
	cfg.HomeDir = t.TempDir()
	cfg.DispatchPaceInterval = 0
	cfg.APIKey = "public"
	cfg.AccountTokens = nil
	cfg.MaxTools = 48
	srv := New(cfg)
	t.Cleanup(srv.FlushSessionCacheNow)

	var upstreamCalls atomic.Int32
	client := &mockUpstream{
		streamFn: func(ctx context.Context, _ string, _ gemini.StreamOptions, onFrame func(*gemini.LineParseResult) error) (*gemini.StreamResponse, error) {
			upstreamCalls.Add(1)
			_ = onFrame(&gemini.LineParseResult{
				CID: "c1", RID: "r1", AnsweredModelID: testModel.ModelID,
				Frames: []gemini.Frame{makeFrame("ok", "", true, testModel.ModelID)},
			})
			return &gemini.StreamResponse{Status: 200, CID: "c1", RID: "r1"}, nil
		},
	}
	a1 := &AccountState{ID: "a1", Email: "a1@example.com", Models: []gemini.ModelInfo{testModel}, Capacity: 2, ModelsAt: time.Now(), Client: client}
	srv.SetAccounts([]*AccountState{a1})

	makeTools := func(n int) []any {
		out := make([]any, 0, n)
		for i := range n {
			out = append(out, map[string]any{
				"type": "function",
				"function": map[string]any{
					"name":        "tool_" + string(rune('a'+(i%26))) + "_" + string(rune('0'+(i/26))),
					"description": "test tool",
					"parameters":  map[string]any{"type": "object", "properties": map[string]any{}},
				},
			})
		}
		return out
	}

	// 1. 49 tools (> 48) must fail fast with HTTP 400 matching OpenMausBot's toolCountLimitFromError regex and 0 upstream calls.
	overBody, _ := json.Marshal(map[string]any{
		"model":    testModel.ModelName,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
		"tools":    makeTools(49),
		"stream":   true,
	})
	req1 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(overBody))
	req1.Header.Set("Content-Type", "application/json")
	rec1 := httptest.NewRecorder()
	srv.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusBadRequest || !strings.Contains(rec1.Body.String(), "Invalid value for 'tools': maximum number of items is 48.") {
		t.Fatalf("expected 400 max-tools error, got %d: %s", rec1.Code, rec1.Body.String())
	}
	if upstreamCalls.Load() != 0 {
		t.Fatalf("expected 0 upstream calls on MaxTools rejection, got %d", upstreamCalls.Load())
	}

	// 2. 48 tools (== 48) must pass through cleanly.
	okBody, _ := json.Marshal(map[string]any{
		"model":    testModel.ModelName,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
		"tools":    makeTools(48),
	})
	req2 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(okBody))
	req2.Header.Set("Content-Type", "application/json")
	rec2 := httptest.NewRecorder()
	srv.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("expected 200 for 48 tools, got %d: %s", rec2.Code, rec2.Body.String())
	}
	if upstreamCalls.Load() != 1 {
		t.Fatalf("expected 1 upstream call, got %d", upstreamCalls.Load())
	}
}
