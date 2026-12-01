package control

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

// SensorSnapshot is the last valid reading of a sensor — the "lg_*" idea
// from the bash ancestor, persisted so a cache survives daemon restarts,
// not just S3 (tmpfs /run survives resume, daemon restarts keep the file).
type SensorSnapshot struct {
	ValueMc int64     `json:"value_mc"`
	LastOk  time.Time `json:"last_ok"`
}

// State is everything that must survive a daemon restart within the same
// boot: per-channel last written pwm (the hysteresis hold state) and the
// per-sensor last valid reading. Deliberately NOT machine-readable-nice;
// it's a cache, safe to delete at any time (hold resets, fans re-converge
// within one tick — worst case one tick of fan dip).
type State struct {
	Channels map[string]int64          `json:"channels"`
	Sensors  map[string]SensorSnapshot `json:"sensors"`
}

func newState() *State {
	return &State{
		Channels: map[string]int64{},
		Sensors:  map[string]SensorSnapshot{},
	}
}

// loadState reads the state file if present; missing/corrupt file is not
// an error — a fresh State is the correct cold-start answer.
func loadState(path string) *State {
	st := newState()
	raw, err := os.ReadFile(path)
	if err != nil {
		return st
	}
	if err := json.Unmarshal(raw, st); err != nil {
		return newState()
	}
	if st.Channels == nil {
		st.Channels = map[string]int64{}
	}
	if st.Sensors == nil {
		st.Sensors = map[string]SensorSnapshot{}
	}
	return st
}

// saveState persists atomically (tmp+rename) — a torn write on power loss
// must not corrupt the hold state.
func (c *Controller) saveState() error {
	raw, err := json.Marshal(c.state)
	if err != nil {
		return err
	}
	dir := filepath.Dir(c.cfg.StateFile)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".state-*")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(raw)
	cerr := tmp.Close()
	rerr := os.Rename(tmp.Name(), c.cfg.StateFile)
	if werr != nil || cerr != nil || rerr != nil {
		os.Remove(tmp.Name())
	}
	if werr != nil {
		return werr
	}
	if cerr != nil {
		return cerr
	}
	return rerr
}
