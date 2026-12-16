package daemon

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/vanviegen/tps/hub"
)

func logf(format string, args ...any) { log.Printf(format, args...) }

// Manager is the registry of projects and tasks, persisted to
// ~/.config/tps/projects.json. Its mutex guards all in-memory task and
// project state; I/O happens outside it.
type Manager struct {
	mu         sync.Mutex
	projects   map[string]*Project
	dataDir    string
	configFile string
	hub        *hub.Hub
	saveCh     chan []byte
	exit       func(code int)
	busy       atomic.Int32 // long operations in flight (builds, clones, merges, deletions)
	restarting bool
	usedAt     time.Time   // when a dashboard was last connected; Start and quitIfUnused are all that touch it
	quitting   atomic.Bool // a stop is under way; both quit tickers can ask for one
	loginGone  atomic.Bool // claude's login here stopped being accepted (see loginExpired)
	identity   Identity    // who the commits made here are by (see setIdentity)
	orKey      string      // the OpenRouter management key agents' keys are made with (see openrouter.go)
	dictKey    string      // the OpenRouter key made with it for dictating (see dictation.go)
	dictMu     sync.Mutex  // one dictation key made at a time

	savedMu sync.Mutex // serialises writing the registry file with reading it back (see quitIfConfigReplaced)
	saved   []byte     // what the file held when this daemon last wrote or read it

	modelsMu     sync.Mutex // guards the model detection
	modelsFound  bool
	modelsFailed bool
}

// Identity is who the commits TPS makes are authored by: the git identity of
// the machine the dashboard runs on, handed over whenever one connects (see
// ui/relay.go), so that work done on any host is committed as the person
// steering it. It is kept with the registry, because agents go on committing
// while no dashboard is connected.
type Identity struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

// tpsIdentity is who commits are by until a dashboard hands one over.
var tpsIdentity = Identity{Name: "TPS", Email: "tps@localhost"}

func (m *Manager) gitIdentity() Identity {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.identity.Name == "" || m.identity.Email == "" {
		return tpsIdentity
	}
	return m.identity
}

// setIdentity makes a dashboard's git identity this host's. Workspaces that
// exist already are given it too, so that a task in flight does not go on
// committing as whoever the last dashboard was.
func (m *Manager) setIdentity(id Identity) error {
	if id.Name == "" || id.Email == "" {
		return errors.New("a git identity needs both a name and an email")
	}
	m.mu.Lock()
	if id == m.identity {
		m.mu.Unlock()
		return nil
	}
	m.identity = id
	m.saveL()
	tasks := m.allTasksL()
	m.mu.Unlock()
	logf("commits here are by %s <%s>", id.Name, id.Email)
	for _, t := range tasks {
		if t.hasWorkspace() {
			if err := t.setIdentity(t.repoDir()); err != nil {
				logf("task %s: %v", t.tid, err)
			}
		}
	}
	return nil
}

// work brackets an operation a restart must not interrupt.
func (m *Manager) work() func() {
	m.busy.Add(1)
	return func() { m.busy.Add(-1) }
}

// unusedExit is how long the daemon goes on without a dashboard before it
// stops itself. Stopping takes the workspaces down with it, and a container
// holds more than the agent: a code-server with unsaved editors and whatever
// its terminals are running. So this is minutes, not seconds — long enough to
// walk away from a dashboard and come back to it, and to sit out the gap
// between a daemon being started and being dialled, which over ssh is seconds.
const unusedExit = 2 * time.Minute

// quitIfUnused stops a daemon nobody is using any more. The dashboard starts
// it detached, so it outlives the dashboard on purpose — but once that
// dashboard is gone there is nothing it can be asked to do, while it still
// holds the whole board in memory (and would write that back over a config
// edited underneath it) and keeps every workspace container up. Work is what
// keeps it: a command in flight, an agent mid-turn, a task waiting out a usage
// limit, a scheduled run still to come. Nothing else does, a daemon no
// dashboard ever reached included.
func (m *Manager) quitIfUnused() {
	if m.hub.ClientCount() > 0 {
		m.usedAt = time.Now()
		return
	}
	if time.Since(m.usedAt) < unusedExit || m.anyAwake() {
		return
	}
	m.mu.Lock()
	scheduled := !m.nextRunL().IsZero()
	m.mu.Unlock()
	if scheduled {
		return
	}
	m.stop("no dashboard connected and nothing running")
}

// quitIfConfigReplaced stops the daemon when its registry file is no longer
// the one it last wrote. The board lives in memory and is saved over that
// file, so something else editing it — demo/seed.sh reseeding, a hand-edited
// projects.json — would simply be undone by the next save. Stopping hands it
// to the next daemon, which reads the file as it now is.
func (m *Manager) quitIfConfigReplaced() {
	m.savedMu.Lock()
	data, err := os.ReadFile(m.configFile)
	same := (err == nil || os.IsNotExist(err)) && bytes.Equal(data, m.saved)
	m.savedMu.Unlock()
	if same || err != nil && !os.IsNotExist(err) {
		return
	}
	m.stop("the project registry changed on disk")
}

// stop shuts the daemon down for a reason of its own (the two above), once
// nothing is running that the exit would cut short. A task waiting out a usage
// limit is not that: the wait is on disk and picked up again.
func (m *Manager) stop(why string) {
	if m.anyWorking() || !m.quitting.CompareAndSwap(false, true) {
		return
	}
	logf("%s: stopping", why)
	m.Shutdown()
	m.exit(0)
}

