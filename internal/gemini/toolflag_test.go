package gemini

import (
	"encoding/json"
	"testing"
)

// The web client sends inner[49]=40 for 4 Neon (model number 3), 4 Carbon (8),
// and standard-tier 4 Hydrogen (1) / Auto (6). Without it a signed-in paid
// account receives "I'm having a hard time fulfilling your request." or stalls
// for 30-60s before the first frame.
func TestBuildInnerRequestToolFlag(t *testing.T) {
	ac := &AccountClient{}
	cases := []struct {
		name   string
		number int
		want   int
	}{
		{"4 Neon", 3, 40},
		{"4 Carbon", 8, 40},
		{"4 Hydrogen standard", 1, 40},
		{"Auto standard", 6, 40},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			innerJSON, _, _ := ac.BuildInnerRequest("What is 2 + 2?", StreamOptions{
				Model: &ModelInfo{ModelNumber: c.number},
			})
			var inner []any
			if err := json.Unmarshal([]byte(innerJSON), &inner); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if len(inner) != 81 {
				t.Fatalf("slot count = %d, want 81", len(inner))
			}
			got, _ := inner[49].(float64)
			if int(got) != c.want {
				t.Fatalf("inner[49] = %v, want %d", inner[49], c.want)
			}
		})
	}
}

// Asking for medium (4) or high (2) reasoning on Hydrogen or Auto already
// satisfies the server; adding the tool flag there silently downgrades the
// answer to the standard tier, so those two must not receive it.
func TestBuildInnerRequestToolFlagSkipsThinking(t *testing.T) {
	ac := &AccountClient{}
	for _, number := range []int{1, 6} {
		for _, thinkLvl := range []int{2, 4} {
			innerJSON, _, _ := ac.BuildInnerRequest("What is 2 + 2?", StreamOptions{
				Model:         &ModelInfo{ModelNumber: number},
				ThinkingLevel: thinkLvl,
			})
			var inner []any
			if err := json.Unmarshal([]byte(innerJSON), &inner); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if inner[49] != nil {
				t.Fatalf("model %d thinkLvl %d must not set inner[49], got %v", number, thinkLvl, inner[49])
			}
		}
	}
}

// Operators can explicitly disable the inner[49] workaround if upstream shifts.
func TestBuildInnerRequestToolFlagCanBeDisabled(t *testing.T) {
	ac := &AccountClient{}
	innerJSON, _, _ := ac.BuildInnerRequest("What is 2 + 2?", StreamOptions{
		Model:                &ModelInfo{ModelNumber: 3},
		DisableModelToolFlag: true,
	})
	var inner []any
	if err := json.Unmarshal([]byte(innerJSON), &inner); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if inner[49] != nil {
		t.Fatalf("expected inner[49] unset when DisableModelToolFlag=true, got %v", inner[49])
	}
}
