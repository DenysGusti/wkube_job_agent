package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/iiasa/wkube-job-agent/services"
)

func abortIfCancelled(ctx context.Context, where string) error {
	if ctx.Err() != nil {
		return fmt.Errorf("context cancelled during %s — aborting", where)
	}
	return nil
}

func isMountPoint(path string) bool {
	stat, err := os.Lstat(path)
	if err != nil {
		return false
	}
	parentStat, err := os.Lstat(filepath.Dir(path))
	if err != nil {
		return false
	}
	
	statDev := stat.Sys().(*syscall.Stat_t).Dev
	parentDev := parentStat.Sys().(*syscall.Stat_t).Dev
	
	return statDev != parentDev
}

// scopedMountReady reports whether an interactive job's mounts work. In scoped mode /mnt/wdrv
// holds only the job's folder (WDRV_FOLDER, possibly read-only), its own heartbeat marker and
// hf-mount's special files, each mounted on its own, so /mnt/wdrv is not a mountpoint and
// can't be written to.
func scopedMountReady() bool {
	marker := filepath.Join("/mnt/wdrv", ".wagt_alive", os.Getenv("JOB_GID"))
	if _, err := os.ReadFile(marker); err != nil {
		return false
	}
	if folder := os.Getenv("WDRV_FOLDER"); folder != "" {
		path := filepath.Join("/mnt/wdrv", folder)
		if !isMountPoint(path) {
			return false
		}
		if _, err := os.ReadDir(path); err != nil {
			return false
		}
	}
	return true
}

func waitForMount(ctx context.Context) error {
	// If the mountpoint directory doesn't exist, it wasn't configured for this pod.
	if _, err := os.Stat("/mnt/wdrv"); os.IsNotExist(err) {
		return nil
	}

	if services.ScopedMount() {
		fmt.Fprintln(services.MultiLogWriter, "Waiting for this interactive job's folder on /mnt/wdrv to become ready...")
		for i := 1; i <= 180; i++ {
			if scopedMountReady() {
				fmt.Fprintf(services.MultiLogWriter, "Folder on /mnt/wdrv is ready (attempt %d/180)\n", i)
				return nil
			}
			fmt.Fprintf(services.MultiLogWriter, "  attempt %d/180: folder on /mnt/wdrv not readable yet, sleeping 5s...\n", i)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(5 * time.Second):
			}
		}
		return fmt.Errorf("FATAL: the folder on /mnt/wdrv did not become readable within 900s (15 minutes)")
	}

	jobID := os.Getenv("JOB_ID")
	probeFile := filepath.Join("/mnt/wdrv", fmt.Sprintf(".wagt_init_probe_%s", jobID))

	fmt.Fprintln(services.MultiLogWriter, "Waiting for FUSE mount on /mnt/wdrv to become ready...")

	// Create a cleanup function for the probe file
	cleanup := func() {
		_ = os.Remove(probeFile)
	}
	defer cleanup()

	for i := 1; i <= 180; i++ {
		// First check if it's a mountpoint using pure Go device ID comparison
		if isMountPoint("/mnt/wdrv") {
			// Try writing to the probe file
			err := os.WriteFile(probeFile, []byte("wagt-probe-ok"), 0644)
			if err == nil {
				// Try reading it back
				data, err := os.ReadFile(probeFile)
				if err == nil && string(data) == "wagt-probe-ok" {
					fmt.Fprintf(services.MultiLogWriter, "FUSE mount /mnt/wdrv is ready and I/O works (attempt %d/180)\n", i)
					return nil
				}
			}
			fmt.Fprintf(services.MultiLogWriter, "  attempt %d/180: /mnt/wdrv is mounted but I/O probe failed (FUSE not ready yet), sleeping 5s...\n", i)
		} else {
			fmt.Fprintf(services.MultiLogWriter, "  attempt %d/180: /mnt/wdrv is not a mountpoint yet, sleeping 5s...\n", i)
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}

	return fmt.Errorf("FATAL: FUSE mount /mnt/wdrv did not become I/O-ready within 900s (15 minutes)")
}

