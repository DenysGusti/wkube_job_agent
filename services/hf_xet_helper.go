package services

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

const HfXetHelperScript = `import sys
import json
import urllib.request
import urllib.error
import time
import os
import re

# Exit codes the agent reads (helperPermanentExitCode in Go): a temporary failure is retried,
# a permanent one is not (a retry would send the same rejected request).
EXIT_TEMPORARY = 1
EXIT_PERMANENT = 3

class TokenRefresher:
    def __init__(self, cas_token, expires_at):
        self.cas_token = cas_token
        self.expires_at = expires_at
        # After a failed refresh, do not ask again before this time.
        self.retry_after = 0
        try:
            self.project_slug = cas_token.split("xet_session_prj_")[1].split("_")[0]
        except Exception:
            self.project_slug = ""

    def refresh(self):
        import time
        import sys
        import socket
        import json

        # Refresh if token has less than 5 minutes (300 seconds) remaining
        if time.time() < self.expires_at - 300:
            return self.cas_token, self.expires_at
        if time.time() < self.retry_after:
            return self.cas_token, self.expires_at

        try:
            s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
            s.settimeout(30)
            s.connect("__WAGT_SOCK__")
            payload = json.dumps({"action": "get-access-token"}).encode("utf-8")
            s.sendall(payload)
            s.shutdown(socket.SHUT_WR)
            
            resp_bytes = s.recv(4096)
            s.close()
            
            resp = json.loads(resp_bytes.decode("utf-8"))
            if resp.get("status") == "success":
                access_token = resp.get("access_token")
                self.expires_at = resp.get("expires_at")
                self.cas_token = f"xet_session_prj_{self.project_slug}_{access_token}"
                print("Token successfully refreshed via Go IPC socket", file=sys.stderr)
            else:
                self.retry_after = time.time() + 30
                print(f"IPC token request failed: {resp.get('error')}", file=sys.stderr)
        except socket.timeout:
            self.retry_after = time.time() + 30
            print("Token refresh timed out after 30s waiting for IPC server", file=sys.stderr)
        except Exception as e:
            self.retry_after = time.time() + 30
            print(f"Token refresh failed in Python helper: {e}", file=sys.stderr)

        return self.cas_token, self.expires_at

def compute_size(filepath):
    return os.path.getsize(filepath)

def do_download(endpoint, cas_token, expires_at, files_json):
    import hf_xet
    files_list = json.loads(files_json)
    
    refresher = TokenRefresher(cas_token, expires_at)
    current_token, current_expiry = refresher.refresh()
    
    print(f"Starting download of {len(files_list)} files via hf_xet...", file=sys.stderr)
    
    total_size = sum(f.get("file_size", 0) for f in files_list)
    
    def progress_callback(group_report, item_reports):
        downloaded_bytes = group_report.total_bytes_completed
        if total_size > 0:
            percent = (downloaded_bytes / total_size) * 100
            print(f"Download progress: {percent:.2f}% ({downloaded_bytes}/{total_size} bytes)", file=sys.stderr)
        else:
            print(f"Download progress: {downloaded_bytes} bytes", file=sys.stderr)
            
    refresh_url = endpoint.split("/api/")[0] + "/api/v1/oauth/device/cas-token/"
    # The Xet refresh key lets hf_xet refresh for the whole transfer; without one, this run's
    # own token allows one refresh (about an hour).
    refresh_headers = {"Authorization": f"Bearer {os.environ.get('XET_REFRESH_KEY') or current_token}"}

    session = hf_xet.XetSession()
    with session.new_file_download_group(
        endpoint=endpoint,
        token=current_token,
        token_expiry_unix_secs=current_expiry,
        token_refresh_url=refresh_url,
        token_refresh_headers=refresh_headers,
        progress_callback=progress_callback,
        progress_interval_ms=100
    ) as group:
        for f in files_list:
            info = hf_xet.XetFileInfo(f["hash"], f["file_size"])
            group.start_download_file(info, f["destination_path"])
            
    print("DOWNLOAD_SUCCESS")

def report_skipped(body):
    """Name the files the server would not register.

    A job can add files to its project but cannot overwrite ones it did not write
    (the project is read-only under /mnt/wdrv; only the overlay is writable). The
    server skips such a filename instead of failing the batch and returns it with a
    null id, so the job still saves everything else and the log says what was lost.
    """
    try:
        entries = json.loads(body)
    except Exception:
        return
    if not isinstance(entries, list):
        return
    skipped = [e for e in entries if isinstance(e, dict) and e.get("skipped")]
    for entry in skipped:
        print(
            f"NOT SAVED: {entry.get('filename')} \u2014 {entry.get('skipped')}",
            file=sys.stderr,
        )
    if skipped:
        print(
            f"NOT SAVED: {len(skipped)} file(s) were not written to the project. "
            "Write job results to a new path instead of replacing an existing project file.",
            file=sys.stderr,
        )

def do_upload(project_slug, endpoint, cas_token, expires_at, register_url, files_json):
    import hf_xet
    files_list = json.loads(files_json)

    # Compute size for every file BEFORE uploading so the size is guaranteed
    # to match the bytes that will be read by upload_files. Computing it after
    # upload (or relying on hf_xet's upload_info) can cause a race or FUSE stat
    # caching bugs when the file is modified in hf-mount.
    try:
        pre_upload_info = {f["local_path"]: compute_size(f["local_path"]) for f in files_list}
    except OSError as e:
        # A local file problem: retrying does not bring the file back.
        print(f"UPLOAD_FAILED (local file): {e}", file=sys.stderr)
        sys.exit(EXIT_PERMANENT)

    refresher = TokenRefresher(cas_token, expires_at)
    current_token, current_expiry = refresher.refresh()

    refresh_url = endpoint.split("/api/")[0] + "/api/v1/oauth/device/cas-token/"
    # The Xet refresh key lets hf_xet refresh for the whole transfer; without one, this run's
    # own token allows one refresh (about an hour).
    refresh_headers = {"Authorization": f"Bearer {os.environ.get('XET_REFRESH_KEY') or current_token}"}

    session = hf_xet.XetSession()
    try:
        with session.new_upload_commit(
            endpoint=endpoint,
            token=current_token,
            token_expiry_unix_secs=current_expiry,
            token_refresh_url=refresh_url,
            token_refresh_headers=refresh_headers,
        ) as commit:
            handles = []
            for f in files_list:
                h = commit.start_upload_file(f["local_path"])
                handles.append((f, h))
        upload_infos = [(f, h.result()) for f, h in handles]
    except Exception as e:
        text = str(e)
        if "400" in text and "/shards" in text:
            # The server rejected the upload's shard. Usually the node's Xet cache references
            # data that was cleaned up on the server; see HF_XET_CACHE in the job logs.
            print(f"SHARD_REJECTED: {text}", file=sys.stderr)
            print("SHARD_REJECTED: clear this node's Xet cache (HF_XET_CACHE folder), then rerun the job.", file=sys.stderr)
            sys.exit(EXIT_PERMANENT)
        auth_error = getattr(hf_xet, "XetAuthenticationError", None)
        if auth_error is not None and isinstance(e, auth_error):
            print(f"UPLOAD_FAILED (not authorized): {text}", file=sys.stderr)
            sys.exit(EXIT_PERMANENT)
        # hf_xet reports HTTP errors as text, e.g. "HTTP status client error (413 Request
        # Entity Too Large)". A 4xx other than 408/429 is the server refusing this upload
        # (read-only job, upload limit): a retry gets the same answer.
        refused = re.search(r"HTTP status client error \((\d{3})", text)
        if refused and refused.group(1) not in ("408", "429"):
            print(f"UPLOAD_FAILED (refused by the server, HTTP {refused.group(1)}): {text}", file=sys.stderr)
            sys.exit(EXIT_PERMANENT)
        # Anything else (server unreachable or restarting, 5xx, network): the agent retries.
        print(f"UPLOAD_FAILED: {text}", file=sys.stderr)
        sys.exit(EXIT_TEMPORARY)

    registration_items = []
    for f, upload_info in upload_infos:
        file_size_val = pre_upload_info[f["local_path"]]
        # No content_type: the server guesses it from the filename.
        registration_items.append({
            "filename": f"{project_slug}/{f['remote_path']}",
            "merkle_hash": upload_info.xet_info.hash,
            "file_size": file_size_val,
        })

    current_token, _ = refresher.refresh()
    payload = json.dumps({"items": registration_items}).encode("utf-8")
    req = urllib.request.Request(
        register_url,
        data=payload,
        headers={
            "Content-Type": "application/json",
            "X-Project-Slug": project_slug,
            "Authorization": f"Bearer {current_token}"
        },
        method="POST"
    )

    try:
        with urllib.request.urlopen(req) as resp:
            body = resp.read().decode("utf-8")
            print(f"REGISTER_SUCCESS: {body}")
            report_skipped(body)
    except urllib.error.HTTPError as e:
        print(f"REGISTER_FAILED: {e.code} - {e.read().decode('utf-8')}", file=sys.stderr)
        # 4xx other than 408/429 is the request itself (path, permissions, limits): a retry
        # sends the same request. 5xx, 408 and 429 may pass later.
        temporary = e.code >= 500 or e.code in (408, 429)
        sys.exit(EXIT_TEMPORARY if temporary else EXIT_PERMANENT)
    except Exception as e:
        print(f"REGISTER_FAILED: {e}", file=sys.stderr)
        sys.exit(EXIT_TEMPORARY)

def main():
    if len(sys.argv) < 2:
        print("Usage: hf_xet_helper.py [download|upload] ...", file=sys.stderr)
        sys.exit(1)
        
    cmd = sys.argv[1]
    if cmd == "download":
        endpoint = sys.argv[2]
        cas_token = sys.argv[3]
        expires_at = int(sys.argv[4])
        files_json = sys.argv[5]
        if files_json == "-":
            files_json = sys.stdin.read()
        do_download(endpoint, cas_token, expires_at, files_json)
    elif cmd == "upload":
        project_slug = sys.argv[2]
        endpoint = sys.argv[3]
        cas_token = sys.argv[4]
        expires_at = int(sys.argv[5])
        register_url = sys.argv[6]
        files_json = sys.argv[7]
        if files_json == "-":
            files_json = sys.stdin.read()
        do_upload(project_slug, endpoint, cas_token, expires_at, register_url, files_json)
    else:
        print(f"Unknown command: {cmd}", file=sys.stderr)
        sys.exit(1)

if __name__ == "__main__":
    main()
`