// scheduleRestart makes the daemon exit as soon as nothing is running; the
// UI then starts the binary it wants. Containers stay up and are adopted.
func (m *Manager) scheduleRestart() {
	m.mu.Lock()
	pending := m.restarting
	m.restarting = true
	m.mu.Unlock()
	if pending {
		return
	}
	m.hub.Set([]string{"restarting"}, true)
	go func() {
		for range time.Tick(2 * time.Second) {
			if !m.anyWorking() {
				logf("restarting now that nothing is running")
				m.exit(0)
			}
		}
	}()
}

func NewManager(h *hub.Hub, exit func(code int)) *Manager {
	m := &Manager{
		projects:   map[string]*Project{},
		dataDir:    DataDir(),
		configFile: filepath.Join(home(), ".config", "tps", "projects.json"),
		hub:        h,
		saveCh:     make(chan []byte, 1),
		exit:       exit,
	}
	// A watch is a dashboard showing something: a task (its chat streams, its
	// workspace is brought up, and VS Code runs in it), the project's chief or
	// a voice conversation with it (see chief.go), or, under the key
	// "<pid>/-", the project's own checkout in VS Code. The last watcher going
	// leaves both as they are, for the sweep to take down once they idle.
	h.OnWatch = func(key string, count int) {
		pid, tid, _ := strings.Cut(key, "/")
		m.mu.Lock()
		p := m.projects[pid]
		if p == nil {
			m.mu.Unlock()
			return
		}
		if tid == "-" {
			p.codeShown, p.codeSeen = count > 0, time.Now()
			m.mu.Unlock()
			if count > 0 {
				p.bgOpenCode()
			}
			return
		}
		if c := p.chiefL(); c != nil && (tid == chiefTid || tid == voiceTid) {
			c.watchL(tid, count)
		} else if t := p.tasks[tid]; t != nil {
			if count > 0 && t.viewers == 0 {
				go t.ensureChat()
				go t.refreshChanges()
			}
			t.viewers = count
			t.touchL()
			if count > 0 && t.info.Requested != "" { // seen to
				t.info.Requested = ""
				m.saveL()
				t.pubL("requested", nil)
			}
			go t.syncCode()
			if count == 0 && t.info.Phase == PhasePlan {
				go t.leavePlan()
			}
		}
		m.mu.Unlock()
	}
	go m.saver()
	return m
}

func (m *Manager) Start() error {
	saved, err := m.readRegistry()
	if err != nil {
		return err
	}
	m.identity, m.orKey, m.dictKey = saved.Identity, saved.OpenRouterKey, saved.DictationKey
	m.usedAt = time.Now()
	refreshGuestTool() // before any container this daemon adopts is used
	for _, info := range saved.Projects {
		if _, err := m.load(info, ""); err != nil {
			logf("Failed to load project %s: %v", info.Dir, err)
		}
	}
	if err := m.ensureScratch(); err != nil {
		logf("Failed to make the scratch project: %v", err)
	}
	m.hub.Set([]string{"ready"}, true)
	m.publishLogin()
	m.hub.Set([]string{"openrouter"}, m.orKey != "")
	go m.parkAll()
	go m.refreshModels()
	go m.ticker(60*time.Second, m.refreshModels) // until claude answers
	go m.ticker(60*time.Second, m.sweep)
	go m.ticker(time.Second, m.quitIfUnused)
	go m.ticker(time.Second, m.quitIfConfigReplaced)
	go m.ticker(2*time.Second, m.checkLive)
	go m.ticker(5*time.Second, m.refreshWatched)
	go m.ticker(time.Second, m.syncServices)
	go m.inhibitLoop()
	go m.wakeLoop()
	return nil
}

func (m *Manager) ticker(every time.Duration, f func()) {
	for range time.Tick(every) {
		f()
	}
}

// saveL snapshots the registry; the saver goroutine writes the newest snapshot.
func (m *Manager) saveL() {
	projects := make([]*ProjectInfo, 0, len(m.projects))
	for _, p := range m.sortedProjectsL() {
		projects = append(projects, p.info)
	}
	data, err := json.MarshalIndent(registry{Projects: projects, Identity: m.identity, OpenRouterKey: m.orKey, DictationKey: m.dictKey}, "", "\t")
	if err != nil {
		return
	}
	select {
	case m.saveCh <- data:
	default:
		<-m.saveCh
		m.saveCh <- data
	}
}

// save is saveL for a caller that holds no lock.
func (m *Manager) save() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.saveL()
}

func (m *Manager) saver() {
	for data := range m.saveCh {
		data = append(data, '\n')
		// Under savedMu, so that the check for the file having been written by
		// someone else never catches this one half done.
		m.savedMu.Lock()
		if err := m.writeRegistry(data); err != nil {
			logf("save failed: %v", err)
		} else {
			m.saved = data
		}
		m.savedMu.Unlock()
	}
}

// registry is the shape of the file: what this host remembers between runs.
type registry struct {
	Projects      []*ProjectInfo `json:"projects"`
	Identity      Identity       `json:"identity"`
	OpenRouterKey string         `json:"openrouterKey,omitempty"`
	DictationKey  string         `json:"dictationKey,omitempty"`
}

// backupFile holds the registry as it stood one save ago.
func (m *Manager) backupFile() string { return m.configFile + ".bak" }

