package main

import (
	"math/rand/v2"
	"time"
)

type viewSettings struct {
	QuietMin      int `json:"quiet_min"`
	QuietMax      int `json:"quiet_max"`
	ActiveMin     int `json:"active_min"`
	ActiveMax     int `json:"active_max"`
	ActiveMinutes int `json:"active_minutes"`
}

func (s viewSettings) defaults() viewSettings {
	if s == (viewSettings{}) {
		return viewSettings{15, 30, 2, 5, 10}
	}
	return s
}

func (s viewSettings) valid() bool {
	const maxMinutes = int((1<<63 - 1) / time.Minute)
	return 0 < s.QuietMin && s.QuietMin <= s.QuietMax && s.QuietMax <= maxMinutes &&
		0 < s.ActiveMin && s.ActiveMin <= s.ActiveMax && s.ActiveMax <= maxMinutes && 0 < s.ActiveMinutes && s.ActiveMinutes <= maxMinutes
}

// Only reset moves the interval origin. A change of mode or range redraws
// the interval against that same origin, even when the new deadline is past.
type cadence struct {
	origin, lastSpeech, deadline time.Time
	low, high                    int
	active                       bool
}

func (v *cadence) due(now time.Time, g groupSettings) bool {
	s := g.viewSettings.defaults()
	active := !v.lastSpeech.IsZero() && now.Before(v.lastSpeech.Add(time.Duration(s.ActiveMinutes)*time.Minute))
	low, high := s.QuietMin, s.QuietMax
	if active {
		low, high = s.ActiveMin, s.ActiveMax
	} else {
		v.lastSpeech = time.Time{}
	}
	if v.deadline.IsZero() || v.active != active || v.low != low || v.high != high {
		if v.origin.IsZero() {
			v.origin = now
		}
		v.active, v.low, v.high = active, low, high
		v.deadline = v.origin.Add(time.Duration(low+rand.IntN(high-low+1)) * time.Minute)
	}
	return !now.Before(v.deadline)
}
func (v *cadence) reset(now time.Time, g groupSettings) {
	v.origin, v.deadline = now, time.Time{}
	v.due(now, g)
}
func (v *cadence) speak(now time.Time, g groupSettings) {
	v.lastSpeech = now
	v.due(now, g)
}
