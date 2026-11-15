package services

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func tokenWithPayload(payload string) string {
	enc := base64.RawURLEncoding
	return enc.EncodeToString([]byte(`{"alg":"ES256"}`)) + "." + enc.EncodeToString([]byte(payload)) + ".sig"
}

func TestGCIDFromAccessToken(t *testing.T) {
	cases := map[string]string{
		tokenWithPayload(`{"type":"JOB","xet_gc_id":"a3f9c1"}`): "a3f9c1",
		tokenWithPayload(`{"type":"JOB"}`):                      "",
		"not-a-jwt":                                             "",
	}
	for token, want := range cases {
		if got := GCIDFromAccessToken(token); got != want {
			t.Errorf("GCIDFromAccessToken(%q) = %q, want %q", token, got, want)
		}
	}
}

func TestXetCacheFolderName(t *testing.T) {
	if got := xetCacheFolderName("a3f9c1"); got != "xet-a3f9c1" {
		t.Errorf("got %q", got)
	}
	if got := xetCacheFolderName(""); got != "xet-default" {
		t.Errorf("got %q", got)
	}
	if got := xetCacheFolderName("../evil"); got != "xet-default" {
		t.Errorf("unsafe ID must not become a path: got %q", got)
	}
}

func TestCleanupStaleXetCaches(t *testing.T) {
	home := t.TempDir()
	now := time.Now()
	mk := func(name string, age time.Duration) string {
		p := filepath.Join(home, name)
		if err := os.MkdirAll(p, 0755); err != nil {
			t.Fatal(err)
		}
		ts := now.Add(-age)
		if err := os.Chtimes(p, ts, ts); err != nil {
			t.Fatal(err)
		}
		return p
	}
	current := mk("xet-new", 48*time.Hour)
	stale := mk("xet-old", 48*time.Hour)
	recent := mk("xet-other", time.Hour)
	unrelated := mk("hub", 48*time.Hour)

	cleanupStaleXetCaches(home, "xet-new", now)

	for _, keep := range []string{current, recent, unrelated} {
		if _, err := os.Stat(keep); err != nil {
			t.Errorf("%s should be kept", keep)
		}
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("%s should be deleted", stale)
	}
}
