package config

import (
	"encoding/json"
	"testing"
	"time"
)

func TestRetentionDefaultsAndOff(t *testing.T) {
	var r Retention
	day := 24 * time.Hour
	if r.Every() != 6*time.Hour || r.CargoUnusedFor() != 7*day || r.CargoMinStale() != 1e9 || r.SccacheUnusedFor() != 14*day ||
		r.ActionsCacheUnusedFor() != 7*day || r.NixUnusedFor() != 14*day || r.BaseUnusedFor() != 14*day || r.OwnerVMUnusedFor() != 21*day {
		t.Errorf("defaults: %+v", r)
	}
	if err := json.Unmarshal([]byte(`{"every_hours": 1, "cargo_unused_days": 3, "cargo_min_stale_gb": 2.5, "base_unused_days": -1, "nix_unused_days": -1}`), &r); err != nil {
		t.Fatal(err)
	}
	if r.Every() != time.Hour || r.CargoUnusedFor() != 3*day || r.CargoMinStale() != 2.5e9 || r.BaseUnusedFor() != 0 || r.NixUnusedFor() != 0 {
		t.Errorf("set: %+v", r)
	}
	if (Retention{EveryHours: -1}).Every() != 0 {
		t.Error("a negative interval does not turn passes off")
	}
}

func TestRetentionPolicyIsChecked(t *testing.T) {
	for _, bad := range []string{
		`{"retention": {"owner_vms": ["*"]}}`,
		`{"retention": {"owner_vms": ["mcc-image-["]}}`,
		`{"retention": {"report_dir": "logs"}}`,
	} {
		p := DefaultPolicy()
		if err := json.Unmarshal([]byte(bad), &p); err != nil {
			t.Fatal(err)
		}
		if p.Validate() == nil {
			t.Errorf("%s was accepted", bad)
		}
	}
	p := DefaultPolicy()
	_ = json.Unmarshal([]byte(`{"retention": {"owner_vms": ["mcc-image-*"], "report_dir": "/var/log/mcc"}}`), &p)
	if err := p.Validate(); err != nil {
		t.Error(err)
	}
}
