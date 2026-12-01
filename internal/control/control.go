// Package control: the tick loop. One tick =
// re-assert manual mode -> read sensors -> per-channel curve/hold/floor ->
// write pwm (EBUSY-tolerant) -> persist state.
package control

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/71g3pf4c3/funcontrol/internal/config"
	"github.com/71g3pf4c3/funcontrol/internal/hwmon"
)

// Controller holds the loop state.
type Controller struct {
	cfg   *config.Config
	sys   *hwmon.Sys
	log   *slog.Logger
	chips map[string]string // chip name -> hwmon dir, resolved by name

	state *State
	// in-memory, not persisted:
	implausible map[string]bool   // sensor name -> currently implausible (log once per episode)
	writeFail   map[string]uint64 // "chip/pwmN" -> consecutive tick write failures
}

func New(cfg *config.Config, sys *hwmon.Sys, log *slog.Logger) *Controller {
	return &Controller{
		cfg:         cfg,
		sys:         sys,
		log:         log,
		state:       loadState(cfg.StateFile),
		implausible: map[string]bool{},
		writeFail:   map[string]uint64{},
	}
}

// NeededChips is the set of chip names this config references.
func (c *Controller) NeededChips() []string {
	set := map[string]bool{}
	for _, s := range c.cfg.Sensors {
		set[s.Chip] = true
	}
	for _, m := range c.cfg.ManualPWM {
		set[m.Chip] = true
	}
	for _, ch := range c.cfg.Channels {
		for _, o := range ch.Outputs {
			set[o.Chip] = true
		}
	}
	var out []string
	for name := range set {
		out = append(out, name)
	}
	return out
}

// Resolve discovered chips; waits until every needed chip is up. deadline
// <= 0 means wait forever — a systemd restart loop is worse than waiting.
// Called once at start; chips normally appear before this returns, but
// e.g. amdgpu binds late.
func (c *Controller) Resolve(deadline time.Duration) error {
	start := time.Now()
	var lastMissing string
	for {
		chips, err := c.sys.Discover()
		if err == nil {
			missing := make([]string, 0, 4)
			for _, need := range c.NeededChips() {
				if _, ok := chips[need]; !ok {
					missing = append(missing, need)
				}
			}
			if len(missing) == 0 {
				c.chips = chips
				c.log.Info("hwmon chips resolved", "chips", len(chips))
				return nil
			}
			if fmt.Sprint(missing) != lastMissing {
				c.log.Warn("waiting for hwmon chips", "missing", missing)
				lastMissing = fmt.Sprint(missing)
			}
		}
		if deadline > 0 && time.Since(start) > deadline {
			return fmt.Errorf("hwmon chips did not appear within %s", deadline)
		}
		time.Sleep(time.Second)
	}
}

// reading is one sensor's state at tick time.
type reading struct {
	mc        int64 // milli-°C
	present   bool  // fresh or fresh-enough cached value
	fromCache bool
}

// readSensor: fresh read -> plausibility -> last-valid cache -> absent.
// Implausible (e.g. nct6775 SYSTIN latched at 127°C after S3) is NOT the
// same as unreadable: implausible is rejected at once (absent), unreadable
// falls back to cache until stale_after expires.
func (c *Controller) readSensor(name string, now time.Time) reading {
	s := c.cfg.Sensors[name]
	dir, ok := c.chips[s.Chip]
	if !ok {
		return reading{}
	}
	v, err := hwmon.ReadInt(dir, s.Temp)
	if err == nil {
		if s.PlausibilityMaxMc != nil && v >= *s.PlausibilityMaxMc {
			if !c.implausible[name] {
				c.log.Error("sensor reading implausible, marking sensor absent until it recovers",
					"sensor", name, "value_mc", v, "reason", "out of plausibility window")
				c.implausible[name] = true
			}
			return reading{}
		}
		if s.PlausibilityMinMc != nil && v <= *s.PlausibilityMinMc {
			if !c.implausible[name] {
				c.log.Error("sensor reading implausible, marking sensor absent until it recovers",
					"sensor", name, "value_mc", v, "reason", "out of plausibility window")
				c.implausible[name] = true
			}
			return reading{}
		}
		if c.implausible[name] {
			c.log.Info("sensor recovered", "sensor", name, "value_mc", v)
			c.implausible[name] = false
		}
		c.state.Sensors[name] = SensorSnapshot{ValueMc: v, LastOk: now}
		return reading{mc: v, present: true}
	}
	// unreadable: last-valid cache, bounded by stale_after
	if snap, ok := c.state.Sensors[name]; ok {
		staleAfter := c.cfg.Sensors[name].StaleAfter.Std()
		if staleAfter == 0 || now.Sub(snap.LastOk) < staleAfter {
			return reading{mc: snap.ValueMc, present: true, fromCache: true}
		}
	}
	if !c.implausible[name] {
		c.log.Warn("sensor unreadable and no fresh cache, treating as absent",
			"sensor", name, "err", err)
		c.implausible[name] = true
	}
	return reading{}
}

