package main

import (
	"math"
	"sync"
	"time"
)

// Pace answers "will this window last until it resets at the current rate?".
//
// Every upstream quota refresh records one sample per account window. The
// history lives in memory only: after a host restart a fresh lookback of
// samples is needed before pace reappears, which is acceptable.

const (
	// paceResetTimeShift is how far a window's reset time may move before the
	// window counts as a new one.
	paceResetTimeShift = 60 * time.Second
	// paceResetRise is how much the remaining fraction may rise before the
	// window counts as reset. Providers round to whole percents, which never
	// raises the value this much within one window.
	paceResetRise = 0.02
	// paceFractionTolerance absorbs binary floating-point error in provider
	// fractions: 0.52-0.50 is slightly above 0.02 as a float64.
	paceFractionTolerance = 1e-9
	// paceMaxHorizon is the furthest exhaustion projection published. Beyond
	// it the window effectively never runs out, and the arithmetic would
	// approach time.Duration's range.
	paceMaxHorizon = 10 * 365 * 24 * time.Hour
	// paceMinSamples is the fewest samples a slope is computed from.
	paceMinSamples = 3
)

// quotaPace is published on a quota group for contract v2.
type quotaPace struct {
	// Multiplier is the burn rate divided by the rate that would exactly use
	// up the remaining quota at reset: 1.0 lasts exactly, 2.0 runs out halfway.
	Multiplier float64 `json:"multiplier"`
	// BurnPerHour is the fraction of the whole window spent per hour.
	BurnPerHour float64 `json:"burnPerHour"`
	// ExhaustAt projects when the window runs out at this rate (RFC 3339).
	// Omitted when nothing is being spent.
	ExhaustAt string `json:"exhaustAt,omitempty"`
	// SampleMinutes is how much history the estimate is based on.
	SampleMinutes int `json:"sampleMinutes"`
}

type paceSample struct {
	at        time.Time
	remaining float64
	// resetAt is zero when the provider reported no reset time.
	resetAt time.Time
}

type paceKey struct {
	authIndex    string
	group        string
	weeklyBucket string // separate namespace from public group IDs
}

type paceHistory struct {
	mu     sync.Mutex
	series map[paceKey][]paceSample
}

func newPaceHistory() *paceHistory {
	return &paceHistory{series: map[paceKey][]paceSample{}}
}

// paceStore survives reconfiguration on purpose: the history describes the
// accounts, not the plugin settings.
var paceStore = newPaceHistory()

// recordGroups adds one sample per group of one account.
func (h *paceHistory) recordGroups(authIndex string, groups []quotaGroup, at time.Time, lookback time.Duration) {
	if authIndex == "" {
		return
	}
	for _, g := range groups {
		h.record(paceKey{authIndex: authIndex, group: g.ID}, paceSample{
			at:        at,
			remaining: g.RemainingFraction,
			resetAt:   parseResetTime(g.ResetTime),
		}, lookback, 0)
	}
}

// record optionally snapshots pace while the accepted sample is still the
// latest. A stale observation must never borrow a later refresh's forecast.
func (h *paceHistory) record(key paceKey, s paceSample, lookback, minSpan time.Duration) *quotaPace {
	h.mu.Lock()
	defer h.mu.Unlock()

	series := h.series[key]
	if n := len(series); n > 0 {
		last := series[n-1]
		if !s.at.After(last.at) {
			return nil
		}
		if windowReset(last, s) {
			series = nil
		}
	}
	series = append(series, s)

	cutoff := s.at.Add(-lookback)
	drop := 0
	for drop < len(series)-1 && series[drop].at.Before(cutoff) {
		drop++
	}
	if drop > 0 {
		series = append([]paceSample(nil), series[drop:]...)
	}
	h.series[key] = series
	if minSpan > 0 {
		return computePace(series, minSpan)
	}
	return nil
}

// windowReset reports whether next belongs to a new window rather than the
// one prev was taken from.
func windowReset(prev, next paceSample) bool {
	if !prev.resetAt.IsZero() && !next.resetAt.IsZero() {
		shift := next.resetAt.Sub(prev.resetAt)
		if shift > paceResetTimeShift || shift < -paceResetTimeShift {
			return true
		}
	}
	return next.remaining-prev.remaining > paceResetRise+paceFractionTolerance
}

