package sshx

import (
	"crypto/ed25519"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// Builtin says whether Client runs this binary's own ssh (`tps --ssh`, see
// Main) rather than the user's: on Android, which has none.
//
// It knows just what Client asks of ssh: a command or -W on a destination
// given as `[-p port] [-l user] [-o Port=… / User=…] user@host`, other -o
// options ignored, and its prompts (a password, an unknown host key) asked
// through SSH_ASKPASS as ssh asks them. There is no ~/.ssh/config, agent or
// multiplexing: each run makes a connection of its own, and logs in with the
// device's key (see DeviceKey) or a password.
const Builtin = runtime.GOOS == "android"

// sshCmd is ssh run with args: the user's, or the builtin one.
func sshCmd(args ...string) *exec.Cmd {
	if Builtin {
		exe, _ := os.Executable()
		return exec.Command(exe, append([]string{"--ssh"}, args...)...)
	}
	return exec.Command("ssh", args...)
}

// DeviceKey is the public key the builtin ssh logs in with, made on first
// use: the line for a host's ~/.ssh/authorized_keys.
func DeviceKey() (string, error) {
	dir, err := sshDir()
	if err != nil {
		return "", err
	}
	file := filepath.Join(dir, "id_ed25519")
	data, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		_, priv, _ := ed25519.GenerateKey(nil)
		block, err := ssh.MarshalPrivateKey(priv, "")
		if err != nil {
			return "", err
		}
		data = pem.EncodeToMemory(block)
		if err := os.WriteFile(file, data, 0o600); err != nil {
			return "", err
		}
	} else if err != nil {
		return "", err
	}
	signer, err := ssh.ParsePrivateKey(data)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey()))) + " tps-android", nil
}

func sshDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(home, ".ssh")
	return dir, os.MkdirAll(dir, 0o700)
}

// Main is the builtin ssh, run with ssh's arguments. Like ssh, it exits with
// the command's status, or 255 when it could not run it.
func Main(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	code, err := run(args, stdin, stdout, stderr)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 255
	}
	return code
}

type options struct {
	user, host, port string
	forward          string // -W's host:port
	command          string
}