// readRegistry reads the board off disk, and falls back to the backup when the
// registry itself does not parse — the empty file a disk running full leaves
// behind. What it recovers is written back at once, so that the file is a
// registry again and is the one this daemon holds (see quitIfConfigReplaced).
func (m *Manager) readRegistry() (registry, error) {
	var saved registry
	data, err := os.ReadFile(m.configFile)
	if os.IsNotExist(err) {
		return saved, nil
	}
	if err == nil {
		if err = json.Unmarshal(data, &saved); err == nil {
			m.savedMu.Lock()
			m.saved = data // what this daemon is the daemon for (see quitIfConfigReplaced)
			m.savedMu.Unlock()
			return saved, nil
		}
	}
	backup, bErr := os.ReadFile(m.backupFile())
	if bErr != nil {
		return saved, fmt.Errorf("%s: %w", m.configFile, err)
	}
	if bErr = json.Unmarshal(backup, &saved); bErr != nil {
		return saved, fmt.Errorf("%s: %w (and %s: %v)", m.configFile, err, m.backupFile(), bErr)
	}
	logf("%s: %v; recovered the registry from %s", m.configFile, err, m.backupFile())
	m.savedMu.Lock()
	if err := m.writeRegistry(backup); err != nil {
		logf("restoring the registry failed: %v", err)
	} else {
		m.saved = backup
	}
	m.savedMu.Unlock()
	return saved, nil
}

// writeRegistry puts data in the registry file. It is written beside it and
// renamed over it, so that a write failing halfway — the disk being full — is
// a registry left as it was rather than one truncated to nothing. What the
// file held becomes the backup, for when it is lost all the same.
func (m *Manager) writeRegistry(data []byte) error {
	dir := filepath.Dir(m.configFile)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "projects-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Sync() // renaming over blocks that were never written would lose the file to a power cut
	}
	if cErr := tmp.Close(); err == nil {
		err = cErr
	}
	if err == nil {
		err = os.Chmod(tmp.Name(), 0o644)
	}
	if err != nil {
		return err
	}
	_ = os.Remove(m.backupFile())
	_ = os.Link(m.configFile, m.backupFile())
	return os.Rename(tmp.Name(), m.configFile)
}

func (m *Manager) sortedProjectsL() []*Project {
	// Registration order is what the JSON file had; keep it stable by pid.
	return slices.SortedFunc(maps.Values(m.projects), func(a, b *Project) int { return strings.Compare(a.pid, b.pid) })
}

// load registers a project under the pid it had, or a fresh one. A staged
// directory becomes its tasks directory first (see Import).
func (m *Manager) load(info *ProjectInfo, staged string) (*Project, error) {
	m.mu.Lock()
	pid := info.Pid
	if pid == "" {
		pid = Slugify(filepath.Base(info.Dir))
	}
	for m.projects[pid] != nil {
		pid += "x"
	}
	info.Pid = pid // the tasks directory is named after it, so it has to stay
	p := newProject(m, pid, info)
	m.projects[pid] = p
	m.mu.Unlock()
	err := error(nil)
	if staged != "" {
		if err = os.MkdirAll(filepath.Dir(p.tasksDir()), 0o755); err == nil {
			err = os.Rename(staged, p.tasksDir())
		}
	}
	if err == nil {
		err = p.init()
	}
	if err != nil {
		m.mu.Lock()
		delete(m.projects, pid)
		m.mu.Unlock()
		m.hub.Set([]string{"projects", pid}, nil)
		return nil, err
	}
	return p, nil
}

// Add registers a git repository (a path relative to the home directory, or
// absolute) under the name given, or returns it as it is when it is already
// registered: the list is the host's, and dashboards share it. A directory
// that is missing, or holds no repository, is made one only when init says
// so; otherwise Add says which of the two it would have to do, as missing
// "dir" or "git", and registers nothing.
func (m *Manager) Add(dir, name string, init bool) (*Project, string, error) {
	dir = homePath(dir)
	created := false
	if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
		if !init {
			return nil, "dir", nil
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, "", err
		}
		created = true
	}
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, "", fmt.Errorf("No such directory: %s", dir)
	}
	dir = real
	m.mu.Lock()
	for _, p := range m.projects {
		if p.dir() == dir {
			m.mu.Unlock()
			return p, "", nil
		}
	}
	m.mu.Unlock()
	// A directory just made is a repository of its own, whatever it is in.
	if created || !gitOK(dir, "rev-parse", "--git-dir") {
		if !init {
			return nil, "git", nil
		}
		if _, err := git(dir, "init", "--quiet"); err != nil {
			return nil, "", err
		}
	}
	// Workspaces clone a branch, so one without commits gets its first: an
	// empty one, leaving the checkout's files as they are, new to git.
	if !gitOK(dir, "rev-parse", "--verify", "-q", "HEAD") {
		tree, err := git(dir, "mktree")
		if err != nil {
			return nil, "", err
		}
		id := m.gitIdentity()
		sha, err := git(dir, "-c", "user.name="+id.Name, "-c", "user.email="+id.Email, "commit-tree", tree, "-m", "Initial commit")
		if err != nil {
			return nil, "", err
		}
		if _, err := git(dir, "update-ref", "HEAD", sha); err != nil {
			return nil, "", err
		}
	}
	p, err := m.load(&ProjectInfo{Dir: dir, Name: strings.TrimSpace(name)}, "")
	if err != nil {
		return nil, "", err
	}
	m.save()
	return p, "", nil
}

