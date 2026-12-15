package services

import (
	"context"
	"io"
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

// keyServer answers the refresh key route with issueCode and records the calls.
func keyServer(t *testing.T, issueCode int) *[]string {
	t.Helper()
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/oauth/device/xet-refresh-key/" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		calls = append(calls, r.Method+" "+r.Header.Get("Authorization"))
		if r.Method == http.MethodPost {
			w.WriteHeader(issueCode)
			w.Write([]byte(`{"refreshKey": "acc_xrk_key", "refreshUrl": "x"}`))
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	oldClient, oldCtx, oldWriter := HTTPClient, RootCtx, MultiLogWriter
	oldToken, oldExpiry := cachedAccessToken, cachedExpiresAt
	HTTPClient, RootCtx, MultiLogWriter = srv.Client(), context.Background(), io.Discard
	cachedAccessToken, cachedExpiresAt = "job-token", time.Now().Add(time.Hour)
	t.Setenv("ACC_JOB_GATEWAY_SERVER", srv.URL)
	t.Cleanup(func() {
		srv.Close()
		HTTPClient, RootCtx, MultiLogWriter = oldClient, oldCtx, oldWriter
		cachedAccessToken, cachedExpiresAt = oldToken, oldExpiry
	})
	return &calls
}

func TestRefreshKeyIsIssuedPassedToTheHelperAndRevoked(t *testing.T) {
	calls := keyServer(t, http.StatusCreated)

	key := issueXetRefreshKey("proj")
	env, timeout := helperRunEnvAndTimeout(key)
	revokeXetRefreshKey(key)

	if key != "acc_xrk_key" || len(env) != 1 || env[0] != "XET_REFRESH_KEY=acc_xrk_key" || timeout != helperTimeoutWithKey {
		t.Fatalf("got key %q, env %v, timeout %s", key, env, timeout)
	}
	want := []string{"POST Bearer xet_session_prj_proj_job-token", "DELETE Bearer acc_xrk_key"}
	if strings.Join(*calls, "|") != strings.Join(want, "|") {
		t.Fatalf("calls %v, want %v", *calls, want)
	}
}

func TestBackendWithoutKeysKeepsTheOldBehaviour(t *testing.T) {
	calls := keyServer(t, http.StatusNotFound)

	key := issueXetRefreshKey("proj")
	env, timeout := helperRunEnvAndTimeout(key)
	revokeXetRefreshKey(key)

	if key != "" || env != nil || timeout != helperTimeoutWithoutKey || len(*calls) != 1 {
		t.Fatalf("got key %q, env %v, timeout %s, calls %v", key, env, timeout, *calls)
	}
}

// The helper script must give hf_xet the key as its refresh credential, or its own token
// when there is none.
func TestHelperSendsTheKeyWhenRefreshing(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available")
	}
	recordingHfXet := fakeHfXet + `
import json
_original = XetSession.new_upload_commit
def _record(self, **kwargs):
    with open(os.environ["FAKE_RECORD"], "w") as f:
        json.dump(kwargs["token_refresh_headers"], f)
    return _original(self, **kwargs)
XetSession.new_upload_commit = _record
`
	for _, key := range []string{"acc_xrk_key", ""} {
		dir := t.TempDir()
		os.WriteFile(filepath.Join(dir, "hf_xet.py"), []byte(recordingHfXet), 0o644)
		script := filepath.Join(dir, "helper.py")
		os.WriteFile(script, []byte(HfXetHelperScript), 0o644)
		local := filepath.Join(dir, "out.csv")
		os.WriteFile(local, []byte("a,b\n"), 0o644)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("{}")) }))
		defer srv.Close()

		record := filepath.Join(dir, "headers.json")
		cmd := exec.Command(python, script, "upload", "proj", srv.URL+"/api/xet-cas", "xet_session_prj_proj_tok",
			strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10), srv.URL+"/register", "-")
		cmd.Stdin = strings.NewReader(`[{"local_path": "` + local + `", "remote_path": "proj/out.csv"}]`)
		cmd.Env = append(os.Environ(), "PYTHONPATH="+dir, "FAKE_MODE=ok", "FAKE_RECORD="+record, "XET_REFRESH_KEY="+key)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("helper failed: %v\n%s", err, out)
		}
		got, _ := os.ReadFile(record)
		want := "acc_xrk_key"
		if key == "" {
			want = "xet_session_prj_proj_tok"
		}
		if !strings.Contains(string(got), "Bearer "+want) {
			t.Fatalf("key %q: refresh headers %s, want Bearer %s", key, got, want)
		}
	}
}
