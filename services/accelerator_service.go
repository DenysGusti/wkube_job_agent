package services

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

var (
	tokenMutex          sync.Mutex
	currentRefreshToken string
	cachedAccessToken   string
	cachedExpiresAt     time.Time

	// refreshFailures counts consecutive transient failures (network errors, 5xx);
	// no refresh request is sent before nextRefreshAttempt.
	refreshFailures    int
	nextRefreshAttempt time.Time
)

const maxRefreshBackoff = 5 * time.Minute

// rejectedTokenRetry is the wait after the server rejects the refresh token (400/401/403).
// Usually the token is dead (expired or already rotated), but the server also answers 401
// on internal errors, so it is still retried, rarely, instead of never.
const rejectedTokenRetry = 5 * time.Minute

// tokenUnavailable returns the cached access token while it has not yet expired,
// so a failed refresh does not break callers early; otherwise it returns err.
func tokenUnavailable(now time.Time, err error) (string, int64, error) {
	if cachedAccessToken != "" && now.Before(cachedExpiresAt) {
		return cachedAccessToken, cachedExpiresAt.Unix(), nil
	}
	return "", 0, err
}

// recordRefreshFailure schedules the next allowed refresh attempt with exponential backoff.
func recordRefreshFailure(now time.Time) time.Duration {
	refreshFailures++
	delay := maxRefreshBackoff
	if refreshFailures <= 9 {
		delay = time.Second << (refreshFailures - 1)
		if delay > maxRefreshBackoff {
			delay = maxRefreshBackoff
		}
	}
	nextRefreshAttempt = now.Add(delay)
	return delay
}

