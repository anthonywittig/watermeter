package watermeter

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"sync"
	"time"

	"cloud.google.com/go/firestore"
)

var leakRules = [...]struct {
	gap, span time.Duration
}{
	{5 * time.Minute, 2 * time.Hour},
	{10 * time.Minute, 6 * time.Hour},
	{30 * time.Minute, 18 * time.Hour},
}

type leakRun struct {
	start, last time.Time
	pulses      int
	gap         time.Duration
}

// Evaluate newest first. Silence can expire a run but cannot extend its
// measured duration. Prefer the longest qualifying run when tiers overlap.
func detectLeak(now time.Time, pulses []time.Time) leakRun {
	var best leakRun
	for _, rule := range leakRules {
		newer := now
		for i, t := range pulses {
			if newer.Sub(t) > rule.gap {
				break
			}
			newer = t
			if i+1 > best.pulses && pulses[0].Sub(t) >= rule.span {
				best = leakRun{start: t, last: pulses[0], pulses: i + 1, gap: rule.gap}
			}
		}
	}
	return best
}

// Read the current run from the indexed UTC pulse log, including on startup.
// Stop at the first gap that breaks every rule. Page by time so multi-day
// incidents retain their true start and volume as the window advances.
func currentLeak(ctx context.Context, db *sql.DB, now time.Time) (leakRun, error) {
	var pulses []time.Time
	maxGap := leakRules[len(leakRules)-1].gap
	newer := now
	// Most checks end within the first hour. Fetch older days only when
	// that first window looks continuous.
	window := time.Hour
	for end := now; ; {
		start := end.Add(-window)
		rows, err := db.QueryContext(ctx, `select recorded_at from meter
			where recorded_at >= $1 and recorded_at < $2 order by recorded_at desc`, start, end)
		if err != nil {
			return leakRun{}, err
		}
		for rows.Next() {
			var t time.Time
			if err := rows.Scan(&t); err != nil {
				rows.Close()
				return leakRun{}, err
			}
			if newer.Sub(t) > maxGap {
				break
			}
			pulses = append(pulses, t)
			newer = t
		}
		if err := rows.Close(); err != nil {
			return leakRun{}, err
		}
		if err := rows.Err(); err != nil {
			return leakRun{}, err
		}
		if newer.Sub(start) > maxGap {
			return detectLeak(now, pulses), nil
		}
		end = start
		window = 24 * time.Hour
	}
}

func (r leakRun) fields() map[string]any {
	if r.pulses == 0 {
		return map[string]any{"active": false}
	}
	return map[string]any{
		"active":      true,
		"startedAt":   r.start,
		"lastPulseAt": r.last,
		"gapMinutes":  int(r.gap / time.Minute),
		"gallons":     float64(r.pulses) / 10,
	}
}

func (r leakRun) message() string {
	minutes := int(r.last.Sub(r.start) / time.Minute)
	return fmt.Sprintf("No gap over %d min for %dh %dm. Metered use: %.1f gal. Check for running water.",
		int(r.gap/time.Minute), minutes/60, minutes%60, float64(r.pulses)/10)
}

// One timestamp suffices for deduplication: any qualifying run containing
// the last alerted pulse belongs to the same incident, even across tiers.
type leakMonitor struct {
	db          *sql.DB
	publish     func(context.Context, map[string]any) error
	notify      func(context.Context, string, string) error
	published   *leakRun
	notified    time.Time
	pendingSave bool
}

func (m *leakMonitor) update(ctx context.Context, r leakRun) {
	if m.published == nil || *m.published != r {
		if err := m.publish(ctx, r.fields()); err != nil {
			m.published = nil // A timed-out write may still have reached the server.
			log.Printf("leak monitor: publish: %v", err)
		} else {
			m.published = &r
		}
	}
	if r.pulses > 0 && r.start.After(m.notified) {
		if err := m.notify(ctx, "Possible water leak", r.message()); err != nil {
			log.Printf("leak monitor: notify: %v", err)
			return
		}
		m.notified = r.last
		m.pendingSave = true
	}
}

func (m *leakMonitor) check(ctx context.Context) error {
	now := time.Now().UTC()
	r, err := currentLeak(ctx, m.db, now)
	if err != nil {
		return err
	}
	m.update(ctx, r)
	if m.pendingSave {
		_, err = m.db.ExecContext(ctx, `insert into leak_monitor (id, notified_through) values (1, $1)
			on conflict (id) do update set notified_through = excluded.notified_through`, m.notified)
		if err == nil {
			m.pendingSave = false
		}
	}
	return err
}

// The leak monitor is advisory only. It never takes a valve reference and
// runs independently of GPIO sampling and the high-flow shutoff.
func StartLeakMonitor(ctx context.Context, wg *sync.WaitGroup, db *sql.DB, fs *firestore.Client, notifier *PushNotifier) {
	doc := fs.Collection("usage").Doc("leak")
	m := leakMonitor{
		db:     db,
		notify: notifier.NotifyLeak,
		publish: func(ctx context.Context, fields map[string]any) error {
			_, err := doc.Set(ctx, fields)
			return err
		},
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		tick := time.NewTicker(time.Minute)
		defer tick.Stop()
		ready := false
		for {
			checkCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
			if !ready {
				if err := m.load(checkCtx); err != nil {
					log.Printf("leak monitor: load: %v", err)
				} else {
					ready = true
					log.Print("leak monitor: started (alerts only)")
				}
			}
			if ready {
				if err := m.check(checkCtx); err != nil {
					log.Printf("leak monitor: check: %v", err)
				}
			}
			cancel()
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
		}
	}()
}

func (m *leakMonitor) load(ctx context.Context) error {
	var exists bool
	if err := m.db.QueryRowContext(ctx, "select to_regclass('leak_monitor') is not null").Scan(&exists); err != nil {
		return err
	}
	if !exists {
		if _, err := m.db.ExecContext(ctx, `create table if not exists leak_monitor (
			id smallint primary key check (id = 1), notified_through timestamp not null)`); err != nil {
			return err
		}
	}
	err := m.db.QueryRowContext(ctx, "select notified_through from leak_monitor where id = 1").Scan(&m.notified)
	if err == sql.ErrNoRows {
		return nil
	}
	return err
}
