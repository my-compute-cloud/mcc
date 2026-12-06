package procstat

import (
	"testing"
	"time"
)

func TestStatIsParsedPastAnAwkwardName(t *testing.T) {
	line := "4242 (a (b) c) S 1 4200 4200 0 -1 4194560 100 0 0 0 150 50 30 20 20 0 3 0 100 1000000 256 18446744073709551615"
	s, ok := parseStat([]byte(line))
	if !ok {
		t.Fatal("not parsed")
	}
	if s.pgrp != 4200 || s.usage.CPU != 2500*time.Millisecond || s.usage.Memory != 256*pageSize {
		t.Errorf("%+v", s)
	}
}