const RuntimeDir = "/mnt/tmp/.wkube_agent/xet_python"
const LocalDevDir = "/agent/xet_python"

// WriteHelperScript writes the helper python script to the temporary execution directory.
func WriteHelperScript() error {
	destDir := "/mnt/tmp/.wkube_agent"
	if _, err := os.Stat(destDir); os.IsNotExist(err) {
		destDir = "/agent" // Local dev fallback
	}
	if err := os.MkdirAll(destDir, 0755); err != nil {
		return fmt.Errorf("failed to create runtime dir: %w", err)
	}
	destPath := filepath.Join(destDir, "hf_xet_helper.py")
	script := strings.Replace(HfXetHelperScript, "__WAGT_SOCK__", WagtSocketPath, 1)
	return os.WriteFile(destPath, []byte(script), 0644)
}

// GetPythonInterpreter resolves the best python interpreter path pre-built in the container.
func GetPythonInterpreter() (string, error) {
	// 1. Check in the Kubernetes mounted agent shared volume
	targetPython := filepath.Join(RuntimeDir, "bin", "python3")
	if _, err := os.Stat(targetPython); err == nil {
		return targetPython, nil
	}

	// 2. Check in local development /agent folder fallback
	devPython := filepath.Join(LocalDevDir, "bin", "python3")
	if _, err := os.Stat(devPython); err == nil {
		return devPython, nil
	}

	return "", fmt.Errorf("pre-packaged standalone Python environment with hf_xet not found under %s or %s", RuntimeDir, LocalDevDir)
}