func parse(args []string) (o options, err error) {
	o.port = "22"
	for i := 0; i < len(args); i++ {
		a := args[i]
		if o.host != "" { // the destination is followed by the command
			if a == "--" {
				i++
			}
			o.command = strings.Join(args[i:], " ")
			break
		}
		if !strings.HasPrefix(a, "-") {
			if at := strings.LastIndex(a, "@"); at >= 0 {
				o.user, a = a[:at], a[at+1:]
			}
			o.host = a
			continue
		}
		if len(a) < 2 || !strings.Contains("oplW", a[1:2]) {
			return o, fmt.Errorf("ssh option %s is not supported here", a)
		}
		flag, value := a[1:2], a[2:]
		if value == "" {
			if i+1 == len(args) {
				return o, fmt.Errorf("ssh option %s needs a value", a)
			}
			i++
			value = args[i]
		}
		switch flag {
		case "o": // the rest tune ssh, which this one does without
			k, v, _ := strings.Cut(value, "=")
			switch strings.ToLower(k) {
			case "port":
				o.port = v
			case "user":
				o.user = v
			}
		case "p":
			o.port = value
		case "l":
			o.user = value
		case "W":
			o.forward = value
		}
	}
	if o.host == "" {
		return o, errors.New("no host given")
	}
	if o.user == "" {
		return o, fmt.Errorf("give the user to log in as: user@%s", o.host)
	}
	return o, nil
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	o, err := parse(args)
	if err != nil {
		return 0, err
	}
	dir, err := sshDir()
	if err != nil {
		return 0, err
	}
	client, err := ssh.Dial("tcp", net.JoinHostPort(o.host, o.port), &ssh.ClientConfig{
		User: o.user,
		Auth: []ssh.AuthMethod{
			ssh.PublicKeysCallback(func() ([]ssh.Signer, error) {
				data, err := os.ReadFile(filepath.Join(dir, "id_ed25519"))
				if err != nil {
					return nil, nil
				}
				signer, err := ssh.ParsePrivateKey(data)
				if err != nil {
					return nil, err
				}
				return []ssh.Signer{signer}, nil
			}),
			ssh.PasswordCallback(func() (string, error) { return askpass(fmt.Sprintf("%s@%s's password: ", o.user, o.host)) }),
		},
		HostKeyCallback: hostKeys(filepath.Join(dir, "known_hosts")),
		Timeout:         20 * time.Second,
	})
	if err != nil {
		return 0, err
	}
	defer client.Close()
	go keepAlive(client)

	if o.forward != "" {
		conn, err := client.Dial("tcp", o.forward)
		if err != nil {
			return 0, err
		}
		go func() {
			_, _ = io.Copy(conn, stdin)
			_ = conn.(interface{ CloseWrite() error }).CloseWrite()
		}()
		_, _ = io.Copy(stdout, conn)
		return 0, nil
	}
	if o.command == "" {
		return 0, errors.New("no command given: this ssh runs commands, not shells")
	}
	sess, err := client.NewSession()
	if err != nil {
		return 0, err
	}
	sess.Stdout, sess.Stderr = stdout, stderr
	// Not sess.Stdin, which Run would wait to reach its end: a command
	// that is done without reading all of it would never be.
	in, err := sess.StdinPipe()
	if err != nil {
		return 0, err
	}
	go func() {
		_, _ = io.Copy(in, stdin)
		in.Close()
	}()
	err = sess.Run(o.command)
	var exit *ssh.ExitError
	if errors.As(err, &exit) {
		return exit.ExitStatus(), nil
	}
	return 0, err
}

// askpass asks the user through SSH_ASKPASS, as ssh does.
func askpass(prompt string) (string, error) {
	out, err := exec.Command(os.Getenv("SSH_ASKPASS"), prompt).Output()
	if err != nil {
		return "", errors.New("not answered")
	}
	return strings.TrimSuffix(string(out), "\n"), nil
}

// hostKeys checks a host's key against known_hosts, as ssh does: a known one
// passes, a changed one fails, and an unknown one is the user's to accept,
// after which it is known.
func hostKeys(file string) ssh.HostKeyCallback {
	return func(hostname string, remote net.Addr, key ssh.PublicKey) error {
		f, err := os.OpenFile(file, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		defer f.Close()
		known, err := knownhosts.New(file)
		if err != nil {
			return err
		}
		err = known(hostname, remote, key)
		var unknown *knownhosts.KeyError
		if !errors.As(err, &unknown) || len(unknown.Want) > 0 {
			return err
		}
		host, fp := knownhosts.Normalize(hostname), ssh.FingerprintSHA256(key)
		answer, err := askpass(fmt.Sprintf("The authenticity of host '%s' can't be established.\n%s key fingerprint is %s.\nAre you sure you want to continue connecting (yes/no/[fingerprint])? ", host, key.Type(), fp))
		if err != nil || (answer != "yes" && answer != fp) {
			return errors.New("host key verification failed")
		}
		_, err = fmt.Fprintln(f, knownhosts.Line([]string{host}, key))
		return err
	}
}

// keepAlive closes the connection once the host stops answering, as ssh's
// ServerAliveInterval=15 and ServerAliveCountMax=2 that Client asks for do.
func keepAlive(c *ssh.Client) {
	for {
		time.Sleep(15 * time.Second)
		answered := make(chan error, 1)
		go func() {
			_, _, err := c.SendRequest("keepalive@openssh.com", true, nil)
			answered <- err
		}()
		select {
		case err := <-answered:
			if err != nil { // closed
				return
			}
		case <-time.After(30 * time.Second):
			c.Close()
			return
		}
	}
}
