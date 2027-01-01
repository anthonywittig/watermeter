package watermeter

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func leakPulses(last time.Time, interval, span time.Duration) []time.Time {
	var pulses []time.Time
	for elapsed := time.Duration(0); elapsed <= span; elapsed += interval {
		pulses = append(pulses, last.Add(-elapsed))
	}
	return pulses
}

func TestLeakRules(t *testing.T) {
	now := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	if detectLeak(now, nil).pulses != 0 {
		t.Fatal("silence alone triggered an alert")
	}
	for _, test := range []struct{ gap, span time.Duration }{
		{5 * time.Minute, 2 * time.Hour}, {10 * time.Minute, 6 * time.Hour}, {30 * time.Minute, 18 * time.Hour},
	} {
		t.Run(test.gap.String(), func(t *testing.T) {
			p := leakPulses(now, test.gap, test.span)
			r := detectLeak(now, p)
			if r.gap != test.gap || r.pulses != len(p) || r.start != now.Add(-test.span) || r.last != now {
				t.Fatalf("wrong run at threshold: %+v", r)
			}
			if detectLeak(now.Add(test.gap), p) != r {
				t.Error("expired exactly at the allowed gap")
			}
			if detectLeak(now.Add(test.gap+time.Second), p).pulses != 0 {
				t.Error("didn't expire during silence")
			}
			if detectLeak(now, p[1:]).pulses != 0 {
				t.Error("silence after the last pulse counted toward duration")
			}
			p[len(p)/2] = p[len(p)/2].Add(-time.Second)
			if detectLeak(now, p).pulses != 0 {
				t.Error("ignored a break in the middle of the run")
			}
		})
	}
}

func TestLeakIncident(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	var sent int
	var docs []map[string]any
	m := leakMonitor{
		publish: func(_ context.Context, doc map[string]any) error { docs = append(docs, doc); return nil },
		notify: func(_ context.Context, title, body string) error {
			sent++
			if title != "Possible water leak" || !strings.Contains(body, "2h 0m") || !strings.Contains(body, "2.5 gal") {
				t.Errorf("unexpected alert: %s / %s", title, body)
			}
			return nil
		},
	}
	r := detectLeak(now, leakPulses(now, 5*time.Minute, 2*time.Hour))
	m.update(ctx, r)
	m.update(ctx, r)
	if sent != 1 || len(docs) != 1 || docs[0]["active"] != true || docs[0]["gallons"] != 2.5 || !m.pendingSave {
		t.Fatalf("unexpected initial state: %v, sent %d", docs, sent)
	}
	// Reconstruct with only the durable marker. Even a slower tier that
	// includes the original run must not generate another push.
	m = leakMonitor{notify: m.notify, publish: m.publish, notified: m.notified}
	m.update(ctx, r)
	later := now.Add(4 * time.Hour)
	p := append(leakPulses(later, 10*time.Minute, 4*time.Hour-10*time.Minute), leakPulses(now, 5*time.Minute, 2*time.Hour)...)
	continued := detectLeak(later, p)
	if continued.start != r.start || continued.gap != 10*time.Minute {
		t.Fatalf("wrong tier: %+v", continued)
	}
	m.update(ctx, continued)
	m.update(ctx, leakRun{})
	m.update(ctx, leakRun{})
	if sent != 1 || len(docs) != 4 || docs[3]["active"] != false {
		t.Fatalf("duplicate or stale warning: %d, %v", sent, docs)
	}
	next := later.Add(3 * time.Hour)
	m.update(ctx, detectLeak(next, leakPulses(next, 5*time.Minute, 2*time.Hour)))
	if sent != 2 {
		t.Error("new incident was suppressed")
	}
}

func TestLeakRetries(t *testing.T) {
	now := time.Now()
	r := detectLeak(now, leakPulses(now, time.Minute, 2*time.Hour))
	var pushes, writes int
	m := leakMonitor{
		publish: func(context.Context, map[string]any) error {
			writes++
			if writes == 1 {
				return errors.New("offline")
			}
			return nil
		},
		notify: func(context.Context, string, string) error {
			pushes++
			if pushes == 1 {
				return errors.New("offline")
			}
			return nil
		},
	}
	for i := 0; i < 3; i++ {
		m.update(context.Background(), r)
	}
	if pushes != 2 || writes != 2 || m.notified != now {
		t.Fatalf("pushes=%d writes=%d notified=%s", pushes, writes, m.notified)
	}
}
