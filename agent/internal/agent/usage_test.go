package agent

import "testing"

func TestAMachineSaysHowBusyAndHowFullItIs(t *testing.T) {
	u := nodeUsage(t.TempDir())
	if u.Cpus < 1 {
		t.Errorf("cpus = %d", u.Cpus)
	}
	if u.MemoryTotalBytes <= 0 || u.MemoryAvailableBytes <= 0 || u.MemoryAvailableBytes > u.MemoryTotalBytes {
		t.Errorf("memory: %d available of %d", u.MemoryAvailableBytes, u.MemoryTotalBytes)
	}
	if u.DiskTotalBytes <= 0 || u.DiskFreeBytes <= 0 || u.DiskFreeBytes > u.DiskTotalBytes {
		t.Errorf("disk: %d free of %d", u.DiskFreeBytes, u.DiskTotalBytes)
	}
	if _, ok := loadAverage(); !ok {
		t.Error("the load average could not be read")
	}
}

func TestWithNoDirectoryNothingIsSaidOfTheDisk(t *testing.T) {
	u := nodeUsage("")
	if u.DiskTotalBytes != 0 || u.DiskFreeBytes != 0 {
		t.Errorf("disk: %d free of %d", u.DiskFreeBytes, u.DiskTotalBytes)
	}
}