// homePath reads a directory as the dashboard names one: relative to the home
// directory, or absolute.
func homePath(dir string) string {
	if dir == "~" {
		dir = ""
	}
	dir = strings.TrimPrefix(dir, "~/")
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(home(), dir)
	}
	return dir
}

// ensureScratch registers the host's scratch project, unless it has one: the
// home of tasks that belong to no project. Its repository holds nothing but a
// root commit and never gets more, there being nothing to merge into it, so
// every task cloning it starts in an empty repository of its own.
func (m *Manager) ensureScratch() error {
	m.mu.Lock()
	for _, p := range m.projects {
		if p.info.Scratch {
			m.mu.Unlock()
			return nil
		}
	}
	m.mu.Unlock()
	p, _, err := m.Add(filepath.Join(m.dataDir, "scratch"), "Scratch", true)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	p.info.Scratch = true
	p.info.Defaults.OnReady = AnswerHuman // reviewing a question's answer is seldom worth a turn
	p.pubScratch()
	p.pubDefaults()
	m.saveL()
	return nil
}

// TurnIntoProject makes a scratch task the first task of a project of its own:
// a repository made at dir as a copy of the scratch one — the same root
// commit, so the work sits on the new branch exactly as it sat on the scratch
// one — and the task moved into it, workspace, conversation and all, its
// work unmerged.
func (m *Manager) TurnIntoProject(t *Task, dir, name string) (*Project, *Task, error) {
	defer m.work()()
	if !t.p.info.Scratch {
		return nil, nil, errors.New("Only a scratch task can be turned into a project")
	}
	dir = homePath(dir)
	if _, err := runCmd([]string{"git", "clone", "--quiet", t.p.dir(), dir}, RunOpts{}); err != nil {
		return nil, nil, err
	}
	if _, err := git(dir, "remote", "remove", "origin"); err != nil {
		return nil, nil, err
	}
	p, _, err := m.Add(dir, name, false)
	if err != nil {
		return nil, nil, err
	}
	// The container is named after the project it ran in (see containerName).
	t.stopAgent()
	t.down()
	t.dropContainer()
	t.cloneMu.Lock()
	defer t.cloneMu.Unlock()
	m.mu.Lock()
	tid := p.nextTidL()
	moved := newTask(p, tid, t.info)
	m.mu.Unlock()
	if err := os.MkdirAll(p.tasksDir(), 0o755); err != nil {
		return nil, nil, err
	}
	if err := os.Rename(t.dir(), moved.dir()); err != nil {
		return nil, nil, err
	}
	if moved.hasWorkspace() {
		if _, err := git(moved.repoDir(), "remote", "set-url", hostRemote, p.dir()); err != nil {
			return nil, nil, err
		}
	}
	m.mu.Lock()
	t.dropTaskL()
	t.info.WaitFor = nil // the scratch tasks it waited for are not this project's
	p.info.Tasks[tid] = t.info
	p.tasks[tid] = moved
	moved.queueL("project", projectPrompt(p.info.Name, p.dir()))
	moved.publishL()
	p.touchL()
	m.saveL()
	m.mu.Unlock()
	moved.loadChat()
	go moved.refreshChanges()
	return p, moved, nil
}

// Export says what a copy of the project takes: its info, its checkout and its
// tasks directory, which the dashboard copies to where Import picks them up.
// Not while an agent is at work in it, as its workspace would be copied
// halfway through a turn.
func (m *Manager) Export(pid string) (map[string]any, error) {
	p, err := m.project(pid)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(p.tasksDir(), 0o755); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, t := range p.taskListL() {
		if t.workingL() {
			return nil, fmt.Errorf("The agent of %q is at work; wait for it, or stop it", t.info.Title)
		}
	}
	info, err := json.Marshal(p.info) // here, under the lock that guards it
	if err != nil {
		return nil, err
	}
	return map[string]any{"dir": p.dir(), "tasks": p.tasksDir(), "project": json.RawMessage(info)}, nil
}

