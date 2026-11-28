package services

import (
	"fmt"
	"os"
	"path"
	"strings"
)

// InteractiveLogFolder is the subfolder of an interactive job's selected folder that holds its logs.
const InteractiveLogFolder = "wkube-logs"

// JobLogDestination returns where the job log goes in the project, relative to the project root.
// When the log must not be uploaded it returns "" and the reason to print instead.
//
// Batch jobs: job-outputs/<JOB_ID>/<logFileName>.
// Interactive jobs (interactive_socket set) may only write inside their selected folder, and only
// with read-write access (see commons/wdrv_scope.py on the API). They get
// <WDRV_FOLDER>/wkube-logs/<log file name>; read-only jobs and jobs without a folder get no log.
func JobLogDestination(logFileName string) (string, string) {
	logFileName = strings.TrimPrefix(logFileName, "/")

	if os.Getenv("interactive_socket") == "" {
		if jobID := os.Getenv("JOB_ID"); jobID != "" {
			return fmt.Sprintf("job-outputs/%s/%s", jobID, logFileName), ""
		}
		return logFileName, ""
	}

	folder := strings.Trim(strings.TrimSpace(os.Getenv("WDRV_FOLDER")), "/")
	if folder == "" {
		return "", "this interactive job has no project folder"
	}
	if strings.ToLower(strings.TrimSpace(os.Getenv("WDRV_ACCESS"))) != "read-write" {
		return "", "this interactive job has read-only access to its folder"
	}
	return path.Join(folder, InteractiveLogFolder, path.Base(logFileName)), ""
}
