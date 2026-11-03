package services

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func useCachedAccessToken(t *testing.T) {
	t.Helper()
	tokenMutex.Lock()
	cachedAccessToken, cachedExpiresAt = "test-token", time.Now().Add(time.Hour)
	tokenMutex.Unlock()
	t.Cleanup(func() {
		tokenMutex.Lock()
		cachedAccessToken, cachedExpiresAt = "", time.Time{}
		tokenMutex.Unlock()
	})
}

func useTestAPI(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	useCachedAccessToken(t)

	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	t.Setenv("ACC_JOB_GATEWAY_SERVER", server.URL)

	previous := HTTPClientWithRetry
	HTTPClientWithRetry = server.Client()
	t.Cleanup(func() { HTTPClientWithRetry = previous })
}

func useLogWriter(t *testing.T) {
	t.Helper()
	previous := MultiLogWriter
	MultiLogWriter = io.Discard
	t.Cleanup(func() { MultiLogWriter = previous })
}

func TestPrepareTunnelCredentialsWritesPrivateFiles(t *testing.T) {
	var receivedKey, receivedToken string
	useTestAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/ajob-cli/tunnel-certificate/" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		receivedToken = r.Header.Get("X-Authorization")

		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		receivedKey = body["public_key"]

		_ = json.NewEncoder(w).Encode(tunnelCertificateResponse{
			Certificate:    "ssh-ed25519-cert-v01@openssh.com AAAAcert",
			TunnelName:     "notebook-demo",
			GatewayHostKey: "ssh-ed25519 AAAAhost",
		})
	})

	credentials, err := prepareTunnelCredentials("hpg1021", "31188")
	if err != nil {
		t.Fatalf("prepareTunnelCredentials: %v", err)
	}
	defer os.RemoveAll(credentials.dir)

	if receivedToken != "test-token" {
		t.Fatalf("job token not sent: %q", receivedToken)
	}

	sent, _, _, _, err := ssh.ParseAuthorizedKey([]byte(receivedKey))
	if err != nil || sent.Type() != ssh.KeyAlgoED25519 {
		t.Fatalf("sent key %q: %v", receivedKey, err)
	}

	info, err := os.Stat(credentials.dir)
	if err != nil || info.Mode().Perm() != 0700 {
		t.Fatalf("directory mode: %v %v", info.Mode().Perm(), err)
	}
	for _, path := range []string{credentials.keyPath, credentials.certPath, credentials.knownHostsPath} {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatalf("%s mode: %v %v", path, info.Mode().Perm(), err)
		}
	}

	privateKey, _ := os.ReadFile(credentials.keyPath)
	signer, err := ssh.ParsePrivateKey(privateKey)
	if err != nil {
		t.Fatalf("private key unreadable: %v", err)
	}
	if !bytes.Equal(signer.PublicKey().Marshal(), sent.Marshal()) {
		t.Fatal("certified key is not the key on disk")
	}

	knownHosts, _ := os.ReadFile(credentials.knownHostsPath)
	if string(knownHosts) != "[hpg1021]:31188 ssh-ed25519 AAAAhost\n" {
		t.Fatalf("known_hosts: %q", knownHosts)
	}
}

func TestPrepareTunnelCredentialsLeavesNothingOnRefusal(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())

	useTestAPI(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"detail":"This job is no longer running."}`, http.StatusForbidden)
	})

	_, err := prepareTunnelCredentials("hpg1021", "31188")
	if err == nil || !strings.Contains(err.Error(), "no longer running") {
		t.Fatalf("expected the API refusal, got %v", err)
	}

	left, _ := filepath.Glob(filepath.Join(os.Getenv("TMPDIR"), "wkube_tunnel_*"))
	if len(left) != 0 {
		t.Fatalf("credentials left behind: %v", left)
	}
}

func TestBuildTunnelSSHArgs(t *testing.T) {
	useLogWriter(t)
	credentials := &tunnelCredentials{
		keyPath:        "/tmp/x/id_ed25519",
		certPath:       "/tmp/x/id_ed25519-cert.pub",
		knownHostsPath: "/tmp/x/known_hosts",
		tunnelName:     "notebook-demo",
	}

	args := buildTunnelSSHArgs(credentials, "0.0.0.0:8888", "hpg1021", "31188")

	for _, want := range []string{
		"CertificateFile=/tmp/x/id_ed25519-cert.pub",
		"IdentitiesOnly=yes",
		"UserKnownHostsFile=/tmp/x/known_hosts",
		"StrictHostKeyChecking=yes",
		"/tmp/notebook-demo.sock:0.0.0.0:8888",
	} {
		if !slices.Contains(args, want) {
			t.Fatalf("missing %q in %v", want, args)
		}
	}
	if args[len(args)-1] != "notebook-demo@hpg1021" {
		t.Fatalf("destination: %s", args[len(args)-1])
	}
	if slices.Contains(args, "StrictHostKeyChecking=no") {
		t.Fatal("host key checking is off")
	}

	args = buildTunnelSSHArgs(credentials, "unix:/run/app.sock", "hpg1021", "31188")
	if !slices.Contains(args, "/tmp/notebook-demo.sock:/run/app.sock") {
		t.Fatalf("unix socket forward missing: %v", args)
	}
}

func TestKnownHostsEntryOnDefaultPort(t *testing.T) {
	if got := knownHostsEntry("gateway", "22", " ssh-ed25519 AAAA \n"); got != "gateway ssh-ed25519 AAAA\n" {
		t.Fatalf("got %q", got)
	}
}

func TestTunnelFailuresGiveUpOnAQuickStreak(t *testing.T) {
	var failures tunnelFailures
	now := time.Now()

	for i := 1; i < tunnelMaxConsecutiveErr; i++ {
		if failures.record(now, now.Add(time.Second)) {
			t.Fatalf("gave up after %d quick failures", i)
		}
		now = now.Add(tunnelRetryDelay)
	}
	if !failures.record(now, now.Add(time.Second)) {
		t.Fatal("kept retrying after the maximum quick failures")
	}
}

func TestTunnelFailuresResetAfterAWorkingTunnel(t *testing.T) {
	var failures tunnelFailures
	start := time.Now()

	// A blip, a reconnect that runs for hours, then another drop: both are first failures.
	if failures.record(start, start.Add(time.Second)) {
		t.Fatal("gave up on the first failure")
	}
	reconnected := start.Add(tunnelRetryDelay)
	if failures.record(reconnected, reconnected.Add(4*time.Hour)) {
		t.Fatal("a drop after hours of working tunnel ended the job")
	}
	if failures.count != 1 {
		t.Fatalf("streak not reset: count=%d", failures.count)
	}
}

func TestTunnelFailuresGiveUpAfterTheGracePeriod(t *testing.T) {
	var failures tunnelFailures
	start := time.Now()

	failures.record(start, start.Add(time.Second))
	later := start.Add(tunnelGracePeriod + 2*time.Second)
	if !failures.record(later.Add(-time.Second), later) {
		t.Fatal("kept retrying past the grace period")
	}
}
