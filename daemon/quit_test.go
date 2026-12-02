package daemon

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A daemon nobody is using stops itself; one that is being used, or that has
// something of its own to finish, does not.
func TestQuitIfUnused(t *testing.T) {
	exited := 0
	m := testManager()
	m.exit = func(int) { exited++ }
	m.usedAt = time.Now()

	m.quitIfUnused()
	if exited != 0 {
		t.Fatal("a daemon that has only just started should stay")
	}

	c := m.hub.AddClient()
	m.usedAt = time.Now().Add(-2 * unusedExit)
	m.quitIfUnused()
	if exited != 0 {
		t.Fatal("a daemon with a dashboard on it should stay")
	}

	m.hub.RemoveClient(c)
	m.quitIfUnused()
	if exited != 0 {
		t.Fatal("a daemon should sit out a reconnect, not go the moment the link drops")
	}

	unused := func() { m.usedAt = time.Now().Add(-2 * unusedExit) }

	unused()
	done := m.work()
	m.quitIfUnused()
	if exited != 0 {
		t.Fatal("a daemon with an operation in flight should stay")
	}
	done()

	p := newProject(m, "project", &ProjectInfo{Dir: "/tmp/project", Tasks: map[string]*TaskInfo{
		"1": {Phase: PhaseAgent, LimitUntil: time.Now().Add(time.Hour).UnixMilli()},
	}})
	p.tasks["1"] = newTask(p, "1", p.info.Tasks["1"])
	m.projects[p.pid] = p
	unused()
	m.quitIfUnused()
	if exited != 0 {
		t.Fatal("a daemon with a task waiting out a usage limit should stay")
	}
	delete(m.projects, p.pid)

	p = newProject(m, "project", &ProjectInfo{Dir: "/tmp/project", Tasks: map[string]*TaskInfo{
		"1": {Phase: PhasePlan, Schedule: newSchedule()},
	}})
	p.tasks["1"] = newTask(p, "1", p.info.Tasks["1"])
	m.projects[p.pid] = p
	unused()
	m.quitIfUnused()
	if exited != 0 {
		t.Fatal("a daemon with a scheduled run to come should stay")
	}
	p.info.Tasks["1"].Schedule.Enabled = false

	unused()
	m.quitIfUnused()
	if exited != 1 {
		t.Fatalf("an unused daemon, its schedules disabled, should stop, exited %d times", exited)
	}
}

// The registry being written by something else (demo/seed.sh, an editor) stops
// the daemon, so that what is on disk is not undone by the next save.
func TestQuitIfConfigReplaced(t *testing.T) {
	newManager := func() (*Manager, *int) {
		exited := 0
		m := testManager()
		m.configFile = filepath.Join(t.TempDir(), "projects.json")
		m.exit = func(int) { exited++ }
		return m, &exited
	}

	m, exited := newManager()
	m.quitIfConfigReplaced()
	if *exited != 0 {
		t.Fatal("no registry, and none written: nothing has changed")
	}

	m, exited = newManager()
	write(t, m.configFile, `{"projects": []}`)
	m.saved = []byte(`{"projects": []}`)
	m.quitIfConfigReplaced()
	if *exited != 0 {
		t.Fatal("the registry this daemon wrote itself should not stop it")
	}
	write(t, m.configFile, `{"projects": [{"dir": "/tmp/elsewhere"}]}`)
	m.quitIfConfigReplaced()
	if *exited != 1 {
		t.Fatalf("a registry written by someone else should stop the daemon, exited %d times", *exited)
	}

	m, exited = newManager()
	m.saved = []byte(`{"projects": []}`)
	m.quitIfConfigReplaced()
	if *exited != 1 {
		t.Fatal("a registry taken away should stop the daemon too")
	}
}

// A registry that reads back empty — what a disk running full used to leave
// behind — is recovered from the backup beside it, and the file repaired.
func TestRegistryRecovered(t *testing.T) {
	m := testManager()
	m.configFile = filepath.Join(t.TempDir(), "projects.json")
	m.exit = func(int) { t.Error("a repaired registry is this daemon's own and should not stop it") }

	good := []byte(`{"projects":[{"dir":"/tmp/project","tasks":{}}]}`)
	if err := m.writeRegistry(good); err != nil {
		t.Fatal(err)
	}
	if err := m.writeRegistry([]byte(`{"projects":[]}`)); err != nil {
		t.Fatal(err)
	}
	write(t, m.configFile, "") // the disk filled up mid-save

	saved, err := m.readRegistry()
	if err != nil {
		t.Fatal(err)
	}
	if len(saved.Projects) != 1 || saved.Projects[0].Dir != "/tmp/project" {
		t.Fatalf("the backup should have been read back, got %+v", saved.Projects)
	}
	if data, err := os.ReadFile(m.configFile); err != nil || len(data) == 0 {
		t.Fatalf("the registry should have been repaired: %v %q", err, data)
	}
	m.quitIfConfigReplaced()
}

// What TPS makes of a turn is part of it: from claude reporting the turn over
// until that is acted on, the daemon counts as working, so a restart waiting
// for nothing to run does not cut it off.
func TestTurnEndCountsAsWork(t *testing.T) {
	m := testManager()
	p := newProject(m, "project", &ProjectInfo{Dir: "/tmp/project", Tasks: map[string]*TaskInfo{"1": {Phase: PhaseAgent}}})
	task := newTask(p, "1", p.info.Tasks["1"])
	p.tasks["1"] = task
	m.projects[p.pid] = p
	held := false
	s := &Session{pending: map[string]*ChatEntry{}, opts: SessionOpts{
		OnEntry:   func(*ChatEntry) {},
		OnTurnEnd: func(TurnEnd) { held = !task.session.TurnActive() && m.anyWorking() },
		Hold:      m.work,
	}}
	task.session = s
	s.turnActive.Store(true)
	s.onEvent(&event{Type: "result"})
	if !held {
		t.Error("a turn being acted on should count as work, the turn itself over")
	}
	if m.anyWorking() {
		t.Error("once acted on, the turn should hold nothing up")
	}
}