// PrepareImport makes the directory a copied project is to go in, which must
// not hold anything yet, and one to stage its tasks directory in.
func (m *Manager) PrepareImport(dir string) (map[string]any, error) {
	dir = homePath(dir)
	if entries, err := os.ReadDir(dir); err == nil && len(entries) > 0 {
		return nil, fmt.Errorf("%s is not empty", dir)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	staging, err := os.MkdirTemp(m.dataDir, "import-")
	if err != nil {
		return nil, err
	}
	return map[string]any{"dir": dir, "staging": staging}, nil
}

// Import registers a project copied into dir, its tasks directory into
// staging (see PrepareImport): the workspaces clone it from its new place.
func (m *Manager) Import(dir, staging string, info *ProjectInfo) (*Project, error) {
	info.Dir = dir
	for tid := range info.Tasks {
		if repo := filepath.Join(staging, tid, "repo"); exists(filepath.Join(repo, ".git")) {
			if err := matchRemotes(repo, dir); err != nil {
				return nil, err
			}
			if _, err := git(repo, "remote", "set-url", hostRemote, dir); err != nil {
				return nil, err
			}
		}
	}
	p, err := m.load(info, staging)
	if err != nil {
		return nil, err
	}
	m.save()
	return p, nil
}

// Remove unregisters a project, with the tasks and workspaces it holds. The
// repository itself is left alone.
func (m *Manager) Remove(pid string) error {
	p, err := m.project(pid)
	if err != nil {
		return err
	}
	p.forget()
	for _, dir := range []string{p.tasksDir(), p.cacheDir()} { // else a project added later under the same pid inherits them
		if err := rmTree(dir); err != nil {
			logf("%s: removing %s: %v", pid, dir, err)
		}
	}
	m.mu.Lock()
	delete(m.projects, pid)
	m.saveL()
	m.mu.Unlock()
	m.hub.Set([]string{"projects", pid}, nil)
	return nil
}

func (m *Manager) project(pid string) (*Project, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p := m.projects[pid]; p != nil {
		return p, nil
	}
	return nil, fmt.Errorf("Unknown project: %s", pid)
}

// chief is the project's chief; a scratch project has none.
func (m *Manager) chief(pid string) (*Chief, error) {
	p, err := m.project(pid)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if c := p.chiefL(); c != nil {
		return c, nil
	}
	return nil, errors.New("A scratch project has no chief")
}

func (m *Manager) task(pid, tid string) (*Task, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p := m.projects[pid]; p != nil {
		if t := p.tasks[tid]; t != nil {
			return t, nil
		}
	}
	return nil, fmt.Errorf("Unknown task: %s/%s", pid, tid)
}

func (m *Manager) allTasksL() []*Task {
	var out []*Task
	for _, p := range m.projects {
		out = append(out, p.taskListL()...)
	}
	return out
}

// parkAll puts away the finished and muted tasks found with their workspace in
// place or their data uncompressed (see park), one at a time: those the daemon
// went down before parking, and those a save point was read from (see UsePoint).
func (m *Manager) parkAll() {
	m.mu.Lock()
	tasks := m.allTasksL()
	m.mu.Unlock()
	for _, t := range tasks {
		t.park()
	}
}

// idleL: the task's container is up with nobody using it — no agent's turn, no
// dashboard, a job's run or a merge's test, which wait on what runs in there —
// for long enough to take it down.
func (t *Task) idleL() bool {
	return t.status == StatusUp && !t.workingL() && t.viewers == 0 && time.Since(t.lastActivity) > idleShutdown &&
		!(t.job() && t.info.Phase == PhaseMerging) && !t.testing
}

// sweep is the minute's housekeeping: the 'dirty' flags, the auto-starts no
// event announced (a daemon that restarted with tasks already waiting), the
// scheduled runs whose time has come, and the workspaces and VS Codes nobody
// is using.
func (m *Manager) sweep() {
	m.mu.Lock()
	projects := m.sortedProjectsL()
	m.mu.Unlock()
	for _, p := range projects {
		p.refreshMeta() // keep the 'dirty' flag current
		p.closeIdleCode()
	}
	m.mu.Lock()
	for _, p := range m.projects {
		p.endWaitsL()
		p.runSchedulesL(time.Now())
		if p.chief != nil {
			p.chief.stopIdleL()
		}
	}
	now := time.Now().UnixMilli()
	var idle, overdue []*Task
	for _, t := range m.allTasksL() {
		// A usage-limit wait about to be up is left alone: it starts a turn of
		// its own in a moment, which a workspace torn down under it would not
		// survive. One well past its time slept through a suspend — the
		// monotonic clock its timer runs on stops with the machine — and is
		// caught up here.
		if t.info.LimitUntil > 0 && now > t.info.LimitUntil-2*time.Minute.Milliseconds() {
			if now > t.info.LimitUntil+time.Minute.Milliseconds() {
				overdue = append(overdue, t)
			}
		} else if t.idleL() {
			idle = append(idle, t)
		}
	}
	m.mu.Unlock()
	for _, t := range overdue {
		go t.resumeAfterLimit()
	}
	for _, t := range idle {
		if t.terminalBusy() {
			t.lock()
			t.touchL()
			t.unlock()
			continue
		}
		// Taking the ones before it down took a while: an agent may have been
		// sent into this one since (see send).
		t.lock()
		still := t.idleL()
		t.unlock()
		if !still {
			continue
		}
		if t.phase() == PhasePlan { // no agent to tell: there has been none yet
			t.shelve()
			continue
		}
		// A task only looked at since the last time says nothing new.
		if t.lastNote() != idleNote {
			t.note(idleNote)
		}
		t.queue("container", idlePrompt)
		t.down()
	}
}

var liveClient = &http.Client{Timeout: 1500 * time.Millisecond}

// portProbe is what a round found on one published port.
type portProbe struct {
	Open bool // something listens inside the container
	HTTP bool // and answers HTTP: the port is worth a browser tab
}

// checkLive probes each running task's published ports. One round per task
// at a time, all of its ports at once.
func (m *Manager) checkLive() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, t := range m.allTasksL() {
		if t.status != StatusUp || t.container == nil || t.checkingLive || len(t.container.Ports) == 0 {
			continue
		}
		t.checkingLive = true
		c := t.container
		go func() {
			live := make(map[int]portProbe, len(c.Ports))
			var mu sync.Mutex
			var wg sync.WaitGroup
			for _, p := range c.Ports {
				wg.Add(1)
				go func() {
					defer wg.Done()
					probe := probePort(p.Host)
					mu.Lock()
					live[p.Port] = probe
					mu.Unlock()
				}()
			}
			wg.Wait()
			m.mu.Lock()
			t.checkingLive = false
			if t.container == c && t.status == StatusUp {
				t.setLiveL(live)
			}
			m.mu.Unlock()
		}()
	}
}

