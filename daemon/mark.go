package daemon

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Save points: the state of a task at the end of an agent run, kept so that
// the task can be put back to it or a second task started from it. All three
// things that make up that state are already append-only, so a point is a
// position in each and costs nothing to keep:
//
//   - the work, as a commit on the steps branch of the task's own clone (see
//     step; a merge squashes the work back into one commit);
//   - the chat log, as the bytes up to the entry the point is;
//   - what the agent remembers, as the length of each of its session
//     transcripts. It only ever appends to those, also when a later process
//     picks the session back up, so cutting one back to a length is the agent
//     forgetting everything after it.
//
// Reverting is therefore a reset, a truncate and a cut log.

// Mark is one save point, carried by the chat entry that shows it.
type Mark struct {
	Commit string           `json:"commit"`           // the step the point made on stepsBranch
	Claude map[string]int64 `json:"claude,omitempty"` // transcript, relative to the claude dir → the length it had
}

// How long the transcripts must hold still to count as written out, and how
// long a save point may be held up insisting on it.
const (
	transcriptQuiet = 300 * time.Millisecond
	transcriptWait  = 5 * time.Second
)

// settleTranscripts waits for a running agent to finish writing down the turn it
// has just reported over. The message a turn ends on reaches the transcript
// some tens of milliseconds after the stream says the turn is done, and a
// point measured in that window holds a length from before the agent's last
// words: reverting to it would cut away the very answer it was made at, and
// the agent would pick the conversation back up without the analysis the user
// is answering. So the lengths are only taken once the files have gone quiet.
func (t *Task) settleTranscripts() {
	t.lock()
	running := t.session != nil
	t.unlock()
	if !running {
		return // nothing is writing; whatever is there is all there is
	}
	lengths := t.transcripts()
	for deadline := time.Now().Add(transcriptWait); time.Now().Before(deadline); {
		time.Sleep(transcriptQuiet)
		now := t.transcripts()
		if maps.Equal(now, lengths) {
			return
		}
		lengths = now
	}
}

// transcripts measures every session transcript the task has. Paths are
// relative to the claude dir, so they survive being copied into a fork's.
func (t *Task) transcripts() map[string]int64 {
	dir := t.claudeDir()
	paths, err := filepath.Glob(filepath.Join(dir, claudeTranscripts))
	if err != nil || len(paths) == 0 {
		return nil
	}
	lengths := map[string]int64{}
	for _, path := range paths {
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			continue
		}
		if fi, err := os.Stat(path); err == nil {
			lengths[filepath.ToSlash(rel)] = fi.Size()
		}
	}
	return lengths
}

// rewindTranscripts puts a claude dir back to what a mark measured: every
// transcript is cut to the length it had then, and one that did not exist yet
// goes. Nothing else of the dir is touched — its config and caches say
// nothing about the conversation.
//
// No agent may be running on it: a live process writes at the offset it holds
// and would tear a hole in the file behind it.
func rewindTranscripts(dir string, lengths map[string]int64) error {
	paths, err := filepath.Glob(filepath.Join(dir, claudeTranscripts))
	if err != nil {
		return err
	}
	for _, path := range paths {
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			continue
		}
		size, kept := lengths[filepath.ToSlash(rel)]
		if !kept {
			if err := os.Remove(path); err != nil {
				return err
			}
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if int64(len(data)) <= size {
			continue
		}
		// Back to the last whole line. Nothing is writing here now — the agent
		// was stopped first — but the length was taken at the end of a turn,
		// with the agent alive and its transcript possibly part-way through a
		// line; those lines carry whole tool outputs and run to megabytes, which
		// is more than a write lands atomically. Half a line is the one thing an
		// agent cannot read its own file past, so it is never cut on one.
		cut := bytes.LastIndexByte(data[:size], '\n') + 1
		if err := os.Truncate(path, int64(cut)); err != nil {
			return err
		}
	}
	return nil
}

// stepsBranch is where a task's clone keeps its steps: a commit of the whole
// tree at every save point, each on top of the one before, and a merge with
// the new base wherever a rebase moved it (see plant). The branch checked out
// stays at the base, so that what the tree differs from it in is the task's
// work as a whole, uncommitted.
const stepsBranch = "tps-steps"

// lastStep is the tip of stepsBranch, or — before the first step — HEAD.
func lastStep(repo string) (string, error) {
	if tip, err := git(repo, "rev-parse", "--verify", "--quiet", stepsBranch); err == nil {
		return tip, nil
	}
	return git(repo, "rev-parse", "HEAD")
}

