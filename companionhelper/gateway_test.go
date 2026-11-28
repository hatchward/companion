package companionhelper

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The companion-side gateway, the P helper and the custom broker's configure
// input.

func eventually(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition never held")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// startGatewayForTest runs a gateway on a free port in a short temp dir (a
// Unix socket path is capped near 104 bytes).
func startGatewayForTest(t *testing.T, gateway Gateway) (string, string) {
	t.Helper()
	dir, err := os.MkdirTemp("", "hwgw")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	gateway.Listen, gateway.Dir = "127.0.0.1:0", dir
	go func() { done <- gateway.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("gateway: %v", err)
		}
		os.RemoveAll(dir)
	})
	var port int
	eventually(t, func() bool { port, err = Port(dir); return err == nil })
	return dir, fmt.Sprintf("127.0.0.1:%d", port)
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// runnerSide plays the runner's end of one P helper's exec: stdin pipe and
// stdout pipe, with ProxyChannel running against the gateway's control.
func runnerSide(t *testing.T, dir string) (io.WriteCloser, io.Reader, chan error) {
	t.Helper()
	control, err := net.Dial("unix", filepath.Join(dir, controlSocketName))
	if err != nil {
		t.Fatal(err)
	}
	stdinReader, stdinWriter := io.Pipe()
	stdoutReader, stdoutWriter := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := ProxyChannel(stdinReader, stdoutWriter, control)
		control.Close()
		stdoutWriter.CloseWithError(io.EOF)
		done <- err
	}()
	return stdinWriter, stdoutReader, done
}

func readFrames(t *testing.T, r io.Reader) []byte {
	t.Helper()
	var out []byte
	for {
		var header [5]byte
		if _, err := io.ReadFull(r, header[:]); err != nil {
			t.Fatalf("read frame: %v", err)
		}
		size := binary.BigEndian.Uint32(header[1:])
		if header[0] == 'F' {
			return out
		}
		payload := make([]byte, size)
		if _, err := io.ReadFull(r, payload); err != nil {
			t.Fatal(err)
		}
		out = append(out, payload...)
	}
}

func TestGatewayCarriesAConnectionThroughAPHelperBothWays(t *testing.T) {
	dir, address := startGatewayForTest(t, Gateway{})
	if exists(filepath.Join(dir, channelsReadyName)) {
		t.Fatal("channels.ready before any helper")
	}
	stdin, stdout, done := runnerSide(t, dir)
	eventually(t, func() bool { return exists(filepath.Join(dir, channelsReadyName)) })
	if info, err := os.Stat(filepath.Join(dir, controlSocketName)); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("control socket = %v, %v", info, err)
	}

	client, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	// The runner sees the raw P header before any frame.
	var header [1]byte
	if _, err := io.ReadFull(stdout, header[:]); err != nil || header[0] != 'P' {
		t.Fatalf("header = %q, %v", header, err)
	}
	_, _ = client.Write([]byte("CONNECT db.example.test:5432"))
	_ = client.(*net.TCPConn).CloseWrite()
	if got := readFrames(t, stdout); string(got) != "CONNECT db.example.test:5432" {
		t.Fatalf("runner got %q", got)
	}
	// The proxy's reply, then its EOF.
	writer := frameWriter{out: stdin}
	_, _ = writer.Write([]byte("HTTP/1.1 200 OK\r\n\r\n"))
	_ = writer.closeWrite()
	reply, err := io.ReadAll(client)
	if err != nil || string(reply) != "HTTP/1.1 200 OK\r\n\r\n" {
		t.Fatalf("client got %q, %v", reply, err)
	}
	if err := <-done; err != nil {
		t.Fatalf("helper: %v", err)
	}
	// One stream per helper: with it gone, none is held.
	eventually(t, func() bool { return !exists(filepath.Join(dir, channelsReadyName)) })
}

func TestGatewayHoldsAtMostItsSlotsAndDropsCanceledHelpers(t *testing.T) {
	dir, _ := startGatewayForTest(t, Gateway{Slots: 2})
	dialControl := func() net.Conn {
		conn, err := net.Dial("unix", filepath.Join(dir, controlSocketName))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		return conn
	}
	closed := func(conn net.Conn) bool {
		_ = conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		_, err := conn.Read(make([]byte, 1))
		var timeout net.Error
		return !(errors.As(err, &timeout) && timeout.Timeout())
	}
	first, second := dialControl(), dialControl()
	third := dialControl()
	if !closed(third) {
		t.Fatal("a third helper was held past two slots")
	}
	if closed(first) || closed(second) {
		t.Fatal("a held helper was closed")
	}
	// A canceled idle helper frees its slot.
	first.Close()
	eventually(t, func() bool {
		fourth := dialControl()
		return !closed(fourth)
	})
}

func TestGatewayClosesAConnectionNoHelperTakes(t *testing.T) {
	_, address := startGatewayForTest(t, Gateway{PendingTimeout: 100 * time.Millisecond})
	client, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	_ = client.SetReadDeadline(time.Now().Add(5 * time.Second))
	if n, err := client.Read(make([]byte, 1)); n != 0 || err == nil {
		t.Fatalf("read = %d, %v; want the connection closed", n, err)
	}
}

