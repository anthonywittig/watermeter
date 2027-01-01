package watermeter

import (
	"context"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/anthonywittig/watermeter/watermeter/iot"
	"github.com/stianeikeland/go-rpio"
)

func StartHardware(ctx context.Context, wg *sync.WaitGroup) (chan time.Time, *iot.Valve, error) {
	// Uses BCM addresses.
	led := rpio.Pin(17)
	meter := rpio.Pin(18)
	valveOpen := rpio.Pin(19)
	valveClose := rpio.Pin(26)

	if err := rpio.Open(); err != nil {
		return nil, nil, fmt.Errorf("error opening rpio: %w", err)
	}

	led.Output()

	meter.Input()
	meter.PullUp()

	valve, err := iot.NewValve(valveOpen, valveClose)
	if err != nil {
		return nil, nil, fmt.Errorf("error setting up valve: %w", err)
	}

	fmt.Println("after initial valve settings")

	pulse := make(chan time.Time, 50)
	wg.Add(1)

	// GPIO config has been observed to get partially reset while the process
	// runs (pin modes back to input, pull-ups cleared) — cause unknown, likely
	// an electrical/firmware upset. Re-asserting our config is a cheap,
	// idempotent register write, so do it periodically to self-heal — but log
	// any drift found first, so upsets leave a trail instead of being
	// silently repaired.
	const reassertEvery = 60 * time.Second
	expectedModes := map[uint8]string{
		uint8(led): "OUT", uint8(meter): "IN", uint8(valveOpen): "OUT", uint8(valveClose): "OUT",
	}
	regs, err := openGPIORegs()
	if err != nil {
		log.Printf("gpio drift detection unavailable (reassert still active): %v", err)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		tick := time.NewTicker(reassertEvery)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				if regs != nil {
					if drift := gpioModeDrift(regs, expectedModes); drift != "" {
						log.Printf("gpio config drift detected (repairing): %s", drift)
					}
				}
				meter.Input()
				meter.PullUp()
				led.Output()
				// Valve pins are re-asserted under the valve's lock so we
				// can't fight an in-progress actuation.
				valve.Reassert()
			}
		}
	}()

	go func() {
		defer wg.Done()

		fmt.Printf("wm meter poll=%s min_pulse_interval=%s stats_interval=%s\n",
			meterPollInterval, minPulseInterval, reedStatsInterval)
		ticker := time.NewTicker(meterPollInterval)
		defer ticker.Stop()
		statsTicker := time.NewTicker(reedStatsInterval)
		defer statsTicker.Stop()
		var detector reedDetector
		var stats reedStats
		droppedPulses := 0
		for {
			select {
			case <-ctx.Done():
				fmt.Println("shutting down hardware")
				close(pulse)
				return
			case <-statsTicker.C:
				if line := stats.flush(); line != "" {
					fmt.Println(line)
				}
			case <-ticker.C:
				// look at https://github.com/stianeikeland/go-rpio/issues/46#issuecomment-524267649
				open := meter.Read() == rpio.High
				now := time.Now()
				count, closedFor := detector.sample(open, now)
				if closedFor > 0 {
					if detector.closedAt.Equal(detector.lastPulse) {
						stats.addWidth(closedFor)
					} else {
						stats.rejected++
						fmt.Printf("wm reed closed_at=%s closed_ms=%d accepted=false\n",
							detector.closedAt.UTC().Format(time.RFC3339Nano),
							closedFor.Round(time.Millisecond).Milliseconds())
					}
				}
				if count {
					stats.pulses++
					fmt.Printf("wm pulse @ %s\n", now.UTC().Format(time.RFC3339Nano))
					// Never block the detector on a slow consumer: dropping a
					// pulse loses 0.1 gal of history; blocking here would stop
					// pulse detection entirely.
					select {
					case pulse <- now.UTC():
					default:
						droppedPulses++
						fmt.Printf("pulse channel full, dropped pulse (%d dropped total)\n", droppedPulses)
					}
					led.Toggle()
				}
			}
		}
	}()

	return pulse, valve, nil
}
