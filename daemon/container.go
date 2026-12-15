package daemon

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// VS Code state (settings, keybindings, snippets, extensions, UI state) lives
// in one shared directory, mounted into every task container and used by the
// code-server on a project's own checkout (see code.go). Configure once, and
// every task of every project has it; it also survives container rebuilds. Seeded from the host's code-server or desktop VS Code settings on
// first use, defaulting to a dark theme. Trade-off of sharing the whole data
// dir: workspace UI state is keyed by folder path (/work everywhere), so open
// tabs can bleed between tasks.
var (
	sharedVscodeOnce sync.Once
	sharedVscodeErr  error
)

func sharedVscodeDir() (string, error) {
	dir := filepath.Join(DataDir(), "code-server")
	sharedVscodeOnce.Do(func() { sharedVscodeErr = seedVscodeDir(dir) })
	return dir, sharedVscodeErr
}

func seedVscodeDir(dir string) error {
	userDir := filepath.Join(dir, "User")
	if err := os.MkdirAll(filepath.Join(dir, "extensions"), 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(userDir, 0o755); err != nil {
		return err
	}
	settingsFile := filepath.Join(userDir, "settings.json")
	if !exists(settingsFile) {
		for _, src := range []string{
			filepath.Join(home(), ".local", "share", "code-server", "User"),
			filepath.Join(home(), ".config", "Code", "User"),
		} {
			if !exists(filepath.Join(src, "settings.json")) {
				continue
			}
			for _, name := range []string{"settings.json", "keybindings.json"} {
				if data, err := os.ReadFile(filepath.Join(src, name)); err == nil {
					_ = os.WriteFile(filepath.Join(userDir, name), data, 0o644)
				}
			}
			if exists(filepath.Join(src, "snippets")) {
				_ = os.CopyFS(filepath.Join(userDir, "snippets"), os.DirFS(filepath.Join(src, "snippets")))
			}
			break
		}
	}
	if !exists(settingsFile) {
		if err := os.WriteFile(settingsFile, []byte("{}\n"), 0o644); err != nil {
			return err
		}
	}
	// Settings with comments (JSONC) don't parse; those are left untouched.
	var settings map[string]any
	if data, err := os.ReadFile(settingsFile); err == nil && json.Unmarshal(data, &settings) == nil {
		changed := false
		for k, v := range vscodeDefaults {
			if _, ok := settings[k]; !ok {
				settings[k], changed = v, true
			}
		}
		if out, err := json.MarshalIndent(settings, "", "\t"); changed && err == nil {
			_ = os.WriteFile(settingsFile, append(out, '\n'), 0o644)
		}
	}
	return nil
}

// vscodeDefaults go into settings that don't set them: a dark theme in the
// dashboard's colours, a terminal instead of the welcome screen when nothing is
// left open, no secondary side bar, no port-forward popups (the ports the
// Containerfile exposes are what TPS forwards), and none of the editor's own AI
// features, as the task's agent is what edits this checkout.
var vscodeDefaults = map[string]any{
	"workbench.colorTheme":                         "Dark Modern",
	"workbench.colorCustomizations":                map[string]any{"[Dark Modern]": tpsColors},
	"workbench.startupEditor":                      "terminal",
	"workbench.secondarySideBar.defaultVisibility": "hidden",
	"remote.autoForwardPorts":                      false,
	"chat.disableAIFeatures":                       true,
}

// tpsColors paint VS Code in the dashboard's dark palette (Staffa's neutral
// surfaces and its brand green, see web/main.ts), and its terminals in the
// ANSI colours the dashboard shows service logs in (web/ansi.ts). Scoped to
// the default theme, so a theme of the user's own choosing is left alone.
var tpsColors = func() map[string]string {
	const (
		page    = "#0e0f12"
		surface = "#191b1f"
		raised  = "#23262b"
		text    = "#e9eaec"
		muted   = "#929396"
		faint   = "#3a3b3e"
		primary = "#00a884"
		chosen  = "#00a88433"
		danger  = "#dc5b41"
		warning = "#ef6b00"
		link    = "#3f8cd8"
	)
	colors := map[string]string{
		"focusBorder":                       "#00a88461",
		"foreground":                        text,
		"descriptionForeground":             muted,
		"errorForeground":                   danger,
		"textLink.foreground":               link,
		"textLink.activeForeground":         link,
		"widget.border":                     faint,
		"sash.hoverBorder":                  primary,
		"button.background":                 primary,
		"button.foreground":                 "#ffffff",
		"button.hoverBackground":            "#1fb893",
		"badge.background":                  primary,
		"badge.foreground":                  "#ffffff",
		"progressBar.background":            primary,
		"input.background":                  page,
		"input.border":                      faint,
		"dropdown.background":               raised,
		"dropdown.border":                   faint,
		"list.activeSelectionBackground":    chosen,
		"list.inactiveSelectionBackground":  raised,
		"list.hoverBackground":              raised,
		"list.highlightForeground":          primary,
		"quickInput.background":             raised,
		"menu.background":                   raised,
		"menu.selectionBackground":          chosen,
		"titleBar.activeBackground":         surface,
		"titleBar.inactiveBackground":       surface,
		"titleBar.border":                   faint,
		"activityBar.background":            surface,
		"activityBar.foreground":            text,
		"activityBar.inactiveForeground":    muted,
		"activityBar.activeBorder":          primary,
		"activityBar.border":                faint,
		"activityBarBadge.background":       primary,
		"activityBarBadge.foreground":       "#ffffff",
		"sideBar.background":                surface,
		"sideBar.border":                    faint,
		"sideBarSectionHeader.background":   surface,
		"sideBarSectionHeader.border":       faint,
		"editorGroupHeader.tabsBackground":  surface,
		"editorGroupHeader.tabsBorder":      faint,
		"tab.activeBackground":              page,
		"tab.inactiveBackground":            surface,
		"tab.border":                        faint,
		"tab.activeBorderTop":               primary,
		"editor.background":                 page,
		"editor.foreground":                 text,
		"editor.lineHighlightBackground":    surface,
		"editor.selectionBackground":        "#00a88440",
		"editorCursor.foreground":           primary,
		"editorLineNumber.foreground":       faint,
		"editorLineNumber.activeForeground": muted,
		"editorGutter.background":           page,
		"editorWidget.background":           raised,
		"editorWidget.border":               faint,
		"editorSuggestWidget.background":    raised,
		"editorError.foreground":            danger,
		"editorWarning.foreground":          warning,
		"panel.background":                  page,
		"panel.border":                      faint,
		"panelTitle.activeBorder":           primary,
		"statusBar.background":              surface,
		"statusBar.foreground":              muted,
		"statusBar.border":                  faint,
		"statusBar.noFolderBackground":      surface,
		"statusBarItem.remoteBackground":    primary,
		"statusBarItem.remoteForeground":    "#ffffff",
		"terminal.background":               page,
		"terminal.foreground":               text,
		"terminalCursor.foreground":         primary,
	}
	ansi := []string{
		"#5c6370", "#e06c75", "#98c379", "#d19a66", "#61afef", "#c678dd", "#56b6c2", "#abb2bf",
		"#7f848e", "#ff7b86", "#b5e08c", "#e5c07b", "#7fc6ff", "#d8a0e8", "#6fdbe8", "#ffffff",
	}
	for i, name := range []string{"Black", "Red", "Green", "Yellow", "Blue", "Magenta", "Cyan", "White"} {
		colors["terminal.ansi"+name] = ansi[i]
		colors["terminal.ansiBright"+name] = ansi[i+8]
	}
	return colors
}()

func home() string {
	h, _ := os.UserHomeDir()
	return h
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// Podman wrapper. Images are tagged by content hash of their Containerfile, so
// identical Containerfiles (across tasks and projects) share one image and a
// change triggers a rebuild exactly when needed. Builds get the task's repo
// clone as their only context, so they cannot pull in files from elsewhere.

// The image tasks run in when the repository has no Containerfile.dev of its
// own. Also placed in the toolbox (at /tps/Containerfile.dev) so an agent that
// needs more can start from it.
const defaultContainerfile = `# Dev container image for this project (Containerfile.dev).
#
# TPS builds it with the task's repo clone as the (only) build context, and
# runs the task in it as uid 1000 with that clone mounted at /work. code-server
# and the agent are mounted in at run time, so nothing here is TPS-specific: use
# whatever base suits the project, as long as it has bash and git, and a user
# with uid 1000 who owns a home directory. A CMD line that starts what the
# project serves gives the dashboard a play button that runs it (as the service
# 'app'; a LABEL tps.service.<name>="command" declares another, say a test
# suite or a review app), and every port an EXPOSE line names is forwarded to
# the dashboard's machine. Listen on 0.0.0.0 there: the forwarded port arrives
# on the container's own address, so localhost-only would be unreachable, and
# TPS publishes it on the host's loopback, so 0.0.0.0 here is not exposure.
# A LABEL tps.cache="/path /other/path" line names directories TPS keeps per
# project and mounts into every task's container, so package and build caches
# (npm's, pip's, Go's, cargo's) carry over from one task to the next. A LABEL
# tps.test="command" line declares what work must pass to be merged (the test
# suite, say), and a LABEL tps.deploy="command" line how the project is deployed.

FROM docker.io/library/debian:bookworm-slim
ENV DEBIAN_FRONTEND=noninteractive LANG=C.UTF-8
RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates curl git sudo bash procps psmisc ripgrep less nano \
      openssh-client unzip zip xz-utils build-essential pkg-config python3 \
    && rm -rf /var/lib/apt/lists/*
RUN useradd -m -u 1000 -s /bin/bash dev && echo 'dev ALL=(ALL) NOPASSWD:ALL' >/etc/sudoers.d/dev
USER dev
WORKDIR /work
`

// imageRepo is the repository every image TPS builds is tagged in, so that
// they can be told from the user's own (and found, see anyImage).
const imageRepo = "localhost/tps"

func imageTag(containerfile string) string {
	return imageRepo + ":" + sha256hex(containerfile)[:12]
}

func imageExists(tag string) bool {
	return cmdOK([]string{"podman", "image", "exists", tag}, RunOpts{})
}

type writerFunc func(string)

func (w writerFunc) Write(p []byte) (int, error) { w(string(p)); return len(p), nil }

func buildImage(tag, containerfile, contextDir string, onLog func(string)) error {
	// Written to a temp file: writing it into the context dir would dirty the worktree.
	dir, err := os.MkdirTemp("", "tps-build-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	file := filepath.Join(dir, "Containerfile")
	if err := os.WriteFile(file, []byte(containerfile), 0o644); err != nil {
		return err
	}
	cmd := exec.Command("podman", "build", "-t", tag, "-f", file, contextDir)
	var tail string // the end of the build output, for the error message
	log := writerFunc(func(s string) {
		onLog(s)
		tail += s
		if len(tail) > 3000 {
			tail = tail[len(tail)-3000:]
		}
	})
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return fmt.Errorf("podman build failed (%d):\n%s", ee.ExitCode(), strings.TrimSpace(tail))
		}
		return err
	}
	return nil
}

const codePort = 9000 // code-server inside the container

type Container struct {
	Name     string
	CodePort int       // code-server's port, published on the host loopback
	Ports    []PortMap // the ports the image exposes, each published likewise
}

// PortMap is one published port: Port inside the container, Host on the
// host's loopback.
type PortMap struct {
	Port, Host int
}

// exposedPorts lists the tcp ports the image declares (EXPOSE lines, its base
// images' included), in ascending order. The code-server port is left out:
// it is published regardless, and once is all podman allows.
func exposedPorts(image string) ([]int, error) {
	r, err := runCmd([]string{"podman", "image", "inspect", "--format", "{{json .Config.ExposedPorts}}", image}, RunOpts{})
	if err != nil {
		return nil, err
	}
	var exposed map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(r.Out)), &exposed); err != nil {
		return nil, fmt.Errorf("reading the exposed ports of %s: %w", image, err)
	}
	var ports []int
	for spec := range exposed {
		if port, proto := splitPortSpec(spec); proto == "tcp" && port != codePort {
			ports = append(ports, port)
		}
	}
	slices.Sort(ports)
	return ports, nil
}

