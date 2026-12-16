// TPS: a kanban-style manager for AI coding agents working in podman dev
// containers. One binary, two roles: the UI (default) serves the web app and
// relays to daemons; --daemon runs the workflow on a host, without a UI of its
// own and outliving the one that started it, until nothing is running and no
// dashboard is connected. The daemon runs on Linux only; on macOS the UI does
// without one of its own, and reaches Linux hosts over SSH, as it does in the
// Android app (android/). --auto-start also has the desktop start it at
// login, and --auto-update has it replace itself by new releases.
package main

import (
	"embed"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"strings"

	"github.com/vanviegen/podnester"
	"github.com/vanviegen/tps/daemon"
	"github.com/vanviegen/tps/sshx"
	"github.com/vanviegen/tps/ui"
)

//go:embed web/index.html web/manifest.webmanifest web/icon.svg web/icon-192.png web/icon-512.png web/dist
var webFS embed.FS

func main() {
	log.SetFlags(log.Ltime)
	// The guest tool: this binary as /tps/guest-tool, copied into task containers.
	if handled, code := daemon.GuestToolInvoked(os.Args); handled {
		os.Exit(code)
	}
	// The podnester helpers: run inside task containers (port forwarding) and under podman unshare (path resolving).
	if handled, err := podnester.Subcommand(os.Args); handled {
		if err != nil {
			log.Fatal(err)
		}
		return
	}
	// Invoked by ssh as its askpass program: `tps "<prompt>"`, with our socket in the environment.
	if sock := os.Getenv("TPS_ASKPASS_SOCK"); sock != "" && len(os.Args) == 2 && !strings.HasPrefix(os.Args[1], "-") {
		os.Exit(ui.Askpass(sock, os.Getenv("TPS_ASKPASS_HOST"), os.Getenv("TPS_ASKPASS_RUN"), os.Args[1]))
	}
	// The ssh this binary is where there is no other (see sshx.Builtin): `tps --ssh <ssh's arguments>`.
	if len(os.Args) > 1 && os.Args[1] == "--ssh" {
		os.Exit(sshx.Main(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
	}
	isDaemon := flag.Bool("daemon", false, "run as the daemon (the UI starts one when needed)")
	port := flag.Int("port", 4820, "port for the web UI")
	flag.IntVar(port, "p", 4820, "port for the web UI (shorthand)")
	host := flag.String("host", "127.0.0.1", "address to listen on")
	noOpen := flag.Bool("no-open", false, "don't open the browser")
	doAutostart := flag.Bool("auto-start", false, "also start this binary (with --no-open) at every login, then run as usual")
	autoUpdate := flag.Bool("auto-update", false, "install new GitHub releases, checked for at startup and when the last dashboard closes")
	daemonBinary := flag.String("daemon-binary", "", "binary to install on remote hosts, instead of this one or (for another platform) its release's build for them")
	relayPath := flag.String("relay", "", "internal: relay stdio to the unix socket at this path")
	signIn := flag.Bool("sign-in", false, "internal: sign claude in, for the dashboard")
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: tps [--port 4820] [--host 127.0.0.1] [--no-open] [--daemon-binary FILE] [--auto-start] [--auto-update] | tps --daemon")
		flag.PrintDefaults()
	}
	flag.Parse()

	if *relayPath != "" {
		relay(*relayPath)
		return
	}
	if *signIn {
		os.Exit(daemon.SignIn())
	}
	if *doAutostart {
		path, err := autostart(*autoUpdate)
		if err != nil {
			log.Fatal(err)
		}
		log.Printf("TPS starts at login: %s", path)
	}
	if *isDaemon {
		if err := daemon.Serve(ui.BuildID()); err != nil {
			log.Fatal(err)
		}
		return
	}
	log.Fatal(ui.Run(ui.Options{Addr: fmt.Sprintf("%s:%d", *host, *port), WebFS: webFS, Open: !*noOpen, DaemonBinary: *daemonBinary, AutoUpdate: *autoUpdate}))
}

// relay connects stdio to a unix socket; the UI runs it over ssh to reach a
// remote daemon.
func relay(path string) {
	conn, err := net.Dial("unix", path)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Stdout.WriteString(sshx.RelayOK)
	go func() {
		_, _ = io.Copy(conn, os.Stdin)
		_ = conn.(*net.UnixConn).CloseWrite()
	}()
	_, _ = io.Copy(os.Stdout, conn)
}