// writeTree makes a tree object of the working tree, untracked files
// included. Ignored files are not work (see the merge, which stages the same
// set).
func writeTree(repo string) (string, error) {
	return stagedGit(repo, []string{"write-tree"})
}

// dirtyTree: the working tree has something the last step does not hold. The
// agent's account of the work is not the work (see summaryFile): a turn that
// only brought that up to date changed nothing to read over again.
func (t *Task) dirtyTree(repo string) (bool, error) {
	tree, err := writeTree(repo)
	if err != nil {
		return false, err
	}
	last, err := lastStep(repo)
	return !gitOK(repo, "diff", "--quiet", last, tree, "--", ".", ":!"+summaryFile), err
}

// step records the working tree on stepsBranch — as a commit of its own if it
// holds anything the last step does not — and puts HEAD and the index back on
// the base, the tree untouched: whatever was committed or staged in the
// workspace itself is unstaged work again. A base the steps do not have yet, a
// rebase's, becomes the commit's second parent. Answers the branch's tip, and
// whether that is a new commit.
func (t *Task) step(repo, message string) (string, bool, error) {
	base, err := t.base(repo, "HEAD")
	if err != nil {
		return "", false, err
	}
	last, err := lastStep(repo)
	if err != nil {
		return "", false, err
	}
	tree, err := writeTree(repo)
	if err != nil {
		return "", false, err
	}
	parents := []string{"-p", last}
	if !gitOK(repo, "merge-base", "--is-ancestor", base, last) {
		parents = append(parents, "-p", base)
	}
	head, made := last, len(parents) > 2 || !gitOK(repo, "diff", "--quiet", last, tree)
	if made {
		if head, err = git(repo, append([]string{"commit-tree", tree, "-m", message}, parents...)...); err != nil {
			return "", false, err
		}
	}
	if _, err := git(repo, "update-ref", "refs/heads/"+stepsBranch, head); err != nil {
		return "", false, err
	}
	_, err = git(repo, "reset", "--quiet", base)
	return head, made, err
}

// checkoutStep puts the working tree and the steps at a step, and HEAD and
// the index at its base, so that the step is uncommitted work again.
func (t *Task) checkoutStep(repo, step string) error {
	base, err := t.base(repo, step)
	if err != nil {
		return err
	}
	return gitSeq(repo, []string{"reset", "--quiet", "--hard", step}, []string{"clean", "--quiet", "-fd"}, []string{"update-ref", "refs/heads/" + stepsBranch, step}, []string{"reset", "--quiet", base})
}

// markSummary is how long a one-line summary of a run may be: a commit subject.
const markSummary = 200

// mark closes an agent run at a point the task can be put back to: the working
// tree becomes a step (see step), and the log gets a save point holding that
// step next to the length of every transcript the agent has.
//
// `by` names the point and heads the commit message: "Agent", with the summary
// it ended its run on (see statusOf), "Human" for what was in the tree
// before an agent was sent in, "Rebase" for a merge of the latest branch (see
// Rebase), or "Start" for the point every task opens on. A run that changed
// nothing still gets a point, the conversation having moved even where the
// tree did not, and so does the start; a human's or a rebase's nothing is
// nothing at all.
func (t *Task) mark(by, summary string) error {
	if !t.hasWorkspace() {
		return nil // in Plan, or finished: no tree to commit and nothing to come back to
	}
	message := by
	if summary = oneLine(summary, markSummary); summary != "" {
		message = by + ": " + summary
	}
	head, made, err := t.step(t.repoDir(), message)
	if err != nil {
		t.noteErr("Committing the work so far failed, so no save point was made", err)
		return err
	}
	summarized := t.summaryTime()
	t.lock()
	t.summarized = summarized
	t.unlock()
	if !made && (by == "Human" || by == "Rebase") {
		return nil
	}
	t.settleTranscripts()
	m := &Mark{Commit: head, Claude: t.transcripts()}
	e := newEntry("mark")
	// Its own id, which UsePoint names it by; the tool
	// call ids entries otherwise carry cannot collide with it.
	e.ID = "mark-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	e.Text = message
	e.Mark = m
	t.addEntry(e)
	go t.refreshChanges()
	return nil
}

// --- finding a point back in the log ---

// chatPoint is a save point found in the chat log: its entry, and where in
// the log that entry ends. The bytes before that are what a revert leaves of
// the log and what a fork copies of it, and the rest is what either leaves
// behind (see nextPrompt).
type chatPoint struct {
	*ChatEntry
	at int
}

