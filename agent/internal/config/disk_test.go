package config

import "testing"

func TestParseDiskSpace(t *testing.T) {
	for in, want := range map[string]DiskSpace{
		"5%":     {Percent: 5},
		" 7.5 %": {Percent: 7.5},
		"50GB":   {Bytes: 50e9},
		"50 gb":  {Bytes: 50e9},
		"1.5TB":  {Bytes: 1.5e12},
		"500MB":  {Bytes: 500e6},
	} {
		if got, err := ParseDiskSpace(in); err != nil || got != want {
			t.Errorf("%q: %+v, %v", in, got, err)
		}
	}
	for _, in := range []string{"", "5", "100%", "-1%", "fiveGB", "50GiB"} {
		if _, err := ParseDiskSpace(in); err == nil {
			t.Errorf("%q was taken", in)
		}
	}
}

func TestFreeDiskDefaultsToAShareOfTheVolume(t *testing.T) {
	const tb = 1e12
	low, high := Policy{}.FreeDisk()
	if low.Of(2*tb) != 100e9 || high.Of(2*tb) != 150e9 {
		t.Fatalf("defaults: %d %d", low.Of(2*tb), high.Of(2*tb))
	}
	// A size set alone resumes at half as much again; both set are taken as they are.
	low, high = Policy{MinFreeDisk: "40GB"}.FreeDisk()
	if low.Of(tb) != 40e9 || high.Of(tb) != 60e9 {
		t.Fatalf("min alone: %d %d", low.Of(tb), high.Of(tb))
	}
	low, high = Policy{MinFreeDisk: "2%", ResumeFreeDisk: "100GB"}.FreeDisk()
	if low.Of(tb) != 20e9 || high.Of(tb) != 100e9 {
		t.Fatalf("both: %d %d", low.Of(tb), high.Of(tb))
	}
	if err := (Policy{MinFreeDisk: "lots"}).Validate(); err == nil {
		t.Fatal("a policy with min_free_disk \"lots\" was taken")
	}
}
