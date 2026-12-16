package sshx

import (
	"bytes"
	"crypto/ed25519"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func TestBuiltin(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	// The user, through askpass: accepts the host, and knows the password while there is one.
	password := filepath.Join(home, "password")
	if err := os.WriteFile(password, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	askpass := filepath.Join(home, "askpass")
	script := "#!/bin/sh\ncase \"$1\" in *yes/no*) echo yes ;; *password*) cat " + password + " ;; *) exit 1 ;; esac\n"
	if err := os.WriteFile(askpass, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSH_ASKPASS", askpass)

	device, err := DeviceKey()
	if err != nil {
		t.Fatal(err)
	}
	devicePub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(device))
	if err != nil {
		t.Fatal(err)
	}
	keyAccepted := false
	cfg := &ssh.ServerConfig{
		PasswordCallback: func(c ssh.ConnMetadata, pw []byte) (*ssh.Permissions, error) {
			if c.User() == "alice" && string(pw) == "secret" {
				return nil, nil
			}
			return nil, errors.New("wrong password")
		},
		PublicKeyCallback: func(c ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
			if keyAccepted && bytes.Equal(k.Marshal(), devicePub.Marshal()) {
				return nil, nil
			}
			return nil, errors.New("unknown key")
		},
	}
	_, hostPriv, _ := ed25519.GenerateKey(nil)
	hostKey, _ := ssh.NewSignerFromKey(hostPriv)
	cfg.AddHostKey(hostKey)
	port := strconv.Itoa(serveSSH(t, cfg))

	run := func(stdin string, args ...string) (int, string, string) {
		var out, errb bytes.Buffer
		code := Main(args, strings.NewReader(stdin), &out, &errb)
		return code, out.String(), errb.String()
	}

	// A password login to a host not known yet, accepted: the command gets
	// stdin, and its output and exit status come back.
	code, out, errs := run("in", "-o", "ServerAliveInterval=15", "-p", port, "alice@127.0.0.1", "--", "cat; echo out; exit 3")
	if code != 3 || out != "inout\n" {
		t.Fatalf("command: %d %q %q", code, out, errs)
	}
	if known, _ := os.ReadFile(filepath.Join(home, ".ssh", "known_hosts")); !strings.Contains(string(known), "[127.0.0.1]:"+port) {
		t.Fatalf("known_hosts: %q", known)
	}

	// With the password forgotten, the device key does it once the host has it.
	os.Remove(password)
	if code, _, _ := run("", "-p", port, "alice@127.0.0.1", "true"); code != 255 {
		t.Fatalf("login without key or password: %d", code)
	}
	keyAccepted = true
	if code, out, errs := run("", "-o", "Port="+port, "-l", "alice", "127.0.0.1", "echo", "hi"); code != 0 || out != "hi\n" {
		t.Fatalf("key login: %d %q %q", code, out, errs)
	}

	// -W connects to a port on the host.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err == nil {
			_, _ = io.Copy(c, c)
			c.Close()
		}
	}()
	if code, out, errs := run("ping", "-W", ln.Addr().String(), "-p", port, "alice@127.0.0.1"); code != 0 || out != "ping" {
		t.Fatalf("-W: %d %q %q", code, out, errs)
	}

	if code, _, errs := run("", "-J", "jump", "alice@127.0.0.1", "true"); code != 255 || !strings.Contains(errs, "-J") {
		t.Fatalf("unsupported option: %d %q", code, errs)
	}
}

// serveSSH is a host that runs exec requests with sh and connects
// direct-tcpip channels, enough for Main.
func serveSSH(t *testing.T, cfg *ssh.ServerConfig) int {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				_, chans, reqs, err := ssh.NewServerConn(conn, cfg)
				if err != nil {
					return
				}
				go ssh.DiscardRequests(reqs)
				for nc := range chans {
					go serveChannel(nc)
				}
			}()
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

func serveChannel(nc ssh.NewChannel) {
	switch nc.ChannelType() {
	case "direct-tcpip":
		var p struct {
			Host     string
			Port     uint32
			OrigHost string
			OrigPort uint32
		}
		_ = ssh.Unmarshal(nc.ExtraData(), &p)
		target, err := net.Dial("tcp", net.JoinHostPort(p.Host, strconv.Itoa(int(p.Port))))
		if err != nil {
			_ = nc.Reject(ssh.ConnectionFailed, err.Error())
			return
		}
		ch, reqs, _ := nc.Accept()
		go ssh.DiscardRequests(reqs)
		go func() { _, _ = io.Copy(target, ch); target.(*net.TCPConn).CloseWrite() }()
		_, _ = io.Copy(ch, target)
		ch.Close()
	case "session":
		ch, reqs, _ := nc.Accept()
		for req := range reqs {
			if req.Type != "exec" {
				_ = req.Reply(false, nil)
				continue
			}
			_ = req.Reply(true, nil)
			var p struct{ Command string }
			_ = ssh.Unmarshal(req.Payload, &p)
			cmd := exec.Command("sh", "-c", p.Command)
			cmd.Stdin, cmd.Stdout, cmd.Stderr, cmd.WaitDelay = ch, ch, ch.Stderr(), time.Second
			_ = cmd.Run()
			_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{uint32(cmd.ProcessState.ExitCode())}))
			ch.Close()
		}
	default:
		_ = nc.Reject(ssh.UnknownChannelType, "")
	}
}