// GetAccessToken retrieves a valid access token. If no valid access token is cached,
// it exchanges ACC_JOB_API_REFRESH_TOKEN (with token rotation) and caches it.
func GetAccessToken() (string, int64, error) {
	tokenMutex.Lock()
	defer tokenMutex.Unlock()

	now := time.Now()
	// Reuse cached access token if it has at least 5 minutes remaining
	if cachedAccessToken != "" && now.Before(cachedExpiresAt.Add(-5*time.Minute)) {
		return cachedAccessToken, cachedExpiresAt.Unix(), nil
	}

	if currentRefreshToken == "" {
		currentRefreshToken = os.Getenv("ACC_JOB_API_REFRESH_TOKEN")
	}

	if currentRefreshToken == "" {
		return "", 0, fmt.Errorf("ACC_JOB_API_REFRESH_TOKEN environment variable is not set")
	}

	if now.Before(nextRefreshAttempt) {
		return tokenUnavailable(now, fmt.Errorf("token refresh is backing off until %s after a failed attempt", nextRefreshAttempt.Format(time.RFC3339)))
	}

	gatewayServer := getenvWithDefault(
		"ACC_JOB_GATEWAY_SERVER",
		"https://accelerator.iiasa.ac.at",
	)
	refreshURL := fmt.Sprintf("%s/api/v1/oauth/device/access-token/", strings.TrimRight(gatewayServer, "/"))

	type RefreshPayload struct {
		RefreshToken string `json:"refresh_token"`
	}
	type RefreshResponse struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}

	payloadBytes, err := json.Marshal(RefreshPayload{RefreshToken: currentRefreshToken})
	if err != nil {
		return "", 0, fmt.Errorf("failed to marshal refresh payload: %w", err)
	}

	req, err := http.NewRequest("POST", refreshURL, bytes.NewBuffer(payloadBytes))
	if err != nil {
		return "", 0, fmt.Errorf("failed to create refresh request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	// Use HTTPClientWithRetry since it handles connection errors/retries and is defined in config.go
	resp, err := HTTPClientWithRetry.Do(req)
	if err != nil {
		recordRefreshFailure(now)
		return tokenUnavailable(now, fmt.Errorf("failed to send refresh token request: %w", err))
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		errBody, _ := io.ReadAll(resp.Body)
		switch resp.StatusCode {
		case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden:
			nextRefreshAttempt = now.Add(rejectedTokenRetry)
		default:
			recordRefreshFailure(now)
		}
		return tokenUnavailable(now, fmt.Errorf("refresh token request returned status %d: %s", resp.StatusCode, string(errBody)))
	}

	var respData RefreshResponse
	if err := json.NewDecoder(resp.Body).Decode(&respData); err != nil {
		recordRefreshFailure(now)
		return tokenUnavailable(now, fmt.Errorf("failed to decode refresh response: %w", err))
	}

	if respData.AccessToken == "" {
		recordRefreshFailure(now)
		return tokenUnavailable(now, fmt.Errorf("refresh response did not contain access token"))
	}

	refreshFailures = 0
	nextRefreshAttempt = time.Time{}

	// Update the refresh token for the next rotation
	currentRefreshToken = respData.RefreshToken
	cachedAccessToken = respData.AccessToken
	// Assume 1 hour access token lifetime, expire slightly earlier (50 minutes)
	cachedExpiresAt = now.Add(50 * time.Minute)

	return cachedAccessToken, cachedExpiresAt.Unix(), nil
}

func getenvWithDefault(key, fallback string) string {
	if value, ok := os.LookupEnv(key); ok {
		return value
	}
	return fallback
}

func CreateRequest(method, endpoint string, body []byte) (*http.Request, error) {
	gatewayServer := getenvWithDefault(
		"ACC_JOB_GATEWAY_SERVER",
		"https://accelerator.iiasa.ac.at",
	)

	authToken, _, err := GetAccessToken()
	if err != nil {
		return nil, fmt.Errorf("failed to retrieve access token: %w", err)
	}

	url := fmt.Sprintf("%s/api/v1/ajob-cli%s", gatewayServer, endpoint)
	var req *http.Request

	if body != nil {
		req, err = http.NewRequest(method, url, bytes.NewBuffer(body))
	} else {
		req, err = http.NewRequest(method, url, nil)
	}

	if err != nil {
		return nil, fmt.Errorf("error creating HTTP request: %v", err)
	}

	req.Header.Set("X-Authorization", authToken)
	req.Header.Set("Content-Type", "application/json")

	return req, nil
}

func HandleHTTPError(resp *http.Response) error {
	if resp == nil {
		return fmt.Errorf("response is nil with status")
	}

	var body string
	if resp.Body != nil {
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			return fmt.Errorf("failed to read response body (status %d): %w", resp.StatusCode, err)
		}
		body = string(b)
	}

	return fmt.Errorf("received status %d, response: %s", resp.StatusCode, body)
}

func EnumerateFilesByPrefix(prefix string) ([]string, error) {
	// Extract the project slug from the prefix (assuming the prefix starts with the project slug)
	projectSlug := strings.Split(prefix, "/")[0]

	// Base64 encode the prefix
	b64EncodedPrefix := base64.StdEncoding.EncodeToString([]byte(prefix))

	// Construct the endpoint
	endpoint := fmt.Sprintf("/%s/enumerate-all-files/%s", projectSlug, b64EncodedPrefix)

	// Create the HTTP request
	req, err := CreateRequest("GET", endpoint, nil)
	if err != nil {
		return nil, err
	}

	// Send the request
	resp, err := HTTPClientWithRetry.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		err := HandleHTTPError(resp)
		return nil, fmt.Errorf("GET %s returned not okay status %v", endpoint, err)
	}

	// Decode the response
	var result []string
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, err
	}

	return result, nil
}

type StatusEventDataType struct {
	NewStatus string `json:"new_status"`
}

// NestedData represents the nested data structure
type UpdateStatusEventPostData struct {
	Type            string              `json:"type"`
	StatusEventData StatusEventDataType `json:"data"`
}