// probePort: does something listen behind this host port, and is it HTTP?
// Podman's port forwarder accepts every connection itself and only then
// tries the container, so accepting says nothing; a connection that stays
// open (or greets us) does, where one closed at once means nothing listened
// inside.
func probePort(port int) portProbe {
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), time.Second)
	if err != nil {
		return portProbe{}
	}
	_ = conn.SetReadDeadline(time.Now().Add(400 * time.Millisecond))
	_, err = conn.Read(make([]byte, 1))
	conn.Close()
	var nerr net.Error
	if err != nil && !(errors.As(err, &nerr) && nerr.Timeout()) {
		return portProbe{}
	}
	return portProbe{Open: true, HTTP: answersHTTP(port, "/")}
}

// answersHTTP: does an HTTP server answer at this path of a loopback port?
func answersHTTP(port int, path string) bool {
	resp, err := liveClient.Get(fmt.Sprintf("http://127.0.0.1:%d%s", port, path))
	if err != nil {
		return false
	}
	resp.Body.Close()
	return true
}

// refreshWatched keeps what the dashboard has open current: the changed files,
// and the services Containerfile.dev declares, which an agent may just have written.
func (m *Manager) refreshWatched() {
	m.mu.Lock()
	var watched []*Task
	for _, t := range m.allTasksL() {
		if t.viewers > 0 {
			watched = append(watched, t)
		}
	}
	m.mu.Unlock()
	for _, t := range watched {
		go t.refreshChanges() // it may wait on a clone; one at a time per task (see refreshing)
		t.syncDeclared()
	}
}

// Shutdown stops every workspace (containers included).
func (m *Manager) Shutdown() {
	m.mu.Lock()
	projects := m.sortedProjectsL()
	m.mu.Unlock()
	var wg sync.WaitGroup
	for _, p := range projects {
		wg.Add(1)
		go func() { defer wg.Done(); p.close() }()
	}
	wg.Wait()
}

// anyWorking: an agent's turn is under way, or work a restart must not cut
// short (see work) — what TPS makes of a turn that ended among it. Whatever
// hands a turn on to such work, or such work on to a turn, takes the one
// before letting go of the other, and lets go of a hold only after taking
// this lock (see Session.onEvent, send): so read under the lock, the turns
// first, nothing is ever caught in between.
func (m *Manager) anyWorking() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, t := range m.allTasksL() {
		if t.workingL() {
			return true
		}
	}
	return m.busy.Load() != 0
}

// anyAwake: work the machine must not suspend under. A task waiting out a
// usage limit counts: its timer is hours away and would not fire on a sleeping
// machine, while a restart may take it (the wait is on disk, and picked back
// up), which is why this is the inhibitor's question and not anyWorking's. So
// does a scheduled run coming up within wakeLead, for a machine woken for it
// not to go back to sleep before it starts.
func (m *Manager) anyAwake() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, t := range m.allTasksL() {
		if t.workingL() || t.info.LimitUntil > 0 || t.job() && t.info.Phase == PhaseMerging || t.testing {
			return true
		}
	}
	next := m.nextRunL()
	return !next.IsZero() && time.Until(next) < wakeLead
}

// nextRunL is when the first scheduled run comes up, the zero time when none
// ever does.
func (m *Manager) nextRunL() time.Time {
	var first time.Time
	now := time.Now()
	for _, t := range m.allTasksL() {
		if s := t.info.Schedule; s != nil {
			if at := s.next(now); !at.IsZero() && (first.IsZero() || at.Before(first)) {
				first = at
			}
		}
	}
	return first
}

// --- commands ---

type ref struct {
	Pid     string `json:"pid"`
	Tid     string `json:"tid"`
	Dir     string `json:"dir"`
	Name    string `json:"name"`
	Init    bool   `json:"init"` // addProject may make the directory and the repository
	Text    string `json:"text"`
	Phase   Phase  `json:"phase"`
	Message string `json:"message"`
	// mergeTask: whether the merge skips the test; moveInQueue: where the
	// task goes in the merge queue, 0 being the head.
	SkipTests bool `json:"skipTests"`
	Index     int  `json:"index"`
	// What a use of a save point acts on: the point the conversation goes back
	// to, the one the code does (none to leave it be), and whether it is a fork
	// rather than this task put back (see mark.go).
	Entry string `json:"entry"`
	Work  string `json:"work"`
	Fork  bool   `json:"fork"`
	Title string `json:"title"` // usePoint: the fork's
	Turn  int    `json:"turn"`  // chatTurn: which, counting what the user said
	// What a dashboard attaches to a message (see uploads.go).
	Files  []ChatFile `json:"files"`
	Commit string     `json:"commit"` // deploy: what to deploy, the tip for none
	Path   string     `json:"path"`   // openInCode: the file to open
}

func decode(raw json.RawMessage) (ref, map[string]any, error) {
	var r ref
	partial := map[string]any{}
	if len(raw) == 0 {
		return r, partial, nil
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return r, partial, errors.New("bad arguments")
	}
	_ = json.Unmarshal(raw, &partial)
	delete(partial, "pid")
	delete(partial, "tid")
	return r, partial, nil
}