// chatPoints reads the chat log and the save points in it, oldest first.
func (t *Task) chatPoints() (log []byte, points []chatPoint, err error) {
	t.chatMu.Lock()
	defer t.chatMu.Unlock()
	log, err = os.ReadFile(t.chatFile())
	if err != nil {
		return nil, nil, errors.New("this task's chat log is not there to work back through")
	}
	at := 0
	// SplitAfter keeps the newlines, so the lengths add up to positions in the log.
	for _, line := range bytes.SplitAfter(log, []byte("\n")) {
		at += len(line)
		var e ChatEntry
		if json.Unmarshal(line, &e) == nil && e.Mark != nil {
			points = append(points, chatPoint{&e, at})
		}
	}
	return log, points, nil
}

// nextPrompt is the first thing the user said after a point: the message that
// set off the run being undone. Reverting and forking both hand it back to
// the composer, where it can be sent again as it is or said differently —
// having to retype it would be the one thing lost that nobody meant to lose.
func nextPrompt(rest []byte) string {
	for _, line := range bytes.Split(rest, []byte("\n")) {
		var e ChatEntry
		if json.Unmarshal(line, &e) == nil && e.K == "user" {
			return e.Text
		}
	}
	return ""
}

// --- using a point ---

// Use is what is asked of save points. The conversation and the code each go
// back to a point of their own: the same one is the plain undo, and two apart
// are the interesting cases — an older mind on newer code, or the whole
// discussion of code that is gone. Forking does the same to a copy and leaves
// this task be.
type Use struct {
	Fork  bool   // to a second task, rather than to this one
	Title string // the fork's
	Chat  string // the point the chat log and the agent's memory end at
	Work  string // the point whose step the working tree and the steps go back to; none leaves them be
}

// UsePoint is the one way a save point is acted on. It answers with the task
// the state landed in (this one, or the fork it made), whose composer is
// offered the message that set the undone run off (see nextPrompt). A merged
// task has no workspace left, and its work is on the default branch: it only
// forks, the conversation alone, onto a fresh clone of that branch.
func (t *Task) UsePoint(use Use) (tid string, err error) {
	defer t.p.m.work()()
	merged := t.phase() == PhaseMerged
	if merged {
		if !use.Fork {
			return "", errors.New("a merged task is not put back; fork it instead")
		}
		use.Work = ""
	} else if !t.hasWorkspace() {
		return "", errors.New("This task has no workspace to work from; pick it up first")
	}
	// A finished task keeps its conversation compressed; this reads from the
	// files, and the task is parked again by itself (see parkAll).
	if err := t.unarchive(); err != nil {
		return "", err
	}
	log, points, err := t.chatPoints()
	if err != nil {
		return "", err
	}
	find := func(id string) int { return slices.IndexFunc(points, func(p chatPoint) bool { return p.ID == id }) }
	// Code left be is the newest point's, as far as the agent can tell.
	c, w := find(use.Chat), len(points)-1
	if use.Work != "" {
		w = find(use.Work)
	}
	if c < 0 || w < 0 {
		return "", errors.New("that save point is no longer in the chat log")
	}
	chat, work := points[c], &points[w]
	if use.Work == "" {
		work = nil
	} else if !gitOK(t.repoDir(), "cat-file", "-e", work.Mark.Commit+"^{commit}") {
		return "", errors.New("the commit that point was made at is no longer in the workspace")
	}
	// Two points apart, the agent's memory and the tree in front of it no
	// longer agree, and it has to be told which way.
	prompt := ""
	if merged {
		prompt = mergedPointPrompt(t.p.defaultBranch)
	} else if c != w {
		prompt = pointPrompt(w > c)
	}
	if use.Fork {
		return t.fork(use.Title, chat, work, log, prompt, merged)
	}
	if err := t.revert(chat, work, log[:chat.at], prompt); err != nil {
		return t.tid, err
	}
	t.lock()
	t.offerDraftL(nextPrompt(log[chat.at:]))
	t.unlock()
	return t.tid, nil
}