// splitPortSpec reads "8080/tcp" (or "8080", which is tcp too).
func splitPortSpec(spec string) (port int, proto string) {
	num, proto, ok := strings.Cut(spec, "/")
	if !ok {
		proto = "tcp"
	}
	port, _ = strconv.Atoi(num)
	return port, strings.ToLower(proto)
}

type containerOpts struct {
	name, image, toolbox, repoDir string
	claudeDir                     string   // where the task keeps claude's state, mounted where claude expects it (see claudeMounts)
	servicesDir                   string   // the task's services (see services.go), mounted at /services
	uploadsDir                    string   // what the user attached to its messages (see uploads.go), mounted read-only at /uploads
	nestDir                       string   // the task's control directory for its docker socket, see nest.go
	cacheDir                      string   // the project's cache directories live in here (see caches)
	caches                        []string // container paths the Containerfile declares as caches (see cacheLabel): package and build caches, kept per project on the host and mounted into every task's container, so a task starts warm
	mounts                        []Mount  // the host's files the project gives the task (see volumes)
	checkout                      string   // the project's checkout on the host, where relative mounts are
}

// ensureContainer makes sure a container by this name, based on this image
// and toolbox, is running with the task's repo clone mounted at /work and its
// claude state dir at /claude. Reuses a running match; otherwise replaces.
func ensureContainer(o containerOpts) (*Container, error) {
	// The socket for sub-containers is served before the container starts, and a container found running gets it too.
	nest, err := nestFor(o.name, o.nestDir)
	if err != nil {
		return nil, err
	}
	config := containerConfig(o.image, o.toolbox, o.caches, o.mounts)
	if c := runningContainer(o.name, config); c != nil {
		return c, nil
	}
	vols, err := volumes(o.mounts, o.checkout, o.image)
	if err != nil {
		return nil, err
	}
	rmErr := rmWorkspace(o.name, o.nestDir)
	resetServices(o.servicesDir)         // whatever ran in the old one is gone; the commands stay
	_ = os.MkdirAll(o.uploadsDir, 0o755) // a task that was never sent a file still needs the mountpoint
	vscode, err := sharedVscodeDir()
	if err != nil {
		return nil, err
	}
	exposed, err := exposedPorts(o.image)
	if err != nil {
		return nil, err
	}
	if err := checkNetworkDNS(); err != nil {
		return nil, err
	}
	if err := nest.EnsureNetwork(context.Background()); err != nil {
		return nil, fmt.Errorf("creating the task's network: %w", err)
	}
	args := []string{
		"run", "-d", "--name", o.name, "--label", "tps.config=" + config,
		"--userns=keep-id:uid=1000,gid=1000", "--user", "1000:1000",
		// SELinux separation is off so the mounts stay usable without
		// relabeling the user's real files.
		"--security-opt", "label=disable",
		// The task's own network, which its sub-containers join (see nest.go), and the socket they are made through.
		"--network", nest.Network(),
		"-v", o.nestDir + ":" + nestMount,
		"-e", "DOCKER_HOST=unix://" + nest.SocketMount(),
		"-e", "CONTAINER_HOST=unix://" + nest.SocketMount(),
		"-e", "DOCKER_BUILDKIT=0", // podman builds without buildkit
		"-v", o.toolbox + ":/tps:ro",
		"-v", o.repoDir + ":/work",
		"-v", o.servicesDir + ":" + servicesMount,
		// Read-only: what the user attached is theirs, and the agent only reads it.
		"-v", o.uploadsDir + ":" + uploadsMount + ":ro",
		"-v", vscode + ":/vscode",
		"-w", "/work",
	}
	if err := os.MkdirAll(o.claudeDir, 0o755); err != nil {
		return nil, err
	}
	args = append(args, claudeMounts(o.claudeDir)...)
	// Each cache directory is one of the project's, named after its path in
	// the container, and ours to make: uid 1000 in there is us.
	for _, path := range o.caches {
		dir := filepath.Join(o.cacheDir, Slugify(path))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
		args = append(args, "-v", dir+":"+path)
	}
	for _, v := range vols {
		args = append(args, "-v", v)
	}
	// Every port the image exposes goes on a loopback port of the host's
	// choosing, like code-server's: nothing of a task is reachable beyond the
	// machine, and the dashboard tunnels what it shows.
	for _, port := range append([]int{codePort}, exposed...) {
		args = append(args, "-p", fmt.Sprintf("127.0.0.1::%d", port))
	}
	// The container idles under our own init: the agent, the project's
	// CMD and code-server are all exec'd into it, so each comes and goes on
	// its own — VS Code in particular is started when a dashboard shows the
	// task (see StartCode), and goes with the container once it idles.
	args = append(args, o.image, guestToolPath, "init")
	if err := runContainer(o.name, o.nestDir, args, rmErr); err != nil {
		return nil, err
	}
	// Podman makes the directories a mount lands in as root, which would leave
	// uid 1000 unable to write ~/.config, say, for one host file mounted in it.
	targets := append([]string{}, o.caches...)
	for _, v := range vols {
		targets = append(targets, strings.Split(v, ":")[1])
	}
	if len(targets) > 0 {
		home, _ := imageHome(o.image) // none: only /work's are seen to
		if dirs := mountDirs(targets, home); len(dirs) > 0 {
			if _, err := runCmd(append([]string{"podman", "exec", "-u", "0", o.name, "chown", "1000:1000"}, dirs...), RunOpts{Timeout: 10 * time.Second}); err != nil {
				logf("%s: %v", o.name, err)
			}
		}
	}
	// podman binds the ports as the container starts. A docker socket served
	// by podnester (TPS running inside a TPS task) picks them a moment later,
	// so a container short of its ports is given a few seconds to get them.
	var c *Container
	for i := 0; i < 60; i++ {
		if c = publishedContainer(o.name); c != nil && len(c.Ports) == len(exposed) {
			return c, c.waitReady()
		}
		time.Sleep(250 * time.Millisecond)
	}
	if c == nil {
		return nil, fmt.Errorf("container %s has no published ports", o.name)
	}
	return c, c.waitReady()
}

