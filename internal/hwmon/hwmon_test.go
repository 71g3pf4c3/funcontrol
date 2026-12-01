package hwmon

import (
	"os"
	"path/filepath"
	"testing"
)

func mkChip(t *testing.T, root, dir, name string) {
	t.Helper()
	d := filepath.Join(root, dir)
	if err := os.MkdirAll(d, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, "name"), []byte(name+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// Real-world case found on first -probe run: duplicate chip names must not
// fail discovery (spd5118 per DDR5 DIMM, nvme per drive, amdgpu per card).
func TestDiscoverDuplicateNames(t *testing.T) {
	root := t.TempDir()
	// deliberately unsorted creation order: hwmon2 first
	mkChip(t, root, "hwmon2", "spd5118")
	mkChip(t, root, "hwmon1", "spd5118")
	mkChip(t, root, "hwmon0", "nct6799")

	s := &Sys{Root: root}
	chips, err := s.Discover()
	if err != nil {
		t.Fatalf("duplicate names must not error: %v", err)
	}
	if chips["nct6799"] != filepath.Join(root, "hwmon0") {
		t.Errorf("nct6799 -> %s", chips["nct6799"])
	}
	// deterministic: sorted-first (hwmon1) wins, not last-writer
	if chips["spd5118"] != filepath.Join(root, "hwmon1") {
		t.Errorf("spd5118 -> %s, want hwmon1 (sorted-first)", chips["spd5118"])
	}
}

func TestDiscoverUnreadableNameSkipped(t *testing.T) {
	root := t.TempDir()
	// dir without a name file — some virtual chips probe like this
	if err := os.MkdirAll(filepath.Join(root, "hwmon9"), 0o755); err != nil {
		t.Fatal(err)
	}
	mkChip(t, root, "hwmon0", "k10temp")

	s := &Sys{Root: root}
	chips, err := s.Discover()
	if err != nil {
		t.Fatal(err)
	}
	if len(chips) != 1 || chips["k10temp"] == "" {
		t.Errorf("expected only k10temp, got %v", chips)
	}
}
