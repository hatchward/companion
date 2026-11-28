package companionhelper

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// SSHAgentSocket is where the companion's own ssh-agent listens (on the
// 1 MiB /run/agent tmpfs the broker registry gives it).
const SSHAgentSocket = "/run/agent/ssh-agent.sock"

const maxConfigBytes = 1 << 20

var (
	hostnamePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)*$`)
	hostKeyPattern  = regexp.MustCompile(`^(ssh-ed25519|ecdsa-sha2-nistp256|ecdsa-sha2-nistp384|ecdsa-sha2-nistp521|ssh-rsa) [A-Za-z0-9+/]+={0,3}$`)
)

// SSHHost is a remote the key may sign for, with its pinned host keys.
type SSHHost struct {
	Host     string   `json:"host"`
	Port     int      `json:"port"`
	HostKeys []string `json:"hostKeys"`
}

// SSHAgentConfig is the configure input for the ssh-agent broker: the runner
// sends one secret, base64 encoded, and the one endpoint's pinned SSH hosts.
type SSHAgentConfig struct {
	Secrets   map[string]string `json:"secrets"`
	Endpoints []struct {
		Name     string    `json:"name"`
		SSHHosts []SSHHost `json:"sshHosts"`
	} `json:"endpoints"`
}

// ParseSSHAgentConfig decodes and checks configure's input, returning the
// key and its SSH hosts. The ssh-agent broker has no egress, so a proxy
// section is refused with any other unknown key.
func ParseSSHAgentConfig(data []byte) ([]byte, []SSHHost, error) {
	var config SSHAgentConfig
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&config); err != nil {
		return nil, nil, fmt.Errorf("invalid configuration")
	}
	if len(config.Secrets) != 1 || len(config.Endpoints) != 1 || config.Endpoints[0].Name != "ssh-agent" {
		return nil, nil, fmt.Errorf("ssh-agent takes one secret and the ssh-agent endpoint")
	}
	hosts := config.Endpoints[0].SSHHosts
	if len(hosts) == 0 || len(hosts) > 16 {
		return nil, nil, fmt.Errorf("ssh-agent needs 1 to 16 SSH hosts")
	}
	for _, host := range hosts {
		if !hostnamePattern.MatchString(host.Host) || host.Port < 1 || host.Port > 65535 || len(host.HostKeys) == 0 {
			return nil, nil, fmt.Errorf("invalid SSH host")
		}
		for _, key := range host.HostKeys {
			if !hostKeyPattern.MatchString(key) {
				return nil, nil, fmt.Errorf("invalid host key")
			}
		}
	}
	var encoded string
	for _, value := range config.Secrets {
		encoded = value
	}
	key, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(key) == 0 {
		return nil, nil, fmt.Errorf("invalid secret encoding")
	}
	return key, hosts, nil
}

// KnownHosts is the file ssh-add -H reads to bind each -h destination to its
// pinned host keys. Destination constraints are matched by host key, and
// ssh-add looks the -h name up as given, so entries use the bare host name.
func KnownHosts(hosts []SSHHost) string {
	var out strings.Builder
	for _, host := range hosts {
		for _, key := range host.HostKeys {
			fmt.Fprintf(&out, "%s %s\n", host.Host, key)
		}
	}
	return out.String()
}

// SSHAddArgs are the arguments that load a key read from stdin, constrained
// to the pinned destinations: the agent then signs only user authentication
// to those hosts, verified against their keys (OpenSSH 8.9 or later).
func SSHAddArgs(knownHosts string, hosts []SSHHost) []string {
	args := []string{"-q", "-H", knownHosts}
	seen := map[string]bool{}
	for _, host := range hosts {
		if !seen[host.Host] {
			seen[host.Host] = true
			args = append(args, "-h", host.Host)
		}
	}
	return append(args, "-")
}

func zero(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

// RunSSHAgentConfigure is `hatchward-companion configure` for the ssh-agent
// broker. The key lives only in this process's memory until ssh-add has read
// it, then in the agent's.
func RunSSHAgentConfigure(stdin io.Reader) int {
	data, err := io.ReadAll(io.LimitReader(stdin, maxConfigBytes+1))
	defer zero(data)
	if err != nil || len(data) > maxConfigBytes {
		fmt.Fprintln(os.Stderr, "hatchward-companion: configuration exceeds limit")
		return 1
	}
	key, hosts, err := ParseSSHAgentConfig(data)
	defer zero(key)
	if err != nil {
		fmt.Fprintln(os.Stderr, "hatchward-companion:", err)
		return 1
	}
	knownHosts := filepath.Join(filepath.Dir(SSHAgentSocket), "known_hosts")
	if err := os.WriteFile(knownHosts, []byte(KnownHosts(hosts)), 0o600); err != nil {
		fmt.Fprintln(os.Stderr, "hatchward-companion: write known_hosts:", err)
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ssh-add", SSHAddArgs(knownHosts, hosts)...)
	cmd.Env = []string{"SSH_AUTH_SOCK=" + SSHAgentSocket, "PATH=/usr/bin:/bin"}
	// The runner trims a secret file's trailing line ending, and OpenSSH
	// refuses a private key without one.
	input := make([]byte, len(key), len(key)+1)
	copy(input, key)
	if !bytes.HasSuffix(input, []byte("\n")) {
		input = append(input, '\n')
	}
	defer zero(input)
	cmd.Stdin = bytes.NewReader(input)
	cmd.Stdout, cmd.Stderr = io.Discard, os.Stderr
	if err := cmd.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "hatchward-companion: ssh-add refused the key")
		return 1
	}
	return 0
}

// RunSSHAgentReady is `hatchward-companion ready`: exit 0 once the agent
// answers and holds the key.
func RunSSHAgentReady() int {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ssh-add", "-l")
	cmd.Env = []string{"SSH_AUTH_SOCK=" + SSHAgentSocket, "PATH=/usr/bin:/bin"}
	cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
	if cmd.Run() != nil {
		return 1
	}
	return 0
}
