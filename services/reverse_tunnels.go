package services

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
)

type tunnelCertificateResponse struct {
	Certificate    string `json:"certificate"`
	TunnelName     string `json:"tunnel_name"`
	GatewayHostKey string `json:"gateway_host_key"`
}

// tunnelCredentials are the files one ssh run needs. They live in dir, removed when it returns.
type tunnelCredentials struct {
	dir            string
	keyPath        string
	certPath       string
	knownHostsPath string
	tunnelName     string
}

func requestTunnelCertificate(publicKey string) (*tunnelCertificateResponse, error) {
	body, err := json.Marshal(map[string]string{"public_key": publicKey})
	if err != nil {
		return nil, fmt.Errorf("error marshaling tunnel certificate request: %v", err)
	}

	endpoint := "/tunnel-certificate/"

	req, err := CreateRequest("POST", endpoint, body)
	if err != nil {
		return nil, err
	}

	resp, err := HTTPClientWithRetry.Do(req)
	if err != nil {
		return nil, fmt.Errorf("error requesting tunnel certificate: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		err := HandleHTTPError(resp)
		return nil, fmt.Errorf("POST %s returned non-OK status: %v", endpoint, err)
	}

	var result tunnelCertificateResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("failed to decode tunnel certificate response: %v", err)
	}
	if result.Certificate == "" || result.TunnelName == "" || result.GatewayHostKey == "" {
		return nil, fmt.Errorf("incomplete tunnel certificate response")
	}

	return &result, nil
}

func knownHostsEntry(sshServer, sshPort, hostKey string) string {
	host := sshServer
	if sshPort != "22" {
		host = fmt.Sprintf("[%s]:%s", sshServer, sshPort)
	}
	return host + " " + strings.TrimSpace(hostKey) + "\n"
}

// prepareTunnelCredentials generates a keypair, has the API certify it, and writes what ssh reads.
// Each connection gets a new key and a certificate that expires in minutes. The caller removes dir.
func prepareTunnelCredentials(sshServer, sshPort string) (*tunnelCredentials, error) {
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("failed to generate tunnel key: %v", err)
	}

	sshPublicKey, err := ssh.NewPublicKey(publicKey)
	if err != nil {
		return nil, fmt.Errorf("failed to encode tunnel public key: %v", err)
	}

	issued, err := requestTunnelCertificate(strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPublicKey))))
	if err != nil {
		return nil, err
	}

	privateKeyBlock, err := ssh.MarshalPrivateKey(privateKey, "")
	if err != nil {
		return nil, fmt.Errorf("failed to encode tunnel private key: %v", err)
	}

	dir, err := os.MkdirTemp("", "wkube_tunnel_")
	if err != nil {
		return nil, fmt.Errorf("failed to create tunnel credentials directory: %v", err)
	}

	credentials := &tunnelCredentials{
		dir:            dir,
		keyPath:        filepath.Join(dir, "id_ed25519"),
		certPath:       filepath.Join(dir, "id_ed25519-cert.pub"),
		knownHostsPath: filepath.Join(dir, "known_hosts"),
		tunnelName:     issued.TunnelName,
	}

	files := map[string][]byte{
		credentials.keyPath:        pem.EncodeToMemory(privateKeyBlock),
		credentials.certPath:       []byte(issued.Certificate + "\n"),
		credentials.knownHostsPath: []byte(knownHostsEntry(sshServer, sshPort, issued.GatewayHostKey)),
	}
	for path, content := range files {
		if err := os.WriteFile(path, content, 0600); err != nil {
			os.RemoveAll(dir)
			return nil, fmt.Errorf("failed to write %s: %v", filepath.Base(path), err)
		}
	}

	return credentials, nil
}

func buildTunnelSSHArgs(credentials *tunnelCredentials, localSocket, sshServer, sshPort string) []string {
	remoteSocketPath := "/tmp/" + credentials.tunnelName + ".sock"

	sshArgs := []string{
		"-i", credentials.keyPath,
		"-o", "CertificateFile=" + credentials.certPath,
		"-o", "IdentitiesOnly=yes",
		"-o", "UserKnownHostsFile=" + credentials.knownHostsPath,
		"-o", "StrictHostKeyChecking=yes",
		"-o", "ExitOnForwardFailure=yes",
		"-o", "ServerAliveInterval=10", // 🔸 detect dead tunnel fast
		"-o", "ServerAliveCountMax=3", // 🔸 after 30s of no response, exit
		"-N", // Don't run remote command
		"-p", sshPort,
	}

	if strings.HasPrefix(localSocket, "unix:") {
		unixPath := strings.TrimPrefix(localSocket, "unix:")
		sshArgs = append(sshArgs, "-R", remoteSocketPath+":"+unixPath)
		fmt.Fprintf(MultiLogWriter, "Setting up UNIX → UNIX tunnel: %s -> %s \n", unixPath, remoteSocketPath)
	} else {
		sshArgs = append(sshArgs, "-R", remoteSocketPath+":"+localSocket)
		fmt.Fprintf(MultiLogWriter, "Setting up TCP → UNIX tunnel: %s -> %s \n", localSocket, remoteSocketPath)
	}

	return append(sshArgs, credentials.tunnelName+"@"+sshServer)
}

