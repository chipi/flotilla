package hostcheck

import (
	"fmt"
	"time"
)

// offlineSince is when an intermittent host that is not connected last made contact: such a host is judged as of then, not as
// of now, so a laptop that sleeps does not fail for sleeping. False for any other host, and for one never heard from.
func offlineSince(in Inputs) (time.Time, bool) {
	h := in.Host
	if !in.Intermittent || h.Connected || h.RevokedAt != nil || h.EnrolledAt == nil {
		return time.Time{}, false
	}
	return parseTime(h.LastContact)
}

func (in Inputs) readWithin() time.Duration {
	if in.ReadWithin > 0 {
		return in.ReadWithin
	}
	return DefaultReadWithin
}

func (in Inputs) offlineMax() time.Duration {
	if in.OfflineMax > 0 {
		return in.OfflineMax
	}
	return DefaultOfflineMax
}

// span is a window as the config states it: 7d, 24h, 90m.
func span(d time.Duration) string {
	switch {
	case d >= 48*time.Hour && d%(24*time.Hour) == 0:
		return fmt.Sprintf("%dd", d/(24*time.Hour))
	case d%time.Hour == 0:
		return fmt.Sprintf("%dh", d/time.Hour)
	case d%time.Minute == 0:
		return fmt.Sprintf("%dm", d/time.Minute)
	}
	return d.String()
}
