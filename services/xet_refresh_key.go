package services

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// hf_xet refreshes its 1-hour Xet token by calling the backend with headers fixed when a
// transfer starts. With the job's access token in them, a transfer longer than about an hour
// fails, so a helper run used to be capped at 30 minutes. Now each transfer gets a Xet refresh
// key from the backend for those headers (it lasts at most 24 hours, is revoked when the transfer
// ends, and the backend revokes a job's keys when the job finishes), and a helper run may take
// as long as the key lives. A backend without keys gets the old behaviour.

const helperTimeoutWithoutKey = 30 * time.Minute
const helperTimeoutWithKey = 24 * time.Hour

func xetRefreshKeyURL() string {
	return strings.TrimRight(getenvWithDefault("ACC_JOB_GATEWAY_SERVER", "https://accelerator.iiasa.ac.at"), "/") +
		"/api/v1/oauth/device/xet-refresh-key/"
}

// issueXetRefreshKey returns a new key, or "" if the backend has none to give.
func issueXetRefreshKey(projectSlug string) string {
	accessToken, _, err := GetAccessToken()
	if err != nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(RootCtx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, xetRefreshKeyURL(), nil)
	if err != nil {
		return ""
	}
	req.Header.Set("Authorization", fmt.Sprintf("Bearer xet_session_prj_%s_%s", projectSlug, accessToken))
	resp, err := HTTPClient.Do(req)
	if err != nil {
		fmt.Fprintf(MultiLogWriter, "No Xet refresh key (%v)\n", err)
		return ""
	}
	defer resp.Body.Close()
	var body struct {
		RefreshKey string `json:"refreshKey"`
	}
	if resp.StatusCode != http.StatusCreated || json.NewDecoder(resp.Body).Decode(&body) != nil {
		io.Copy(io.Discard, resp.Body)
		fmt.Fprintf(MultiLogWriter, "No Xet refresh key (HTTP %d)\n", resp.StatusCode)
		return ""
	}
	return body.RefreshKey
}

// revokeXetRefreshKey revokes the key. Best effort: an unrevoked key still expires.
func revokeXetRefreshKey(key string) {
	if key == "" {
		return
	}
	ctx, cancel := context.WithTimeout(RootCtx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, xetRefreshKeyURL(), nil)
	if err != nil {
		return
	}
	req.Header.Set("Authorization", "Bearer "+key)
	if resp, err := HTTPClient.Do(req); err == nil {
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
}

// helperRunEnvAndTimeout: what to add to a helper run's environment, and how long it may take.
func helperRunEnvAndTimeout(key string) ([]string, time.Duration) {
	if key == "" {
		return nil, helperTimeoutWithoutKey
	}
	return []string{"XET_REFRESH_KEY=" + key}, helperTimeoutWithKey
}