func startReverseTunnel(localSocket string) error {
	sshServer := os.Getenv("TUNNEL_GATEWAY_SSH_SERVER")
	sshPort := os.Getenv("TUNNEL_GATEWAY_SSH_PORT")

	if sshPort == "" {
		sshPort = "22" // default
	}

	tunnelGatewayDomain := os.Getenv("TUNNEL_GATEWAY_DOMAIN")
	tunnelGatewayPort := getenvWithDefault("TUNNEL_GATEWAY_PORT", "")

	if sshServer == "" || tunnelGatewayDomain == "" {
		return fmt.Errorf("missing required environment variables: TUNNEL_GATEWAY_SSH_SERVER, TUNNEL_GATEWAY_DOMAIN")
	}

	credentials, err := prepareTunnelCredentials(sshServer, sshPort)
	if err != nil {
		return err
	}
	defer os.RemoveAll(credentials.dir)

	sshArgs := buildTunnelSSHArgs(credentials, localSocket, sshServer, sshPort)

	cmd := exec.Command("/mnt/tmp/.wkube_agent/ssh", sshArgs...)
	cmd.Stdout = MultiLogWriter
	cmd.Stderr = MultiLogWriter

	// fmt.Fprintf(MultiLogWriter, "Starting reverse tunnel with command: ssh %s \n", strings.Join(sshArgs, " "))
	fmt.Fprintf(MultiLogWriter, "Starting tunnel at 🔗  %s.%s%s \n", credentials.tunnelName, tunnelGatewayDomain, tunnelGatewayPort)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("failed to start SSH reverse tunnel: %v", err)
	} else {
		fmt.Fprintf(MultiLogWriter, "Interactive socket tunneled at: %s.%s \n", credentials.tunnelName, tunnelGatewayDomain)
	}

	return nil
}

const (
	tunnelRetryDelay        = 5 * time.Second
	tunnelGracePeriod       = 30 * time.Second
	tunnelMaxConsecutiveErr = 5
	// A tunnel that stayed up this long was working, so its exit starts a new failure streak.
	tunnelHealthyRun = time.Minute
)

// tunnelFailures counts consecutive tunnel failures. ssh -N never exits cleanly, so the streak
// is reset by how long the last tunnel ran, not by its exit status.
type tunnelFailures struct {
	count   int
	firstAt time.Time
}

// record notes a tunnel that started at startedAt and failed at now, and reports whether to give up.
func (f *tunnelFailures) record(startedAt, now time.Time) bool {
	if now.Sub(startedAt) >= tunnelHealthyRun {
		f.count = 0
	}
	f.count++
	if f.count == 1 {
		f.firstAt = now
	}
	return now.Sub(f.firstAt) > tunnelGracePeriod || f.count >= tunnelMaxConsecutiveErr
}

func StartTunnelWithRestart(ctx context.Context, localSocket string, errCh chan<- error) {
	go func() {
		var failures tunnelFailures

		for {
			select {
			case <-ctx.Done():
				fmt.Fprintln(MultiLogWriter, "Tunnel goroutine exiting due to context cancellation")
				return
			default:
				startedAt := time.Now()
				err := startReverseTunnel(localSocket)
				if err == nil {
					err = fmt.Errorf("ssh exited")
				}
				fmt.Fprintf(MultiLogWriter, "Tunnel process exited with error: %v\n", err)

				if failures.record(startedAt, time.Now()) {
					errCh <- fmt.Errorf("tunnel failed %d times over %s — giving up", failures.count, time.Since(failures.firstAt))
					return
				}

				fmt.Fprintf(MultiLogWriter, "Retrying tunnel in %s (%d/%d)\n", tunnelRetryDelay, failures.count, tunnelMaxConsecutiveErr)
				time.Sleep(tunnelRetryDelay)
			}
		}
	}()
}