// RunHelperCommand executes the hf_xet helper python subcommand.
func RunHelperCommand(ctx context.Context, args []string) error {
	if err := WriteHelperScript(); err != nil {
		return err
	}

	pythonBin, err := GetPythonInterpreter()
	if err != nil {
		return err
	}

	destDir := "/mnt/tmp/.wkube_agent"
	if _, err := os.Stat(destDir); os.IsNotExist(err) {
		destDir = "/agent" // Local dev fallback
	}
	scriptPath := filepath.Join(destDir, "hf_xet_helper.py")
	fullArgs := append([]string{scriptPath}, args...)

	helperEnv := xetHelperEnv(destDir)

	cmd := exec.CommandContext(ctx, pythonBin, fullArgs...)
	cmd.Stdout = MultiLogWriter
	cmd.Stderr = MultiLogWriter
	cmd.Env = append(os.Environ(), helperEnv...)

	return cmd.Run()
}

// RunHelperCommandWithStdin executes the hf_xet helper python subcommand, passing stdinData to its
// stdin and extraEnv ("NAME=value") to its environment.
func RunHelperCommandWithStdin(ctx context.Context, args []string, stdinData string, extraEnv ...string) error {
	if err := WriteHelperScript(); err != nil {
		return err
	}

	pythonBin, err := GetPythonInterpreter()
	if err != nil {
		return err
	}

	destDir := "/mnt/tmp/.wkube_agent"
	if _, err := os.Stat(destDir); os.IsNotExist(err) {
		destDir = "/agent" // Local dev fallback
	}
	scriptPath := filepath.Join(destDir, "hf_xet_helper.py")
	fullArgs := append([]string{scriptPath}, args...)

	helperEnv := xetHelperEnv(destDir)

	cmd := exec.CommandContext(ctx, pythonBin, fullArgs...)
	cmd.Stdout = MultiLogWriter
	cmd.Stderr = MultiLogWriter
	cmd.Stdin = strings.NewReader(stdinData)
	cmd.Env = append(append(os.Environ(), helperEnv...), extraEnv...)

	return cmd.Run()
}