func TestProxyChannelEndsWhenTheRunnerCancelsBeforePairing(t *testing.T) {
	dir, _ := startGatewayForTest(t, Gateway{})
	stdin, _, done := runnerSide(t, dir)
	eventually(t, func() bool { return exists(filepath.Join(dir, channelsReadyName)) })
	stdin.Close()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a canceled helper reported success")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the helper outlived its stdin")
	}
	eventually(t, func() bool { return !exists(filepath.Join(dir, channelsReadyName)) })
}

func TestProxyChannelRefusesAnyKindButP(t *testing.T) {
	helper, gateway := net.Pipe()
	go func() { _, _ = gateway.Write([]byte("C")) }()
	stdinReader, _ := io.Pipe()
	var stdout strings.Builder
	if err := ProxyChannel(stdinReader, &stdout, helper); err == nil {
		t.Fatal("a C header was carried")
	}
	if stdout.Len() != 0 {
		t.Fatalf("the runner got %q", stdout.String())
	}
}

// --- configure -------------------------------------------------------------

func TestParseCustomConfigAcceptsOnlyTheRunnersShape(t *testing.T) {
	endpoints := map[string][2]string{"pg": {"tcp", "127.0.0.1:15432"}}
	value := base64.StdEncoding.EncodeToString([]byte("pw"))
	token := strings.Repeat("ab", 32)
	proxy := `"proxy":{"url":"http://hatchward:` + token + `@127.0.0.1:3128","ca":"-----BEGIN CERTIFICATE-----\nx"}`
	valid := map[string]string{
		"with egress":    `{"secrets":{"pg_password":"` + value + `"},` + proxy + `,"endpoints":[{"name":"pg"}]}`,
		"without egress": `{"secrets":{"pg_password":"` + value + `"},"endpoints":[{"name":"pg"}]}`,
	}
	for name, input := range valid {
		if _, err := ParseCustomConfig([]byte(input), endpoints); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	refused := map[string]string{
		"an unknown key":       `{"secrets":{"pg_password":"` + value + `"},"endpoints":[{"name":"pg"}],"env":{}}`,
		"two secrets":          `{"secrets":{"pg_password":"` + value + `","other":"` + value + `"},"endpoints":[{"name":"pg"}]}`,
		"no secret":            `{"secrets":{},"endpoints":[{"name":"pg"}]}`,
		"an empty value":       `{"secrets":{"pg_password":""},"endpoints":[{"name":"pg"}]}`,
		"not base64":           `{"secrets":{"pg_password":"!!"},"endpoints":[{"name":"pg"}]}`,
		"an endpoint not here": `{"secrets":{"pg_password":"` + value + `"},"endpoints":[{"name":"redis"}]}`,
		"two endpoints":        `{"secrets":{"pg_password":"` + value + `"},"endpoints":[{"name":"pg"},{"name":"pg"}]}`,
		"a remote proxy":       `{"secrets":{"pg_password":"` + value + `"},"proxy":{"url":"http://hatchward:` + token + `@10.0.0.1:3128","ca":"-----BEGIN CERTIFICATE-----"},"endpoints":[{"name":"pg"}]}`,
		"another user":         `{"secrets":{"pg_password":"` + value + `"},"proxy":{"url":"http://root:` + token + `@127.0.0.1:3128","ca":"-----BEGIN CERTIFICATE-----"},"endpoints":[{"name":"pg"}]}`,
		"no token":             `{"secrets":{"pg_password":"` + value + `"},"proxy":{"url":"http://hatchward@127.0.0.1:3128","ca":"-----BEGIN CERTIFICATE-----"},"endpoints":[{"name":"pg"}]}`,
		"no CA":                `{"secrets":{"pg_password":"` + value + `"},"proxy":{"url":"http://hatchward:` + token + `@127.0.0.1:3128","ca":""},"endpoints":[{"name":"pg"}]}`,
		"trailing data":        valid["without egress"] + `{}`,
	}
	for name, input := range refused {
		if _, err := ParseCustomConfig([]byte(input), endpoints); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestCustomReadyWaitsForAHelperWhenTheGatewayRuns(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			conn.Close()
		}
	}()
	endpoints := map[string][2]string{"pg": {"tcp", listener.Addr().String()}}
	dir := t.TempDir()
	if !CustomReady(dir, endpoints, "") {
		t.Fatal("no gateway and a listening endpoint isn't ready")
	}
	if err := os.WriteFile(filepath.Join(dir, gatewayReadyName), []byte("3128"), 0o600); err != nil {
		t.Fatal(err)
	}
	if CustomReady(dir, endpoints, "") {
		t.Fatal("ready while the gateway has no helper")
	}
	if err := os.WriteFile(filepath.Join(dir, channelsReadyName), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if !CustomReady(dir, endpoints, "") {
		t.Fatal("not ready with a helper and a listening endpoint")
	}
	if CustomReady(dir, map[string][2]string{"pg": {"tcp", "127.0.0.1:1"}}, "") {
		t.Fatal("ready while the endpoint refuses connections")
	}
	if CustomReady(dir, endpoints, "/usr/bin/false") || !CustomReady(dir, map[string][2]string{"pg": {"tcp", "127.0.0.1:1"}}, "/usr/bin/true") {
		t.Fatal("the image's ready hook doesn't decide")
	}
	if CustomReady(dir, endpoints, "true") {
		t.Fatal("a relative ready hook ran")
	}
}
