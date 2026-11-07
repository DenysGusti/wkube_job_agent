package services

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

const tcpTable = `  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   0: 00000000:22B8 00000000:0000 0A 00000000:00000000 00:00000000 00000000  1000        0 1 1 0000000000000000 100 0 0 10 0
   1: 0100007F:22B8 0100007F:A1B2 01 00000000:00000000 00:00000000 00000000  1000        0 2 1 0000000000000000 20 4 30 10 -1
   2: 0100007F:22B8 0100007F:A1B3 01 00000000:00000000 00:00000000 00000000  1000        0 3 1 0000000000000000 20 4 30 10 -1
   3: 0100007F:A1B4 0100007F:22B8 01 00000000:00000000 00:00000000 00000000  1000        0 4 1 0000000000000000 20 4 30 10 -1
   4: 0100007F:22B8 0100007F:A1B5 06 00000000:00000000 00:00000000 00000000  1000        0 5 1 0000000000000000 20 4 30 10 -1
   5: 0100007F:1F90 0100007F:A1B6 01 00000000:00000000 00:00000000 00000000  1000        0 6 1 0000000000000000 20 4 30 10 -1
`

func TestCountEstablished(t *testing.T) {
	// 0x22B8 = 8888. Rows 1 and 2 count. Row 0 is the listener, row 3 has 8888 as the remote
	// port (the tunnel's own side), row 4 is TIME_WAIT, row 5 is another port.
	n, err := countEstablished(strings.NewReader(tcpTable), 8888)
	if err != nil || n != 2 {
		t.Fatalf("countEstablished = %d, %v; want 2", n, err)
	}
	n, _ = countEstablished(strings.NewReader(tcpTable), 8080)
	if n != 1 {
		t.Fatalf("port 8080: got %d, want 1", n)
	}
}

func TestPortOf(t *testing.T) {
	for input, want := range map[string]int{"0.0.0.0:8888": 8888, "8888": 8888, "localhost:3838": 3838, "[::]:9000": 9000} {
		if got, err := PortOf(input); err != nil || got != want {
			t.Errorf("PortOf(%q) = %d, %v; want %d", input, got, err, want)
		}
	}
	for _, bad := range []string{"unix:/tmp/app.sock", "host:", "abc", "0.0.0.0:99999"} {
		if _, err := PortOf(bad); err == nil {
			t.Errorf("PortOf(%q): want an error", bad)
		}
	}
}

func TestIdleTimeoutFromEnv(t *testing.T) {
	MultiLogWriter = &strings.Builder{}
	cases := map[string]time.Duration{
		"":     60 * time.Minute,
		"15":   15 * time.Minute,
		"1440": 24 * time.Hour,
		"5":    60 * time.Minute, // out of range: default, never earlier
		"abc":  60 * time.Minute,
	}
	for raw, want := range cases {
		t.Setenv("IDLE_TIMEOUT_MINUTES", raw)
		if got := IdleTimeoutFromEnv(); got != want {
			t.Errorf("IDLE_TIMEOUT_MINUTES=%q: got %v, want %v", raw, got, want)
		}
	}
}

func TestIdleClock(t *testing.T) {
	start := time.Date(2026, 11, 7, 12, 0, 0, 0, time.UTC)
	at := func(minutes int) time.Time { return start.Add(time.Duration(minutes) * time.Minute) }

	// Never visited: the 15-minute grace applies, even with a 60-minute idle time.
	c := newIdleClock(60*time.Minute, start)
	if idle, limit := c.observe(0, at(15)); idle < limit || limit != 15*time.Minute {
		t.Fatalf("no visitor: idle %v, limit %v; want stopped at 15m", idle, limit)
	}

	// Visited: the full idle time counts from the last connection.
	c = newIdleClock(60*time.Minute, start)
	c.observe(1, at(10))
	if idle, limit := c.observe(0, at(40)); idle >= limit {
		t.Fatalf("30m after last visit with 60m timeout: stopped too early (idle %v, limit %v)", idle, limit)
	}
	if idle, limit := c.observe(0, at(70)); idle < limit || limit != 60*time.Minute {
		t.Fatalf("60m after last visit: idle %v, limit %v; want stopped", idle, limit)
	}

	// A short idle time is not stretched by the grace period.
	c = newIdleClock(15*time.Minute, start)
	if _, limit := c.observe(0, at(1)); limit != 15*time.Minute {
		t.Fatalf("limit %v, want 15m", limit)
	}
}

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (f *fakeClock) Now() time.Time          { f.mu.Lock(); defer f.mu.Unlock(); return f.now }
func (f *fakeClock) Advance(d time.Duration) { f.mu.Lock(); f.now = f.now.Add(d); f.mu.Unlock() }

func runMonitor(t *testing.T, counts []int, countErr error, stopResults []bool) (stops []string) {
	t.Helper()
	MultiLogWriter = &strings.Builder{}
	clock := &fakeClock{now: time.Date(2026, 11, 7, 12, 0, 0, 0, time.UTC)}
	var mu sync.Mutex
	i, attempt := 0, 0
	done := make(chan struct{})

	monitor := &IdleMonitor{
		Port: 8888, Timeout: 60 * time.Minute, Interval: time.Millisecond, Now: clock.Now,
		Count: func(int) (int, error) {
			mu.Lock()
			defer mu.Unlock()
			clock.Advance(10 * time.Minute) // each check is 10 simulated minutes later
			if countErr != nil {
				return 0, countErr
			}
			n := 0
			if i < len(counts) {
				n = counts[i]
			}
			i++
			return n, nil
		},
		Stop: func(message string) bool {
			mu.Lock()
			defer mu.Unlock()
			stops = append(stops, message)
			ok := attempt >= len(stopResults) || stopResults[attempt]
			attempt++
			return ok
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	go func() { monitor.Run(ctx); close(done) }()
	<-done
	mu.Lock()
	defer mu.Unlock()
	return stops
}

func TestMonitorStopsOnceAfterTheIdleTime(t *testing.T) {
	// Active for 20 minutes, then quiet: stops 60 minutes after the last connection, once.
	stops := runMonitor(t, []int{1, 2, 0, 0, 0, 0, 0, 0, 0}, nil, nil)
	if len(stops) != 1 || !strings.Contains(stops[0], "no connections for 60 minutes") {
		t.Fatalf("stops = %q", stops)
	}
}

func TestMonitorUsesTheGraceWhenNobodyVisits(t *testing.T) {
	stops := runMonitor(t, nil, nil, nil)
	if len(stops) != 1 || !strings.Contains(stops[0], "no visitor within 15 minutes") {
		t.Fatalf("stops = %q", stops)
	}
}

func TestMonitorRetriesAFailedStop(t *testing.T) {
	stops := runMonitor(t, nil, nil, []bool{false, false, true})
	if len(stops) != 3 {
		t.Fatalf("want 3 attempts, got %d: %q", len(stops), stops)
	}
}

func TestMonitorNeverStopsWhenItCantCount(t *testing.T) {
	if stops := runMonitor(t, nil, errors.New("no /proc"), nil); len(stops) != 0 {
		t.Fatalf("stopped although connections couldn't be counted: %q", stops)
	}
}
