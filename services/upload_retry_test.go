package services

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// fakeRetryClock makes retryNow advance only by the waits retryUpload asks for, and records them.
func fakeRetryClock(t *testing.T) *[]time.Duration {
	t.Helper()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var waits []time.Duration
	oldNow, oldWait, oldLog := retryNow, retryWait, MultiLogWriter
	MultiLogWriter = testLogWriter{t}
	uploadRetryStart = time.Time{} // each test starts with no failed upload
	retryNow = func() time.Time { return now }
	retryWait = func(ctx context.Context, d time.Duration) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		waits = append(waits, d)
		now = now.Add(d)
		return nil
	}
	t.Cleanup(func() {
		retryNow, retryWait, MultiLogWriter = oldNow, oldWait, oldLog
		uploadRetryStart = time.Time{}
	})
	return &waits
}

// testLogWriter sends the agent's log lines to the test log.
type testLogWriter struct{ t *testing.T }

func (w testLogWriter) Write(p []byte) (int, error) {
	w.t.Log(strings.TrimRight(string(p), "\n"))
	return len(p), nil
}

// exitError returns the error a helper exiting with code gives.
func exitError(t *testing.T, code int) error {
	t.Helper()
	err := exec.Command("sh", "-c", "exit "+strconv.Itoa(code)).Run()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != code {
		t.Fatalf("could not make exit code %d: %v", code, err)
	}
	return err
}

func TestRetryUploadRetriesTemporaryFailuresUntilSuccess(t *testing.T) {
	waits := fakeRetryClock(t)
	calls := 0
	err := retryUpload(context.Background(), "test files", func() error {
		calls++
		if calls < 4 {
			return exitError(t, 1) // server unreachable, restarting...
		}
		return nil
	})
	if err != nil {
		t.Fatalf("expected success, got %v", err)
	}
	if calls != 4 {
		t.Fatalf("expected 4 attempts, got %d", calls)
	}
	want := []time.Duration{15 * time.Second, 30 * time.Second, time.Minute}
	if len(*waits) != len(want) {
		t.Fatalf("waits %v, want %v", *waits, want)
	}
	for i := range want {
		if (*waits)[i] != want[i] {
			t.Fatalf("waits %v, want %v", *waits, want)
		}
	}
}

func TestRetryUploadStopsAtOnceOnPermanentFailure(t *testing.T) {
	waits := fakeRetryClock(t)
	calls := 0
	err := retryUpload(context.Background(), "test files", func() error {
		calls++
		return exitError(t, helperPermanentExitCode)
	})
	if err == nil || !isPermanentUploadError(err) {
		t.Fatalf("expected the permanent error, got %v", err)
	}
	if calls != 1 || len(*waits) != 0 {
		t.Fatalf("expected 1 attempt and no wait, got %d attempts, waits %v", calls, *waits)
	}
}

func TestRetryUploadGivesUpWithinTheWindow(t *testing.T) {
	waits := fakeRetryClock(t)
	calls := 0
	err := retryUpload(context.Background(), "test files", func() error {
		calls++
		return errors.New("failed to retrieve access token: connection refused")
	})
	if err == nil || !strings.Contains(err.Error(), "gave up") {
		t.Fatalf("expected to give up, got %v", err)
	}
	var total time.Duration
	for _, w := range *waits {
		total += w
	}
	if total > uploadRetryWindow {
		t.Fatalf("waited %s, more than the %s window", total, uploadRetryWindow)
	}
	// It keeps trying for most of the window, not just a few minutes.
	if total < uploadRetryWindow-5*time.Minute {
		t.Fatalf("waited only %s of the %s window", total, uploadRetryWindow)
	}
	if calls != len(*waits)+1 {
		t.Fatalf("%d attempts for %d waits", calls, len(*waits))
	}
}