// runContainer starts the container, taking one more shot at it when podman
// refuses the name as taken: something held it a moment after the removal
// above — a leftover that removal did not get rid of, or a container still on
// its way out. Neither is the task's doing or its image's, so when the name
// stays taken the error says what the removal ran into rather than leaving a
// bare conflict for someone to read as a broken Containerfile.
func runContainer(name, nestDir string, args []string, rmErr error) error {
	err := podmanRun(args)
	if err == nil || !nameTaken(err) {
		return err
	}
	retryErr := rmWorkspace(name, nestDir)
	// The second attempt's own error is the one to report: it is what the
	// container failed on now, and it may be something else entirely.
	err = podmanRun(args)
	if err == nil || !nameTaken(err) {
		return err
	}
	if rmErr == nil {
		rmErr = retryErr
	}
	if rmErr != nil {
		return fmt.Errorf("%w\nremoving the container that holds the name failed: %v", err, rmErr)
	}
	return err
}

func podmanRun(args []string) error {
	_, err := runCmd(append([]string{"podman"}, args...), RunOpts{})
	return err
}

// checkNetworkDNS fails when podman's network backend has no DNS server to
// run. Every task container sits on a network of its own, so the containers it
// starts can reach each other by name (see nest.go), and podman points it at
// that server for everything it resolves. Missing, the queries are dropped
// rather than refused: nothing in the container can resolve a name and nothing
// says why, an agent's every turn ending in a timeout minutes later. Podman is
// asked rather than the host searched for a package, and only a podman that
// answers and names no server counts as a no — the `podman` a TPS running in a
// TPS task has is the docker CLI in disguise (see Containerfile.dev) and knows
// nothing of this, which is not the host's failing. A pass is remembered, as
// `podman info` takes a while and the server does not go away; a failure is
// asked again, so installing the package is all it takes.
func checkNetworkDNS() error {
	if networkDNSFound.Load() {
		return nil
	}
	r, err := runCmd([]string{"podman", "info", "--format", "{{.Host.NetworkBackendInfo.DNS.Path}}"}, RunOpts{Timeout: 30 * time.Second})
	if err != nil || strings.TrimSpace(r.Out) != "" {
		networkDNSFound.Store(true)
		return nil
	}
	return errors.New("this host's podman has no DNS server for container networks: install the aardvark-dns package")
}

