package server

import (
	"log"
	"time"
)

type accountAlertSnapshot struct {
	status string
	plan   string
}

type poolHealthSummary struct {
	Healthy  int
	Ultra    int
	Pro      int
	Free     int
	Degraded []map[string]any
}

func (s *Server) healthAccountSummary(accts []*AccountState, now time.Time) poolHealthSummary {
	out := poolHealthSummary{
		Degraded: make([]map[string]any, 0),
	}
	for _, a := range accts {
		if a == nil {
			continue
		}
		a.mu.RLock()
		status, reason := accountStatusLocked(a, now)
		plan := accountPlanLocked(a)
		id := a.ID
		a.mu.RUnlock()

		switch plan {
		case "ultra":
			out.Ultra++
		case "pro":
			out.Pro++
		case "free":
			out.Free++
		}
		switch status {
		case StatusOK, StatusUnknown:
			out.Healthy++
		default:
			out.Degraded = append(out.Degraded, map[string]any{
				"id":     id,
				"status": status,
				"plan":   plan,
				"reason": reason,
			})
		}
	}
	return out
}

func isCriticalAlertStatus(status string) bool {
	return status == StatusExpired || status == StatusQuarantined
}

func planRank(plan string) int {
	switch plan {
	case "ultra":
		return 3
	case "pro":
		return 2
	case "free":
		return 1
	default:
		return 0
	}
}

// observeAccountHealth logs structured [account-alert] transitions when an
// account becomes expired/quarantined, recovers, or downgrades its plan tier
// (e.g. pro -> free). Duplicate states are suppressed so logs stay clean.
func (s *Server) observeAccountHealth(a *AccountState) {
	if s == nil || a == nil {
		return
	}
	now := s.now()
	a.mu.RLock()
	id := a.ID
	status, reason := accountStatusLocked(a, now)
	plan := accountPlanLocked(a)
	a.mu.RUnlock()

	s.alertMu.Lock()
	if s.alertState == nil {
		s.alertState = make(map[string]accountAlertSnapshot)
	}
	prev, seen := s.alertState[id]
	next := accountAlertSnapshot{status: status, plan: plan}
	if plan == "" && seen && prev.plan != "" {
		next.plan = prev.plan
	}
	s.alertState[id] = next
	s.alertMu.Unlock()

	if isCriticalAlertStatus(status) && (!seen || prev.status != status) {
		prevStatus := prev.status
		if prevStatus == "" {
			prevStatus = "initial"
		}
		log.Printf("[account-alert] account=%s status=%s prev=%s plan=%s reason=%q", id, status, prevStatus, next.plan, reason)
	} else if seen && isCriticalAlertStatus(prev.status) && status == StatusOK {
		log.Printf("[account-alert] account=%s recovered status=%s prev=%s plan=%s", id, status, prev.status, next.plan)
	}
	if seen && plan != "" && prev.plan != "" && planRank(plan) < planRank(prev.plan) {
		log.Printf("[account-alert] account=%s plan_downgrade=%s->%s", id, prev.plan, plan)
	}
}