// applyManual re-asserts pwmN_enable=1. S3 resume resets the bit to 0
// (= full-on on nct6775) while the daemon keeps running — so every tick,
// read first, write only on drift. Idempotent and cheap.
func (c *Controller) applyManual() {
	for _, m := range c.cfg.ManualPWM {
		dir, ok := c.chips[m.Chip]
		if !ok {
			continue
		}
		if err := hwmon.WriteIntIfChanged(dir, fmt.Sprintf("pwm%d_enable", m.PWM), 1); err != nil {
			c.log.Warn("pwmN_enable re-assert failed", "chip", m.Chip, "pwm", m.PWM, "err", err)
		}
	}
}

// evalChannel: curve per source, combine, hysteresis hold, floor.
// Returns target and the per-source readings for logging.
func (c *Controller) evalChannel(ch config.Channel, readings map[string]reading) (int64, []string) {
	var (
		target      int64
		computed    bool
		holdBlocked bool
		detail      []string
	)
	for _, src := range ch.Sources {
		r := readings[src.Sensor]
		if !r.present {
			detail = append(detail, fmt.Sprintf("%s=absent", src.Sensor))
			continue
		}
		pwm := int64(evalCurve(src.Curve, r.mc))
		entry := src.Curve[0].TempMc
		detail = append(detail, fmt.Sprintf("%s=%dmC->%d(entry=%d)", src.Sensor, r.mc, pwm, entry))
		if !computed {
			target = pwm
			computed = true
		} else {
			switch ch.Combine {
			case "min":
				if pwm < target {
					target = pwm
				}
			default: // max
				if pwm > target {
					target = pwm
				}
			}
		}
		// hold: while the sensor is within hysteresis above the curve
		// entry, outputs may only rise or hold — never drop. This kills
		// the boost-loop sawtooth pulsing without a direction state
		// machine: the direction state IS the sensor value.
		if src.HysteresisMc > 0 && r.mc >= entry+src.HysteresisMc {
			holdBlocked = true
		}
	}
	if !computed {
		// every source absent: floor, and do not treat it as hold
		target = int64(ch.Floor)
		detail = append(detail, "all-sources-absent->floor")
	} else if last, ok := c.state.Channels[ch.Name]; ok && target < last && holdBlocked {
		detail = append(detail, fmt.Sprintf("hold(last=%d,blocked)", last))
		target = last
	}
	if target < int64(ch.Floor) {
		target = int64(ch.Floor)
	}
	return target, detail
}

// Tick runs one full control pass.
func (c *Controller) Tick() {
	c.applyManual()
	now := time.Now()
	readings := make(map[string]reading, len(c.cfg.Sensors))
	for name := range c.cfg.Sensors {
		readings[name] = c.readSensor(name, now)
	}
	for _, ch := range c.cfg.Channels {
		target, detail := c.evalChannel(ch, readings)
		for _, out := range ch.Outputs {
			c.writeOutput(out, target)
		}
		c.state.Channels[ch.Name] = target
		c.log.Debug("channel evaluated",
			"channel", ch.Name, "target", target, "detail", fmt.Sprint(detail))
	}
	if err := c.saveState(); err != nil {
		c.log.Warn("state save failed (non-fatal, next tick retries)", "err", err)
	}
}

