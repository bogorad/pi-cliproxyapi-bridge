package main

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Keep the original error text for v1. Classify passthrough and provider
// responses by status, without parsing user-facing messages.
type quotaHTTPError struct {
	status     int
	management bool
}

func (e quotaHTTPError) Error() string {
	if e.management {
		return fmt.Sprintf("upstream returned status %d", e.status)
	}
	return fmt.Sprintf("provider API failed: %d", e.status)
}

func temporaryQuotaFailure(err error) bool {
	var response quotaHTTPError
	if errors.As(err, &response) {
		return response.status == http.StatusRequestTimeout ||
			response.status == http.StatusTooManyRequests ||
			(response.status >= 500 && response.status < 600)
	}
	var timeout net.Error
	return errors.As(err, &timeout) && timeout.Timeout()
}

// The host can reuse a file name or an auth index after a login changes.
// Require an account identity as well. This key never goes into a response.
type quotaIdentity struct {
	provider, index, id, name, email, scope string
	account                                 keyDigest
}

func identityForQuota(provider string, file authFile) quotaIdentity {
	index := strings.TrimSpace(file.AuthIndex)
	email, account := strings.TrimSpace(file.Email), strings.TrimSpace(file.Account)
	if index == "" || (email == "" && (account == "" || account == file.Name || account == file.ID || account == index)) {
		return quotaIdentity{}
	}
	key := quotaIdentity{
		provider: provider, index: index, id: file.ID, name: file.Name,
		email: email, account: digestKey(account),
	}
	switch provider {
	case "antigravity":
		key.scope = strings.TrimSpace(file.ProjectID)
	case "codex":
		if file.IDToken != nil {
			if file.IDToken.invalid {
				return quotaIdentity{}
			}
			key.scope = strings.TrimSpace(file.IDToken.AccountID)
		}
	}
	return key
}

// One observation per base read. Only a completed refresh can commit it.
type quotaObservation struct {
	key       quotaIdentity
	at        time.Time
	temporary bool
	missing   bool
}

type lastGoodQuota struct {
	Groups     []quotaGroup `json:"groups"`
	ObservedAt time.Time    `json:"observedAt"`
}

// An expired reading supersedes the older one. A placeholder does not.
func (q lastGoodQuota) hasReading() bool {
	for _, group := range q.Groups {
		if len(group.Models) == 0 {
			return true
		}
		for _, model := range group.Models {
			if !model.unconfirmed {
				return true
			}
		}
	}
	return false
}

// These groups come straight from the base read, before any v2 enrichment.
// Recheck age and resets on every response, including cache hits. Never
// modify the shared snapshot or attach forecasts to historical readings.
func (q lastGoodQuota) visible(now time.Time, maxAge time.Duration) *lastGoodQuota {
	if maxAge <= 0 || q.ObservedAt.IsZero() || now.Before(q.ObservedAt) || now.Sub(q.ObservedAt) >= maxAge {
		return nil
	}
	out := &lastGoodQuota{ObservedAt: q.ObservedAt}
	for _, group := range q.Groups {
		if len(group.Models) > 0 {
			// A family can have several independent reset instants. Its
			// original aggregate may have expired before the other models.
			models := group.Models
			group.Models = nil
			group.RemainingFraction, group.ResetTime = 1, ""
			var earliest time.Time
			for _, model := range models {
				reset := parseResetTime(model.ResetTime)
				if model.unconfirmed || (model.ResetTime != "" && !reset.After(now)) {
					continue
				}
				group.Models = append(group.Models, model)
				group.RemainingFraction = min(group.RemainingFraction, model.RemainingFraction)
				if !reset.IsZero() && (earliest.IsZero() || reset.Before(earliest)) {
					earliest, group.ResetTime = reset, model.ResetTime
				}
			}
			if len(group.Models) == 0 {
				continue
			}
		} else if group.ResetTime != "" && !parseResetTime(group.ResetTime).After(now) {
			continue
		}
		group.Pace = nil
		out.Groups = append(out.Groups, group)
	}
	if len(out.Groups) == 0 {
		return nil
	}
	return out
}

type lastGoodStore struct {
	mu      sync.Mutex
	entries map[quotaIdentity]lastGoodQuota
}

// Replace the map on every complete refresh. Missing, disabled, ambiguous
// and permanently failed accounts therefore cannot retain history. The
// returned snapshots belong only to the cache entry for this exact body.
func (s *lastGoodStore) update(accounts []usageAccount, now time.Time, maxAge time.Duration) map[int]lastGoodQuota {
	s.mu.Lock()
	defer s.mu.Unlock()
	if maxAge <= 0 {
		s.entries = nil
		return nil
	}
	counts := make(map[string]int, len(accounts))
	for _, a := range accounts {
		counts[strings.TrimSpace(a.AuthIndex)]++
	}
	next := make(map[quotaIdentity]lastGoodQuota)
	var history map[int]lastGoodQuota
	for i, a := range accounts {
		read := a.observation
		if a.Disabled || strings.EqualFold(strings.TrimSpace(a.Status), "disabled") ||
			read.key.index == "" || counts[read.key.index] != 1 {
			continue
		}
		if !read.at.IsZero() && len(a.Groups) != 0 {
			current := lastGoodQuota{Groups: a.Groups, ObservedAt: read.at.UTC()}
			if confirmed := current.visible(now, maxAge); confirmed != nil {
				next[read.key] = *confirmed
				continue
			}
			read.missing = !current.hasReading()
		}
		// An empty success neither proves exhaustion nor qualifies for
		// fallback. Keep the prior timestamp for the next temporary error.
		if !read.temporary && !read.missing {
			continue
		}
		prior := s.entries[read.key].visible(now, maxAge)
		if prior == nil {
			continue
		}
		next[read.key] = *prior
		if !read.temporary {
			continue
		}
		if history == nil {
			history = make(map[int]lastGoodQuota)
		}
		history[i] = *prior
	}
	s.entries = next
	return history
}