func cmdRun(command string) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	services.Init(ctx, cancel)

	go services.StartIPCServer(ctx)

	var cmd *exec.Cmd

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGTERM, syscall.SIGINT)

	go func() {
		sig := <-sigChan
		fmt.Fprintf(services.MultiLogWriter, "Received signal: %s — forwarding to child process\n", sig)
		
		podID := os.Getenv("POD_ID")
		if podID == "" {
			podID = "unknown"
		}
		evictedPath := fmt.Sprintf("/mnt/tmp/.wkube_agent/%s/evicted", podID)
		if err := os.WriteFile(evictedPath, []byte("evicted\n"), 0644); err != nil {
			fmt.Fprintf(services.MultiLogWriter, "warning: could not touch evicted file: %v\n", err)
		}

		if cmd != nil && cmd.Process != nil {
			syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		}
		cancel()
	}()

	go func() {
		<-ctx.Done()
		if cmd != nil && cmd.Process != nil {
			pgid := -cmd.Process.Pid
			fmt.Printf("Context cancelled — killing process group %d\n", -pgid)
			syscall.Kill(pgid, syscall.SIGTERM)
			time.AfterFunc(10*time.Second, func() {
				syscall.Kill(pgid, syscall.SIGKILL)
			})
		}
	}()

	exitCode := 0

	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintf(services.MultiLogWriter, "Panic: %v\nStack trace: %s\n", r, debug.Stack())
			exitCode = 1
		}

		if err := os.WriteFile(services.JobExitCodePath, []byte(strconv.Itoa(exitCode)+"\n"), 0644); err != nil {
			fmt.Fprintf(services.MultiLogWriter, "error writing exit code: %v\n", err)
		}

		podID := os.Getenv("POD_ID")
		if podID == "" {
			podID = "unknown"
		}
		mainDonePath := fmt.Sprintf("/mnt/tmp/.wkube_agent/%s/main_done", podID)
		if err := os.WriteFile(mainDonePath, []byte("done\n"), 0644); err != nil {
			fmt.Fprintf(services.MultiLogWriter, "warning: could not touch main_done file: %v\n", err)
		}

		services.FlushLogMasker()
		cancel()
		services.RemoteLogSink.Wait()
		services.RemoteLogSink.FinalFlush()

		counterStr := strconv.Itoa(services.GetLogCounter()) + "\n"
		if err := os.WriteFile(services.LogCounterPath, []byte(counterStr), 0644); err != nil {
			fmt.Fprintf(services.MultiLogWriter, "error writing log counter: %v\n", err)
		}

		cmdFinalize()
	}()

	// We will create the cmd inside the retry loop below

	if err := services.UpdateJobStatus("MAPPING_INPUTS"); err != nil {
		fmt.Fprintf(services.MultiLogWriter, "error updating status to MAPPING_INPUTS: %v\n", err)
		exitCode = 1
		return
	}

	if err := waitForMount(ctx); err != nil {
		fmt.Fprintf(services.MultiLogWriter, "%v\n", err)
		exitCode = 1
		return
	}

	// Mark this job alive in the shared overlay before sweeping, so concurrent
	// sweeps on the same node never treat its files as abandoned.
	if err := services.StartOverlayHeartbeat(); err != nil {
		fmt.Fprintf(services.MultiLogWriter, "error: %v\n", err)
		exitCode = 1
		return
	}
	services.SweepStaleOverlayFiles()

	if err := services.PreProcessMappings(); err != nil {
		fmt.Fprintf(services.MultiLogWriter, "error in pre-process-mappings: %v\n", err)
		exitCode = 1
		return
	}

	if err := abortIfCancelled(ctx, "input mappings"); err != nil {
		fmt.Fprintf(services.MultiLogWriter, "%v\n", err)
		exitCode = 1
		return
	}

	if err := services.UpdateJobStatus("PROCESSING"); err != nil {
		fmt.Fprintf(services.MultiLogWriter, "error updating status to PROCESSING: %v\n", err)
		exitCode = 1
		return
	}

	if err := services.ReportNodeName(); err != nil {
		fmt.Fprintf(services.MultiLogWriter, "error reporting node name: %v\n", err)
	}

	if socketAddress := os.Getenv("interactive_socket"); socketAddress != "" {
		tunnelErrCh := make(chan error, 1)
		services.StartTunnelWithRestart(ctx, socketAddress, tunnelErrCh)
		// Sleep and wake: stop the app when nobody has used it for IDLE_TIMEOUT_MINUTES.
		services.StartIdleShutdown(ctx, socketAddress, cancel)

		go func() {
			select {
			case err := <-tunnelErrCh:
				fmt.Fprintf(services.MultiLogWriter, "Tunnel broke: %v — shutting down job\n", err)
				cancel()
			case <-ctx.Done():
			}
		}()
	}

	if err := abortIfCancelled(ctx, "tunnel setup"); err != nil {
		fmt.Fprintf(services.MultiLogWriter, "%v\n", err)
		exitCode = 1
		return
	}

	globalStartTime := time.Now()
	for attempt := 1; attempt <= 12; attempt++ {
		if shellPath, err := exec.LookPath("sh"); err == nil {
			cmd = exec.CommandContext(ctx, shellPath, "-c", command)
		} else {
			parts := strings.Fields(command)
			if len(parts) > 0 {
				cmd = exec.CommandContext(ctx, parts[0], parts[1:]...)
			} else {
				fmt.Fprintf(services.MultiLogWriter, "Error: empty command string\n")
				exitCode = 1
				return
			}
		}
		
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Env = append(os.Environ(), "PYTHONUNBUFFERED=1")
		
		var stderrBuf ringBuffer
		stderrBuf.max = 64 * 1024 // 64KB limit
		cmd.Stdout = services.MultiLogWriter
		// Write to both the log and our bounded buffer to inspect for errors
		cmd.Stderr = io.MultiWriter(services.MultiLogWriter, &stderrBuf)

		if err := cmd.Start(); err != nil {
			fmt.Fprintf(services.MultiLogWriter, "error starting command: %v\n", err)
			exitCode = 1
			return
		}

		err := cmd.Wait()
		if err == nil {
			exitCode = 0
			if reportErr := services.VerboseResourceReport(); reportErr != nil {
				fmt.Fprintf(services.MultiLogWriter, "Error generating resource report: %v\n", reportErr)
			}
			break
		}

		// If the command failed and stderr mentions missing files in /mnt/wdrv,
		// we retry if we are still within the first 2 minutes of the total execution time.
		if time.Since(globalStartTime) < 2*time.Minute && ctx.Err() == nil {
			stderrStr := stderrBuf.String()
			if strings.Contains(stderrStr, "No such file or directory") && strings.Contains(stderrStr, "/mnt/wdrv") {
				fmt.Fprintf(services.MultiLogWriter, "\n[Agent] Detected missing /mnt/wdrv file. Refreshing the mount and retrying script in 10s (attempt %d/12)...\n\n", attempt)
				time.Sleep(10 * time.Second)
				services.RefreshWdrv()
				continue
			}
		}

		if ctx.Err() != nil {
			fmt.Fprintf(services.MultiLogWriter, "Command interrupted due to context cancellation: %v\n", ctx.Err())
		} else {
			fmt.Fprintf(services.MultiLogWriter, "command execution error: %v\n", err)
		}
		if exitErr, ok := err.(*exec.ExitError); ok {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = 1
		}
		if reportErr := services.VerboseResourceReport(); reportErr != nil {
			fmt.Fprintf(services.MultiLogWriter, "Error generating resource report: %v\n", reportErr)
		}
		break
	}
}