var networkDNSFound atomic.Bool

// usePrivatePastaAddress has every podman the daemon runs (the API service
// it starts included) give the rootless network namespace, through which
// all rootless bridge networks reach the outside, an address of its own.
// pasta copies the host's address into it by default, which makes the host's
// IP local to that namespace: a container connecting to it there finds
// nothing listening, rather than the host. 169.254.0.0/24 is reserved and
// assigned to no one, so the address shadows nothing a container might want
// to reach. The namespace is made by whichever podman needs it first and
// lives until its last container stops, so one already up keeps the host's
// address till then.
func usePrivatePastaAddress() error {
	conf := filepath.Join(DataDir(), "containers.conf")
	if err := os.WriteFile(conf, []byte("[network]\npasta_options = [\"-a\", \"169.254.0.2\", \"-n\", \"30\", \"-g\", \"169.254.0.1\"]\n"), 0o644); err != nil {
		return err
	}
	return os.Setenv("CONTAINERS_CONF_OVERRIDE", conf)
}

// nameTaken reports whether podman refused to start the container because
// another one has its name.
func nameTaken(err error) bool {
	return err != nil && strings.Contains(err.Error(), "already in use")
}

// The home directory of uid 1000 in an image, by image: where the host's
// files go that live in the home of the host's user (see volumes).
var (
	imageHomes   = map[string]string{}
	imageHomesMu sync.Mutex
)

