// Package config loads and validates the funcontrol YAML configuration.
//
// Design goals, in order:
//   - chips are referenced by NAME, never by hwmonN index (boot enumeration
//     order is not stable across reboots or S3 resume);
//   - strict parsing: unknown keys are a hard error, not a silent ignore;
//   - everything observed on real hardware (nct6775/amdgpu/k10temp, S3
//     wedges, EBUSY pwm writes) is expressible in config, nothing is hidden.
package config

import (
	"bytes"
	"fmt"
	"os"
	"time"

	"gopkg.in/yaml.v3"
)

// Duration wraps time.Duration for YAML parsing ("2s", "500ms", "1m").
type Duration time.Duration

func (d *Duration) UnmarshalYAML(node *yaml.Node) error {
	var s string
	if err := node.Decode(&s); err != nil {
		return err
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", s, err)
	}
	*d = Duration(v)
	return nil
}

func (d Duration) Std() time.Duration { return time.Duration(d) }

// PWMRef points at a sysfs pwm file: hwmon chip name + pwmN number.
type PWMRef struct {
	Chip string `yaml:"chip"`
	PWM  int    `yaml:"pwm"`
}

func (r PWMRef) key() string { return fmt.Sprintf("%s/pwm%d", r.Chip, r.PWM) }

// PWMEnableRef points at a sysfs pwmN_enable file.
type PWMEnableRef struct {
	Chip string `yaml:"chip"`
	PWM  int    `yaml:"pwm"`
}

// Sensor binds a named temperature input.
type Sensor struct {
	Chip string `yaml:"chip"`
	// Temp is the input file name inside the chip dir, e.g. "temp1_input".
	Temp string `yaml:"temp"`
	// PlausibilityMaxMc/PlausibilityMinMc: readings outside
	// (min, max) are treated as a wedged/floating input (the nct6775
	// Super I/O latches dead diode pins at exactly 127°C = 127000 m°C
	// across S3 resume; only a cold power cycle clears it). A sensor
	// failing plausibility is marked absent for that tick — channels
	// keyed on it fall to floors instead of pinning fans at 255.
	// Values are milli-degree Celsius, sysfs-native.
	PlausibilityMinMc *int64 `yaml:"plausibility_min_mc,omitempty"`
	PlausibilityMaxMc *int64 `yaml:"plausibility_max_mc,omitempty"`
	// StaleAfter: how long a cached last-valid reading may substitute
	// for an unreadable input before the sensor is declared absent.
	// Unreadable != implausible: a transient read error falls back to
	// the last valid value (same idea as the old bash loop's lg_* files),
	// but never indefinitely. Default 60s, 0 disables the watchdog.
	StaleAfter Duration `yaml:"stale_after,omitempty"`
}

// Point is one vertex of a piecewise-linear fan curve.
// Accepts both flow style [temp_mc, pwm] and mapping {temp_mc: .., pwm: ..}.
type Point struct {
	TempMc int64
	PWM    int
}

func (p *Point) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.SequenceNode && len(node.Content) == 2 {
		var pair [2]int64
		if err := node.Decode(&pair); err != nil {
			return err
		}
		p.TempMc, p.PWM = pair[0], int(pair[1])
		return nil
	}
	type rawPoint struct {
		TempMc int64 `yaml:"temp_mc"`
		PWM    int   `yaml:"pwm"`
	}
	var r rawPoint
	if err := node.Decode(&r); err != nil {
		return err
	}
	*p = Point(r)
	return nil
}

// Source is one (sensor, curve) pair feeding a channel.
type Source struct {
	Sensor string  `yaml:"sensor"`
	Curve  []Point `yaml:"curve"`
	// HysteresisMc: while the source's sensor is within this band above
	// the curve entry (first point temp), the channel's target may only
	// rise or hold, never drop (Noctua 5°C guidance against the Tctl
	// boost-loop sawtooth pulsing fans). Default 0.
	HysteresisMc int64 `yaml:"hysteresis_mc,omitempty"`
}

// Channel maps sensor state onto one or more pwm outputs.
type Channel struct {
	Name string `yaml:"name"`
	// Combine picks the winner among sources: "max" (default) or "min".
	Combine string `yaml:"combine,omitempty"`
	// Floor is the never-below duty applied after the hold logic, and
	// also the fallback when every source is absent.
	Floor int `yaml:"floor"`
	// Combine outputs: all get the same computed duty.
	Outputs []PWMRef `yaml:"outputs"`
	Sources []Source `yaml:"sources"`
}