type SignedURLResponse struct {
	UploadURL   string `json:"upload_url"`
	IsHealthy   bool   `json:"is_healthy"`
}

type HealthCheckResponse struct {
	IsHealthy bool `json:"is_healthy"`
}

func SendWebhookEvent(eventType string, payload interface{}) error {
	// Wrap payload with event type
	eventData := map[string]interface{}{
		"type": eventType,
		"data": payload,
	}

	jsonEventData, err := json.Marshal(eventData)
	if err != nil {
		return fmt.Errorf("error marshaling webhook event JSON: %v", err)
	}

	_, err = sendWebhookEventOnce(HTTPClientWithRetry, jsonEventData)
	return err
}

// sendWebhookEventOnce posts one webhook event. temporary reports a failure that may pass
// on a later try: no access token yet, no connection, or a 5xx, 408 or 429 answer.
func sendWebhookEventOnce(client *http.Client, jsonEventData []byte) (temporary bool, err error) {
	endpoint := "/webhook-event/"

	req, err := CreateRequest("POST", endpoint, jsonEventData)
	if err != nil {
		return true, fmt.Errorf("error creating HTTP request: %v", err)
	}

	resp, err := client.Do(req)
	if err != nil {
		return true, fmt.Errorf("error sending webhook HTTP request: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		temporary := resp.StatusCode >= 500 || resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode == http.StatusTooManyRequests
		return temporary, fmt.Errorf("POST %s returned non-OK status: %v", endpoint, HandleHTTPError(resp))
	}

	return false, nil
}

// statusRetryWindow is how long a status update keeps being retried while the backend is
// unreachable or failing (restarting after a crash, a deploy). Without it a job's final
// status (DONE, ERROR) is lost and the job looks stuck.
const statusRetryWindow = 10 * time.Minute

// statusRetryWaits are the waits between status update attempts; the last one repeats.
var statusRetryWaits = []time.Duration{5 * time.Second, 10 * time.Second, 20 * time.Second, 40 * time.Second, time.Minute}

func UpdateJobStatus(newStatus string) error {
	payload := StatusEventDataType{NewStatus: newStatus}
	jsonEventData, err := json.Marshal(map[string]interface{}{"type": "STATUS_UPDATE", "data": payload})
	if err != nil {
		return fmt.Errorf("error marshaling webhook event JSON: %v", err)
	}

	start := retryNow()
	for i := 0; ; i++ {
		// HTTPClient, not HTTPClientWithRetry: the retries are here, each with a fresh request.
		temporary, err := sendWebhookEventOnce(HTTPClient, jsonEventData)
		if err == nil {
			if i > 0 {
				fmt.Fprintf(MultiLogWriter, "Status %s sent on attempt %d\n", newStatus, i+1)
			}
			return nil
		}
		if !temporary {
			return err
		}
		wait := statusRetryWaits[min(i, len(statusRetryWaits)-1)]
		if retryNow().Sub(start)+wait > statusRetryWindow {
			return fmt.Errorf("%w (gave up after %d attempts)", err, i+1)
		}
		fmt.Fprintf(MultiLogWriter, "Status %s: attempt %d failed: %v; retrying in %s\n", newStatus, i+1, err, wait)
		if retryWait(RootCtx, wait) != nil {
			return err
		}
	}
}

func ReportNodeName() error {
	type NodeNameReportDataType struct {
		Name string `json:"name"`
	}
	nodeName := os.Getenv("CLUSTER_NODE_NAME")
	if nodeName == "" {
		fmt.Fprintf(MultiLogWriter, "CLUSTER_NODE_NAME environment variable not found")
		return nil
	}
	payload := NodeNameReportDataType{Name: nodeName}

	return SendWebhookEvent("NODE_NAME", payload)
}

func SendBatch(lines []byte, logFilename string, cancel context.CancelFunc) error {
	signedURLEndpoint := fmt.Sprintf("/presigned-log-upload-url/?filename=%s.log", logFilename)
	req, err := CreateRequest("GET", signedURLEndpoint, nil)
	if err != nil {
		return err
	}

	resp, err := HTTPClientWithRetry.Do(req)
	if err != nil {
		return fmt.Errorf("error getting signed URL: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		err := HandleHTTPError(resp)
		return fmt.Errorf("GET %s returned not okay status %v", signedURLEndpoint, err)
	}

	var signedURLResponse SignedURLResponse
	if err := json.NewDecoder(resp.Body).Decode(&signedURLResponse); err != nil {
		return fmt.Errorf("error decoding signed URL response: %v", err)
	}

	// PUT log data to signed URL
	putReq, err := http.NewRequest("PUT", signedURLResponse.UploadURL, bytes.NewReader(lines))
	if err != nil {
		return fmt.Errorf("error creating PUT request for chunk: %v", err)
	}

	putResp, err := HTTPClient.Do(putReq)
	if err != nil {
		return fmt.Errorf("error sending batch over HTTP: %v", err)
	}
	defer putResp.Body.Close()

	if putResp.StatusCode != http.StatusOK {
		err := HandleHTTPError(putResp)
		return fmt.Errorf("PUT %s returned not okay status %v", signedURLResponse.UploadURL, err)
	}

	if !signedURLResponse.IsHealthy {

		fmt.Fprintf(MultiLogWriter, "Health check failed: job is not healthy\n")

		if cancel != nil {
			cancel()
		}
	}

	return nil
}

func CheckHealth(cancel context.CancelFunc) (bool, error) {
	endpoint := "/is-healthy/"
	req, err := CreateRequest("GET", endpoint, nil)
	if err != nil {
		return false, err
	}

	resp, err := HTTPClientWithRetry.Do(req)
	if err != nil {
		return false, fmt.Errorf("error checking health: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		err := HandleHTTPError(resp)
		return false, fmt.Errorf("GET %s returned not okay status %v", endpoint, err)
	}

	var healthCheckResponse HealthCheckResponse
	if err := json.NewDecoder(resp.Body).Decode(&healthCheckResponse); err != nil {
		return false, fmt.Errorf("error decoding health check response: %v", err)
	}

	if !healthCheckResponse.IsHealthy {
		if cancel != nil {
			cancel()
		}
	}

	return healthCheckResponse.IsHealthy, nil
}

type RegisterValidationPayload struct {
	ValidatedFilename             string          `json:"validated_filename"`
	DatasetTemplateID             int             `json:"dataset_template_id"`
	ValidatedMetadata             json.RawMessage `json:"validated_metadata"`
	ValidationSupportingFilenames []string        `json:"validation_supporting_filenames"`
}

func RegisterValidationWithFilename(payload *RegisterValidationPayload) (bool, error) {
	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		return false, fmt.Errorf("failed to marshal payload: %w", err)
	}

	httpReq, err := CreateRequest("PUT", "/register-validation-with-filename/", payloadBytes)
	if err != nil {
		return false, fmt.Errorf("failed to create gateway request: %w", err)
	}

	resp, err := HTTPClientWithRetry.Do(httpReq)
	if err != nil {
		return false, fmt.Errorf("gateway request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respBytes, _ := io.ReadAll(resp.Body)
		return false, fmt.Errorf("gateway returned status %d: %s", resp.StatusCode, string(respBytes))
	}

	var result bool
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return false, fmt.Errorf("failed to decode gateway response: %w", err)
	}

	return result, nil
}


// GCIDFromAccessToken reads the server's GC ID (claim "xet_gc_id") from an access token's
// payload. The value is only compared for equality, so the signature isn't checked.
// Returns "" when the token has no such claim (GC ID not set on the server).
func GCIDFromAccessToken(token string) string {
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return ""
	}
	var claims struct {
		GCID string `json:"xet_gc_id"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return ""
	}
	return claims.GCID
}