func imageHome(image string) (string, error) {
	imageHomesMu.Lock()
	defer imageHomesMu.Unlock()
	if dir, ok := imageHomes[image]; ok {
		return dir, nil
	}
	r, err := runCmd([]string{"podman", "run", "--rm", "--user", "1000:1000", "--entrypoint", "sh", image, "-c", "echo ~"}, RunOpts{Timeout: time.Minute})
	dir := strings.TrimSpace(r.Out)
	if err != nil {
		return "", fmt.Errorf("finding the home directory in the image: %w", err)
	}
	if !filepath.IsAbs(dir) {
		return "", fmt.Errorf("the image has no home directory for uid 1000 (%q)", dir)
	}
	imageHomes[image] = dir
	return dir, nil
}

// mountDirs are the directories that lead from the home, or from /work, to
// these mount targets in them.
func mountDirs(targets []string, home string) []string {
	var dirs []string
	for _, t := range targets {
		for _, base := range []string{"/work", home} {
			if rest, ok := strings.CutPrefix(t, base+"/"); ok && base != "" {
				for d := filepath.Dir(rest); d != "."; d = filepath.Dir(d) {
					dirs = append(dirs, filepath.Join(base, d))
				}
			}
		}
	}
	return dirs
}

// mountHost is where the host has a mount's path: a path in ~/ in the host
// user's home, and a relative one in the project's checkout.
func mountHost(path, checkout string) string {
	if rest, ok := strings.CutPrefix(path, "~/"); ok {
		return filepath.Join(home(), rest)
	} else if !filepath.IsAbs(path) {
		return filepath.Join(checkout, path)
	}
	return path
}