// Config is the whole daemon config.
type Config struct {
	Interval  Duration `yaml:"interval"`
	StateFile string   `yaml:"state_file"`
	// OnExit: what to do with outputs on clean shutdown.
	//   "full" (default) — write 255, maximum airflow, safest if the
	//     operator stops the daemon on a hot machine to fix config;
	//   "drop" — write 0 to every channel/manual pwm*_enable, handing
	//     control back to the board firmware (note: on nct6775
	//     pwm_enable=0 means FULL SPEED, not firmware curve);
	//   "none" — leave everything as-is.
	OnExit string `yaml:"on_exit,omitempty"`
	// ManualPWM (optional): pwm outputs put in manual mode (pwmN_enable=1)
	// and re-asserted every tick — S3 resume resets pwmN_enable to 0 on
	// some Super I/O chips. Put every channel output here unless the
	// board keeps the bit set on resume (yours does not, verified).
	ManualPWM []PWMEnableRef    `yaml:"manual_pwm,omitempty"`
	Sensors   map[string]Sensor `yaml:"sensors"`
	Channels  []Channel         `yaml:"channels"`
}

// Load reads and validates a config file.
func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cfg Config
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &cfg, nil
}

func (c *Config) Validate() error {
	if c.Interval == 0 {
		c.Interval = Duration(2 * time.Second)
	}
	if c.Interval < Duration(100*time.Millisecond) {
		return fmt.Errorf("interval %s is too small", c.Interval.Std())
	}
	if c.StateFile == "" {
		c.StateFile = "/run/funcontrol/state.json"
	}
	switch c.OnExit {
	case "":
		c.OnExit = "full"
	case "full", "drop", "none":
	default:
		return fmt.Errorf("on_exit: invalid value %q (want full|drop|none)", c.OnExit)
	}
	if len(c.Sensors) == 0 {
		return fmt.Errorf("no sensors defined")
	}
	if len(c.Channels) == 0 {
		return fmt.Errorf("no channels defined")
	}
	for name, s := range c.Sensors {
		if s.Chip == "" {
			return fmt.Errorf("sensor %q: chip is required", name)
		}
		if s.Temp == "" {
			return fmt.Errorf("sensor %q: temp is required", name)
		}
		if s.StaleAfter == 0 {
			s.StaleAfter = Duration(60 * time.Second)
		}
		if s.PlausibilityMinMc != nil && s.PlausibilityMaxMc != nil &&
			*s.PlausibilityMinMc >= *s.PlausibilityMaxMc {
			return fmt.Errorf("sensor %q: plausibility_min_mc >= plausibility_max_mc", name)
		}
		c.Sensors[name] = s
	}
	seen := map[string]bool{}
	for _, ch := range c.Channels {
		if ch.Name == "" {
			return fmt.Errorf("channel with empty name")
		}
		if seen[ch.Name] {
			return fmt.Errorf("duplicate channel name %q", ch.Name)
		}
		seen[ch.Name] = true
		if len(ch.Outputs) == 0 {
			return fmt.Errorf("channel %q: no outputs", ch.Name)
		}
		if len(ch.Sources) == 0 {
			return fmt.Errorf("channel %q: no sources", ch.Name)
		}
		if ch.Floor < 0 || ch.Floor > 255 {
			return fmt.Errorf("channel %q: floor %d out of range 0..255", ch.Name, ch.Floor)
		}
		switch ch.Combine {
		case "", "max", "min":
		default:
			return fmt.Errorf("channel %q: combine %q (want max|min)", ch.Name, ch.Combine)
		}
		for _, o := range ch.Outputs {
			if o.Chip == "" || o.PWM < 1 {
				return fmt.Errorf("channel %q: bad output %+v", ch.Name, o)
			}
		}
		for i, src := range ch.Sources {
			if _, ok := c.Sensors[src.Sensor]; !ok {
				return fmt.Errorf("channel %q: source %d refers to unknown sensor %q", ch.Name, i, src.Sensor)
			}
			if len(src.Curve) == 0 {
				return fmt.Errorf("channel %q: source %q: empty curve", ch.Name, src.Sensor)
			}
			for j, p := range src.Curve {
				if j > 0 && p.TempMc <= src.Curve[j-1].TempMc {
					return fmt.Errorf("channel %q: source %q: curve temps must be strictly ascending (point %d)", ch.Name, src.Sensor, j)
				}
				if p.PWM < 0 || p.PWM > 255 {
					return fmt.Errorf("channel %q: source %q: pwm %d out of range 0..255 (point %d)", ch.Name, src.Sensor, p.PWM, j)
				}
			}
			if src.HysteresisMc < 0 {
				return fmt.Errorf("channel %q: source %q: negative hysteresis_mc", ch.Name, src.Sensor)
			}
		}
	}
	return nil
}
