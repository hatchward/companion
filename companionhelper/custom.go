package companionhelper

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

// A custom broker is an image the operator lists
// by digest in runtime.companionImages. This helper is its side of the
// contract: `configure` validates the runner's input, starts the gateway
// when the broker has egress, and hands the input to the image's own
// configure hook; `ready` waits for the gateway's helpers and the image's
// own readiness. See cmd/hatchward-companion/README.md.

// The image's environment names its hooks: absolute paths of executables in
// the image, run with no arguments.
const (
	// ConfigureHookEnv names the executable that receives configure's input
	// on stdin and hands the secret to the broker. Required.
	ConfigureHookEnv = "HATCHWARD_COMPANION_CONFIGURE"
	// ReadyHookEnv names an executable that exits 0 once the broker serves.
	// Optional: without it, ready dials each endpoint once.
	ReadyHookEnv = "HATCHWARD_COMPANION_READY"
)

var (
	endpointNamePattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
	secretNamePattern   = regexp.MustCompile(`^[a-z][a-z0-9_]{1,63}$`)
	proxyTokenPattern   = regexp.MustCompile(`^[a-f0-9]{16,128}$`)
)

// CustomConfig is a custom broker's configure input: one secret, base64
// encoded; with egress, the proxy URL carrying the companion's own
// credential and the proxy's CA; and the broker's one endpoint.
type CustomConfig struct {
	Secrets map[string]string `json:"secrets"`
	Proxy   *struct {
		URL string `json:"url"`
		CA  string `json:"ca"`
	} `json:"proxy,omitempty"`
	Endpoints []struct {
		Name string `json:"name"`
	} `json:"endpoints"`
}

// ParseCustomConfig decodes and checks configure's input against the image's
// endpoint table. It returns the config and whether a gateway is needed.
func ParseCustomConfig(data []byte, endpoints map[string][2]string) (CustomConfig, error) {
	var config CustomConfig
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&config); err != nil || decoder.More() {
		return CustomConfig{}, fmt.Errorf("invalid configuration")
	}
	if len(config.Secrets) != 1 {
		return CustomConfig{}, fmt.Errorf("a custom broker takes one secret")
	}
	for name, encoded := range config.Secrets {
		decoded, err := base64.StdEncoding.DecodeString(encoded)
		if !secretNamePattern.MatchString(name) || err != nil || len(decoded) == 0 {
			zero(decoded)
			return CustomConfig{}, fmt.Errorf("invalid secret")
		}
		zero(decoded)
	}
	if len(config.Endpoints) != 1 || !endpointNamePattern.MatchString(config.Endpoints[0].Name) {
		return CustomConfig{}, fmt.Errorf("a custom broker takes one named endpoint")
	}
	if _, ok := endpoints[config.Endpoints[0].Name]; !ok {
		return CustomConfig{}, fmt.Errorf("the image doesn't serve endpoint %s", config.Endpoints[0].Name)
	}
	if config.Proxy != nil {
		parsed, err := url.Parse(config.Proxy.URL)
		var token string
		if err == nil && parsed.User != nil {
			token, _ = parsed.User.Password()
		}
		if err != nil || parsed.Scheme != "http" || parsed.Host != GatewayListen || parsed.User.Username() != "hatchward" ||
			!proxyTokenPattern.MatchString(token) || (parsed.Path != "" && parsed.Path != "/") || parsed.RawQuery != "" ||
			!strings.HasPrefix(config.Proxy.CA, "-----BEGIN CERTIFICATE-----") {
			return CustomConfig{}, fmt.Errorf("invalid proxy")
		}
	}
	return config, nil
}

// RunCustomConfigure is `hatchward-companion configure` for a custom broker.
func RunCustomConfigure(stdin io.Reader) int {
	data, err := io.ReadAll(io.LimitReader(stdin, maxConfigBytes+1))
	defer zero(data)
	if err != nil || len(data) > maxConfigBytes {
		fmt.Fprintln(os.Stderr, "hatchward-companion: configuration exceeds limit")
		return 1
	}
	endpoints, err := Endpoints(os.Getenv("HATCHWARD_COMPANION_ENDPOINTS"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "hatchward-companion:", err)
		return 1
	}
	config, err := ParseCustomConfig(data, endpoints)
	if err != nil {
		fmt.Fprintln(os.Stderr, "hatchward-companion:", err)
		return 1
	}
	hook := os.Getenv(ConfigureHookEnv)
	if !filepath.IsAbs(hook) {
		fmt.Fprintln(os.Stderr, "hatchward-companion: the image sets no absolute", ConfigureHookEnv)
		return 1
	}
	if config.Proxy != nil {
		if err := startGateway(GatewayDir, 5*time.Second); err != nil {
			fmt.Fprintln(os.Stderr, "hatchward-companion:", err)
			return 1
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, hook)
	cmd.Stdin = bytes.NewReader(data)
	cmd.Stdout, cmd.Stderr = io.Discard, os.Stderr
	if err := cmd.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "hatchward-companion: the image's configure hook failed")
		return 1
	}
	return 0
}