// revert puts this task back: the agent's memory to the length it had at the
// chat point and the log to that entry itself, and the working tree and the
// steps to the step the work point holds and HEAD to that step's base. What
// it undoes is gone: this is the dashboard's one destructive action that no
// bundle or archive keeps a copy of.
//
// The workspace is moved rather than made anew, so what is in it but not in
// git — an ignored build directory, installed dependencies — is still there
// afterwards, which is most of why reverting is quick.
func (t *Task) revert(chat chatPoint, work *chatPoint, upTo []byte, prompt string) error {
	// Before anything is cut: an agent still running would write on past the
	// truncation, and would keep the memory this is undoing besides.
	t.stopAgent()
	if work != nil {
		t.cloneMu.Lock() // a refreshChanges reading the tree would hold git's index lock
		err := t.checkoutStep(t.repoDir(), work.Mark.Commit)
		t.cloneMu.Unlock()
		if err != nil {
			return err
		}
	}
	if err := rewindTranscripts(t.claudeDir(), chat.Mark.Claude); err != nil {
		return err
	}
	t.chatMu.Lock()
	err := os.WriteFile(t.chatFile(), upTo, 0o644)
	t.chatMu.Unlock()
	if err != nil {
		return err
	}
	t.loadChat()
	t.lock()
	// The commit message is not put back here: it is a file of the tree the
	// point holds, and the refresh below reads and publishes it (see
	// commitMessageFile) — and with it whether the work is ready.
	t.info.Pending = nil // what was waiting was waiting for a turn that is now undone
	// A point from before the agent ever ran leaves no session to resume.
	t.info.Started = len(chat.Mark.Claude) > 0
	t.info.Context = 0 // the conversation is another length now; the next turn measures it
	if prompt != "" {
		t.queueL("point", prompt)
	}
	t.setPhaseL(PhaseHuman)
	t.unlock()
	// The one record of a revert there is, the rest having just been cut away.
	tree := "the working tree as it stood"
	if work != nil && work.ID == chat.ID {
		tree = "the working tree too"
	} else if work != nil {
		tree = fmt.Sprintf("the working tree to %q", work.Text)
	}
	t.note(fmt.Sprintf("Put back to %q, %s; what came after is gone", chat.Text, tree))
	go t.refreshChanges()
	return nil
}

// --- forking ---

// forkNumber matches the ' #2' a fork's title ends in, so forking a fork
// numbers from the same stem instead of stacking suffixes.
var forkNumber = regexp.MustCompile(` #\d+$`)

// forkTitleL names a fork: the source's title with the lowest free number
// after it, so the board tells the two apart at a glance.
func (p *Project) forkTitleL(title string) string {
	stem := cmp.Or(strings.TrimSpace(forkNumber.ReplaceAllString(strings.TrimSpace(title), "")), "Task")
	taken := map[string]bool{}
	for _, info := range p.info.Tasks {
		taken[info.Title] = true
	}
	for n := 2; ; n++ {
		if name := fmt.Sprintf("%s #%d", stem, n); !taken[name] {
			return name
		}
	}
}

// newForkL makes the fork's task: the source's settings, its description, and
// a title of its own. It waits for a human — a fork is something to look at
// before it is sent anywhere.
func (p *Project) newForkL(src *TaskInfo, title string) *Task {
	return p.addTaskL(&TaskInfo{
		Title: title, Description: src.Description, Model: src.Model,
		ReviewModel: src.ReviewModel, Effort: src.Effort, ReviewEffort: src.ReviewEffort, OnReady: src.OnReady, OnAccept: src.OnAccept, OnMerge: src.OnMerge,
		ReviewLoops: copyPtr(src.ReviewLoops), Budget: copyPtr(src.Budget), ORBudget: copyPtr(src.ORBudget),
		Phase: PhaseHuman, PhaseAt: time.Now().UnixMilli(),
		TitleAsked: true, ByChief: src.ByChief,
	})
}

// fork is the same rewind, done to a copy: a new task in the same project that
// starts where this one is, put back to the points. This task is left exactly
// as it is — a fork is the answer to "what if", where reverting is "no". The
// fork of a merged task gets no work of this one's: it starts on a fresh clone.
// The title is the one given, or forkTitleL's.
func (t *Task) fork(title string, chat chatPoint, work *chatPoint, log []byte, prompt string, merged bool) (string, error) {
	t.lock()
	src := *t.info
	title = cmp.Or(strings.TrimSpace(title), t.p.forkTitleL(src.Title))
	f := t.p.newForkL(&src, title)
	t.unlock()
	if err := os.MkdirAll(f.dir(), 0o755); err != nil {
		return f.tid, err
	}
	// The work first, for the workspace to be made from.
	if !merged {
		if err := t.bundleFork(f, work); err != nil {
			return f.tid, err
		}
	}
	// The log the fork opens on, and what the user attached, which it refers to
	// by the path those files are read at.
	if err := os.WriteFile(f.chatFile(), log[:chat.at], 0o644); err != nil {
		return f.tid, err
	}
	if err := copyTree(t.uploadsDir(), f.uploadsDir()); err != nil {
		return f.tid, err
	}
	if err := copyTree(t.claudeDir(), f.claudeDir()); err != nil {
		return f.tid, err
	}
	if err := rewindTranscripts(f.claudeDir(), chat.Mark.Claude); err != nil {
		return f.tid, err
	}
	note := fmt.Sprintf("Forked from %q, at its save point %q", src.Title, oneLine(chat.Text, 60))
	if merged {
		note += fmt.Sprintf(": that task is merged, and the workspace is a fresh clone of %s", t.p.defaultBranch)
	}
	if err := t.openFork(f, note, fmt.Sprintf("Forked from this point into %q", title)); err != nil {
		return f.tid, err
	}
	f.lock()
	// Unbundling left the note a parked task gets when it is picked back up;
	// this is a fork, and what it is comes from pointPrompt instead.
	f.dropPendingL("reopened")
	if prompt != "" {
		f.queueL("point", prompt)
	}
	f.offerDraftL(nextPrompt(log[chat.at:]))
	f.unlock()
	return f.tid, nil
}

