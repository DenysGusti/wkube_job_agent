package services

import "testing"

func TestJobLogDestination(t *testing.T) {
	const logName = "logs/full/job-21542--131713.log"
	cases := []struct {
		name        string
		env         map[string]string
		wantDest    string
		wantSkipped bool
	}{
		{"batch job", map[string]string{"JOB_ID": "21542"}, "job-outputs/21542/logs/full/job-21542--131713.log", false},
		{"batch job without id", map[string]string{}, "logs/full/job-21542--131713.log", false},
		{"interactive read-write", map[string]string{"JOB_ID": "21542", "interactive_socket": "/tmp/app.sock", "WDRV_FOLDER": "g4m-emulator/", "WDRV_ACCESS": "read-write"}, "g4m-emulator/wkube-logs/job-21542--131713.log", false},
		{"interactive read-write upper case", map[string]string{"interactive_socket": "/tmp/app.sock", "WDRV_FOLDER": "data/2024", "WDRV_ACCESS": " Read-Write "}, "data/2024/wkube-logs/job-21542--131713.log", false},
		{"interactive read-only", map[string]string{"JOB_ID": "21542", "interactive_socket": "/tmp/app.sock", "WDRV_FOLDER": "g4m-emulator", "WDRV_ACCESS": "read-only"}, "", true},
		{"interactive access not set", map[string]string{"interactive_socket": "/tmp/app.sock", "WDRV_FOLDER": "g4m-emulator"}, "", true},
		{"interactive without folder", map[string]string{"interactive_socket": "/tmp/app.sock", "WDRV_ACCESS": "read-write"}, "", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			for _, key := range []string{"JOB_ID", "interactive_socket", "WDRV_FOLDER", "WDRV_ACCESS"} {
				t.Setenv(key, c.env[key])
			}
			dest, reason := JobLogDestination(logName)
			if dest != c.wantDest {
				t.Errorf("destination = %q, want %q", dest, c.wantDest)
			}
			if skipped := reason != ""; skipped != c.wantSkipped {
				t.Errorf("skipped = %v (reason %q), want %v", skipped, reason, c.wantSkipped)
			}
		})
	}
}
