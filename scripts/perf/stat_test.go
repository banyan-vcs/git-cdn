package main

import (
	"testing"
)

func TestContainerStatIsReadFromTheCgroupFiles(t *testing.T) {
	stat := parseContainerStat(
		[]byte("usage_usec 123456789\nuser_usec 100000000\nsystem_usec 23456789\nnr_periods 12\nnr_throttled 3\nthrottled_usec 4567\n"),
		[]byte("2715342848\n"), []byte("3221225472\n"),
		[]byte("Name:\tgit-cdn\nVmPeak:\t  200000 kB\nVmRSS:\t   25000 kB\nVmData:\t   10000 kB\n"))
	if stat.CPUUsec != 123456789 || stat.UserUsec != 100000000 || stat.SystemUsec != 23456789 || stat.ThrottledUsec != 4567 {
		t.Fatalf("unexpected CPU figures: %+v", stat)
	}
	if stat.MemBytes != 2715342848 || stat.PeakBytes != 3221225472 || stat.RSSBytes != 25000*1024 {
		t.Fatalf("unexpected memory figures: %+v", stat)
	}
}

func TestAContainerWithoutCgroupV2ReadsAsZero(t *testing.T) {
	if stat := parseContainerStat(nil, []byte("max\n"), nil, nil); stat != (containerStat{}) {
		t.Fatalf("unexpected stat: %+v", stat)
	}
}