// bundleFork puts the fork's work beside its task dir, as a bundle: making the
// workspace puts its steps back (see ensureWorkspace), so the save points the
// fork's log keeps are ones it can go back to. The tree left alone is this
// task's as it stands, made a step of the fork's own on top of the last one;
// the point's step is what rewinding it means.
func (t *Task) bundleFork(f *Task, work *chatPoint) error {
	repo := t.repoDir()
	if work != nil {
		return t.saveBundle(repo, work.Mark.Commit, f.bundleFile())
	}
	tree, err := writeTree(repo)
	if err != nil {
		return err
	}
	last, err := lastStep(repo)
	if err != nil {
		return err
	}
	tip, err := git(repo, "commit-tree", tree, "-p", last, "-m", "Human")
	if err != nil {
		return err
	}
	return t.saveBundle(repo, tip, f.bundleFile())
}

// openFork brings a task made from this one to life, once its files are in
// place: the agent picks up the session its transcripts hold, if any, each
// log gets its note, and the fork's workspace is made. The commit message its
// work holds is taken as it is, rather than renaming the fork after it (see
// setCommitMessageL): a fork keeps the title it was given.
func (t *Task) openFork(f *Task, note, ours string) error {
	f.lock()
	f.info.Started = len(f.transcripts()) > 0
	f.p.m.saveL()
	f.unlock()
	f.note(note)
	if err := f.ensureWorkspace(); err != nil {
		return err
	}
	message := f.commitMessage()
	f.lock()
	f.info.CommitMessage = message
	f.p.m.saveL()
	f.pubL("commitMessage", orNil(message))
	f.unlock()
	f.loadChat()
	t.note(ours)
	go f.refreshChanges()
	return nil
}

// workable is the task to work on in this one's stead: itself, unless it is
// merged. A merged task stays as it is, on the board as in the git log, so
// picking it up makes a follow-up instead (see followUp).
func (t *Task) workable() (*Task, error) {
	if t.phase() == PhaseMerged {
		return t.followUp()
	}
	return t, nil
}

// followUp carries a merged task on in a task of its own, whose work becomes a
// commit of its own: the conversation, the agent's memory and the uploads, with
// a fresh clone of the branch to work in, and the notes waiting for the agent
// (that its work was merged). An agent that waited for the deploy to carry on
// by itself (see landed) has been overtaken.
func (t *Task) followUp() (*Task, error) {
	defer t.p.m.work()()
	// Read from the files, and compressed again after (see park).
	if err := t.unarchive(); err != nil {
		return nil, err
	}
	defer t.park()
	t.lock()
	t.info.AwaitDeploy = ""
	src := *t.info
	title := "Follow-up: " + src.Title
	f := t.p.newForkL(&src, title)
	f.info.Pending = slices.Clone(src.Pending)
	t.unlock()
	if err := os.MkdirAll(f.dir(), 0o755); err != nil {
		return f, err
	}
	for from, to := range map[string]string{t.chatFile(): f.chatFile(), t.uploadsDir(): f.uploadsDir(), t.claudeDir(): f.claudeDir()} {
		if err := copyTree(from, to); err != nil {
			return f, err
		}
	}
	return f, t.openFork(f, fmt.Sprintf("Follows up on %q, which is merged: the workspace is a fresh clone of %s", src.Title, t.p.defaultBranch),
		fmt.Sprintf("Followed up on in %q", title))
}

// copyTree copies a directory, if it is there at all.
func copyTree(from, to string) error {
	if !exists(from) {
		return nil
	}
	_, err := runCmd([]string{"cp", "-a", from, to}, RunOpts{})
	return err
}
