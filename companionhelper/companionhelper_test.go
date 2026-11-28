package companionhelper

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"io"
	"net"
	"reflect"
	"strings"
	"testing"
)

func frames(parts ...string) []byte {
	var out []byte
	for _, part := range parts {
		if part == "EOF" {
			out = append(out, 'F', 0, 0, 0, 0)
			continue
		}
		out = append(out, 'D')
		out = binary.BigEndian.AppendUint32(out, uint32(len(part)))
		out = append(out, part...)
	}
	return out
}

// pipeDial returns a dialer whose peer reads a request to EOF and answers it.
func pipeDial(t *testing.T, dials *int) func() (net.Conn, error) {
	return func() (net.Conn, error) {
		*dials++
		left, right := net.Pipe()
		go func() {
			defer right.Close()
			request, _ := io.ReadAll(halfReader{right})
			_, _ = right.Write(append([]byte("reply:"), request...))
		}()
		return halfConn{left}, nil
	}
}

// net.Pipe has no half-close; a zero-length marker stands in for one.
type halfConn struct{ net.Conn }

func (c halfConn) CloseWrite() error { _, err := c.Conn.Write([]byte{0}); return err }

type halfReader struct{ net.Conn }

func (r halfReader) Read(p []byte) (int, error) {
	n, err := r.Conn.Read(p)
	if n > 0 && p[n-1] == 0 {
		return n - 1, io.EOF
	}
	return n, err
}

func TestChannelRelaysFramesAndDialsOnlyOnTheFirstFrame(t *testing.T) {
	dials := 0
	var out bytes.Buffer
	err := Channel(bytes.NewReader(frames("hello ", "agent", "EOF")), &out, pipeDial(t, &dials))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out.Bytes(), frames("reply:hello agent", "EOF")) {
		t.Fatalf("out = %q", out.Bytes())
	}
	// A warm channel the runner cancels before using never dials.
	dials = 0
	if err := Channel(bytes.NewReader(nil), io.Discard, pipeDial(t, &dials)); err == nil || dials != 0 {
		t.Fatalf("canceled warm channel: err = %v, dials = %d", err, dials)
	}
	for _, bad := range [][]byte{{'X', 0, 0, 0, 0}, {'F', 0, 0, 0, 1}, {'D', 0, 0, 0, 0}, {'D', 0, 1, 0, 1}} {
		if err := Channel(bytes.NewReader(bad), io.Discard, pipeDial(t, &dials)); err == nil {
			t.Fatalf("frame %q was accepted", bad)
		}
	}
}

func TestEndpointsComeOnlyFromTheImage(t *testing.T) {
	got, err := Endpoints("ssh-agent=unix:/run/agent/ssh-agent.sock, pg=tcp:127.0.0.1:5432")
	if err != nil || !reflect.DeepEqual(got, map[string][2]string{"ssh-agent": {"unix", "/run/agent/ssh-agent.sock"}, "pg": {"tcp", "127.0.0.1:5432"}}) {
		t.Fatalf("Endpoints = %v, %v", got, err)
	}
	for _, bad := range []string{"x", "x=udp:1", "=unix:/a", "x=unix:"} {
		if _, err := Endpoints(bad); err == nil {
			t.Fatalf("%q accepted", bad)
		}
	}
}

func TestSSHAgentConfigureLoadsOnlyConstrainedKeys(t *testing.T) {
	key := base64.StdEncoding.EncodeToString([]byte("key-bytes"))
	input := `{"secrets":{"deploy_key":"` + key + `"},"endpoints":[{"name":"ssh-agent","sshHosts":[{"host":"ssh.github.com","port":443,"hostKeys":["ssh-ed25519 AAAAC3Nza"]},{"host":"git.example.org","port":22,"hostKeys":["ssh-ed25519 AAAAB","ssh-rsa AAAAC"]}]}]}`
	value, hosts, err := ParseSSHAgentConfig([]byte(input))
	if err != nil || string(value) != "key-bytes" || len(hosts) != 2 {
		t.Fatalf("parse = %q, %v, %v", value, hosts, err)
	}
	if got := KnownHosts(hosts); got != "ssh.github.com ssh-ed25519 AAAAC3Nza\ngit.example.org ssh-ed25519 AAAAB\ngit.example.org ssh-rsa AAAAC\n" {
		t.Fatalf("known_hosts = %q", got)
	}
	if got := strings.Join(SSHAddArgs("/run/agent/known_hosts", hosts), " "); got != "-q -H /run/agent/known_hosts -h ssh.github.com -h git.example.org -" {
		t.Fatalf("ssh-add %s", got)
	}
	for name, bad := range map[string]string{
		"a proxy for a broker without egress": strings.Replace(input, `"endpoints"`, `"proxy":{},"endpoints"`, 1),
		"no SSH hosts":                        `{"secrets":{"k":"` + key + `"},"endpoints":[{"name":"ssh-agent","sshHosts":[]}]}`,
		"no host keys":                        strings.Replace(input, `"hostKeys":["ssh-ed25519 AAAAC3Nza"]`, `"hostKeys":[]`, 1),
		"a host key option":                   strings.Replace(input, `"ssh-ed25519 AAAAC3Nza"`, `"cert-authority ssh-ed25519 AAAA"`, 1),
		"a host pattern":                      strings.Replace(input, `"ssh.github.com"`, `"*.github.com"`, 1),
		"two secrets":                         strings.Replace(input, `"deploy_key":"`+key+`"`, `"a":"`+key+`","b":"`+key+`"`, 1),
		"another endpoint":                    strings.Replace(input, `"name":"ssh-agent"`, `"name":"pg"`, 1),
	} {
		if _, _, err := ParseSSHAgentConfig([]byte(bad)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
