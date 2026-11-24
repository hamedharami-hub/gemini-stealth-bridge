package gemini

import (
	"context"
	"encoding/json"
	"io"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/azrinaldi/gemini-stealth-bridge/internal/transport"
	fhttp "github.com/bogdanfinn/fhttp"
)

func TestParseThinkingPolicyReadsUpstreamLevels(t *testing.T) {
	// Shape taken from a live otAQ7b response: field 24 is
	// [policyName, [[modelDescriptor, [[enum,label,description,...],...], null, [1]], ...]].
	policy := []any{
		"launch_ultra_mode_pro_policy",
		[]any{
			[]any{
				[]any{"", float64(6), false, nil, "Flash-Lite", "Fastest answers", nil, false, nil, nil, false, nil, "3.5 Flash-Lite"},
				[]any{
					[]any{float64(1), "Low", "Quick and efficient", false},
					[]any{float64(4), "Medium", "Balanced depth", false},
					[]any{float64(2), "High", "Extra thorough", false},
				},
				nil,
				[]any{float64(1)},
			},
			[]any{
				[]any{"", float64(8), false, nil, "Argon", "Complex tasks", nil, true},
				[]any{
					[]any{float64(1), "Low", "Quick and efficient", false},
					[]any{float64(2), "High", "Extra thorough", false},
				},
				nil,
				[]any{float64(1)},
			},
		},
	}

	got := ParseThinkingPolicy(policy)
	want := map[int][]string{
		6: {"low", "medium", "high"},
		8: {"low", "high"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ParseThinkingPolicy = %v, want %v", got, want)
	}
}

func TestParseThinkingPolicyDropsUnknownEnums(t *testing.T) {
	policy := []any{
		"policy",
		[]any{
			[]any{
				[]any{"", float64(3)},
				[]any{
					[]any{float64(1), "Low"},
					[]any{float64(9), "Mystery"}, // unknown enum must not be advertised
					[]any{float64(2), "High"},
				},
			},
		},
	}
	got := ParseThinkingPolicy(policy)
	if want := []string{"low", "high"}; !reflect.DeepEqual(got[3], want) {
		t.Fatalf("levels = %v, want %v", got[3], want)
	}
}

func TestParseThinkingPolicyHandlesMissingPayload(t *testing.T) {
	for _, in := range []any{nil, "nope", []any{}, []any{"only-name"}} {
		if got := ParseThinkingPolicy(in); len(got) != 0 {
			t.Fatalf("ParseThinkingPolicy(%v) = %v, want empty", in, got)
		}
	}
}

// The registry is authoritative: a model named "flash" that upstream says has no
// thinking levels must not be advertised as a reasoning model.
func TestResolveModelCapabilitiesPrefersRegistryOverName(t *testing.T) {
	noThinking := ModelInfo{ModelName: "gemini-flash", DisplayName: "3.8 Flash", ThinkingPolicyKnown: true}
	caps := ResolveModelCapabilities(noThinking)
	if caps.Reasoning {
		t.Fatal("model without registry levels must not be advertised as reasoning")
	}
	if len(caps.EffortLevels) != 0 {
		t.Fatalf("effort levels = %v, want none", caps.EffortLevels)
	}

	withThinking := ModelInfo{
		ModelName:      "gemini-flash",
		DisplayName:    "3.8 Flash",
		ThinkingLevels: []string{"low", "medium", "high"},
	}
	caps = ResolveModelCapabilities(withThinking)
	if !caps.Reasoning {
		t.Fatal("model with registry levels must be advertised as reasoning")
	}
	if !reflect.DeepEqual(caps.EffortLevels, []string{"low", "medium", "high"}) {
		t.Fatalf("effort levels = %v", caps.EffortLevels)
	}
}

// A lite model that upstream advertises thinking levels must still be reasoning:
// the heuristic "lite means no thinking" is a fallback, not an override.
func TestResolveModelCapabilitiesLiteWithRegistryLevels(t *testing.T) {
	m := ModelInfo{
		ModelName:      "gemini-flash-lite",
		DisplayName:    "3.5 Flash-Lite",
		ThinkingLevels: []string{"low", "medium", "high"},
	}
	caps := ResolveModelCapabilities(m)
	if !caps.Reasoning {
		t.Fatal("upstream advertises thinking levels for this lite model, so it is a reasoning model")
	}
}

func TestResolveModelCapabilitiesFallbackKeepsLiteNonReasoning(t *testing.T) {
	caps := ResolveModelCapabilities(ModelInfo{ModelName: "gemini-flash-lite", DisplayName: "3.5 Flash-Lite"})
	if caps.Reasoning {
		t.Fatal("without registry levels the lite heuristic must still apply")
	}
}

func TestResolveModelLimitsUsesDocumentedValues(t *testing.T) {
	cases := []ModelInfo{
		{DisplayName: "3.5 Flash-Lite"},
		{DisplayName: "3.8 Flash"},
		{DisplayName: "3.1 Pro"},
		{DisplayName: "4 Argon"},
		{DisplayName: "4 Hydrogen"},
	}
	for _, m := range cases {
		lim, source := ResolveModelLimits(m, 1, 1)
		if source != "documented" {
			t.Fatalf("%s: source = %q, want documented", m.DisplayName, source)
		}
		if lim.ContextWindow != 1048576 || lim.MaxOutput != 65536 {
			t.Fatalf("%s: limits = %+v, want 1048576/65536", m.DisplayName, lim)
		}
	}
}

func TestResolveModelLimitsFallsBackForUnknownModel(t *testing.T) {
	lim, source := ResolveModelLimits(ModelInfo{DisplayName: "9.9 Mystery"}, 200000, 32000)
	if source != "config" {
		t.Fatalf("source = %q, want config", source)
	}
	if lim.ContextWindow != 200000 || lim.MaxOutput != 32000 {
		t.Fatalf("limits = %+v, want the configured fallback", lim)
	}
}

func TestDocumentedModelKey(t *testing.T) {
	cases := map[string]string{
		"3.5 Flash-Lite": "gemini-3.5-flash-lite",
		"3.8 Flash":      "gemini-3.8-flash",
		"3.1 Pro":        "gemini-3.1-pro",
		"4 Argon":        "gemini-4-argon",
		"4 Hydrogen":     "gemini-4-hydrogen",
	}
	for in, want := range cases {
		if got := DocumentedModelKey(ModelInfo{DisplayName: in}); got != want {
			t.Fatalf("DocumentedModelKey(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDocumentedModelKeysNormalizePrefixedCandidates(t *testing.T) {
	model := ModelInfo{
		Description: "  GeMiNi-4 Hydrogen  ",
		DisplayName: "Gemini 4 HYDROGEN",
		ModelName:   "GEMINI-HYDROGEN",
	}
	keys := DocumentedModelKeys(model)
	if len(keys) != 2 || keys[0] != "gemini-4-hydrogen" || keys[1] != "gemini-hydrogen" {
		t.Fatalf("unexpected documented model keys: %q", keys)
	}
}

// The everyday tier was renamed from Flash to Hydrogen on 2026-11-13. A name
// missing from the reasoning tables silently forces thinking level low, so a
// registry that carries no thinking policy would strip the new tier's thinking.
func TestHydrogenIsReasoningModel(t *testing.T) {
	for _, name := range []string{"gemini-hydrogen", "gemini-4-hydrogen"} {
		if !IsReasoningModel(name) {
			t.Fatalf("%s must be a reasoning model", name)
		}
		if got := ThinkingLevelFor(nil, name, "high"); got != 2 {
			t.Fatalf("%s default thinking = %d, want 2 (high)", name, got)
		}
	}
}

// The registry exposes the tier as `gemini-hydrogen` while the versioned id a
// client reads is `gemini-4-hydrogen`. Matching only aliases left the versioned
// id unresolved and returned 404 model_not_found.
func TestMatchesModelAcceptsVersionedDescription(t *testing.T) {
	m := ModelInfo{
		ModelID:     "hydrogen-id",
		ModelName:   "gemini-hydrogen",
		DisplayName: "Everyday help",
		Description: "4 Hydrogen",
	}
	for _, wanted := range []string{"gemini-hydrogen", "gemini-4-hydrogen", "gsb/gemini-4-hydrogen@think=high"} {
		if !MatchesModel(m, wanted) {
			t.Fatalf("MatchesModel(%q) = false, want true", wanted)
		}
	}
}

// The live catalogue advertises both `4 Hydrogen` and `4 Hydrogen Thinking`;
// each must resolve to the same documented limits rather than a config guess.
func TestResolveModelLimitsCoversHydrogenThinking(t *testing.T) {
	m := ModelInfo{
		ModelName:   "gemini-hydrogen-thinking",
		DisplayName: "Solves complex problems",
		Description: "4 Hydrogen Thinking",
	}
	lim, source := ResolveModelLimits(m, 1, 1)
	if source != "documented" {
		t.Fatalf("source = %q, want documented", source)
	}
	if lim.ContextWindow != 1048576 || lim.MaxOutput != 65536 {
		t.Fatalf("limits = %+v", lim)
	}
}

func TestParseModelRequestGeminiWebPrefixAndColonThinking(t *testing.T) {
	cases := []struct {
		raw       string
		wantModel string
		wantThink string
	}{
		{"gemini-web/gemini-4-hydrogen:high", "gemini-4-hydrogen", "high"},
		{"gemini-4-neon:medium", "gemini-4-neon", "medium"},
		{"gsb/gemini-4-carbon@think=low", "gemini-4-carbon", "low"},
		{"gemini-4-hydrogen:notaneffort", "gemini-4-hydrogen:notaneffort", ""},
	}
	for _, tc := range cases {
		gotModel, gotThink := ParseModelRequest(tc.raw)
		if gotModel != tc.wantModel || gotThink != tc.wantThink {
			t.Fatalf("ParseModelRequest(%q) = (%q, %q), want (%q, %q)", tc.raw, gotModel, gotThink, tc.wantModel, tc.wantThink)
		}
	}
}

func TestParsePolicyModelAliasesAndAvailableModelsArgonSlot(t *testing.T) {
	policy := []any{
		"carbon_multi_ultra_pro_policy",
		[]any{
			[]any{
				[]any{"", float64(8), false, "argon", "Argon", "4 Argon", nil, false, "Argon4p0", nil, false, "Argon4p0", "Code & analysis", []any{float64(2)}, nil, float64(2), "Thinking level"},
				[]any{
					[]any{float64(1), "Low", "Fast and efficient", false},
					[]any{float64(4), "Medium", "Balanced depth", false},
					[]any{float64(2), "High", "Extra thorough", false},
				},
				nil,
				[]any{float64(1)},
			},
		},
	}

	gotAliases := ParsePolicyModelAliases(policy)
	wantSlot8 := []string{"gemini-4-argon", "gemini-argon", "gemini-code-and-analysis"}
	if !slices.Equal(gotAliases[8], wantSlot8) {
		t.Fatalf("ParsePolicyModelAliases[8] = %v, want %v", gotAliases[8], wantSlot8)
	}

	carbonRow := make([]any, 18)
	carbonRow[0] = "95a4c0abcba24364"
	carbonRow[1] = "Carbon"
	carbonRow[11] = "Most complex work"
	carbonRow[12] = "4 Carbon"
	carbonRow[17] = float64(8)

	pArr := make([]any, 25)
	pArr[15] = []any{carbonRow}
	pArr[16] = []any{float64(8)}
	pArr[17] = []any{float64(19)}
	pArr[24] = policy

	payloadBytes, err := json.Marshal(pArr)
	if err != nil {
		t.Fatalf("marshal pArr: %v", err)
	}
	batchBytes, err := json.Marshal([][]any{{"wrb.fr", "otAQ7b", string(payloadBytes)}})
	if err != nil {
		t.Fatalf("marshal batch: %v", err)
	}

	doer := &stubGeminiDoer{
		fn: func(req *fhttp.Request) (*fhttp.Response, error) {
			body := ")]}'\n\n" + string(batchBytes) + "\n"
			return &fhttp.Response{
				StatusCode: 200,
				Header:     fhttp.Header{},
				Body:       io.NopCloser(strings.NewReader(body)),
			}, nil
		},
	}
	pool := transport.NewPool(transport.PoolOptions{
		ClientConfig: transport.ClientConfig{CustomDoer: doer},
		MaxSessions:  2,
	})
	ac := NewAccountClient("acct_argon", "SAPISID=sap1; __Secure-1PSID=p1", "", pool, nil)
	ac.SetTokens("at_valid", "bl_valid", "fsid_1")

	res, err := ac.AvailableModels(context.Background(), true)
	if err != nil {
		t.Fatalf("AvailableModels failed: %v", err)
	}
	if len(res.Models) != 1 {
		t.Fatalf("expected 1 model, got %d", len(res.Models))
	}
	m := res.Models[0]
	if m.ModelID != "95a4c0abcba24364" || m.ModelName != "gemini-4-carbon" {
		t.Fatalf("unexpected model entry: %+v", m)
	}
	wantCombinedAliases := []string{
		"gemini-carbon",
		"gemini-most-complex-work",
		"gemini-4-argon",
		"gemini-argon",
		"gemini-code-and-analysis",
	}
	if !slices.Equal(m.Aliases, wantCombinedAliases) {
		t.Fatalf("Aliases = %v, want %v", m.Aliases, wantCombinedAliases)
	}
	for _, wanted := range []string{
		"gemini-4-argon",
		"gemini-argon",
		"gemini-code-and-analysis",
		"gsb/gemini-4-argon@think=low",
		"gemini-web/gemini-4-argon:high",
		"gemini-4-carbon",
		"gemini-carbon",
	} {
		if !MatchesModel(m, wanted) {
			t.Fatalf("MatchesModel(%q) = false, want true", wanted)
		}
	}
}

func TestParsePolicyModelAliasesNoDoublePrefixAndNoAmbiguousCollisions(t *testing.T) {
	if got := policyAliasSlug("Gemini 4 Argon"); got != "gemini-4-argon" {
		t.Fatalf("policyAliasSlug('Gemini 4 Argon') = %q, want 'gemini-4-argon'", got)
	}
	if got := policyAliasSlug("Gemini_Argon"); got != "gemini-argon" {
		t.Fatalf("policyAliasSlug('Gemini_Argon') = %q, want 'gemini-argon'", got)
	}
	if got := policyAliasSlug("Gemini"); got != "" {
		t.Fatalf("policyAliasSlug('Gemini') = %q, want empty", got)
	}

	policy := []any{
		"ambiguous_policy",
		[]any{
			[]any{
				[]any{"", float64(1), false, "default", "Pro", "3.1 Pro", nil, false, nil, nil, false, nil, "Code & analysis"},
				[]any{[]any{float64(1), "Low"}},
			},
			[]any{
				[]any{"", float64(8), false, "argon", "Pro", "Gemini 4 Argon", nil, false, nil, nil, false, nil, "Code & analysis"},
				[]any{[]any{float64(1), "Low"}, []any{float64(2), "High"}},
			},
		},
	}

	gotAliases := ParsePolicyModelAliases(policy)
	want1 := []string{"gemini-3.1-pro", "gemini-default"}
	want8 := []string{"gemini-4-argon", "gemini-argon"}
	if !slices.Equal(gotAliases[1], want1) {
		t.Fatalf("gotAliases[1] = %v, want %v", gotAliases[1], want1)
	}
	if !slices.Equal(gotAliases[8], want8) {
		t.Fatalf("gotAliases[8] = %v, want %v", gotAliases[8], want8)
	}

	row0 := make([]any, 18)
	row0[0] = "95a4c0abcba24364"
	row0[1] = "Carbon"
	row0[11] = "Most complex work"
	row0[12] = "4 Carbon"
	row0[17] = float64(8)

	row1NoNum := make([]any, 13)
	row1NoNum[0] = "1111222233334444"
	row1NoNum[1] = "Argon"
	row1NoNum[11] = "Legacy Argon"
	row1NoNum[12] = "Argon"

	pArr := make([]any, 25)
	pArr[15] = []any{row0, row1NoNum}
	pArr[16] = []any{float64(8)}
	pArr[17] = []any{float64(19)}
	pArr[24] = policy

	payloadBytes, err := json.Marshal(pArr)
	if err != nil {
		t.Fatalf("marshal pArr: %v", err)
	}
	batchBytes, err := json.Marshal([][]any{{"wrb.fr", "otAQ7b", string(payloadBytes)}})
	if err != nil {
		t.Fatalf("marshal batch: %v", err)
	}

	doer := &stubGeminiDoer{
		fn: func(req *fhttp.Request) (*fhttp.Response, error) {
			return &fhttp.Response{
				StatusCode: 200,
				Header:     fhttp.Header{},
				Body:       io.NopCloser(strings.NewReader(")]}'\n\n" + string(batchBytes) + "\n")),
			}, nil
		},
	}
	pool := transport.NewPool(transport.PoolOptions{
		ClientConfig: transport.ClientConfig{CustomDoer: doer},
		MaxSessions:  2,
	})
	ac := NewAccountClient("acct_collision", "SAPISID=sap1; __Secure-1PSID=p1", "", pool, nil)
	ac.SetTokens("at_valid", "bl_valid", "fsid_1")

	res, err := ac.AvailableModels(context.Background(), true)
	if err != nil {
		t.Fatalf("AvailableModels failed: %v", err)
	}
	if len(res.Models) != 2 {
		t.Fatalf("expected 2 models, got %d", len(res.Models))
	}
	if !slices.Contains(res.Models[0].Aliases, "gemini-4-argon") {
		t.Fatalf("expected row0 to have alias gemini-4-argon, got %v", res.Models[0].Aliases)
	}
	for _, forbidden := range []string{"gemini-argon", "gemini-code-and-analysis", "gemini-pro"} {
		if slices.Contains(res.Models[0].Aliases, forbidden) {
			t.Fatalf("row0 must not claim colliding/ambiguous alias %q, got %v", forbidden, res.Models[0].Aliases)
		}
	}
	for _, forbidden := range []string{"gemini-3.1-pro", "gemini-default"} {
		if slices.Contains(res.Models[1].Aliases, forbidden) {
			t.Fatalf("row1 without modelNumber must not inherit policyAliases[1] (%q), got %v", forbidden, res.Models[1].Aliases)
		}
	}
}