// startGateway runs `hatchward-companion gateway` in its own session, so it
// outlives this configure exec, and waits for it to be ready.
func startGateway(dir string, timeout time.Duration) error {
	self, err := os.Executable()
	if err != nil {
		return wrapf(err, "find the helper binary")
	}
	cmd := exec.Command(self, "gateway")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = nil, nil, nil
	if err := cmd.Start(); err != nil {
		return wrapf(err, "start the gateway")
	}
	_ = cmd.Process.Release()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := Port(dir); err == nil {
			return nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	return fmt.Errorf("the gateway didn't start")
}

// RunGateway is `hatchward-companion gateway`: it serves until SIGTERM.
func RunGateway() int {
	ctx, stop := signalContext()
	defer stop()
	if err := (Gateway{}).Run(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "hatchward-companion: gateway:", err)
		return 1
	}
	return 0
}

// CustomReady reports whether a custom broker is ready: when its gateway runs,
// at least one runner helper has registered with it; then the image's ready
// hook exits 0, or without one, every endpoint accepts a connection.
func CustomReady(dir string, endpoints map[string][2]string, hook string) bool {
	if _, err := os.Stat(filepath.Join(dir, gatewayReadyName)); err == nil {
		if _, err := os.Stat(filepath.Join(dir, channelsReadyName)); err != nil {
			return false
		}
	}
	if hook != "" {
		if !filepath.IsAbs(hook) {
			return false
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, hook)
		cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
		return cmd.Run() == nil
	}
	for _, target := range endpoints {
		conn, err := net.DialTimeout(target[0], target[1], time.Second)
		if err != nil {
			return false
		}
		_ = conn.Close()
	}
	return true
}

// RunCustomReady is `hatchward-companion ready` for a custom broker.
func RunCustomReady() int {
	endpoints, err := Endpoints(os.Getenv("HATCHWARD_COMPANION_ENDPOINTS"))
	if err != nil || len(endpoints) == 0 {
		return 1
	}
	if !CustomReady(GatewayDir, endpoints, os.Getenv(ReadyHookEnv)) {
		return 1
	}
	return 0
}

// ProxyChannel carries one gateway connection for the runner: it registers
// with the gateway over conn, waits to be paired, copies the P header to
// stdout before any frame, then relays framed stdio to the gateway's client.
// Real stdin EOF is the runner canceling the helper, paired or not.
func ProxyChannel(stdin io.Reader, stdout io.Writer, conn net.Conn) error {
	input := &frameReader{in: stdin}
	output := frameWriter{out: stdout}
	inbound := make(chan error, 1)
	go func() {
		_, err := io.Copy(conn, input)
		if err == nil {
			if half, ok := conn.(interface{ CloseWrite() error }); ok {
				err = half.CloseWrite()
			}
		} else {
			conn.Close()
		}
		inbound <- err
	}()
	// On failure the helper exits without waiting for stdin: the process
	// ending is what releases the runner's side.
	var header [1]byte
	if _, err := io.ReadFull(conn, header[:]); err != nil {
		conn.Close()
		return err
	}
	if header[0] != 'P' {
		conn.Close()
		return fmt.Errorf("unknown gateway channel kind")
	}
	if _, err := stdout.Write(header[:]); err != nil {
		conn.Close()
		return err
	}
	if _, err := io.Copy(output, conn); err != nil {
		conn.Close()
		return err
	}
	if err := output.closeWrite(); err != nil {
		conn.Close()
		return err
	}
	return <-inbound
}

// RunProxyChannel is `hatchward-channel` with no endpoint: one P helper.
func RunProxyChannel(dir string) int {
	conn, err := net.Dial("unix", filepath.Join(dir, controlSocketName))
	if err != nil {
		return 1
	}
	defer conn.Close()
	if err := ProxyChannel(os.Stdin, os.Stdout, conn); err != nil {
		return 1
	}
	return 0
}
