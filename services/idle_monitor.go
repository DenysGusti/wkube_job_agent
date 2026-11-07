package services

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"
)

// Idle shutdown of interactive jobs (sleep and wake, build step 4).
//
// Every browser connection through the gateway reaches the app as one local TCP connection from
// the ssh reverse tunnel. When the app's port has had no established connections for the idle
// time, the agent marks its own job KILLED. From there it is the same as a user's terminate: the
// health check stops the app, and finalize still syncs outputs and /mnt/wdrv. The next visit to
// the app's URL wakes a fresh copy of the job.

const (
	idleTimeoutDefault = 60 * time.Minute
	idleTimeoutMin     = 15 * time.Minute
	idleTimeoutMax     = 24 * time.Hour
	// A job that never had a connection since it started sleeps after this, whatever its idle
	// time: wakes caused by bots or link previews never reach the app.
	noVisitorGrace = 15 * time.Minute
	idleCheckEvery = 30 * time.Second
)

// IdleTimeoutFromEnv reads IDLE_TIMEOUT_MINUTES. The API already refuses values outside 15 to
// 1440 at dispatch; anything unusable here falls back to the default rather than stopping early.
func IdleTimeoutFromEnv() time.Duration {
	raw := strings.TrimSpace(os.Getenv("IDLE_TIMEOUT_MINUTES"))
	if raw == "" {
		return idleTimeoutDefault
	}
	minutes, err := strconv.Atoi(raw)
	timeout := time.Duration(minutes) * time.Minute
	if err != nil || timeout < idleTimeoutMin || timeout > idleTimeoutMax {
		fmt.Fprintf(MultiLogWriter, "[Agent] Ignoring invalid IDLE_TIMEOUT_MINUTES=%q, using %d minutes\n", raw, int(idleTimeoutDefault.Minutes()))
		return idleTimeoutDefault
	}
	return timeout
}

// PortOf returns the TCP port of an interactive_socket such as "0.0.0.0:8888" or "8888".
// Unix sockets ("unix:/path") have no port and return an error.
func PortOf(socketAddress string) (int, error) {
	if strings.HasPrefix(socketAddress, "unix:") {
		return 0, fmt.Errorf("unix sockets are not watched for idleness")
	}
	raw := socketAddress
	if i := strings.LastIndex(raw, ":"); i >= 0 {
		raw = raw[i+1:]
	}
	port, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || port <= 0 || port > 65535 {
		return 0, fmt.Errorf("can't read a port from interactive_socket %q", socketAddress)
	}
	return port, nil
}

const tcpEstablished = "01"

// countEstablished counts established connections whose local port is port, in the format of
// /proc/net/tcp and /proc/net/tcp6: "sl local_address rem_address st ...", addresses as hex IP:PORT.
func countEstablished(table io.Reader, port int) (int, error) {
	wantPort := fmt.Sprintf("%04X", port)
	count := 0
	scanner := bufio.NewScanner(table)
	first := true
	for scanner.Scan() {
		if first { // header line
			first = false
			continue
		}
		fields := strings.Fields(scanner.Text())
		if len(fields) < 4 || fields[3] != tcpEstablished {
			continue
		}
		local := fields[1]
		if i := strings.LastIndex(local, ":"); i >= 0 && strings.EqualFold(local[i+1:], wantPort) {
			count++
		}
	}
	return count, scanner.Err()
}

// CountAppConnections counts established TCP connections to the app's port, over IPv4 and IPv6.
// It errors only if neither table can be read.
func CountAppConnections(port int) (int, error) {
	total, readable := 0, 0
	var lastErr error
	for _, path := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		file, err := os.Open(path)
		if err != nil {
			lastErr = err
			continue
		}
		n, err := countEstablished(file, port)
		file.Close()
		if err != nil {
			lastErr = err
			continue
		}
		readable++
		total += n
	}
	if readable == 0 {
		return 0, lastErr
	}
	return total, nil
}

// idleClock decides when an app counts as idle. It's separate from the loop so it can be tested
// without waiting.
type idleClock struct {
	timeout    time.Duration
	lastActive time.Time
	seenVisit  bool
}

func newIdleClock(timeout time.Duration, start time.Time) *idleClock {
	return &idleClock{timeout: timeout, lastActive: start}
}

// observe records a connection count taken at now, and returns how long the app has been idle and
// the limit that applies.
func (c *idleClock) observe(connections int, now time.Time) (idleFor, limit time.Duration) {
	if connections > 0 {
		c.lastActive = now
		c.seenVisit = true
	}
	limit = c.timeout
	if !c.seenVisit && noVisitorGrace < limit {
		limit = noVisitorGrace
	}
	return now.Sub(c.lastActive), limit
}

// IdleMonitor watches an interactive app and calls stop once it has been idle for its limit.
type IdleMonitor struct {
	Port     int
	Timeout  time.Duration
	Interval time.Duration
	Count    func(port int) (int, error)
	Now      func() time.Time
	// Stop is called once with a message for the log. It returns false if the stop didn't take
	// (e.g. the status update failed), in which case the monitor tries again on the next check.
	Stop func(message string) bool
}

func (m *IdleMonitor) Run(ctx context.Context) {
	clock := newIdleClock(m.Timeout, m.Now())
	ticker := time.NewTicker(m.Interval)
	defer ticker.Stop()
	countErrorLogged := false

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		connections, err := m.Count(m.Port)
		if err != nil {
			// Never stop an app because connections can't be counted.
			if !countErrorLogged {
				fmt.Fprintf(MultiLogWriter, "[Agent] Can't count connections to port %d, idle shutdown paused: %v\n", m.Port, err)
				countErrorLogged = true
			}
			continue
		}

		idleFor, limit := clock.observe(connections, m.Now())
		if idleFor < limit {
			continue
		}

		reason := fmt.Sprintf("no connections for %d minutes", int(limit.Minutes()))
		if !clock.seenVisit {
			reason = fmt.Sprintf("no visitor within %d minutes of starting", int(limit.Minutes()))
		}
		if m.Stop(fmt.Sprintf("[Agent] Stopping: idle, %s. The next visit to the app's URL starts it again.", reason)) {
			return
		}
	}
}

// StartIdleShutdown starts watching the interactive app on socketAddress. When it is idle, the job
// is marked KILLED and cancel is called, so the app stops and finalize runs as for a terminate.
func StartIdleShutdown(ctx context.Context, socketAddress string, cancel context.CancelFunc) {
	port, err := PortOf(socketAddress)
	if err != nil {
		fmt.Fprintf(MultiLogWriter, "[Agent] Idle shutdown off: %v\n", err)
		return
	}
	timeout := IdleTimeoutFromEnv()
	fmt.Fprintf(MultiLogWriter,
		"[Agent] This app stops after %d minutes with no connections (IDLE_TIMEOUT_MINUTES) and restarts fresh on the next visit. "+
			"Only files in /mnt/wdrv and outputs are kept. Don't use interactive jobs for long background work.\n",
		int(timeout.Minutes()))

	monitor := &IdleMonitor{
		Port:     port,
		Timeout:  timeout,
		Interval: idleCheckEvery,
		Count:    CountAppConnections,
		Now:      time.Now,
		Stop: func(message string) bool {
			fmt.Fprintln(MultiLogWriter, message)
			if err := UpdateJobStatus("KILLED"); err != nil {
				fmt.Fprintf(MultiLogWriter, "[Agent] Couldn't mark the job KILLED, retrying on the next check: %v\n", err)
				return false
			}
			cancel()
			return true
		},
	}
	go monitor.Run(ctx)
}
