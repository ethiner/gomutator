package main

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	// idleInterval is how long the machine has to be idle.
	idleInterval = 5 * time.Second
	// idleShare is the share of the CPU time that may be in use on an idle machine.
	idleShare = 0.05
)

// cpuTimes are the CPU times since boot, added up over all CPUs, in ticks.
type cpuTimes struct{ busy, total uint64 }

// waitIdle waits until the machine has been idle for one interval, at most limit. It reports whether
// the machine became idle. It compares CPU times instead of using the load average, which stays high
// for minutes after the previous run.
func waitIdle(ctx context.Context, limit, interval time.Duration, read func() (cpuTimes, error)) (bool, error) {
	end := time.Now().Add(limit)
	last, err := read()
	if err != nil {
		return false, err
	}
	for {
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(interval):
		}
		now, err := read()
		if err != nil {
			return false, err
		}
		if total := now.total - last.total; total > 0 && float64(now.busy-last.busy) < idleShare*float64(total) {
			return true, nil
		}
		if time.Now().After(end) {
			return false, nil
		}
		last = now
	}
}

func readCPUTimes() (cpuTimes, error) {
	b, err := os.ReadFile("/proc/stat")
	if err != nil {
		return cpuTimes{}, err
	}
	return parseCPUTimes(string(b))
}

// parseCPUTimes reads the first line of /proc/stat:
//
//	cpu user nice system idle iowait irq softirq steal guest guest_nice
//
// The times of guests are already part of user and nice.
func parseCPUTimes(stat string) (cpuTimes, error) {
	line, _, _ := strings.Cut(stat, "\n")
	f := strings.Fields(line)
	if len(f) < 9 || f[0] != "cpu" {
		return cpuTimes{}, fmt.Errorf("unexpected first line in /proc/stat: %q", line)
	}
	var t cpuTimes
	for i, s := range f[1:9] {
		v, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			return cpuTimes{}, fmt.Errorf("unexpected first line in /proc/stat: %q", line)
		}
		t.total += v
		if i != 3 && i != 4 { // idle and iowait
			t.busy += v
		}
	}
	return t, nil
}
