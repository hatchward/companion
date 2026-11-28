package companionhelper

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"
)

// The companion-side gateway. A companion runs
// with --network none, so nothing answers at 127.0.0.1:3128 unless something
// inside it listens. The gateway does, mirroring hatchward/agent's gateway.py
// P channels: each connection to 127.0.0.1:3128 is paired with one idle
// `hatchward-channel` helper the runner started in this container, and the
// runner relays that helper's stream to its own egress proxy. The gateway
// never reads the bytes it carries: the companion's own proxy credential, in
// the CONNECT it sends, decides what the proxy lets it reach.
const (
	// GatewayDir holds the gateway's control socket and readiness files, on
	// the custom broker's /run/hatchward tmpfs.
	GatewayDir = "/run/hatchward/gateway"
	// GatewayListen is where a companion's broker sends its proxy traffic:
	// the host its configure input's proxy URL names.
	GatewayListen = "127.0.0.1:3128"
	// GatewaySlots is how many helpers the gateway holds at once, idle or
	// paired: the runner's per-companion P pool size (hostedrunner
	// companionProxyChannels). Helpers beyond it are closed.
	GatewaySlots = 4
	// gatewayPending bounds connections waiting for a helper, and
	// gatewayPendingTimeout how long one waits, as gateway.py does.
	gatewayPending        = 32
	gatewayPendingTimeout = 15 * time.Second

	controlSocketName = "control.sock"
	gatewayReadyName  = "gateway.ready"
	channelsReadyName = "channels.ready"
)

// Gateway is one companion's gateway. The zero value of each field takes the
// production default.
type Gateway struct {
	// Listen is the proxy listener, 127.0.0.1:3128 by default.
	Listen string
	// Dir holds control.sock, gateway.ready and channels.ready.
	Dir string
	// Slots caps helpers held at once.
	Slots int
	// PendingTimeout is how long a connection waits for a helper.
	PendingTimeout time.Duration
}

func (g Gateway) withDefaults() Gateway {
	if g.Listen == "" {
		g.Listen = GatewayListen
	}
	if g.Dir == "" {
		g.Dir = GatewayDir
	}
	if g.Slots <= 0 {
		g.Slots = GatewaySlots
	}
	if g.PendingTimeout <= 0 {
		g.PendingTimeout = gatewayPendingTimeout
	}
	return g
}

// idleHelper is a registered helper waiting for a connection. While idle a
// watcher reads from it: a helper sends nothing before it is paired, so any
// read result means the runner canceled it.
type idleHelper struct {
	conn net.Conn
	done chan struct{}
	dead bool
}

type gatewayState struct {
	gateway Gateway
	mu      sync.Mutex
	idle    []*idleHelper
	active  int
	pending int
	// wake is closed, and replaced, whenever a helper becomes idle.
	wake chan struct{}
	// present tracks whether channels.ready exists.
	present bool
	conns   map[net.Conn]struct{}
	closed  bool
}

// Run serves until ctx ends, then closes every connection and removes its
// sockets and readiness files. gateway.ready is written once both listeners
// are up; channels.ready exists while at least one helper is registered.
func (g Gateway) Run(ctx context.Context) error {
	g = g.withDefaults()
	if err := os.MkdirAll(g.Dir, 0o700); err != nil {
		return wrapf(err, "create gateway directory")
	}
	if err := os.Chmod(g.Dir, 0o700); err != nil {
		return wrapf(err, "restrict gateway directory")
	}
	controlPath := filepath.Join(g.Dir, controlSocketName)
	_ = os.Remove(controlPath)
	control, err := net.Listen("unix", controlPath)
	if err != nil {
		return wrapf(err, "listen on the gateway's control socket")
	}
	defer control.Close()
	if err := os.Chmod(controlPath, 0o600); err != nil {
		return wrapf(err, "restrict the gateway's control socket")
	}
	proxy, err := net.Listen("tcp", g.Listen)
	if err != nil {
		return wrapf(err, "listen on the gateway's proxy address")
	}
	defer proxy.Close()
	state := &gatewayState{gateway: g, wake: make(chan struct{}), conns: map[net.Conn]struct{}{}}
	readyPath := filepath.Join(g.Dir, gatewayReadyName)
	defer func() {
		_ = os.Remove(readyPath)
		_ = os.Remove(filepath.Join(g.Dir, channelsReadyName))
		_ = os.Remove(controlPath)
	}()
	port := strconv.Itoa(proxy.Addr().(*net.TCPAddr).Port)
	if err := writeAtomic(readyPath, []byte(port)); err != nil {
		return err
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); state.acceptHelpers(control) }()
	go func() { defer wg.Done(); state.acceptClients(ctx, proxy) }()
	<-ctx.Done()
	control.Close()
	proxy.Close()
	state.closeAll()
	wg.Wait()
	return nil
}

// Port reads the proxy port a running gateway in dir wrote, once it is ready.
func Port(dir string) (int, error) {
	data, err := os.ReadFile(filepath.Join(dir, gatewayReadyName))
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(string(data))
}

func writeAtomic(path string, data []byte) error {
	part := path + ".part"
	if err := os.WriteFile(part, data, 0o600); err != nil {
		return wrapf(err, "write %s", filepath.Base(path))
	}
	if err := os.Rename(part, path); err != nil {
		return wrapf(err, "write %s", filepath.Base(path))
	}
	return nil
}

