package watermeter

import (
	"fmt"
	"time"
)

const (
	meterPollInterval = 20 * time.Millisecond
	minPulseInterval  = 100 * time.Millisecond
	reedStatsInterval = 5 * time.Minute
)

// The zero value waits for an open contact. A switch already closed at
// startup has no known start time and may have been counted before restart.
type reedDetector struct {
	open      bool
	closedAt  time.Time
	lastPulse time.Time
}

// sample emits a pulse immediately on an accepted closure, even if the dial
// stops there. On reopening it reports the observed width, including for
// rejected closures. Keep the monotonic clock until we export timestamps.
func (r *reedDetector) sample(open bool, now time.Time) (pulse bool, closedFor time.Duration) {
	if r.open == open {
		return false, 0
	}
	r.open = open
	if open {
		if r.closedAt.IsZero() {
			return false, 0
		}
		return false, now.Sub(r.closedAt)
	}

	r.closedAt = now
	if !r.lastPulse.IsZero() && now.Sub(r.lastPulse) < minPulseInterval {
		return false, 0
	}
	r.lastPulse = now
	return true, 0
}

// Count pulses on closure and measure accepted widths on reopening. A contact
// can span a reporting boundary, so the two counts may differ.
type reedStats struct {
	pulses, rejected, widths int
	min, total, max          time.Duration
}

func (s *reedStats) addWidth(width time.Duration) {
	if s.widths == 0 || width < s.min {
		s.min = width
	}
	s.max = max(s.max, width)
	s.total += width
	s.widths++
}

func (s *reedStats) flush() string {
	if s.pulses == 0 && s.rejected == 0 && s.widths == 0 {
		return ""
	}
	line := fmt.Sprintf("wm stats: pulses=%d rejected=%d widths=%d", s.pulses, s.rejected, s.widths)
	if s.widths > 0 {
		avg := s.total / time.Duration(s.widths)
		line += fmt.Sprintf(" closed_ms min=%d avg=%d max=%d",
			s.min.Round(time.Millisecond).Milliseconds(),
			avg.Round(time.Millisecond).Milliseconds(),
			s.max.Round(time.Millisecond).Milliseconds())
	}
	*s = reedStats{}
	return line
}