func TestUploadsShareOneRetryWindow(t *testing.T) {
	waits := fakeRetryClock(t)
	failing := func() error { return errors.New("connection refused") }

	// The output upload uses up the window...
	if err := retryUpload(context.Background(), "output files", failing); err == nil {
		t.Fatal("expected the first upload to give up")
	}
	waitsAfterFirst := len(*waits)

	// ...so the next upload of the same job only uses what is left of it, not another hour.
	if err := retryUpload(context.Background(), "files created by the job in /mnt/wdrv", failing); err == nil {
		t.Fatal("expected the second upload to give up too")
	}
	var total time.Duration
	for _, w := range *waits {
		total += w
	}
	if total > uploadRetryWindow {
		t.Fatalf("the job waited %s in all, more than one %s window", total, uploadRetryWindow)
	}
	if len(*waits) == waitsAfterFirst {
		t.Log("second upload had no time left to retry")
	}
}

func TestRetryWindowStartsAtTheFirstFailure(t *testing.T) {
	waits := fakeRetryClock(t)
	// An earlier upload that succeeded at once does not use up any of the window.
	if err := retryUpload(context.Background(), "output files", func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if !uploadRetryStart.IsZero() {
		t.Fatal("a successful upload must not start the retry window")
	}
	calls := 0
	retryUpload(context.Background(), "log files", func() error {
		calls++
		if calls < 3 {
			return errors.New("temporary")
		}
		return nil
	})
	if calls != 3 || len(*waits) != 2 {
		t.Fatalf("expected 3 attempts, got %d (waits %v)", calls, *waits)
	}
}

func TestRetryUploadStopsWhenCancelled(t *testing.T) {
	fakeRetryClock(t)
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	err := retryUpload(ctx, "test files", func() error {
		calls++
		cancel()
		return errors.New("temporary")
	})
	if err == nil || calls != 1 {
		t.Fatalf("expected one attempt and an error, got %d attempts, %v", calls, err)
	}
}

// statusServer answers the webhook endpoint with the given status codes in turn.
func statusServer(t *testing.T, codes ...int) (*int, func()) {
	t.Helper()
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/webhook-event/") {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		code := codes[min(calls, len(codes)-1)]
		calls++
		w.WriteHeader(code)
	}))
	oldClient, oldCtx := HTTPClient, RootCtx
	oldToken, oldExpiry := cachedAccessToken, cachedExpiresAt
	HTTPClient = srv.Client()
	RootCtx = context.Background()
	cachedAccessToken, cachedExpiresAt = "test-token", time.Now().Add(time.Hour)
	t.Setenv("ACC_JOB_GATEWAY_SERVER", srv.URL)
	return &calls, func() {
		srv.Close()
		HTTPClient, RootCtx = oldClient, oldCtx
		cachedAccessToken, cachedExpiresAt = oldToken, oldExpiry
	}
}

func TestUpdateJobStatusRetriesWhileTheBackendIsDown(t *testing.T) {
	waits := fakeRetryClock(t)
	calls, done := statusServer(t, 502, 503, 200)
	defer done()

	if err := UpdateJobStatus("DONE"); err != nil {
		t.Fatalf("expected the status to arrive, got %v", err)
	}
	if *calls != 3 || len(*waits) != 2 {
		t.Fatalf("expected 3 attempts and 2 waits, got %d and %v", *calls, *waits)
	}
}

func TestUpdateJobStatusDoesNotRetryARejection(t *testing.T) {
	waits := fakeRetryClock(t)
	calls, done := statusServer(t, 400)
	defer done()

	if err := UpdateJobStatus("DONE"); err == nil {
		t.Fatal("expected an error")
	}
	if *calls != 1 || len(*waits) != 0 {
		t.Fatalf("expected one attempt, got %d and waits %v", *calls, *waits)
	}
}

func TestUpdateJobStatusGivesUpAfterTheWindow(t *testing.T) {
	waits := fakeRetryClock(t)
	_, done := statusServer(t, 503)
	defer done()

	err := UpdateJobStatus("DONE")
	if err == nil || !strings.Contains(err.Error(), "gave up") {
		t.Fatalf("expected to give up, got %v", err)
	}
	var total time.Duration
	for _, w := range *waits {
		total += w
	}
	if total > statusRetryWindow || total < statusRetryWindow-2*time.Minute {
		t.Fatalf("waited %s for a %s window", total, statusRetryWindow)
	}
}