// staleXetCacheAge is how long an unused xet-<gc_id> cache folder is kept before it's deleted.
const staleXetCacheAge = 24 * time.Hour

var (
	xetCacheCleanupOnce sync.Once
	safeGCID            = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
)

// xetCacheFolderName returns the Xet cache folder name for a GC ID. Pods on a node share the
// cache, so instead of deleting it when the server's GC ID changes, each ID gets its own folder:
// a new ID means a new, empty cache.
func xetCacheFolderName(gcID string) string {
	if gcID == "" || !safeGCID.MatchString(gcID) {
		return "xet-default"
	}
	return "xet-" + gcID
}

// cleanupStaleXetCaches deletes xet-* folders other than `keep` that haven't been used for a day.
func cleanupStaleXetCaches(hfHome, keep string, now time.Time) {
	entries, err := os.ReadDir(hfHome)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), "xet-") || e.Name() == keep {
			continue
		}
		info, err := e.Info()
		if err != nil || now.Sub(info.ModTime()) < staleXetCacheAge {
			continue
		}
		if err := os.RemoveAll(filepath.Join(hfHome, e.Name())); err != nil {
			fmt.Fprintf(MultiLogWriter, "Warning: failed to remove old Xet cache %s: %v\n", e.Name(), err)
		}
	}
}

// xetHelperEnv returns HF_HOME and HF_XET_CACHE for the helper. HF_XET_CACHE is
// <HF_HOME>/xet-<gc_id>, where the GC ID comes from the current access token.
func xetHelperEnv(destDir string) []string {
	hfHome := "/mnt/tmp/hf_cache"
	if destDir == "/agent" {
		hfHome = "/agent/hf_cache"
	}
	if err := os.MkdirAll(hfHome, 0755); err != nil {
		fmt.Fprintf(MultiLogWriter, "Warning: failed to create HF_HOME: %v\n", err)
	}

	gcID := ""
	if token, _, err := GetAccessToken(); err == nil {
		gcID = GCIDFromAccessToken(token)
	} else {
		fmt.Fprintf(MultiLogWriter, "Warning: could not get access token for the GC ID: %v\n", err)
	}
	folder := xetCacheFolderName(gcID)
	xetCache := filepath.Join(hfHome, folder)
	if err := os.MkdirAll(xetCache, 0755); err != nil {
		fmt.Fprintf(MultiLogWriter, "Warning: failed to create HF_XET_CACHE: %v\n", err)
	}
	// Mark the folder as in use, so other pods' cleanup keeps it.
	now := time.Now()
	_ = os.Chtimes(xetCache, now, now)

	xetCacheCleanupOnce.Do(func() { cleanupStaleXetCaches(hfHome, folder, now) })

	return []string{
		"HF_HOME=" + hfHome,
		"HF_XET_CACHE=" + xetCache,
		// "RUST_LOG=debug",
		// "HF_XET_LOG_DEST=stderr",
	}
}
