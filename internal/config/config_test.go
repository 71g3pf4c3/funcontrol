package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// The shipped example must always load and validate — it doubles as the
// reference config in README and the config used on the reference machine.
func TestExampleConfigLoads(t *testing.T) {
	cfg, err := Load(filepath.Join("..", "..", "example", "config.yaml"))
	if err != nil {
		t.Fatalf("example config: %v", err)
	}
	if cfg.Interval != Duration(2*time.Second) {
		t.Errorf("interval = %v", cfg.Interval)
	}
	if cfg.OnExit != "full" {
		t.Errorf("on_exit = %q", cfg.OnExit)
	}
	wantFloors := map[string]int{"cpu-cooler": 65, "top-splitter": 48, "bottom-splitter": 48, "rear": 72}
	if len(cfg.Channels) != len(wantFloors) {
		t.Fatalf("channels = %d, want %d", len(cfg.Channels), len(wantFloors))
	}
	for _, ch := range cfg.Channels {
		if wantFloors[ch.Name] != ch.Floor {
			t.Errorf("channel %s: floor = %d, want %d", ch.Name, ch.Floor, wantFloors[ch.Name])
		}
		if len(ch.Outputs) == 0 || len(ch.Sources) == 0 {
			t.Errorf("channel %s: empty outputs/sources", ch.Name)
		}
	}
}

func TestDurationYAML(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cfg.yaml")
	// minimal valid config: defaults applied (interval 2s)
	os.WriteFile(path, []byte("sensors:\n  a: {chip: c, temp: t}\nchannels:\n  - name: x\n    floor: 0\n    outputs: [{chip: c, pwm: 1}]\n    sources: [{sensor: a, curve: [[1, 10]]}]\n"), 0o644)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Interval != Duration(2*time.Second) {
		t.Fatalf("default interval = %v, want 2s", cfg.Interval)
	}
	// explicit interval override
	os.WriteFile(path, []byte("interval: 500ms\nsensors:\n  a: {chip: c, temp: t}\nchannels:\n  - name: x\n    floor: 0\n    outputs: [{chip: c, pwm: 1}]\n    sources: [{sensor: a, curve: [[1, 10]]}]\n"), 0o644)
	cfg, err = Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Interval != Duration(500*time.Millisecond) {
		t.Fatalf("interval = %v, want 500ms", cfg.Interval)
	}
	// garbage duration
	os.WriteFile(path, []byte("interval: nonsense\n"), 0o644)
	if _, err := Load(path); err == nil {
		t.Fatal("invalid duration string must fail")
	}
}

func TestValidateRejectsGarbage(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name, yaml string
	}{
		{"unknown key", "interval: 2s\nbogus: 1\nsensors: {}"},
		{"no sensors", "channels: []\n"},
		{"unknown sensor ref", "sensors:\n  a: {chip: c, temp: t}\nchannels:\n  - name: x\n    floor: 0\n    outputs: [{chip: c, pwm: 1}]\n    sources: [{sensor: nope, curve: [[1, 10]]}]"},
		{"bad pwm range", "sensors:\n  a: {chip: c, temp: t}\nchannels:\n  - name: x\n    floor: 0\n    outputs: [{chip: c, pwm: 1}]\n    sources: [{sensor: a, curve: [[1, 300]]}]"},
		{"descending temps", "sensors:\n  a: {chip: c, temp: t}\nchannels:\n  - name: x\n    floor: 0\n    outputs: [{chip: c, pwm: 1}]\n    sources: [{sensor: a, curve: [[80, 10], [70, 20]]}]"},
		{"bad on_exit", "on_exit: maybe\n"},
		{"no outputs", "sensors:\n  a: {chip: c, temp: t}\nchannels:\n  - name: x\n    floor: 0\n    sources: [{sensor: a, curve: [[1, 10]]}]"},
	}
	for _, c := range cases {
		path := filepath.Join(dir, "cfg.yaml")
		if err := os.WriteFile(path, []byte(c.yaml), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(path); err == nil {
			t.Errorf("%s: expected error", c.name)
		}
	}
}