// writeOutput with EBUSY tolerance and once-per-episode logging:
// a wedged Super I/O can reject every pwm write for an hour+ after a bad
// S3 resume — the bash ancestor logged 7512 consecutive EBUSYes and lived;
// dying there (like lm-sensors fancontrol does) reverts 4 case fans to the
// board's full-speed default.
func (c *Controller) writeOutput(out config.PWMRef, target int64) {
	dir, ok := c.chips[out.Chip]
	if !ok {
		return
	}
	key := fmt.Sprintf("%s/pwm%d", out.Chip, out.PWM)
	err := hwmon.WriteInt(dir, fmt.Sprintf("pwm%d", out.PWM), target)
	if err == nil {
		if c.writeFail[key] > 0 {
			c.log.Info("pwm write recovered", "output", key, "after_ticks", c.writeFail[key])
			c.writeFail[key] = 0
		}
		return
	}
	c.writeFail[key]++
	if hwmon.IsBusy(err) {
		if c.writeFail[key] == 1 {
			c.log.Warn("pwm write busy (S3 resume wedge?), retrying next tick",
				"output", key, "target", target)
		}
		return
	}
	// non-busy errors are louder: log rate-limited every 100 ticks
	if c.writeFail[key] == 1 || c.writeFail[key]%100 == 0 {
		c.log.Error("pwm write failed", "output", key, "err", err, "consecutive_ticks", c.writeFail[key])
	}
}

// OnExit implements cfg.OnExit on clean shutdown.
func (c *Controller) OnExit() {
	switch c.cfg.OnExit {
	case "none":
		return
	case "drop":
		for _, m := range c.cfg.ManualPWM {
			if dir, ok := c.chips[m.Chip]; ok {
				_ = hwmon.WriteInt(dir, fmt.Sprintf("pwm%d_enable", m.PWM), 0)
			}
		}
		c.log.Info("exit: manual mode dropped, board firmware in control")
	default: // "full"
		for _, ch := range c.cfg.Channels {
			for _, o := range ch.Outputs {
				if dir, ok := c.chips[o.Chip]; ok {
					_ = hwmon.WriteInt(dir, fmt.Sprintf("pwm%d", o.PWM), 255)
				}
			}
		}
		c.log.Info("exit: outputs set to full speed")
	}
}

// Report is the -once output: what the controller believes right now.
type Report struct {
	Time     time.Time                 `json:"time"`
	Channels map[string]int64          `json:"channels"` // last written pwm target
	Sensors  map[string]SensorSnapshot `json:"sensors"`  // last valid readings
}

func (c *Controller) Report() *Report {
	return &Report{
		Time:     time.Now(),
		Channels: c.state.Channels,
		Sensors:  c.state.Sensors,
	}
}

// Run is the main loop; returns when ctx is done. First tick immediate.
func (c *Controller) Run(ctx context.Context) error {
	c.Tick()
	ticker := time.NewTicker(c.cfg.Interval.Std())
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			c.Tick()
		}
	}
}

// evalCurve is the piecewise-linear curve. Flat extrapolation outside the
// first/last point (below entry = entry pwm = the bash ancestor's floor
// semantics; above the last point = last pwm, usually 255). Exposed for tests.
func evalCurve(points []config.Point, tMc int64) int {
	if tMc <= points[0].TempMc {
		return points[0].PWM
	}
	n := len(points)
	last := points[n-1]
	if tMc >= last.TempMc {
		return last.PWM
	}
	for i := 1; i < n; i++ {
		p0, p1 := points[i-1], points[i]
		if tMc >= p0.TempMc && tMc < p1.TempMc {
			span := p1.TempMc - p0.TempMc
			delta := int64(p1.PWM-p0.PWM) * (tMc - p0.TempMc) / span
			return p0.PWM + int(delta)
		}
	}
	return last.PWM
}
