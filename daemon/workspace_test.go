package daemon

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vanviegen/tps/hub"
)

func gitRun(t *testing.T, repo string, args ...string) string {
	t.Helper()
	out, err := git(repo, args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// testTask sets up a project repository with one commit, and a task on it.
func testTask(t *testing.T) (*Task, string) {
	t.Helper()
	dir := t.TempDir()
	origin := filepath.Join(dir, "project")
	if err := os.MkdirAll(origin, 0o755); err != nil {
		t.Fatal(err)
	}
	gitRun(t, origin, "init", "--quiet", "-b", "main")
	gitRun(t, origin, "config", "user.name", "TPS")
	gitRun(t, origin, "config", "user.email", "tps@localhost")
	if err := os.WriteFile(filepath.Join(origin, "a.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, origin, "add", "-A")
	gitRun(t, origin, "commit", "--quiet", "-m", "add a.txt")

	data := filepath.Join(dir, "data")
	m := &Manager{projects: map[string]*Project{}, dataDir: data, configFile: filepath.Join(data, "config.json"), saveCh: make(chan []byte, 1), hub: hub.New(nil)}
	p := &Project{m: m, pid: "project", info: &ProjectInfo{Dir: origin, Tasks: map[string]*TaskInfo{}}, tasks: map[string]*Task{}, defaultBranch: "main"}
	m.projects[p.pid] = p
	task := newTask(p, "1", &TaskInfo{Phase: PhaseAgent})
	p.tasks[task.tid] = task
	// A test's directories go the way a task's do (see dropWorkspace): with
	// the workspaces and chat logs held, so that no refresh still running
	// reads one away and no note is written into one, once the work going on
	// in the background (a container failing to come up, say) is over.
	t.Cleanup(func() {
		m.mu.Lock()
		tasks := p.taskListL()
		m.mu.Unlock()
		for {
			for _, task := range tasks {
				task.cloneMu.Lock()
				task.chatMu.Lock()
			}
			if m.busy.Load() == 0 {
				return
			}
			for _, task := range tasks {
				task.chatMu.Unlock()
				task.cloneMu.Unlock()
			}
			time.Sleep(10 * time.Millisecond)
		}
	})
	return task, origin
}

// An agent taken down between turns with its container, as a merge does
// once it lands, has left nothing half done: the task is not handed to the
// user over it. One taken down mid-turn has.
func TestDownBetweenTurns(t *testing.T) {
	task, _ := testTask(t)
	down := func(midTurn bool) *Session {
		s := &Session{cmd: exec.Command("true"), exited: make(chan struct{})}
		s.turnActive.Store(midTurn)
		task.lock()
		task.info.Phase, task.session, task.status = PhaseMerging, s, StatusUp
		task.unlock()
		task.down()
		return s
	}
	if s := down(true); s.stopping.Load() {
		t.Error("an agent taken down mid-turn counts as stopped on purpose")
	}
	s := down(false)
	task.onSessionExit(s, -1, "")
	if task.info.Phase != PhaseMerging {
		t.Errorf("phase after an agent taken down between turns: %s", task.info.Phase)
	}
}

// mergeAndLand merges the task, and waits for the merge queue to land it.
func mergeAndLand(t *testing.T, task *Task, message string) {
	t.Helper()
	if err := task.Merge(message, false); err != nil {
		t.Fatal(err)
	}
	waitLanded(t, task)
}

// waitLanded waits for the merge queue to be done with the task.
func waitLanded(t *testing.T, task *Task) {
	t.Helper()
	for i := 0; ; i++ {
		task.lock()
		phase := task.info.Phase
		task.unlock()
		if phase != PhaseMerging {
			return
		}
		if i == 100 {
			t.Fatal("the merge queue did not land the task")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// What a merged task keeps and what it loses: the conversation stays, the
// clone goes, and picking the task up gives it the branch as it stands then.
func TestDropAndPickUp(t *testing.T) {
	task, origin := testTask(t)
	if err := task.ensureWorkspace(); err != nil {
		t.Fatal(err)
	}
	task.note("hello") // the chat log lives beside the clone, not in it
	transcript(t, task, "s.jsonl", "what the agent remembers, likewise")
	leftover := filepath.Join(task.repoDir(), "scratch.txt")
	if err := os.WriteFile(leftover, []byte("never committed\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Merged: the tree goes, what the task knows stays.
	if err := task.dropWorkspace(); err != nil {
		t.Fatal(err)
	}
	if exists(task.repoDir()) {
		t.Error("the clone survived the merge")
	}
	if !exists(task.claudeDir()) || !exists(task.chatFile()) {
		t.Error("the conversation did not survive the merge")
	}

	// Picked up again, after another task merged something of its own.
	if err := os.WriteFile(filepath.Join(origin, "b.txt"), []byte("two\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, origin, "add", "-A")
	gitRun(t, origin, "commit", "--quiet", "-m", "add b.txt")
	if err := task.ensureWorkspace(); err != nil {
		t.Fatal(err)
	}
	if !exists(filepath.Join(task.repoDir(), "b.txt")) {
		t.Error("the new clone misses what landed on the branch since")
	}
	if exists(leftover) {
		t.Error("the old workspace came back with it")
	}
	if gitRun(t, task.repoDir(), "rev-parse", "HEAD") != gitRun(t, origin, "rev-parse", "HEAD") {
		t.Error("the new clone is not at the branch tip")
	}
	if !exists(task.chatFile()) {
		t.Error("the chat log did not survive picking the task up")
	}
}

// A /compact picks a closed task back up as a message does, but as the
// human's: compacting asks nothing of the agent.
func TestCompactPicksUpAClosedTask(t *testing.T) {
	task, _ := testTask(t)
	if err := task.ensureWorkspace(); err != nil {
		t.Fatal(err)
	}
	writeWork(t, task, "b.txt", "two\n")
	if err := task.Close(); err != nil {
		t.Fatal(err)
	}
	if err := task.SendChat("/compact"); err != nil {
		t.Fatal(err)
	}
	if task.info.Phase != PhaseHuman || !task.hasWorkspace() {
		t.Errorf("after a /compact: %s, workspace %v", task.info.Phase, task.hasWorkspace())
	}
}

// A tree the daemon cannot unlink every file of — what a container writing as
// root leaves behind — must not hold the task hostage: the workspace path is
// free, so picking the task up clones into it as usual.
func TestDropWorkspaceKeepsGoingOnLeftovers(t *testing.T) {
	task, _ := testTask(t)
	if err := task.ensureWorkspace(); err != nil {
		t.Fatal(err)
	}

	// A directory whose files are not ours to unlink stands in for one written
	// as root: a mode without write on it says the same thing to RemoveAll.
	stuck := filepath.Join(task.repoDir(), "vendor")
	if err := os.MkdirAll(stuck, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stuck, "held.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(stuck, 0o500); err != nil {
		t.Fatal(err)
	}
	defer func() { // else the temp directory cannot be cleaned up either
		left, _ := filepath.Glob(task.repoDir() + ".trash-*/vendor")
		for _, d := range append(left, stuck) {
			os.Chmod(d, 0o700)
		}
	}()

	if err := task.dropWorkspace(); err != nil {
		t.Fatal(err)
	}
	if exists(task.repoDir()) {
		t.Fatal("the workspace path is still taken")
	}
	if err := task.ensureWorkspace(); err != nil {
		t.Fatal(err)
	}
	if !task.hasWorkspace() {
		t.Error("picking the task up again did not clone")
	}
}

// A directory where the clone was is no workspace: podman makes the mount
// point back when a container starts as the merge throws the workspace away,
// and git in it only reports that it is not a repository. Merging says what
// is the matter instead, and the next clone clears it out of the way.
func TestLeftoverDirectoryIsNoWorkspace(t *testing.T) {
	task, _ := testTask(t)
	if err := task.ensureWorkspace(); err != nil {
		t.Fatal(err)
	}
	// Nothing was changed: the merge has nothing to commit and drops the clone.
	mergeAndLand(t, task, "no changes at all")
	if task.info.Phase != PhaseMerged || exists(task.repoDir()) {
		t.Fatalf("phase %q, workspace left: %v", task.info.Phase, exists(task.repoDir()))
	}

	if err := os.MkdirAll(filepath.Join(task.repoDir(), "leftover"), 0o755); err != nil {
		t.Fatal(err)
	}
	if task.hasWorkspace() {
		t.Error("a bare directory passes for a workspace")
	}
	err := task.Merge("again", false)
	if err != errNoWorkspace {
		t.Errorf("merging a leftover: %v", err)
	}

	// Picked back up, it gets a clone of the branch, leftover and all removed.
	task.info.Phase = PhaseHuman
	if err := task.ensureWorkspace(); err != nil {
		t.Fatal(err)
	}
	if !task.hasWorkspace() || exists(filepath.Join(task.repoDir(), "leftover")) {
		t.Error("the fresh clone did not replace the leftover")
	}
	mergeAndLand(t, task, "nothing again")
}

// A leftover in the way of a plain clone (one that is not a fresh one after a
// merge) is replaced too, rather than taken for the workspace it is not.
func TestCloneReplacesLeftover(t *testing.T) {
	task, _ := testTask(t)
	if err := os.MkdirAll(task.repoDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(task.repoDir(), "stray.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := task.ensureWorkspace(); err != nil {
		t.Fatal(err)
	}
	if !task.hasWorkspace() {
		t.Error("the clone was skipped over a directory that is not one")
	}
	if exists(filepath.Join(task.repoDir(), "stray.txt")) {
		t.Error("the leftover survived the clone")
	}
	if !exists(filepath.Join(task.repoDir(), "a.txt")) {
		t.Error("the clone misses the branch's files")
	}
}

// The dashboard's identity is what a workspace commits as: the ones made after
// it arrived, and the ones that were there before it did.
func TestIdentityReachesWorkspaces(t *testing.T) {
	task, _ := testTask(t)
	if err := task.ensureWorkspace(); err != nil {
		t.Fatal(err)
	}
	if got := gitRun(t, task.repoDir(), "config", "user.email"); got != tpsIdentity.Email {
		t.Errorf("a workspace made without a dashboard commits as %q", got)
	}
	if err := task.p.m.setIdentity(Identity{Name: "Ada", Email: "ada@example.com"}); err != nil {
		t.Fatal(err)
	}
	if got := gitRun(t, task.repoDir(), "config", "user.email"); got != "ada@example.com" {
		t.Errorf("the workspace in flight still commits as %q", got)
	}
	if err := task.dropWorkspace(); err != nil {
		t.Fatal(err)
	}
	if err := task.ensureWorkspace(); err != nil {
		t.Fatal(err)
	}
	if got := gitRun(t, task.repoDir(), "config", "user.name"); got != "Ada" {
		t.Errorf("a fresh clone commits as %q", got)
	}
}

func TestWorkspaceHasTheProjectsRemotes(t *testing.T) {
	task, origin := testTask(t)
	gitRun(t, origin, "remote", "add", "origin", "git@example.com:me/project.git")
	gitRun(t, origin, "remote", "set-url", "--push", "origin", "git@example.com:me/push.git")
	if err := task.ensureWorkspace(); err != nil {
		t.Fatal(err)
	}
	repo := task.repoDir()
	if got := gitRun(t, repo, "remote", "get-url", "--push", "origin"); got != "git@example.com:me/push.git" {
		t.Errorf("the workspace pushes to %q", got)
	}
	if got := gitRun(t, repo, "remote", "get-url", hostRemote); got != origin {
		t.Errorf("the workspace's %s is %q", hostRemote, got)
	}
	gitRun(t, origin, "remote", "remove", "origin")
	gitRun(t, origin, "remote", "add", "upstream", "git@example.com:them/project.git")
	if err := task.ensureWorkspace(); err != nil {
		t.Fatal(err)
	}
	if got := gitRun(t, repo, "remote"); got != "host\nupstream" {
		t.Errorf("after the project's remotes changed, the workspace has %q", got)
	}
	commitUpstream(t, origin, "upstream", map[string]string{"b.txt": "b\n"})
	if err := task.freshen(); err != nil {
		t.Fatal(err)
	}
	if !exists(filepath.Join(repo, "b.txt")) {
		t.Error("the workspace was not brought onto the project's branch")
	}
}

// commitUpstream lands a change on the project's branch behind the task's back.
func commitUpstream(t *testing.T, origin, message string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(origin, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gitRun(t, origin, "add", "-A")
	gitRun(t, origin, "commit", "--quiet", "-m", message)
}

func writeWork(t *testing.T, task *Task, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(task.repoDir(), name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// A rebase replays the task's work — an edit, an untracked file, and a commit
// the agent made against the rules — by merging the branch into it: what merges
// cleanly is back as uncommitted work, what does not is left with markers and
// named, and no git operation stays in progress.
func TestReplantLeavesConflictsInTheFiles(t *testing.T) {
	task, origin := testTask(t)
	if err := task.ensureWorkspace(); err != nil {
		t.Fatal(err)
	}
	repo := task.repoDir()
	writeWork(t, task, "a.txt", "one task\n")
	writeWork(t, task, "new.txt", "new\n")
	writeWork(t, task, "c.txt", "committed by the agent\n")
	gitRun(t, repo, "add", "c.txt")
	gitRun(t, repo, "commit", "--quiet", "-m", "against the rules")
	commitUpstream(t, origin, "upstream", map[string]string{"a.txt": "one upstream\n", "b.txt": "two\n"})

	conflicts, doubled, err := task.replant(repo)
	if err != nil {
		t.Fatal(err)
	}
	if len(conflicts) != 1 || conflicts[0] != "a.txt" || doubled != nil {
		t.Fatalf("conflicts: %v, doubled: %v", conflicts, doubled)
	}
	if !strings.Contains(readFile(filepath.Join(repo, "a.txt")), "<<<<<<< HEAD") {
		t.Error("a.txt has no conflict markers")
	}
	for name, want := range map[string]string{"new.txt": "new\n", "c.txt": "committed by the agent\n", "b.txt": "two\n"} {
		if got := readFile(filepath.Join(repo, name)); got != want {
			t.Errorf("%s: %q", name, got)
		}
	}
	if gitRun(t, repo, "rev-parse", "HEAD") != gitRun(t, origin, "rev-parse", "HEAD") {
		t.Error("the workspace is not at the branch tip")
	}
	if out := gitRun(t, repo, "diff", "--cached", "--name-only"); out != "" {
		t.Errorf("staged: %q", out)
	}
	if exists(filepath.Join(repo, ".git", "CHERRY_PICK_HEAD")) || exists(filepath.Join(repo, ".git", "MERGE_MSG")) {
		t.Error("something is left in progress")
	}
	// The steps hold the work as it was before, the agent's commit folded in;
	// the merge is not one of them until it is resolved.
	if got := gitRun(t, repo, "log", "--format=%s", "-1", stepsBranch); got != "Human" {
		t.Errorf("last step: %q", got)
	}

	// Merging with the markers still in is refused; resolved, the merge lands
	// everything as one commit on the branch, and the notes about the
	// workspace go with it.
	mergeAndLand(t, task, "the task")
	if note := task.lastNote(); !strings.Contains(note, "conflict markers") {
		t.Fatalf("merging with markers: %q", note)
	}
	if task.info.Phase != PhaseHuman {
		t.Errorf("phase after the refused merge: %s", task.info.Phase)
	}
	// The step that attempt made of the tree first is the replay's merge.
	if gitRun(t, repo, "rev-parse", stepsBranch+"^2") != gitRun(t, origin, "rev-parse", "HEAD") {
		t.Error("the replay is not a merge of the branch into the steps")
	}
	writeWork(t, task, "a.txt", "one both\n")
	mergeAndLand(t, task, "the task")
	if task.info.Phase != PhaseMerged {
		t.Errorf("phase %s", task.info.Phase)
	}
	if got := gitRun(t, origin, "log", "--format=%s", "-3"); got != "the task\nupstream\nadd a.txt" {
		t.Errorf("history: %q", got)
	}
	if got := readFile(filepath.Join(origin, "a.txt")); got != "one both\n" {
		t.Errorf("a.txt on the branch: %q", got)
	}
	if !exists(filepath.Join(origin, "new.txt")) || !exists(filepath.Join(origin, "c.txt")) {
		t.Error("the branch misses part of the work")
	}
	if len(task.info.Pending) != 1 || task.info.Pending[0].Key != "merged" {
		t.Errorf("pending after the merge: %v", task.info.Pending)
	}
}

// Paths .gitattributes marks merge=main or merge=task take that side's version
// instead of conflicting.
func TestReplantTakesTheSideGitattributesNames(t *testing.T) {
	task, origin := testTask(t)
	commitUpstream(t, origin, "attributes", map[string]string{".gitattributes": "gen.* merge=main\nlock merge=task\n", "gen.x": "base\n", "lock": "base\n"})
	if err := task.ensureWorkspace(); err != nil {
		t.Fatal(err)
	}
	writeWork(t, task, "gen.x", "task\n")
	writeWork(t, task, "lock", "task\n")
	commitUpstream(t, origin, "upstream", map[string]string{"gen.x": "upstream\n", "lock": "upstream\n"})
	conflicts, _, err := task.replant(task.repoDir())
	if err != nil {
		t.Fatal(err)
	}
	if len(conflicts) != 0 {
		t.Errorf("conflicts %v", conflicts)
	}
	for name, want := range map[string]string{"gen.x": "upstream\n", "lock": "task\n"} {
		if got := readFile(filepath.Join(task.repoDir(), name)); got != want {
			t.Errorf("%s: %q", name, got)
		}
	}
}

// A change made the same way on both sides merges cleanly, and is named all
// the same — the same version bump, say — but a line that says nothing (a
// brace) does not count, and neither does a file only one side changed.
func TestReplantNamesDoubledChanges(t *testing.T) {
	task, origin := testTask(t)
	commitUpstream(t, origin, "a package", map[string]string{"pkg.json": "{\n  \"version\": \"1.3.0\"\n}\n", "c.js": "x\n"})
	if err := task.ensureWorkspace(); err != nil {
		t.Fatal(err)
	}
	writeWork(t, task, "pkg.json", "{\n  \"version\": \"1.4.0\"\n}\n")
	writeWork(t, task, "c.js", "x\n}\n")
	writeWork(t, task, "mine.txt", "only mine\n")
	commitUpstream(t, origin, "released", map[string]string{"pkg.json": "{\n  \"version\": \"1.4.0\"\n}\n", "c.js": "x\n}\n", "theirs.txt": "only mine\n"})
	conflicts, doubled, err := task.replant(task.repoDir())
	if err != nil {
		t.Fatal(err)
	}
	if len(conflicts) != 0 || len(doubled) != 1 || doubled[0] != "pkg.json" {
		t.Errorf("conflicts %v, doubled %v", conflicts, doubled)
	}
}

// A conflict a merge hits is handed to an agent: the task stays in the merge
// phase, and the workspace holds the markers for it.
func TestMergeHandsConflictsToTheAgent(t *testing.T) {
	task, origin := testTask(t)
	if err := task.ensureWorkspace(); err != nil {
		t.Fatal(err)
	}
	writeWork(t, task, "a.txt", "one task\n")
	commitUpstream(t, origin, "upstream", map[string]string{"a.txt": "one upstream\n"})
	if err := task.Merge("the task", false); err != nil {
		t.Fatal(err)
	}
	for i := 0; !strings.Contains(readFile(filepath.Join(task.repoDir(), "a.txt")), ">>>>>>> "); i++ {
		if i == 100 {
			t.Fatal("the workspace has no conflict to resolve")
		}
		time.Sleep(100 * time.Millisecond)
	}
	// What the merge was told to call the work is in the workspace, for the
	// agent resolving the conflicts to read and amend.
	if got := task.commitMessage(); got != "the task" {
		t.Errorf("commit message: %q", got)
	}
}

// The commit message lives in the workspace: a merge with nothing said commits
// under it, and the file itself stays off the branch.
func TestMergeTakesItsMessageFromTheWorkspace(t *testing.T) {
	task, origin := testTask(t)
	if err := task.ensureWorkspace(); err != nil {
		t.Fatal(err)
	}
	writeWork(t, task, "a.txt", "one task\n")
	writeWork(t, task, commitMessageFile, "Do the thing\n\nAnd say why.\n")
	mergeAndLand(t, task, "")
	// The task's stamp is added as a trailer (see branch.go).
	if got := gitRun(t, origin, "log", "--format=%B", "-1"); got != "Do the thing\n\nAnd say why.\n\n"+taskTrailer+": "+task.info.Stamp+"\n" {
		t.Errorf("the commit message: %q", got)
	}
	if exists(filepath.Join(origin, commitMessageFile)) {
		t.Error("the commit message file reached the branch")
	}
}

// The gzipped archive of an older release is done again as the current one,
// leaving out the skills claude syncs; the chat log, read only once it is
// asked for, comes out of either.
func TestArchiveRedoesAnOlderOne(t *testing.T) {
	task, _ := testTask(t)
	transcript(t, task, "s.jsonl", "what the agent remembers")
	synced := filepath.Join(task.claudeDir(), "skills", "synced", "x")
	if err := os.MkdirAll(synced, 0o755); err != nil {
		t.Fatal(err)
	}
	task.note("said long ago")
	if task.p.m.hub.ChatLoaded(task.key()) {
		t.Error("the chat log was loaded before it was asked for")
	}
	legacy := filepath.Join(task.dir(), "archive.tar.gz")
	runCmd([]string{"tar", "-C", task.dir(), "-czf", legacy, "claude", "chat.jsonl"}, RunOpts{})
	os.RemoveAll(task.claudeDir())
	os.Remove(task.chatFile())
	task.ensureChat()
	if last := task.lastNote(); last != "said long ago" {
		t.Errorf("the old archive's chat log: %q", last)
	}
	if err := task.archive(); err != nil {
		t.Fatal(err)
	}
	if exists(legacy) || !exists(task.archiveFile()) || exists(task.claudeDir()) {
		t.Fatal("the old archive was not done again")
	}
	if entries := task.readChat(); len(entries) != 1 {
		t.Errorf("the chat log after: %d entries", len(entries))
	}
	if err := task.unarchive(); err != nil {
		t.Fatal(err)
	}
	if exists(synced) || !exists(filepath.Join(task.claudeDir(), "projects", "-work", "s.jsonl")) {
		t.Error("the archive kept the synced skills, or lost the transcript")
	}
}

// Closed without merging, a task keeps its work as a bundle and its data
// compressed, and nothing else; picked up again, the work is back as it was —
// its commits, and what was uncommitted — and so is the conversation.
func TestCloseKeepsABundle(t *testing.T) {
	task, origin := testTask(t)
	if err := task.ensureWorkspace(); err != nil {
		t.Fatal(err)
	}
	task.note("before the close")
	transcript(t, task, "s.jsonl", "what the agent remembers")
	writeWork(t, task, "a.txt", "one task\n")
	task.mark("Agent", "a save point")
	step := gitRun(t, task.repoDir(), "rev-parse", stepsBranch)
	base := gitRun(t, task.repoDir(), "rev-parse", "HEAD")
	writeWork(t, task, "new.txt", "new\n")
	if err := task.Close(); err != nil {
		t.Fatal(err)
	}
	if task.info.Phase != PhaseClosed || exists(task.repoDir()) || !exists(task.bundleFile()) {
		t.Fatalf("phase %s, workspace left: %v, bundle: %v", task.info.Phase, exists(task.repoDir()), exists(task.bundleFile()))
	}
	if !exists(task.archiveFile()) || exists(task.chatFile()) || exists(task.claudeDir()) {
		t.Error("the data was not compressed")
	}
	if task.p.m.hub.Get("projects", "project", "tasks", task.tid, "worktree") != nil {
		t.Error("the dashboard is still told of a workspace")
	}
	changes, err := task.changes()
	if err != nil || len(changes) != 2 {
		t.Errorf("changes of the bundle: %v, %v", changes, err)
	}
	if len(task.info.Bundled) != 2 {
		t.Errorf("the bundle's changes were not kept with the task: %v", task.info.Bundled)
	}
	task.note("while closed") // beside the archive; kept
	if entries := task.readChat(); len(entries) < 2 {
		t.Errorf("the chat log was not read from the archive: %d entries", len(entries))
	}

	commitUpstream(t, origin, "upstream", map[string]string{"b.txt": "two\n"})
	if err := task.reopen(); err != nil {
		t.Fatal(err)
	}
	if task.info.Phase != PhaseHuman {
		t.Errorf("phase: %s", task.info.Phase)
	}
	repo := task.repoDir()
	if got := gitRun(t, repo, "rev-parse", "HEAD"); got != base {
		t.Errorf("HEAD is %s, not the base %s", got, base)
	}
	if !gitOK(repo, "merge-base", "--is-ancestor", step, stepsBranch) {
		t.Error("the save point's step is not among the steps")
	}
	if got := gitRun(t, repo, "status", "--porcelain"); got != " M a.txt\n?? new.txt" {
		t.Errorf("uncommitted: %q", got)
	}
	if exists(filepath.Join(repo, "b.txt")) {
		t.Error("the work was moved onto the latest branch")
	}
	if exists(task.bundleFile()) || task.info.Bundled != nil || exists(task.archiveFile()) || !exists(task.chatFile()) || !exists(task.claudeDir()) {
		t.Error("the task's data did not come back out of the archive")
	}
	log := readFile(task.chatFile())
	if !strings.Contains(log, "before the close") || !strings.Contains(log, "while closed") || strings.Index(log, "before the close") > strings.Index(log, "while closed") {
		t.Error("the chat log lost or reordered what was said around the close")
	}
	if len(task.info.Pending) == 0 || task.info.Pending[len(task.info.Pending)-1].Key != "reopened" {
		t.Errorf("pending: %v", task.info.Pending)
	}
	mergeAndLand(t, task, "closed, then merged")
	for name, want := range map[string]string{"a.txt": "one task\n", "new.txt": "new\n", "b.txt": "two\n"} {
		if got := readFile(filepath.Join(origin, name)); got != want {
			t.Errorf("%s on the branch: %q", name, got)
		}
	}
}

// Muting parks a task like closing does, and moving it on brings it back.
func TestMuteParks(t *testing.T) {
	task, _ := testTask(t)
	task.info.Phase = PhaseHuman
	if err := task.ensureWorkspace(); err != nil {
		t.Fatal(err)
	}
	writeWork(t, task, "a.txt", "one task\n")
	if err := task.MoveTo(PhaseMuted); err != nil {
		t.Fatal(err)
	}
	if task.info.Phase != PhaseMuted || exists(task.repoDir()) || !exists(task.bundleFile()) {
		t.Fatal("the muted task was not parked")
	}
	for _, phase := range []Phase{PhaseClosed, PhaseMuted} { // parked either way, and not picked up in between
		if err := task.MoveTo(phase); err != nil {
			t.Fatal(err)
		}
		if task.info.Phase != phase || exists(task.repoDir()) || !exists(task.bundleFile()) {
			t.Fatalf("%s: not parked", phase)
		}
	}
	if err := task.MoveTo(PhaseHuman); err != nil {
		t.Fatal(err)
	}
	if task.info.Phase != PhaseHuman || readFile(filepath.Join(task.repoDir(), "a.txt")) != "one task\n" {
		t.Errorf("phase %s, a.txt %q", task.info.Phase, readFile(filepath.Join(task.repoDir(), "a.txt")))
	}
}

// A closed task found with its workspace in place is parked at startup: its work becomes the bundle, the workspace goes.
func TestParkAtStartup(t *testing.T) {
	task, _ := testTask(t)
	if err := task.ensureWorkspace(); err != nil {
		t.Fatal(err)
	}
	writeWork(t, task, "a.txt", "one task\n")
	task.info.Phase = PhaseClosed
	task.p.m.parkAll()
	if exists(task.repoDir()) || !exists(task.bundleFile()) || !exists(task.archiveFile()) {
		t.Error("the closed task was not parked")
	}
	task.p.m.parkAll() // nothing more to do
	if err := task.reopen(); err != nil {
		t.Fatal(err)
	}
	if got := readFile(filepath.Join(task.repoDir(), "a.txt")); got != "one task\n" {
		t.Errorf("a.txt: %q", got)
	}
}

// A clean rebase is a step of its own: the branch merged into the steps. One
// that conflicts is the agent's to resolve, and is no step until it is.
func TestRebaseMergesTheBranchIntoTheSteps(t *testing.T) {
	task, origin := markTask(t)
	repo := task.repoDir()
	writeWork(t, task, "a.txt", "one task\n")
	commitUpstream(t, origin, "upstream", map[string]string{"b.txt": "two\n"})
	if err := task.Rebase(); err != nil {
		t.Fatal(err)
	}
	if got := gitRun(t, repo, "log", "--format=%s", "-2", stepsBranch); got != "Rebase: onto the latest main\nHuman" {
		t.Errorf("steps: %q", got)
	}
	if gitRun(t, repo, "rev-parse", stepsBranch+"^2") != gitRun(t, origin, "rev-parse", "HEAD") ||
		gitRun(t, repo, "rev-parse", "HEAD") != gitRun(t, origin, "rev-parse", "HEAD") {
		t.Error("the rebase is not a merge of the branch, with HEAD on it")
	}
	if gitRun(t, repo, "diff", "--name-only", "HEAD") != "a.txt" {
		t.Error("the work is not uncommitted on the new base")
	}

	commitUpstream(t, origin, "upstream again", map[string]string{"a.txt": "one upstream\n"})
	if err := task.Rebase(); err != nil {
		t.Fatal(err)
	}
	if task.info.Phase != PhaseAgent {
		t.Errorf("phase: %s", task.info.Phase)
	}
	if got := gitRun(t, repo, "log", "--format=%s", "-1", stepsBranch); got != "Rebase: onto the latest main" {
		t.Errorf("the conflicted merge became a step: %q", got)
	}
}

// A directory that is not a repository yet is only made one when asked, and
// a repository without commits gets an empty first one, leaving the
// checkout's files alone.
func TestAddNewProject(t *testing.T) {
	m := testManager()
	m.dataDir = t.TempDir()
	dir := filepath.Join(t.TempDir(), "new")
	if _, missing, err := m.Add(dir, "", false); missing != "dir" || err != nil || exists(dir) {
		t.Fatalf("missing %q, err %v: asked first?", missing, err)
	}
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, missing, _ := m.Add(dir, "", false); missing != "git" {
		t.Fatalf("missing %q, want git", missing)
	}
	if _, missing, err := m.Add(dir, "", true); err != nil || missing != "" {
		t.Fatal(missing, err)
	}
	if got := gitRun(t, dir, "log", "--format=%s"); got != "Initial commit" {
		t.Errorf("history: %q", got)
	}
	if got := gitRun(t, dir, "status", "--porcelain"); got != "?? a.txt" {
		t.Errorf("checkout after the first commit: %q", got)
	}
}

// The agent says what becomes of the task by the status its turn ends on:
// blocked hands it to the user, merge with a commit message in the tree merges
// a task set to merge by itself.
func TestStatusMerges(t *testing.T) {
	task, origin := testTask(t)
	task.p.info.Tasks = map[string]*TaskInfo{task.tid: task.info}
	task.info.OnReady = AnswerMerge
	if err := task.ensureWorkspace(); err != nil {
		t.Fatal(err)
	}
	head := gitRun(t, origin, "rev-parse", "HEAD")
	writeWork(t, task, "a.txt", "not yet\n")
	task.onTurnEnd(TurnEnd{Text: "Which way?\n\n[blocked]: Started on it."})
	if task.info.Phase != PhaseHuman || gitRun(t, origin, "rev-parse", "HEAD") != head {
		t.Fatalf("blocked work went %s", task.info.Phase)
	}
	if got := gitRun(t, task.repoDir(), "log", "--format=%s", "-1", stepsBranch); got != "Agent: Started on it." {
		t.Errorf("the save point is named %q", got)
	}
	task.info.Phase = PhaseAgent
	writeWork(t, task, commitMessageFile, "Say it twice\n")
	// Work the turn changed and did not write up sends the agent back in.
	task.ending = true // which keeps the agent out, there being none to start here
	task.onTurnEnd(TurnEnd{Text: "[merge]: Finished it."})
	if task.info.Phase != PhaseAgent || task.statusNudges != 1 {
		t.Fatalf("work without a summary went %s, %d nudges", task.info.Phase, task.statusNudges)
	}
	task.ending = false
	writeWork(t, task, summaryFile, "Said it twice.\n")
	task.onTurnEnd(TurnEnd{Text: "[merge]: Finished it."})
	waitLanded(t, task)
	if task.info.Phase != PhaseMerged {
		t.Fatalf("work with a commit message went %s", task.info.Phase)
	}
	if got := gitRun(t, origin, "log", "--format=%s", "-1"); got != "Say it twice" {
		t.Errorf("the merge: %q", got)
	}
	if task.info.Title != "Say it twice" {
		t.Errorf("the task is named %q, not after its commit", task.info.Title)
	}

	// Picked up after the merge, it carries on in a follow-up, and stays merged.
	f, err := task.workable()
	if err != nil {
		t.Fatal(err)
	}
	if f == task || task.info.Phase != PhaseMerged {
		t.Fatalf("the merged task was picked up itself, and is %s", task.info.Phase)
	}
	if f.info.Title != "Follow-up: Say it twice" || f.info.Phase != PhaseHuman {
		t.Errorf("the follow-up is %q, in %s", f.info.Title, f.info.Phase)
	}
	if !slices.ContainsFunc(f.info.Pending, func(n PendingNote) bool { return n.Key == "merged" }) {
		t.Error("the follow-up's agent is not told about the merge")
	}
	if got := readFile(filepath.Join(f.repoDir(), "a.txt")); got != "not yet\n" || !exists(f.chatFile()) {
		t.Errorf("the follow-up's clone has %q, chat log there: %v", got, exists(f.chatFile()))
	}
}

// A scratch task turned into a project lands in a repository of its own that
// starts where the scratch one does, with its work unmerged in its workspace,
// to be merged there like any other task's.
func TestTurnIntoProject(t *testing.T) {
	m := testManager()
	m.dataDir = t.TempDir()
	if err := m.ensureScratch(); err != nil {
		t.Fatal(err)
	}
	scratch := m.projects["scratch"]
	tid, _ := scratch.CreateTask(map[string]any{"draft": "look into it"})
	task := scratch.tasks[tid]
	if err := task.ensureWorkspace(); err != nil {
		t.Fatal(err)
	}
	writeWork(t, task, "notes.md", "found it\n")
	if err := task.Merge("Notes", false); err == nil {
		t.Error("a scratch task merged")
	}

	dir := filepath.Join(t.TempDir(), "app")
	p, moved, err := m.TurnIntoProject(task, dir, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(scratch.tasks) != 0 || p.tasks[moved.tid] != moved || p.info.Name != "app" {
		t.Fatalf("the task did not move: %v, %v", scratch.tasks, p.tasks)
	}
	if gitRun(t, dir, "rev-parse", "HEAD") != gitRun(t, scratch.dir(), "rev-parse", "HEAD") {
		t.Error("the project does not start where the scratch repository does")
	}
	if readFile(filepath.Join(moved.repoDir(), "notes.md")) != "found it\n" {
		t.Error("the work did not come along")
	}
	mergeAndLand(t, moved, "Notes")
	if got := gitRun(t, dir, "log", "--format=%s", "-1"); got != "Notes" {
		t.Errorf("the project's history: %q", got)
	}
}

// A project copied on its own host: the dashboard copies what Export names
// to where PrepareImport says, and Import registers it beside the original.
func TestExportImport(t *testing.T) {
	task, _ := testTask(t)
	m, p := task.p.m, task.p
	p.info.Pid, p.info.Tasks[task.tid] = p.pid, task.info // as load leaves them
	if err := task.ensureWorkspace(); err != nil {
		t.Fatal(err)
	}
	writeWork(t, task, "b.txt", "work\n")
	src, err := m.Export(p.pid)
	if err != nil {
		t.Fatal(err)
	}
	dst, err := m.PrepareImport(filepath.Join(t.TempDir(), "copy"))
	if err != nil {
		t.Fatal(err)
	}
	dir, staging := dst["dir"].(string), dst["staging"].(string)
	for from, to := range map[string]string{src["dir"].(string): dir, src["tasks"].(string): staging} {
		if _, err := runCmd([]string{"cp", "-a", from + "/.", to}, RunOpts{}); err != nil {
			t.Fatal(err)
		}
	}
	var info ProjectInfo
	if err := json.Unmarshal(src["project"].(json.RawMessage), &info); err != nil {
		t.Fatal(err)
	}
	copied, err := m.Import(dir, staging, &info)
	if err != nil {
		t.Fatal(err)
	}
	if copied.pid != "projectx" || copied.info.Pid != "projectx" {
		t.Errorf("the copy is %q, remembered as %q", copied.pid, copied.info.Pid)
	}
	moved := copied.tasks[task.tid]
	if moved == nil || readFile(filepath.Join(moved.repoDir(), "b.txt")) != "work\n" {
		t.Fatal("the task's work did not come along")
	}
	if got := gitRun(t, moved.repoDir(), "remote", "get-url", hostRemote); got != dir {
		t.Errorf("the workspace clones %s", got)
	}
	if _, err := m.PrepareImport(dir); err == nil {
		t.Error("a directory in use was accepted")
	}
}

// An agent ending its last turn on merge-and-continue waits for the deploy of
// its work, not for one of what came before it, and then carries on in a
// follow-up (see carryOn), which a scheduled run's is too; the merged task
// stays as it is.
func TestMergeAndContinue(t *testing.T) {
	task, origin := testTask(t)
	p := task.p
	p.info.Tasks = map[string]*TaskInfo{task.tid: task.info}
	p.info.NextTask = 2 // past the task's own tid
	task.info.OnReady = AnswerHuman
	commitUpstream(t, origin, "deploy", map[string]string{containerfile: "FROM scratch\nLABEL tps.deploy=\"./ship\"\n"})
	task.info.OnMerge = AnswerDeploy
	p.deploying = true // the deploy after the merge waits for one that is not running
	before := gitRun(t, origin, "rev-parse", "main")
	if err := task.ensureWorkspace(); err != nil {
		t.Fatal(err)
	}
	writeWork(t, task, "b.txt", "two\n")
	writeWork(t, task, commitMessageFile, "Add b\n")
	writeWork(t, task, summaryFile, "Added b.\n")
	task.onTurnEnd(TurnEnd{Text: "[merge-and-continue]: Added b."})
	if !task.info.Continue {
		t.Fatal("merge-and-continue was not kept")
	}
	task.info.Phase = PhaseAgent
	task.onTurnEnd(TurnEnd{Text: "[merge]: Added b, and that is all."})
	if task.info.Continue {
		t.Fatal("a later merge did not take merge-and-continue back")
	}
	task.info.Continue = true
	task.info.Scheduled, task.info.RunAt = "9", 1
	mergeAndLand(t, task, "")
	merged := gitRun(t, origin, "rev-parse", "main")
	if task.info.AwaitDeploy != merged || task.info.Continue {
		t.Fatalf("waiting for %q, want %q", task.info.AwaitDeploy, merged)
	}
	p.carryOn(before, "deployed what came before")
	if task.info.AwaitDeploy == "" || len(p.tasks) != 1 {
		t.Error("a deploy that does not hold the work had the agent carry on")
	}
	p.carryOn(merged, "deployed")
	p.m.mu.Lock()
	f := p.tasks["2"]
	p.m.mu.Unlock()
	if f == nil {
		t.Fatal("the deploy of the work made no follow-up")
	}
	f.lock()
	title, scheduled, runAt := f.info.Title, f.info.Scheduled, f.info.RunAt
	f.unlock()
	if title != "Follow-up: Add b" || scheduled != "9" || runAt != 1 {
		t.Errorf("the follow-up is %q, a run of %q at %d", title, scheduled, runAt)
	}
	if got := readFile(filepath.Join(f.repoDir(), "b.txt")); got != "two\n" {
		t.Errorf("its clone has %q of the merged work", got)
	}
	if task.info.Phase != PhaseMerged || task.info.AwaitDeploy != "" || task.hasWorkspace() || task.archiveAt() == "" {
		t.Errorf("the merged task is %s, waiting for %q, workspace %v, archive %q", task.info.Phase, task.info.AwaitDeploy, task.hasWorkspace(), task.archiveAt())
	}
}

// Where the merge is not followed by a deploy, the agent carries on as soon
// as its work has landed.
func TestMergeAndContinueWithoutDeploy(t *testing.T) {
	task, _ := testTask(t)
	p := task.p
	p.info.Tasks = map[string]*TaskInfo{task.tid: task.info}
	p.info.NextTask = 2
	task.info.OnReady = AnswerMerge
	if err := task.ensureWorkspace(); err != nil {
		t.Fatal(err)
	}
	writeWork(t, task, "b.txt", "two\n")
	writeWork(t, task, commitMessageFile, "Add b\n")
	writeWork(t, task, summaryFile, "Added b.\n")
	task.onTurnEnd(TurnEnd{Text: "[merge-and-continue]: Added b."})
	waitLanded(t, task)
	// The follow-up is made once the merge has landed, and the task parked after.
	for i := 0; ; i++ {
		p.m.mu.Lock()
		f := p.tasks["2"]
		p.m.mu.Unlock()
		if f != nil && task.archiveAt() != "" {
			break
		}
		if i == 100 {
			t.Fatalf("the merge left follow-up %v, archive %q", f, task.archiveAt())
		}
		time.Sleep(100 * time.Millisecond)
	}
	if task.info.Phase != PhaseMerged || task.info.Continue || task.hasWorkspace() {
		t.Errorf("the merged task is %s, workspace %v", task.info.Phase, task.hasWorkspace())
	}
}

// A done with nothing to merge finishes a task that merges by itself; a status
// the work does not agree with is no status at all.
func TestStatusDone(t *testing.T) {
	task, _ := testTask(t)
	task.p.info.Tasks = map[string]*TaskInfo{task.tid: task.info}
	task.info.OnReady = AnswerMerge
	if err := task.ensureWorkspace(); err != nil {
		t.Fatal(err)
	}
	task.onTurnEnd(TurnEnd{Text: "[done]: Nothing needed doing."})
	if task.info.Phase != PhaseMerged || task.hasWorkspace() {
		t.Errorf("done with nothing to merge went %s", task.info.Phase)
	}
	for _, c := range []struct {
		status        string
		work, message bool
		ok            bool
	}{
		{turnDone, false, false, true},
		{turnDone, true, false, false},
		{turnMerge, true, true, true},
		{turnMerge, true, false, false},
		{turnMergeAndContinue, false, true, false},
		{turnBlocked, true, false, true},
		{"", false, false, false},
	} {
		if ok := statusMismatch(c.status, c.work, c.message, false) == ""; ok != c.ok {
			t.Errorf("%q with work %v, message %v: ok %v", c.status, c.work, c.message, ok)
		}
	}
}

// A failed deploy stays with the human until the user dismisses it, which
// nothing else can be.
func TestDismissJob(t *testing.T) {
	task, _ := testTask(t)
	p := task.p
	p.info.Tasks = map[string]*TaskInfo{task.tid: task.info}
	task.info.Phase = PhaseHuman
	if task.Dismiss() == nil {
		t.Error("a task of the user's was dismissed")
	}
	jt := p.jobTask(deployTid)
	if jt.Dismiss() == nil {
		t.Error("a job that did not fail was dismissed")
	}
	jt.setJobPhase(PhaseHuman)
	if err := jt.Dismiss(); err != nil || jt.info.Phase != PhaseMerged {
		t.Errorf("dismissing the failure: %v, phase %s", err, jt.info.Phase)
	}
}
