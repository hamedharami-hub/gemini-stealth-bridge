package server

import (
	"bytes"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/azrinaldi/gemini-stealth-bridge/internal/config"
	"github.com/azrinaldi/gemini-stealth-bridge/internal/gemini"
)

func TestHealthReportsPlanCountsAndDegradedAccounts(t *testing.T) {
	now := time.Now()
	srv := New(config.Config{HomeDir: "/synthetic"})
	srv.clock = func() time.Time { return now }

	proOK := &AccountState{
		ID:       "pro1",
		Capacity: 2,
		Models:   []gemini.ModelInfo{{ModelID: "e6fa609c3fa255c0", ModelName: "gemini-4-neon"}},
		Quota:    []gemini.QuotaBucket{{ID: "5h", Label: "5h", Total: 2400, Remaining: 2000, ResetAt: now.Add(time.Hour).UTC().Format(time.RFC3339)}},
	}
	freeExpired := &AccountState{
		ID:        "free1",
		Capacity:  1,
		Models:    []gemini.ModelInfo{{ModelID: "56fdd199312815e2", ModelName: "gemini-adapts-to-your-needs"}},
		LastError: "upstream_auth_error: HTTP 401",
	}
	srv.SetAccounts([]*AccountState{proOK, freeExpired})

	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	var payload struct {
		Accounts         int              `json:"accounts"`
		HealthyAccounts  int              `json:"healthyAccounts"`
		Plans            map[string]int   `json:"plans"`
		DegradedAccounts []map[string]any `json:"degradedAccounts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("unmarshal /health: %v", err)
	}
	if payload.Accounts != 2 || payload.HealthyAccounts != 1 {
		t.Fatalf("unexpected counts: %+v", payload)
	}
	if payload.Plans["pro"] != 1 || payload.Plans["free"] != 1 {
		t.Fatalf("unexpected plans: %+v", payload.Plans)
	}
	if len(payload.DegradedAccounts) != 1 || payload.DegradedAccounts[0]["id"] != "free1" || payload.DegradedAccounts[0]["status"] != StatusExpired {
		t.Fatalf("unexpected degradedAccounts: %+v", payload.DegradedAccounts)
	}
}

func TestObserveAccountHealthLogsTransitionsWithoutDuplicates(t *testing.T) {
	now := time.Now()
	srv := New(config.Config{HomeDir: "/synthetic"})
	srv.clock = func() time.Time { return now }

	var buf bytes.Buffer
	origOut := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(origOut)

	acct := &AccountState{
		ID:       "acct1",
		Capacity: 2,
		Quota:    []gemini.QuotaBucket{{ID: "5h", Label: "5h", Total: 2400, Remaining: 2400, ResetAt: now.Add(time.Hour).UTC().Format(time.RFC3339)}},
	}

	// Initial healthy observation emits no alert.
	srv.observeAccountHealth(acct)
	if buf.Len() != 0 {
		t.Fatalf("expected no alert on initial healthy state, got %q", buf.String())
	}

	// Plan downgrade pro -> free emits plan_downgrade once.
	acct.Capacity = 1
	srv.observeAccountHealth(acct)
	srv.observeAccountHealth(acct)
	if got := strings.Count(buf.String(), "plan_downgrade=pro->free"); got != 1 {
		t.Fatalf("expected 1 plan_downgrade alert, got %d in %q", got, buf.String())
	}

	// Transition to expired emits once even when observed twice.
	acct.LastError = "upstream_auth_error: re-login required"
	srv.observeAccountHealth(acct)
	srv.observeAccountHealth(acct)
	if got := strings.Count(buf.String(), "status=expired"); got != 1 {
		t.Fatalf("expected 1 expired alert, got %d in %q", got, buf.String())
	}

	// Recovery back to ok emits recovered once.
	acct.LastError = ""
	srv.observeAccountHealth(acct)
	if got := strings.Count(buf.String(), "recovered status=ok prev=expired"); got != 1 {
		t.Fatalf("expected 1 recovery alert, got %d in %q", got, buf.String())
	}
}
