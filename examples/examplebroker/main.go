// Command examplebroker is a minimal custom broker, built into
// examples/examplebroker/Dockerfile. Hatchward's runner Docker tests build it,
// and it is the starting point for a broker of your own. It is not published. It is the shape of a database auth proxy: the agent
// connects to its endpoint with no credential, and the broker opens a raw
// tunnel to its upstream through the companion-side gateway, authenticates
// there with the secret, and then relays bytes.
//
// One binary, three names:
//   - example-broker (PID 1) waits on a private socket for its configuration,
//     then listens on the endpoint HATCHWARD_COMPANION_ENDPOINTS names;
//   - example-broker-configure is the image's HATCHWARD_COMPANION_CONFIGURE
//     hook: it passes configure's input to PID 1 and waits for "ok";
//   - readiness is the helper's default: the endpoint accepts a connection.
package main

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const configSocket = "/run/hatchward/example-broker.sock"

type config struct {
	Secrets map[string]string `json:"secrets"`
	Proxy   *struct {
		URL string `json:"url"`
		CA  string `json:"ca"`
	} `json:"proxy"`
}

func main() {
	var err error
	switch filepath.Base(os.Args[0]) {
	case "example-broker-configure":
		err = configure()
	default:
		err = serve()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "example-broker:", err)
		os.Exit(1)
	}
}

func configure() error {
	data, err := io.ReadAll(io.LimitReader(os.Stdin, 1<<20))
	if err != nil {
		return err
	}
	conn, err := net.DialTimeout("unix", configSocket, 5*time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.Write(data); err != nil {
		return err
	}
	_ = conn.(*net.UnixConn).CloseWrite()
	reply, err := io.ReadAll(conn)
	if err != nil || string(reply) != "ok" {
		return errors.New("broker refused its configuration")
	}
	return nil
}

func serve() error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	_ = os.Remove(configSocket)
	control, err := net.Listen("unix", configSocket)
	if err != nil {
		return err
	}
	defer control.Close()
	_ = os.Chmod(configSocket, 0o600)
	go func() { <-ctx.Done(); control.Close() }()
	var cfg config
	var secret []byte
	for secret == nil {
		conn, err := control.Accept()
		if err != nil {
			return err
		}
		data, _ := io.ReadAll(io.LimitReader(conn, 1<<20))
		cfg = config{}
		if json.Unmarshal(data, &cfg) == nil && len(cfg.Secrets) == 1 && cfg.Proxy != nil {
			for _, value := range cfg.Secrets {
				secret, _ = base64.StdEncoding.DecodeString(value)
			}
		}
		if secret != nil {
			_, _ = conn.Write([]byte("ok"))
		}
		conn.Close()
	}
	upstream := os.Getenv("EXAMPLE_BROKER_UPSTREAM")
	_, target, _ := strings.Cut(os.Getenv("HATCHWARD_COMPANION_ENDPOINTS"), "=tcp:")
	listener, err := net.Listen("tcp", target)
	if err != nil {
		return err
	}
	go func() { <-ctx.Done(); listener.Close() }()
	for {
		client, err := listener.Accept()
		if err != nil {
			return nil
		}
		go relay(client, cfg.Proxy.URL, upstream, secret)
	}
}

// relay waits for the client's first bytes, so a readiness probe that only
// connects costs nothing, then opens the upstream tunnel and authenticates.
func relay(client net.Conn, proxyURL, upstream string, secret []byte) {
	defer client.Close()
	reader := bufio.NewReader(client)
	if _, err := reader.Peek(1); err != nil {
		return
	}
	server, err := connect(proxyURL, upstream)
	if err != nil {
		_, _ = fmt.Fprintf(client, "ERR %v\n", err)
		return
	}
	defer server.Close()
	if _, err := fmt.Fprintf(server, "AUTH %s\n", secret); err != nil {
		return
	}
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(server, reader)
		if half, ok := server.(*net.TCPConn); ok {
			_ = half.CloseWrite()
		}
		close(done)
	}()
	_, _ = io.Copy(client, server)
	if half, ok := client.(*net.TCPConn); ok {
		_ = half.CloseWrite()
	}
	<-done
}

// connect opens a raw tunnel to target through the proxy URL configure gave
// this companion: its own credential, on the companion-side gateway.
func connect(proxyURL, target string) (net.Conn, error) {
	parsed, err := url.Parse(proxyURL)
	if err != nil {
		return nil, err
	}
	conn, err := net.DialTimeout("tcp", parsed.Host, 5*time.Second)
	if err != nil {
		return nil, err
	}
	password, _ := parsed.User.Password()
	auth := base64.StdEncoding.EncodeToString([]byte(parsed.User.Username() + ":" + password))
	if _, err := fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: Basic %s\r\n\r\n", target, target, auth); err != nil {
		conn.Close()
		return nil, err
	}
	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, &http.Request{Method: http.MethodConnect})
	if err != nil {
		conn.Close()
		return nil, err
	}
	if response.StatusCode != http.StatusOK {
		conn.Close()
		return nil, fmt.Errorf("proxy answered %s", response.Status)
	}
	if reader.Buffered() > 0 {
		conn.Close()
		return nil, errors.New("proxy sent bytes before the tunnel")
	}
	return conn, nil
}
