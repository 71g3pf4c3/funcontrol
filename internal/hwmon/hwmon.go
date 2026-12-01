// Package hwmon resolves sysfs hwmon chips by NAME and does raw int IO.
//
// The whole point of resolving by name every (re)start: /sys/class/hwmon
// enumeration order is not stable (verified on the reference machine:
// amdgpu 1->2, nct6799 2->3, k10temp 3->4 across boots), and lm-sensors
// fancontrol dies on literal hwmonN paths whenever it shifts.
package hwmon

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
)

// Sys is a thin wrapper over a hwmon root (overridable for tests).
type Sys struct {
	Root string
}

func New() *Sys { return &Sys{Root: "/sys/class/hwmon"} }

// IsBusy reports whether an error is a transient sysfs write rejection
// (EBUSY/EAGAIN) — the nct6775 returns EBUSY for a while after S3 resume
// while the Super I/O is wedged; callers must NOT die on this, just retry
// on the next tick.
func IsBusy(err error) bool {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return errno == syscall.EBUSY || errno == syscall.EAGAIN
	}
	return false
}

// Discover returns chip name -> absolute hwmon dir. Re-run any time; cheap.
// Discover returns chip name -> absolute hwmon dir. Re-run any time; cheap.
//
// Duplicate names are NOT an error: machines routinely have several chips
// with one name (verified: spd5118 per DDR5 DIMM; nvme per drive; amdgpu
// per card). The first dir in sorted order wins, deterministically —
// well-defined, and good enough for any chip a fan config targets
// (superio/EC chips are unique on the LPC bus). Callers that care about
// multi-instance chips use Probe(), which lists every dir.
func (s *Sys) Discover() (map[string]string, error) {
	dirs, err := filepath.Glob(filepath.Join(s.Root, "hwmon*"))
	if err != nil {
		return nil, err
	}
	sort.Strings(dirs)
	out := map[string]string{}
	for _, d := range dirs {
		raw, err := os.ReadFile(filepath.Join(d, "name"))
		if err != nil {
			continue
		}
		name := strings.TrimSpace(string(raw))
		if name == "" {
			continue
		}
		if _, dup := out[name]; !dup {
			out[name] = d
		}
	}
	return out, nil
}

// ReadInt reads <dir>/<file> as a trimmed integer (sysfs convention).
func ReadInt(dir, file string) (int64, error) {
	raw, err := os.ReadFile(filepath.Join(dir, file))
	if err != nil {
		return 0, err
	}
	v, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s/%s: %w", dir, file, err)
	}
	return v, nil
}

// WriteInt writes v to <dir>/<file>.
func WriteInt(dir, file string, v int64) error {
	return os.WriteFile(filepath.Join(dir, file), []byte(strconv.FormatInt(v, 10)), 0o644)
}

// WriteIntIfChanged writes only when the current content differs —
// re-asserting pwmN_enable=1 every tick then costs one read, not a write
// (pwm writes on some chips reset internal smoothing; avoids logspam too).
func WriteIntIfChanged(dir, file string, v int64) error {
	cur, err := ReadInt(dir, file)
	if err == nil && cur == v {
		return nil
	}
	return WriteInt(dir, file, v)
}

// ChipInfo is one entry of Probe output.
type ChipInfo struct {
	Name  string   `json:"name"`
	Dir   string   `json:"dir"`
	Temps []string `json:"temps,omitempty"`
	PWMs  []string `json:"pwms,omitempty"`
	Fans  []string `json:"fans,omitempty"`
}

// Probe lists every discovered chip with its pwm/temp/fan input files —
// the first thing to run on a new machine before writing config.
func (s *Sys) Probe() ([]ChipInfo, error) {
	chips, err := s.Discover()
	if err != nil {
		return nil, err
	}
	var out []ChipInfo
	for name, dir := range chips {
		ci := ChipInfo{Name: name, Dir: dir}
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			n := e.Name()
			switch {
			case strings.HasSuffix(n, "_input") && strings.HasPrefix(n, "temp"):
				ci.Temps = append(ci.Temps, n)
			case strings.HasPrefix(n, "pwm") && !strings.Contains(n, "_"):
				ci.PWMs = append(ci.PWMs, n)
			case strings.HasPrefix(n, "fan") && strings.HasSuffix(n, "_input"):
				ci.Fans = append(ci.Fans, n)
			}
		}
		sort.Strings(ci.Temps)
		sort.Strings(ci.PWMs)
		sort.Strings(ci.Fans)
		out = append(out, ci)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}
