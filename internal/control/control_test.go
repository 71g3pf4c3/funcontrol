package control

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/71g3pf4c3/funcontrol/internal/config"
	"github.com/71g3pf4c3/funcontrol/internal/hwmon"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func mc(t int64) int64 { return t * 1000 }

func newTestController(t *testing.T, cfg *config.Config) *Controller {
	t.Helper()
	return New(cfg, &hwmon.Sys{Root: t.TempDir()}, testLogger())
}

func basicCfg() *config.Config {
	return &config.Config{
		Interval:  config.Duration(2 * time.Second),
		StateFile: "/dev/null",
		OnExit:    "none",
		Sensors: map[string]config.Sensor{
			"tctl":   {Chip: "k10temp", Temp: "temp1_input"},
			"systin": {Chip: "nct6799", Temp: "temp1_input"},
		},
		Channels: []config.Channel{{
			Name:    "rear",
			Combine: "max",
			Floor:   72,
			Outputs: []config.PWMRef{{Chip: "nct6799", PWM: 1}},
			Sources: []config.Source{
				{Sensor: "tctl", Curve: []config.Point{{TempMc: 70000, PWM: 80}, {TempMc: 90000, PWM: 255}}, HysteresisMc: 5000},
				{Sensor: "systin", Curve: []config.Point{{TempMc: 58000, PWM: 72}, {TempMc: 90000, PWM: 255}}, HysteresisMc: 5000},
			},
		}},
	}
}

func TestEvalCurve(t *testing.T) {
	pts := []config.Point{{TempMc: 70000, PWM: 65}, {TempMc: 90000, PWM: 255}}
	cases := []struct {
		in   int64
		want int
	}{
		{0, 65},      // below entry -> entry pwm (floor semantics)
		{69999, 65},  // just below entry
		{70000, 65},  // at entry
		{80000, 160}, // midpoint: (255-65)/2 + 65 = 160
		{90000, 255}, // at exit
		{95000, 255}, // above exit -> last pwm
	}
	for _, c := range cases {
		if got := evalCurve(pts, c.in); got != c.want {
			t.Errorf("evalCurve(%d) = %d, want %d", c.in, got, c.want)
		}
	}
	// rounding: 70001 -> 65 + 190/20000 truncates to 65; 71000 -> 65 + 190*1000/20000 = 74
	if got := evalCurve(pts, 70001); got != 65 {
		t.Errorf("evalCurve(70001) = %d, want 65 (truncation)", got)
	}
	if got := evalCurve(pts, 71000); got != 74 {
		t.Errorf("evalCurve(71000) = %d, want 74", got)
	}
}

func TestHoldHysteresis(t *testing.T) {
	c := newTestController(t, basicCfg())

	// tctl 60C -> 80 pwm; Systin 68C -> (68-58)*183/32+72 = 129 pwm.
	// max = 129. Last written was 200; Systin 68 >= entry+5 (63) -> hold 200.
	c.state.Channels["rear"] = 200
	r := map[string]reading{
		"tctl":   {mc(60), true, false},
		"systin": {mc(68), true, false},
	}
	target, detail := c.evalChannel(c.cfg.Channels[0], r)
	if target != 200 {
		t.Fatalf("hold within band: got %d, want 200 (detail %v)", target, detail)
	}

	// sensors fully let go: tctl 50 (<75), systin 56 (<63) -> drop allowed
	r["tctl"] = reading{mc(50), true, false}
	r["systin"] = reading{mc(56), true, false}
	target, _ = c.evalChannel(c.cfg.Channels[0], r)
	if target != 80 {
		t.Fatalf("drop after let-go: got %d, want 80 (tctl curve only, floor 72 < 80)", target)
	}

	// floor clamps the max-of-curves result: cold sensors still sit at
	// each curve's entry pwm (bash parity: rear idle = 80, the tctl
	// curve's floor arg — the 72 floor only matters when BOTH sources
	// are absent)
	r["tctl"] = reading{mc(40), true, false}
	r["systin"] = reading{mc(50), true, false}
	target, _ = c.evalChannel(c.cfg.Channels[0], r)
	if target != 80 {
		t.Fatalf("cold max-of-curves: got %d, want 80", target)
	}

	// one sensor wedged (absent): the other still defends
	r["tctl"] = reading{mc(60), true, false}
	r["systin"] = reading{}
	target, _ = c.evalChannel(c.cfg.Channels[0], r)
	if target != 80 {
		t.Fatalf("single-source fallback: got %d, want 80", target)
	}

	// every source absent -> floor
	r["tctl"] = reading{}
	target, _ = c.evalChannel(c.cfg.Channels[0], r)
	if target != 72 {
		t.Fatalf("all absent: got %d, want floor 72", target)
	}
}

