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
	provider, index, id, name, email, account string
}

func identityForQuota(provider string, file authFile) quotaIdentity {
	index := strings.TrimSpace(file.AuthIndex)
	email, account := strings.TrimSpace(file.Email), strings.TrimSpace(file.Account)
	if index == "" || (email == "" && (account == "" || account == file.Name || account == file.ID || account == index)) {
		return quotaIdentity{}
	}
	return quotaIdentity{provider, index, file.ID, file.Name, email, account}
}

// One observation per base read. Only a completed refresh can commit it.
type quotaObservation struct {
	key       quotaIdentity
	at        time.Time
	temporary bool
}

type lastGoodQuota struct {
	Groups     []quotaGroup `json:"groups"`
	ObservedAt time.Time    `json:"observedAt"`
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
		if group.ResetTime != "" && !parseResetTime(group.ResetTime).After(now) {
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
		if a.Disabled || read.key.index == "" || counts[read.key.index] != 1 {
			continue
		}
		if !read.at.IsZero() && len(a.Groups) != 0 {
			next[read.key] = lastGoodQuota{Groups: a.Groups, ObservedAt: read.at.UTC()}
			continue
		}
		if read.temporary {
			if prior := s.entries[read.key].visible(now, maxAge); prior != nil {
				next[read.key] = *prior
				if history == nil {
					history = make(map[int]lastGoodQuota)
				}
				history[i] = *prior
			}
		}
	}
	s.entries = next
	return history
}