// volumes are mounts as host:container:ro|rw volumes for a container of this
// image: each path where the host has it (see mountHost), and the same path in
// the container — a path in the host user's home being one in the home of the
// container's, and a relative one in the project's checkout one in the task's,
// at /work.
func volumes(mounts []Mount, checkout, image string) ([]string, error) {
	if len(mounts) == 0 {
		return nil, nil
	}
	inside, err := imageHome(image)
	if err != nil {
		return nil, err
	}
	var vols []string
	for _, m := range mounts {
		path, mode := m.Path, "ro"
		if m.Write {
			mode = "rw"
		}
		target := path
		if rest, ok := strings.CutPrefix(path, "~/"); ok {
			target = filepath.Join(inside, rest)
		} else if !filepath.IsAbs(path) {
			target = filepath.Join("/work", path)
		}
		vols = append(vols, mountHost(path, checkout)+":"+target+":"+mode)
	}
	return vols, nil
}

// containerConfig is the label value recording what a container was started
// with. Bump the version when ensureContainer's run command/args change, so
// existing containers are recycled instead of reused. The host's files it
// mounts are part of it where there are any.
func containerConfig(image, toolbox string, caches []string, mounts []Mount) string {
	fields := []any{19, image, filepath.Base(toolbox), caches}
	if len(mounts) > 0 {
		fields = append(fields, mounts)
	}
	config, _ := json.Marshal(fields)
	return string(config)
}