// The helper script itself, run with a fake hf_xet module, must exit with the code the
// retry loop expects for each kind of failure.
const fakeHfXet = `
import os

class XetAuthenticationError(Exception):
    pass

class _Info:
    def __init__(self):
        self.xet_info = type("X", (), {"hash": "ab" * 32})()

class _Handle:
    def result(self):
        mode = os.environ["FAKE_MODE"]
        if mode == "result_refused":
            raise RuntimeError("Connection refused (os error 111)")
        return _Info()

class _Commit:
    def __enter__(self):
        mode = os.environ["FAKE_MODE"]
        if mode == "refused":
            raise RuntimeError("Connection refused (os error 111)")
        if mode == "shard_rejected":
            raise RuntimeError("HTTP status client error (400 Bad Request) for url (http://x/v1/shards)")
        if mode == "auth":
            raise XetAuthenticationError("token rejected")
        if mode.startswith("http_"):
            # As hf_xet 1.8.0 reports an HTTP error from the server.
            code = mode[len("http_"):]
            kind = "client" if code.startswith("4") else "server"
            raise ConnectionError(f"Network error: Request error: HTTP status {kind} error ({code} Reason), domain: http://x/v1/xorbs/default/ab")
        return self
    def __exit__(self, *a):
        return False
    def start_upload_file(self, path):
        return _Handle()

class XetSession:
    def new_upload_commit(self, **kwargs):
        return _Commit()
`

func runHelper(t *testing.T, mode string, registerCode int, missingFile bool) int {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "hf_xet.py"), []byte(fakeHfXet), 0o644); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "helper.py")
	if err := os.WriteFile(script, []byte(HfXetHelperScript), 0o644); err != nil {
		t.Fatal(err)
	}
	local := filepath.Join(dir, "out.csv")
	if !missingFile {
		if err := os.WriteFile(local, []byte("a,b\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(registerCode)
		w.Write([]byte("{}"))
	}))
	defer srv.Close()

	files := `[{"local_path": "` + local + `", "remote_path": "proj/out.csv"}]`
	expires := time.Now().Add(time.Hour).Unix()
	cmd := exec.Command(python, script, "upload", "proj", srv.URL+"/api/xet-cas", "xet_session_prj_proj_tok",
		strconv.FormatInt(expires, 10), srv.URL+"/register", "-")
	cmd.Stdin = strings.NewReader(files)
	cmd.Env = append(os.Environ(), "PYTHONPATH="+dir, "FAKE_MODE="+mode)
	out, err := cmd.CombinedOutput()
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("helper did not run: %v\n%s", err, out)
	}
	return exitErr.ExitCode()
}

func TestHelperExitCodes(t *testing.T) {
	cases := []struct {
		name         string
		mode         string
		registerCode int
		missingFile  bool
		want         int
	}{
		{"uploaded and registered", "ok", 200, false, 0},
		{"server unreachable during upload", "refused", 200, false, 1},
		{"server unreachable while finishing", "result_refused", 200, false, 1},
		{"shard rejected", "shard_rejected", 200, false, helperPermanentExitCode},
		{"not authorized", "auth", 200, false, helperPermanentExitCode},
		{"upload refused: over the upload limit", "http_413", 200, false, helperPermanentExitCode},
		{"upload refused: read-only job", "http_403", 200, false, helperPermanentExitCode},
		{"upload: rate limited", "http_429", 200, false, 1},
		{"upload: server error", "http_503", 200, false, 1},
		{"registration: server error", "ok", 503, false, 1},
		{"registration: timeout", "ok", 408, false, 1},
		{"registration: rate limited", "ok", 429, false, 1},
		{"registration: forbidden", "ok", 403, false, helperPermanentExitCode},
		{"registration: bad request", "ok", 400, false, helperPermanentExitCode},
		{"local file missing", "ok", 200, true, helperPermanentExitCode},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := runHelper(t, c.mode, c.registerCode, c.missingFile); got != c.want {
				t.Fatalf("exit code %d, want %d", got, c.want)
			}
		})
	}
}