func (s *gatewayState) track(conn net.Conn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	s.conns[conn] = struct{}{}
	return true
}

func (s *gatewayState) untrack(conn net.Conn) {
	s.mu.Lock()
	delete(s.conns, conn)
	s.mu.Unlock()
	_ = conn.Close()
}

func (s *gatewayState) closeAll() {
	s.mu.Lock()
	s.closed = true
	conns := make([]net.Conn, 0, len(s.conns))
	for conn := range s.conns {
		conns = append(conns, conn)
	}
	s.mu.Unlock()
	for _, conn := range conns {
		_ = conn.Close()
	}
}

// helpersLocked is how many helpers are held, idle or paired. s.mu is held.
func (s *gatewayState) helpersLocked() int { return len(s.idle) + s.active }

// syncReadyLocked creates or removes channels.ready when whether any helper
// is held changes. s.mu is held.
func (s *gatewayState) syncReadyLocked() {
	present := s.helpersLocked() > 0
	if present == s.present {
		return
	}
	path := filepath.Join(s.gateway.Dir, channelsReadyName)
	if present {
		if writeAtomic(path, nil) != nil {
			return
		}
	} else {
		_ = os.Remove(path)
	}
	s.present = present
}

func (s *gatewayState) acceptHelpers(listener net.Listener) {
	for {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		if s.helpersLocked() >= s.gateway.Slots || s.closed {
			s.mu.Unlock()
			_ = conn.Close()
			continue
		}
		helper := &idleHelper{conn: conn, done: make(chan struct{})}
		s.idle = append(s.idle, helper)
		s.conns[conn] = struct{}{}
		s.syncReadyLocked()
		close(s.wake)
		s.wake = make(chan struct{})
		s.mu.Unlock()
		go s.watch(helper)
	}
}

// watch waits for an idle helper to be canceled. A claim interrupts it with
// a past read deadline; anything else ends the helper.
func (s *gatewayState) watch(helper *idleHelper) {
	var one [1]byte
	_, err := helper.conn.Read(one[:])
	if err != nil && errors.Is(err, os.ErrDeadlineExceeded) {
		close(helper.done)
		return
	}
	s.mu.Lock()
	for i, idle := range s.idle {
		if idle == helper {
			s.idle = append(s.idle[:i], s.idle[i+1:]...)
			break
		}
	}
	helper.dead = true
	delete(s.conns, helper.conn)
	s.syncReadyLocked()
	s.mu.Unlock()
	_ = helper.conn.Close()
	close(helper.done)
}

// claim takes the oldest live idle helper, waiting up to the pending
// timeout. The caller must call s.release once the pair ends.
func (s *gatewayState) claim(ctx context.Context) net.Conn {
	deadline := time.NewTimer(s.gateway.PendingTimeout)
	defer deadline.Stop()
	for {
		s.mu.Lock()
		if len(s.idle) == 0 {
			wake := s.wake
			s.mu.Unlock()
			select {
			case <-wake:
				continue
			case <-deadline.C:
				return nil
			case <-ctx.Done():
				return nil
			}
		}
		helper := s.idle[0]
		s.idle = s.idle[1:]
		s.active++
		s.mu.Unlock()
		_ = helper.conn.SetReadDeadline(time.Unix(1, 0))
		<-helper.done
		if helper.dead {
			s.release(nil)
			continue
		}
		_ = helper.conn.SetReadDeadline(time.Time{})
		return helper.conn
	}
}

// release ends a pair's hold on a helper slot.
func (s *gatewayState) release(conn net.Conn) {
	s.mu.Lock()
	s.active--
	if conn != nil {
		delete(s.conns, conn)
	}
	s.syncReadyLocked()
	s.mu.Unlock()
	if conn != nil {
		_ = conn.Close()
	}
}

func (s *gatewayState) acceptClients(ctx context.Context, listener net.Listener) {
	for {
		client, err := listener.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		full := s.pending >= gatewayPending
		if !full {
			s.pending++
		}
		s.mu.Unlock()
		if full || !s.track(client) {
			if !full {
				s.mu.Lock()
				s.pending--
				s.mu.Unlock()
			}
			_ = client.Close()
			continue
		}
		go s.serve(ctx, client)
	}
}

// serve pairs one client with a helper: the helper gets the P header, then
// bytes flow both ways with half-close until both sides finish.
func (s *gatewayState) serve(ctx context.Context, client net.Conn) {
	defer s.untrack(client)
	helper := s.claim(ctx)
	s.mu.Lock()
	s.pending--
	s.mu.Unlock()
	if helper == nil {
		return
	}
	defer s.release(helper)
	if _, err := helper.Write([]byte{'P'}); err != nil {
		return
	}
	pipe(client, helper)
}

// pipe copies both ways, half-closing each side's write when the other's
// read ends, and returns when both directions are done.
func pipe(a, b net.Conn) {
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(b, a)
		closeWrite(b)
		close(done)
	}()
	_, _ = io.Copy(a, b)
	closeWrite(a)
	<-done
}

func closeWrite(conn net.Conn) {
	if half, ok := conn.(interface{ CloseWrite() error }); ok {
		_ = half.CloseWrite()
		return
	}
	_ = conn.Close()
}