// prune forgets windows that have not been sampled within the lookback, so a
// removed credential does not linger.
func (h *paceHistory) prune(now time.Time, lookback time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	cutoff := now.Add(-lookback)
	for key, series := range h.series {
		if len(series) == 0 || series[len(series)-1].at.Before(cutoff) {
			delete(h.series, key)
		}
	}
}

func (h *paceHistory) samples(authIndex, group string) []paceSample {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]paceSample(nil), h.series[paceKey{authIndex: authIndex, group: group}]...)
}

func (h *paceHistory) pace(authIndex, group string, minSpan time.Duration) *quotaPace {
	return computePace(h.samples(authIndex, group), minSpan)
}

// computePace derives the pace from a window's history, or nil when there is
// too little history or no known reset time.
//
// The burn rate is the least-squares slope of remaining over time: providers
// round to whole percents, so a first-to-last difference jitters between zero
// and several times the real rate.
func computePace(samples []paceSample, minSpan time.Duration) *quotaPace {
	if len(samples) < paceMinSamples {
		return nil
	}
	first, last := samples[0], samples[len(samples)-1]
	span := last.at.Sub(first.at)
	if span < minSpan || span <= 0 {
		return nil
	}
	if last.resetAt.IsZero() || !last.resetAt.After(last.at) {
		return nil
	}

	// Fit on changes relative to the first reading: a flat series is then
	// exactly zero everywhere, where an inexact mean of equal values would
	// leave a tiny spurious slope.
	var meanX, meanY float64
	for _, s := range samples {
		meanX += s.at.Sub(first.at).Hours()
		meanY += s.remaining - first.remaining
	}
	n := float64(len(samples))
	meanX /= n
	meanY /= n
	var sxy, sxx float64
	for _, s := range samples {
		dx := s.at.Sub(first.at).Hours() - meanX
		sxy += dx * (s.remaining - first.remaining - meanY)
		sxx += dx * dx
	}
	if sxx == 0 {
		return nil
	}
	burn := math.Max(0, -sxy/sxx)
	published := roundTo(burn, 4)

	p := &quotaPace{
		BurnPerHour:   published,
		SampleMinutes: int(span.Minutes()),
	}
	remaining := last.remaining
	// A burn that rounds to zero is published as zero, so it must not
	// project anything either.
	if remaining <= 0 || published <= 0 {
		return p
	}
	hoursToReset := last.resetAt.Sub(last.at).Hours()
	p.Multiplier = roundTo(burn*hoursToReset/remaining, 2)
	if exhaust, ok := projectExhaustion(last.at, remaining, burn); ok {
		p.ExhaustAt = exhaust.UTC().Format(time.RFC3339)
	}
	return p
}

// projectExhaustion is when remaining runs out at burn per hour from at, or
// false when that is not a finite time within paceMaxHorizon.
func projectExhaustion(at time.Time, remaining, burn float64) (time.Time, bool) {
	if !(burn > 0) || math.IsInf(burn, 0) || !(remaining > 0) {
		return time.Time{}, false
	}
	hours := remaining / burn
	if math.IsNaN(hours) || math.IsInf(hours, 0) || hours > paceMaxHorizon.Hours() {
		return time.Time{}, false
	}
	// Round rather than truncate: the fitted slope carries float error, and
	// RFC 3339 output drops sub-second precision anyway.
	return at.Add(time.Duration(hours * float64(time.Hour)).Round(time.Second)), true
}

func parseResetTime(value string) time.Time {
	if value == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}
	}
	return t
}

func roundTo(v float64, places int) float64 {
	scale := math.Pow(10, float64(places))
	return math.Round(v*scale) / scale
}

// attachPace sets the pace on every group of the document that has enough
// history. Only contract v2 calls this.
func attachPace(doc *usageDocument, history *paceHistory, minSpan time.Duration) {
	for i := range doc.Accounts {
		account := &doc.Accounts[i]
		for j := range account.Groups {
			group := &account.Groups[j]
			if group.Stale {
				continue
			}
			group.Pace = history.pace(account.AuthIndex, group.ID, minSpan)
		}
	}
}