// The S3 wedge on real hardware: nct6775 external diode latches at exactly
// 127.0°C. Plausibility must mark the sensor absent within one tick.
// mkChip builds a fake sysfs hwmon tree: <root>/hwmon0/name contains the
// chip name, sensor files live next to it — mirroring Discover()'s glob.
func mkChip(t *testing.T, root, name string) string {
	t.Helper()
	dir := filepath.Join(root, "hwmon0")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "name"), []byte(name+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestSensorWedgeLatched127(t *testing.T) {
	root := t.TempDir()
	dir := mkChip(t, root, "nct6799")
	if err := hwmon.WriteInt(dir, "temp1_input", 127000); err != nil {
		t.Fatal(err)
	}

	var plaus int64 = 115000
	cfg := &config.Config{
		Interval:  config.Duration(2 * time.Second),
		StateFile: "/dev/null",
		OnExit:    "none",
		Sensors: map[string]config.Sensor{
			"systin": {Chip: "nct6799", Temp: "temp1_input", PlausibilityMaxMc: &plaus},
		},
		Channels: []config.Channel{},
	}
	c := New(cfg, &hwmon.Sys{Root: root}, testLogger())
	if err := c.Resolve(0); err != nil {
		t.Fatalf("resolve: %v", err)
	}

	now := time.Now()
	if r := c.readSensor("systin", now); r.present {
		t.Fatalf("127000 must be implausible, got present=%v", r)
	}

	// recovery: a sane reading un-marks the sensor
	if err := hwmon.WriteInt(dir, "temp1_input", 52000); err != nil {
		t.Fatal(err)
	}
	if r := c.readSensor("systin", now.Add(time.Second)); !r.present || r.mc != 52000 {
		t.Fatalf("sensor must recover, got %+v", r)
	}
}

// Unreadable != implausible: read errors fall back to the last valid
// cache until stale_after expires.
func TestSensorUnreadableFallsBackToCache(t *testing.T) {
	root := t.TempDir()
	dir := mkChip(t, root, "nct6799")
	hwmon.WriteInt(dir, "temp1_input", 55000)

	cfg := &config.Config{
		Interval:  config.Duration(2 * time.Second),
		StateFile: "/dev/null",
		OnExit:    "none",
		Sensors: map[string]config.Sensor{
			"systin": {Chip: "nct6799", Temp: "temp1_input", StaleAfter: config.Duration(10 * time.Second)},
		},
		Channels: []config.Channel{},
	}
	c := New(cfg, &hwmon.Sys{Root: root}, testLogger())
	if err := c.Resolve(0); err != nil {
		t.Fatal(err)
	}

	t0 := time.Now()
	if r := c.readSensor("systin", t0); !r.present || r.fromCache {
		t.Fatalf("fresh read expected, got %+v", r)
	}
	if err := os.Remove(filepath.Join(dir, "temp1_input")); err != nil {
		t.Fatal(err)
	}
	if r := c.readSensor("systin", t0.Add(5*time.Second)); !r.present || !r.fromCache {
		t.Fatalf("cache fallback expected, got %+v", r)
	}
	if r := c.readSensor("systin", t0.Add(11*time.Second)); r.present {
		t.Fatalf("stale cache must expire, got %+v", r)
	}
}
