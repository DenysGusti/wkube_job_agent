package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// A job's outputs exist only in its pod (container files, the /mnt/wdrv overlay, the
// workflow volume). If the backend is briefly unavailable when they are uploaded (restarting
// after a crash, a deploy), a single failed attempt loses them. So uploads are retried for
// up to uploadRetryWindow, which keeps the pod, and with it the files, alive through an outage.

// helperPermanentExitCode is the hf_xet helper's exit code for failures a retry won't fix
// (EXIT_PERMANENT in HfXetHelperScript): a rejected shard, no authorization, an upload or
// file registration refused with a 4xx other than 408/429, a missing local file.
const helperPermanentExitCode = 3

// uploadRetryWindow is how long uploads keep being retried, counted from the first failed
// attempt of any upload in this run. All of a job's uploads (outputs, /mnt/wdrv files, log)
// share it, so a long outage holds the job about an hour, not an hour per upload. Once it has
// passed, each later upload still gets one attempt.
const uploadRetryWindow = 60 * time.Minute

var (
	uploadRetryMu    sync.Mutex
	uploadRetryStart time.Time // zero until an upload attempt first fails
)

// retryWindowStart returns when the shared retry window began, starting it now if no upload
// has failed yet.
func retryWindowStart() time.Time {
	uploadRetryMu.Lock()
	defer uploadRetryMu.Unlock()
	if uploadRetryStart.IsZero() {
		uploadRetryStart = retryNow()
	}
	return uploadRetryStart
}

// uploadRetryWaits are the waits between attempts; the last one repeats.
var uploadRetryWaits = []time.Duration{15 * time.Second, 30 * time.Second, time.Minute, 2 * time.Minute, 5 * time.Minute}

// Replaced in tests.
var (
	retryNow  = time.Now
	retryWait = func(ctx context.Context, d time.Duration) error {
		timer := time.NewTimer(d)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return nil
		}
	}
)

// isPermanentUploadError reports a helper failure that a retry would only repeat.
func isPermanentUploadError(err error) bool {
	var exitErr *exec.ExitError
	return errors.As(err, &exitErr) && exitErr.ExitCode() == helperPermanentExitCode
}

// retryUpload runs attempt until it succeeds, fails permanently, or the next wait would pass
// the end of the shared uploadRetryWindow. what names the upload in the logs.
func retryUpload(ctx context.Context, what string, attempt func() error) error {
	for i := 0; ; i++ {
		err := attempt()
		if err == nil {
			if i > 0 {
				fmt.Fprintf(MultiLogWriter, "%s: uploaded on attempt %d\n", what, i+1)
			}
			return nil
		}
		if isPermanentUploadError(err) {
			fmt.Fprintf(MultiLogWriter, "%s: upload failed and a retry would fail the same way: %v\n", what, err)
			return err
		}
		start := retryWindowStart()
		wait := uploadRetryWaits[min(i, len(uploadRetryWaits)-1)]
		if retryNow().Sub(start)+wait > uploadRetryWindow {
			return fmt.Errorf("%w (gave up after %d attempts; uploads have been failing for %s)", err, i+1, retryNow().Sub(start).Round(time.Second))
		}
		fmt.Fprintf(MultiLogWriter, "%s: attempt %d failed: %v; retrying in %s (the server may be restarting)\n", what, i+1, err, wait)
		if waitErr := retryWait(ctx, wait); waitErr != nil {
			return err
		}
	}
}

// uploadFiles uploads the files to projectSlug through the hf_xet helper and registers them,
// retrying as retryUpload does. Each attempt gets a fresh access token. Files already stored
// by an earlier attempt are not sent again (xet deduplication), so a retry costs little.
func uploadFiles(what, projectSlug string, uploadList []uploadFileInfo) error {
	filesJSON, err := json.Marshal(uploadList)
	if err != nil {
		return err
	}
	gatewayServer := strings.TrimRight(getenvWithDefault("ACC_JOB_GATEWAY_SERVER", "https://accelerator.iiasa.ac.at"), "/")
	casEndpoint := gatewayServer + "/api/xet-cas"
	// Create-only: a job may add files to its project but not overwrite ones it was given.
	// A file that already exists is skipped and named in the reply, not replaced; the rest
	// of the batch registers. See bulk_register_xet_objects_create_only in the API.
	registerUrl := gatewayServer + "/api/xet-cas/v1/cas/bulk-register-create-only"

	fmt.Fprintf(MultiLogWriter, "Uploading %d %s via hf_xet...\n", len(uploadList), what)
	key := issueXetRefreshKey(projectSlug)
	defer revokeXetRefreshKey(key)
	extraEnv, timeout := helperRunEnvAndTimeout(key)
	return retryUpload(RootCtx, what, func() error {
		accessToken, expiresAt, err := GetAccessToken()
		if err != nil {
			return fmt.Errorf("failed to retrieve access token: %w", err)
		}
		args := []string{
			"upload",
			projectSlug,
			casEndpoint,
			fmt.Sprintf("xet_session_prj_%s_%s", projectSlug, accessToken),
			fmt.Sprintf("%d", expiresAt),
			registerUrl,
			"-",
		}
		ctx, cancel := context.WithTimeout(RootCtx, timeout)
		defer cancel()
		if err := RunHelperCommandWithStdin(ctx, args, string(filesJSON), extraEnv...); err != nil {
			return fmt.Errorf("hf_xet upload failed: %w", err)
		}
		return nil
	})
}