// runningContainer finds a running container of ours by name, started with
// exactly this config (per the label ensureContainer sets).
func runningContainer(name, config string) *Container {
	inspect, _ := runCmd([]string{"podman", "inspect", "--format", `{{index .Config.Labels "tps.config"}}` + "\t" + `{{.State.Running}}`, name}, RunOpts{NoCheck: true})
	if strings.TrimSpace(inspect.Out) != config+"\ttrue" {
		return nil
	}
	return publishedContainer(name)
}

// rmWorkspace removes a task's container, and first the sub-containers it
// started through its docker socket: podman refuses to remove a container
// anything else depends on, and those run in its user namespace (see
// nestClear). The socket keeps being served, for the container that takes
// its place.
func rmWorkspace(name, nestDir string) error {
	nestClear(name, nestDir)
	return rmContainer(name)
}

// rmContainer removes the container of that name, forcefully, and says when it
// could not: a name that stays taken is what stops the next container from
// starting, and why it is taken is worth more than the conflict that follows.
// A name that was not in use to begin with is gone as far as callers care.
func rmContainer(name string) error {
	r, err := runCmd([]string{"podman", "rm", "-f", "-t", "2", name}, RunOpts{NoCheck: true})
	if err != nil {
		return err
	}
	if r.Code != 0 && !strings.Contains(strings.ToLower(r.Err), "no such container") {
		return fmt.Errorf("`podman rm -f %s` failed (%d): %s", name, r.Code, strings.TrimSpace(r.Err))
	}
	return nil
}

// publishedContainer describes the container by the ports podman gave it;
// nil when it has none for code-server, which means it isn't one of ours.
func publishedContainer(name string) *Container {
	r, err := runCmd([]string{"podman", "inspect", "--format", "{{json .NetworkSettings.Ports}}", name}, RunOpts{})
	if err != nil {
		return nil
	}
	c := &Container{Name: name}
	for _, m := range parsePublishedPorts(r.Out) {
		if m.Port == codePort {
			c.CodePort = m.Host
		} else {
			c.Ports = append(c.Ports, m)
		}
	}
	if c.CodePort == 0 {
		return nil
	}
	return c
}

// parsePublishedPorts reads podman's port bindings, as `podman inspect` shows
// them: {"8080/tcp": [{"HostIp": "127.0.0.1", "HostPort": "45123"}]}. The
// result is sorted by container port.
func parsePublishedPorts(text string) []PortMap {
	var bindings map[string][]struct {
		HostPort string
	}
	_ = json.Unmarshal([]byte(strings.TrimSpace(text)), &bindings)
	var ports []PortMap
	for spec, list := range bindings {
		port, proto := splitPortSpec(spec)
		if proto != "tcp" || len(list) == 0 {
			continue
		}
		if host, _ := strconv.Atoi(list[0].HostPort); host != 0 {
			ports = append(ports, PortMap{port, host})
		}
	}
	slices.SortFunc(ports, func(a, b PortMap) int { return cmp.Compare(a.Port, b.Port) })
	return ports
}

func (c *Container) waitReady() error {
	for i := 0; i < 40; i++ {
		if cmdOK([]string{"podman", "exec", c.Name, "true"}, RunOpts{}) {
			return nil
		}
		time.Sleep(250 * time.Millisecond)
	}
	return fmt.Errorf("container %s did not come up", c.Name)
}