// Cmds returns the command handlers to register on the hub.
func (m *Manager) Cmds() map[string]hub.CmdHandler {
	// A job task (see jobs.go) takes the commands about looking at it and its
	// services; the ones that make it the user's — chatting, merging, moving
	// it, deleting it — are for the user's own tasks (withTask).
	withArgs := func(f func(r ref, partial map[string]any) (any, error)) hub.CmdHandler {
		return func(raw json.RawMessage) (any, error) {
			r, partial, err := decode(raw)
			if err != nil {
				return nil, err
			}
			return f(r, partial)
		}
	}
	withAnyTask := func(f func(t *Task, r ref, partial map[string]any) (any, error)) hub.CmdHandler {
		return withArgs(func(r ref, partial map[string]any) (any, error) {
			t, err := m.task(r.Pid, r.Tid)
			if err != nil {
				return nil, err
			}
			return f(t, r, partial)
		})
	}
	withTask := func(f func(t *Task, r ref, partial map[string]any) (any, error)) hub.CmdHandler {
		return withAnyTask(func(t *Task, r ref, partial map[string]any) (any, error) {
			if t.job() {
				return nil, errors.New("This task is TPS's own, and runs by itself")
			}
			return f(t, r, partial)
		})
	}
	withProject := func(f func(p *Project, r ref, partial map[string]any) (any, error)) hub.CmdHandler {
		return withArgs(func(r ref, partial map[string]any) (any, error) {
			p, err := m.project(r.Pid)
			if err != nil {
				return nil, err
			}
			return f(p, r, partial)
		})
	}
	withChief := func(f func(c *Chief, r ref, partial map[string]any) (any, error)) hub.CmdHandler {
		return withArgs(func(r ref, partial map[string]any) (any, error) {
			c, err := m.chief(r.Pid)
			if err != nil {
				return nil, err
			}
			return f(c, r, partial)
		})
	}
	// The project's state comes along with its pid, so the dashboard can show
	// it before the patches it was not yet listening for.
	projectReply := func(p *Project) map[string]any {
		return map[string]any{"pid": p.pid, "project": m.hub.Snapshot("projects", p.pid)}
	}
	return map[string]hub.CmdHandler{
		"addProject": withArgs(func(r ref, partial map[string]any) (any, error) {
			p, missing, err := m.Add(r.Dir, r.Name, r.Init)
			if err != nil {
				return nil, err
			}
			if missing != "" {
				return map[string]any{"missing": missing}, nil
			}
			return projectReply(p), nil
		}),
		"turnIntoProject": withTask(func(t *Task, r ref, partial map[string]any) (any, error) {
			p, moved, err := m.TurnIntoProject(t, r.Dir, r.Name)
			if err != nil {
				return nil, err
			}
			reply := projectReply(p)
			reply["tid"] = moved.tid
			return reply, nil
		}),
		"exportProject": withArgs(func(r ref, partial map[string]any) (any, error) { return m.Export(r.Pid) }),
		"prepareImport": withArgs(func(r ref, partial map[string]any) (any, error) { return m.PrepareImport(r.Dir) }),
		"importProject": func(raw json.RawMessage) (any, error) {
			var args struct {
				Dir     string       `json:"dir"`
				Staging string       `json:"staging"`
				Project *ProjectInfo `json:"project"`
			}
			if err := json.Unmarshal(raw, &args); err != nil || args.Project == nil {
				return nil, errors.New("bad arguments")
			}
			p, err := m.Import(args.Dir, args.Staging, args.Project)
			if err != nil {
				return nil, err
			}
			return projectReply(p), nil
		},
		"removeProject": withArgs(func(r ref, partial map[string]any) (any, error) { return nil, m.Remove(r.Pid) }),
		"setProject": withProject(func(p *Project, r ref, partial map[string]any) (any, error) {
			return nil, p.SetConfig(partial)
		}),
		"openProjectCode": withProject(func(p *Project, r ref, partial map[string]any) (any, error) {
			p.bgOpenCode()
			return nil, nil
		}),
		"closeProjectCode": withProject(func(p *Project, r ref, partial map[string]any) (any, error) {
			p.closeCode()
			return nil, nil
		}),
		"createTask": withProject(func(p *Project, r ref, partial map[string]any) (any, error) {
			tid, err := p.CreateTask(partial)
			return map[string]any{"tid": tid}, err
		}),
		"updateTask": withTask(func(t *Task, r ref, partial map[string]any) (any, error) { return nil, t.Update(partial) }),
		"grantOpenRouter": withTask(func(t *Task, r ref, partial map[string]any) (any, error) {
			return nil, t.GrantOpenRouter(partial["budget"])
		}),
		"answerSuggestion": withTask(func(t *Task, r ref, partial map[string]any) (any, error) {
			return nil, t.AnswerSuggestion(partial["accept"] == true)
		}),
		"answerAsk": withAnyTask(func(t *Task, r ref, partial map[string]any) (any, error) {
			id, _ := partial["id"].(string)
			button, _ := partial["button"].(string)
			return nil, t.AnswerAsk(id, button)
		}),
		"rejectOpenRouter": withTask(func(t *Task, r ref, partial map[string]any) (any, error) { return nil, t.RejectOpenRouter() }),
		"openTask":         withAnyTask(func(t *Task, r ref, partial map[string]any) (any, error) { t.Open(); return nil, nil }),
		"chat": withTask(func(t *Task, r ref, partial map[string]any) (any, error) {
			t, err := t.workable()
			if err == nil {
				err = t.SendChat(r.Text)
			}
			if err != nil {
				return nil, err
			}
			t.tellChief("the user told its agent:", r.Text, false)
			return t.tid, nil
		}),
		"attach":  withTask(func(t *Task, r ref, partial map[string]any) (any, error) { return t.Attach(r.Files) }),
		"preview": withAnyTask(func(t *Task, r ref, partial map[string]any) (any, error) { return t.Preview(r.Name), nil }),
		"chatTurn": withArgs(func(r ref, partial map[string]any) (any, error) {
			if r.Tid == chiefTid {
				c, err := m.chief(r.Pid)
				if err != nil {
					return nil, err
				}
				return c.ChatTurn(r.Turn), nil
			}
			t, err := m.task(r.Pid, r.Tid)
			if err != nil {
				return nil, err
			}
			return t.ChatTurn(r.Turn), nil
		}),
		"sendNow":    withTask(func(t *Task, r ref, partial map[string]any) (any, error) { return nil, t.SendNow() }),
		"stopAgent":  withTask(func(t *Task, r ref, partial map[string]any) (any, error) { return nil, t.StopAgent() }),
		"mergeTask":  withTask(func(t *Task, r ref, partial map[string]any) (any, error) { return nil, t.Merge(r.Message, r.SkipTests) }),
		"rebaseTask": withTask(func(t *Task, r ref, partial map[string]any) (any, error) { return nil, t.Rebase() }),
		"moveInQueue": withProject(func(p *Project, r ref, partial map[string]any) (any, error) {
			return nil, p.MoveInQueue(r.Tid, r.Index)
		}),
		"moveTask": withTask(func(t *Task, r ref, partial map[string]any) (any, error) {
			t, err := t.workable()
			if err != nil {
				return nil, err
			}
			return t.tid, t.MoveTo(r.Phase)
		}),
		"runSchedule":    withTask(func(t *Task, r ref, partial map[string]any) (any, error) { return nil, t.RunNow() }),
		"deleteTask":     withTask(func(t *Task, r ref, partial map[string]any) (any, error) { return nil, t.Delete() }),
		"runService":     withAnyTask(func(t *Task, r ref, partial map[string]any) (any, error) { return nil, t.RunService(r.Name) }),
		"stopService":    withAnyTask(func(t *Task, r ref, partial map[string]any) (any, error) { return nil, t.StopService(r.Name) }),
		"restartService": withAnyTask(func(t *Task, r ref, partial map[string]any) (any, error) { return nil, t.RestartService(r.Name) }),
		"reloadTask":     withAnyTask(func(t *Task, r ref, partial map[string]any) (any, error) { return nil, t.Reload() }),
		"dismissJob":     withAnyTask(func(t *Task, r ref, partial map[string]any) (any, error) { return nil, t.Dismiss() }),
		"openInCode":     withAnyTask(func(t *Task, r ref, partial map[string]any) (any, error) { return nil, t.OpenInCode(r.Path) }),
		"deploy":         withProject(func(p *Project, r ref, partial map[string]any) (any, error) { return nil, p.Deploy(r.Commit) }),
		// Dictation, which any project's composer has, and the chief's voice (see dictation.go).
		"transcribe": withProject(func(p *Project, r ref, partial map[string]any) (any, error) {
			audio, _ := partial["audio"].(string)
			format, _ := partial["format"].(string)
			return m.Transcribe(audio, format)
		}),
		"speak": withProject(func(p *Project, r ref, partial map[string]any) (any, error) { return m.Speak(r.Text) }), // base64, as JSON has bytes
		// The project's chief (see chief.go): what the user says to it, the
		// parts of its replies a dashboard in voice mode speaks and the user
		// speaks over, and what it runs on.
		"chiefSay": withChief(func(c *Chief, r ref, partial map[string]any) (any, error) { return nil, c.Say(r.Text) }),
		"chiefTake": withChief(func(c *Chief, r ref, partial map[string]any) (any, error) {
			if part := c.Take(); part != nil {
				return part, nil
			}
			return false, nil
		}),
		"chiefCut": withChief(func(c *Chief, r ref, partial map[string]any) (any, error) {
			id, _ := partial["id"].(string)
			heard, _ := partial["heard"].(string)
			c.Cut(id, heard)
			return nil, nil
		}),
		"setChief":    withChief(func(c *Chief, r ref, partial map[string]any) (any, error) { c.Update(partial); return nil, nil }),
		"chiefForget": withChief(func(c *Chief, r ref, partial map[string]any) (any, error) { return nil, c.Forget() }),
		// Reverting and forking are one command: both put a save point's state
		// somewhere, and only differ in where (see UsePoint). The reply names
		// the task it landed in, so the dashboard can go there.
		"usePoint": withTask(func(t *Task, r ref, partial map[string]any) (any, error) {
			return t.UsePoint(Use{Fork: r.Fork, Title: r.Title, Chat: r.Entry, Work: r.Work})
		}),
		// Exit once idle and let the UI start the binary it wants; containers stay up and are reused.
		"restart": func(raw json.RawMessage) (any, error) {
			m.scheduleRestart()
			return nil, nil
		},
		"stop": func(raw json.RawMessage) (any, error) {
			go func() { time.Sleep(200 * time.Millisecond); m.Shutdown(); m.exit(0) }()
			return nil, nil
		},
		// The git identity of the machine the dashboard runs on (see Identity).
		"setIdentity": func(raw json.RawMessage) (any, error) {
			var id Identity
			if err := json.Unmarshal(raw, &id); err != nil {
				return nil, errors.New("bad arguments")
			}
			return nil, m.setIdentity(id)
		},
		"setOpenRouterKey": withArgs(func(r ref, partial map[string]any) (any, error) { m.setOpenRouterKey(r.Text); return nil, nil }),
		// A login the dashboard signed in for, as the credentials claude wrote (see login.go).
		"setLogin": withArgs(func(r ref, partial map[string]any) (any, error) { return nil, m.setLogin(r.Text) }),
	}
}
