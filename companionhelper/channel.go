// Package companionhelper is the code inside a companion image: the
// `hatchward-companion configure|ready` contract and the companion side of a
// `C` channel, `hatchward-channel <endpoint>`. It runs in the container, never
// in the runner. cmd/hatchward-companion/README.md documents the contract.
package companionhelper

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
)

// frameLimit and the D/F framing match the runner's portable channels
// (hostedrunner/portable_frames.go): Docker exec exposes no stdout half-close
// before the process exits, so EOF travels as an explicit frame.
const frameLimit = 65536

var errCanceled = fmt.Errorf("channel input closed without an EOF frame")

type frameReader struct {
	in        io.Reader
	remaining uint32
	finished  bool
}

func (r *frameReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if r.finished {
		return 0, io.EOF
	}
	if r.remaining == 0 {
		var header [5]byte
		if _, err := io.ReadFull(r.in, header[:]); err != nil {
			// Real stdin EOF is the runner canceling the channel.
			return 0, errCanceled
		}
		size := binary.BigEndian.Uint32(header[1:])
		switch {
		case header[0] == 'F' && size == 0:
			r.finished = true
			return 0, io.EOF
		case header[0] == 'D' && size > 0 && size <= frameLimit:
			r.remaining = size
		default:
			return 0, fmt.Errorf("invalid channel frame")
		}
	}
	if uint32(len(p)) > r.remaining {
		p = p[:r.remaining]
	}
	n, err := io.ReadFull(r.in, p)
	r.remaining -= uint32(n)
	if err != nil {
		return n, errCanceled
	}
	return n, nil
}

type frameWriter struct{ out io.Writer }

func (w frameWriter) Write(p []byte) (int, error) {
	total := 0
	for len(p) > 0 {
		size := min(len(p), frameLimit)
		var header [5]byte
		header[0] = 'D'
		binary.BigEndian.PutUint32(header[1:], uint32(size))
		if _, err := w.out.Write(append(header[:], p[:size]...)); err != nil {
			return total, err
		}
		total += size
		p = p[size:]
	}
	return total, nil
}

func (w frameWriter) closeWrite() error {
	_, err := w.out.Write([]byte{'F', 0, 0, 0, 0})
	return err
}

// Endpoints maps an endpoint name to the address inside the companion that
// serves it, from HATCHWARD_COMPANION_ENDPOINTS: comma-separated
// name=unix:/path or name=tcp:host:port entries, fixed by the image.
func Endpoints(spec string) (map[string][2]string, error) {
	out := map[string][2]string{}
	for _, entry := range strings.Split(spec, ",") {
		if entry = strings.TrimSpace(entry); entry == "" {
			continue
		}
		name, target, ok := strings.Cut(entry, "=")
		network, address, ok2 := strings.Cut(target, ":")
		if !ok || !ok2 || name == "" || address == "" || (network != "unix" && network != "tcp") {
			return nil, fmt.Errorf("invalid endpoint entry %q", entry)
		}
		out[name] = [2]string{network, address}
	}
	return out, nil
}

// Channel relays one stream between the runner's framed stdio and the
// endpoint's address. It dials only when the first frame arrives, so a warm
// channel the runner holds in reserve holds no connection.
func Channel(stdin io.Reader, stdout io.Writer, dial func() (net.Conn, error)) error {
	input := &frameReader{in: stdin}
	output := frameWriter{out: stdout}
	first := make([]byte, frameLimit)
	n, err := input.Read(first)
	if err != nil && err != io.EOF {
		return err
	}
	conn, dialErr := dial()
	if dialErr != nil {
		return dialErr
	}
	defer conn.Close()
	if _, werr := conn.Write(first[:n]); werr != nil {
		return werr
	}
	inbound := make(chan error, 1)
	go func() {
		copyErr := err
		if copyErr == nil {
			_, copyErr = io.Copy(conn, input)
		}
		if copyErr == nil || copyErr == io.EOF {
			if half, ok := conn.(interface{ CloseWrite() error }); ok {
				copyErr = half.CloseWrite()
			} else {
				copyErr = nil
			}
		} else {
			// Canceled: stop the other direction too.
			conn.Close()
		}
		inbound <- copyErr
	}()
	if _, err := io.Copy(output, conn); err != nil {
		conn.Close()
		<-inbound
		return err
	}
	if err := output.closeWrite(); err != nil {
		return err
	}
	return <-inbound
}

// RunChannel is `hatchward-channel <endpoint>`.
func RunChannel(args []string) int {
	if len(args) != 1 {
		fmt.Fprintln(os.Stderr, "usage: hatchward-channel <endpoint>")
		return 2
	}
	endpoints, err := Endpoints(os.Getenv("HATCHWARD_COMPANION_ENDPOINTS"))
	target, ok := endpoints[args[0]]
	if err != nil || !ok {
		fmt.Fprintln(os.Stderr, "hatchward-channel: unknown endpoint")
		return 2
	}
	dial := func() (net.Conn, error) { return net.Dial(target[0], target[1]) }
	if err := Channel(os.Stdin, os.Stdout, dial); err != nil {
		return 1
	}
	return 0
}