// codeScript runs code-server in the container, with the toolbox on PATH so
// terminals in VS Code can run claude too. The explicit --port keeps it from
// picking up a $PORT the image may set for whatever the task itself serves.
// Its pid is written down first (exec keeps it), for termBusyScript, and its
// output kept, for StartCode to tell why it did not come up.
var codeScript = fmt.Sprintf("export PATH=/tps/bin:$PATH; echo $$ >%[2]s; exec code-server --bind-addr 0.0.0.0:%[1]d --port %[1]d"+
	" --auth none --disable-workspace-trust --user-data-dir /vscode --extensions-dir /vscode/extensions --session-socket %[3]s /work >%[4]s 2>&1",
	codePort, codePidFile, codeSocket, codeLog)

const (
	codePidFile = "/tmp/.tps-code.pid"
	codeLog     = "/tmp/.tps-code.log"
)

// codeSocket is where code-server takes requests to open files (see
// OpenInCode): in the container's own /tmp, as /vscode is every task's.
const codeSocket = "/tmp/.tps-code-ipc.sock"

// termBusyScript exits 0 when a terminal in VS Code is running something:
// a shell under the pty host of the code-server whose pid it is given (or,
// without one, the pid codeScript wrote down) that has a process of its own —
// one at its prompt has none. Only that code-server's tree is looked at, found
// through the parent ids in /proc; nothing beyond /proc and the shell is
// needed of the image.
const termBusyScript = `root=${1:-$(cat ` + codePidFile + ` 2>/dev/null)} pairs=
for p in /proc/[0-9]*; do
	{ read -r s <"$p/stat"; } 2>/dev/null || continue
	s=${s##*) }; set -- $s
	pairs="$pairs ${p#/proc/}:$2"
done
children() {
	out=" "
	for pp in $pairs; do case "$1" in *" ${pp#*:} "*) out="$out${pp%%:*} " ;; esac; done
	echo "$out"
}
tree=" $root " todo=" $root "
while [ "$todo" != " " ]; do todo=$(children "$todo"); tree="$tree$todo"; done
hosts=" "
for p in $tree; do grep -q -e --type=ptyHost "/proc/$p/cmdline" 2>/dev/null && hosts="$hosts$p "; done
[ "$(children "$(children "$hosts")")" != " " ]`

// StartCode brings code-server up in the container and waits for it to
// answer; one that is running already is left as it is.
func (c *Container) StartCode() error {
	if codeAlive(c.CodePort) {
		return nil
	}
	if _, err := runCmd([]string{"podman", "exec", "-d", c.Name, "sh", "-c", codeScript}, RunOpts{}); err != nil {
		return err
	}
	// It answers within a second or so: asked often, so VS Code shows as soon as it can.
	for i := 0; i < 600; i++ {
		if codeAlive(c.CodePort) {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	r, _ := runCmd([]string{"podman", "exec", c.Name, "tail", "-n", "20", codeLog}, RunOpts{Timeout: 10 * time.Second, NoCheck: true})
	return fmt.Errorf("code-server in %s did not come up: %s", c.Name, strings.TrimSpace(r.Out))
}

// TerminalBusy: is a terminal in the container's VS Code running something?
func (c *Container) TerminalBusy() bool {
	_, err := runCmd([]string{"podman", "exec", c.Name, "sh", "-c", termBusyScript}, RunOpts{Timeout: 10 * time.Second})
	return err == nil
}

// OpenInCode opens a file in the VS Code window connected to the container's
// code-server, through its session socket.
func (c *Container) OpenInCode(path string) error {
	if !cmdOK([]string{"podman", "exec", c.Name, "/tps/bin/code-server",
		"--session-socket", codeSocket, "--reuse-window", path}, RunOpts{Timeout: 10 * time.Second}) {
		return fmt.Errorf("code-server could not open %s", path)
	}
	return nil
}

// codeAlive: does a code-server answer on this (host) port?
func codeAlive(port int) bool { return answersHTTP(port, "/healthz") }

// Exec runs a bash script in the container and waits for it.
func (c *Container) Exec(script string) error {
	_, err := runCmd([]string{"podman", "exec", c.Name, "bash", "-lc", script}, RunOpts{})
	return err
}
