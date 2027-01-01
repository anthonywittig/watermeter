package watermeter

import (
	"testing"
	"time"
)

func TestReedDetector(t *testing.T) {
	var detector reedDetector
	start := time.Now()
	const open, closed = true, false
	for _, step := range []struct {
		ms      int
		level   bool
		pulse   bool
		widthMS int
	}{
		{0, closed, false, 0}, // unknown position at startup
		{20, open, false, 0},
		{40, closed, true, 0},
		{60, open, false, 20},
		{80, closed, false, 0}, // bounce, still measure its width
		{120, open, false, 40},
		{140, closed, true, 0}, // exactly 100 ms since last accepted pulse
		{160, closed, false, 0},
		{5000, closed, false, 0}, // no repeat while held
		{5020, open, false, 4880},
		{5040, open, false, 0},
		{5060, closed, true, 0},
	} {
		now := start.Add(time.Duration(step.ms) * time.Millisecond)
		pulse, width := detector.sample(step.level, now)
		if pulse != step.pulse || width != time.Duration(step.widthMS)*time.Millisecond {
			t.Fatalf("at %d ms got pulse=%t width=%v, want pulse=%t width=%d ms",
				step.ms, pulse, width, step.pulse, step.widthMS)
		}
	}
}

func TestReedShortClosures(t *testing.T) {
	// 100 ms closures every 840 ms (~7.1 GPM). Vary alignment with the poll.
	for offset := 0; offset < 20; offset++ {
		var detector reedDetector
		var pulses, widths int
		start := time.Now()
		for elapsed := time.Duration(offset) * time.Millisecond; elapsed < 8400*time.Millisecond; elapsed += meterPollInterval {
			phase := elapsed.Milliseconds() % 840
			open := phase < 50 || phase >= 150
			pulse, width := detector.sample(open, start.Add(elapsed))
			if pulse {
				pulses++
			}
			if width != 0 {
				if width != 100*time.Millisecond {
					t.Fatalf("offset %d ms got width %v", offset, width)
				}
				widths++
			}
		}
		if pulses != 10 || widths != 10 {
			t.Fatalf("offset %d ms got %d pulses and %d widths, want 10 of each", offset, pulses, widths)
		}
	}
}

func TestReedStats(t *testing.T) {
	var stats reedStats
	check := func(want string) {
		t.Helper()
		if got := stats.flush(); got != want {
			t.Fatalf("summary = %q, want %q", got, want)
		}
	}
	check("") // no idle logging
	stats.pulses = 3
	stats.rejected = 1
	stats.addWidth(200 * time.Millisecond)
	stats.addWidth(179 * time.Millisecond)
	stats.addWidth(190 * time.Millisecond)
	check("wm stats: pulses=3 rejected=1 widths=3 closed_ms min=179 avg=190 max=200")
	check("") // counters reset

	// A pulse starts in one window and the contact opens in the next.
	stats.pulses++
	check("wm stats: pulses=1 rejected=0 widths=0")
	stats.addWidth(250 * time.Millisecond)
	check("wm stats: pulses=0 rejected=0 widths=1 closed_ms min=250 avg=250 max=250")
	stats.rejected++
	check("wm stats: pulses=0 rejected=1 widths=0")
}