func cmdFinalize() {
	exitCode := 1

	exitCodeRaw, err := os.ReadFile(services.JobExitCodePath)
	if err == nil {
		if n, err := strconv.Atoi(strings.TrimSpace(string(exitCodeRaw))); err == nil {
			exitCode = n
		}
	}

	counterRaw, err := os.ReadFile(services.LogCounterPath)
	if err == nil {
		cleaned := strings.TrimSpace(string(counterRaw))
		if n, err := strconv.Atoi(cleaned); err == nil {
			services.SetLogCounter(n)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Pass a dummy cancel function to services.Init in order to NOT cancel the finalizer context on health check failure.
	services.Init(ctx, func() {
		fmt.Fprintf(services.MultiLogWriter, "Health check failed: job is not healthy\n")
	})

	if reason := os.Getenv("WAGT_ABRUPT_TERMINATION"); reason != "" {
		if reason == "EVICTION" {
			fmt.Fprintf(services.MultiLogWriter, "[SYSTEM] Job was abruptly terminated due to Eviction (e.g., exceeded ephemeral storage), Timeout, or Node shutdown.\n")
		} else if reason == "OOM" {
			fmt.Fprintf(services.MultiLogWriter, "[SYSTEM] Job was abruptly terminated due to Out-of-Memory (OOMKilled).\n")
		}
	}

	if err := waitForMount(ctx); err != nil {
		fmt.Fprintf(services.MultiLogWriter, "%v\n", err)
		services.FlushLogMasker()
		services.RemoteLogSink.FinalFlush()
		os.Exit(1)
	}

	defer func() {
		counterStr := strconv.Itoa(services.GetLogCounter()) + "\n"
		if err := os.WriteFile(services.LogCounterPath, []byte(counterStr), 0644); err != nil {
			fmt.Fprintf(services.MultiLogWriter, "error writing final log counter: %v\n", err)
		}
	}()

	postProcessErr := services.PostProcessMappings()
	if postProcessErr != nil {
		fmt.Fprintf(services.MultiLogWriter, "error in post-process-mappings: %v\n", postProcessErr)
	}

	wdrvUploadErr := services.UploadWdrvFilesCreatedByJobGid()
	if wdrvUploadErr != nil {
		fmt.Fprintf(services.MultiLogWriter, "error in wdrv-gid-upload: %v\n", wdrvUploadErr)
	}
	services.StopOverlayHeartbeat()


	if err := services.UpdateJobStatus("MAPPING_OUTPUTS"); err != nil {
		fmt.Fprintf(services.MultiLogWriter, "error updating status to MAPPING_OUTPUTS: %v\n", err)
	}

	if err := services.ExecutePostTaskRegistry(); err != nil {
		fmt.Fprintf(services.MultiLogWriter, "error executing post task registry: %v\n", err)
	}

	services.FlushLogMasker()
	projectSlug := services.GetProjectSlug()
	if projectSlug != "" {
		if destination, skipReason := services.JobLogDestination(services.LogFileName); skipReason != "" {
			fmt.Fprintf(services.MultiLogWriter, "Job log not saved: %s.\n", skipReason)
		} else {
			if os.Getenv("interactive_socket") != "" {
				fmt.Fprintf(services.MultiLogWriter, "Saving job log to %s/%s\n", projectSlug, destination)
			}
			if err := services.RemotePushLog(services.JobLogPath, destination, projectSlug); err != nil {
				fmt.Fprintf(services.MultiLogWriter, "error uploading job log via xet: %v\n", err)
			}
		}
	} else {
		fmt.Fprintln(services.MultiLogWriter, "error uploading job log: project slug not found")
	}

	services.FlushLogMasker()
	services.RemoteLogSink.FinalFlush()

	if exitCode == 0 && postProcessErr == nil && wdrvUploadErr == nil {
		if err := services.UpdateJobStatus("DONE"); err != nil {
			fmt.Fprintf(services.MultiLogWriter, "error updating status to DONE: %v\n", err)
		}
	} else {
		if err := services.UpdateJobStatus("ERROR"); err != nil {
			fmt.Fprintf(services.MultiLogWriter, "error updating status to ERROR: %v\n", err)
		}
	}

	os.Exit(exitCode)
}

func usage() {
	fmt.Fprintf(os.Stderr, "Usage:\n")
	fmt.Fprintf(os.Stderr, "  wagt run \"<command>\"       — Phase 1: init → IPC → input mapping → run command\n")
	fmt.Fprintf(os.Stderr, "  wagt finalize              — Phase 2: output mapping → resource report → status → push log\n")
	os.Exit(1)
}

func main() {
	if len(os.Args) < 2 {
		usage()
	}

	switch os.Args[1] {
	case "run":
		if len(os.Args) < 3 {
			fmt.Fprintln(os.Stderr, "usage: wagt run \"<command>\"")
			os.Exit(1)
		}
		cmdRun(os.Args[2])
	case "finalize":
		cmdFinalize()
	default:
		usage()
	}
}

type ringBuffer struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func (r *ringBuffer) Write(p []byte) (n int, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	
	if len(p) >= r.max {
		r.buf = append([]byte{}, p[len(p)-r.max:]...)
		return len(p), nil
	}
	
	r.buf = append(r.buf, p...)
	if len(r.buf) > r.max {
		r.buf = r.buf[len(r.buf)-r.max:]
	}
	return len(p), nil
}

func (r *ringBuffer) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return string(r.buf)
}
