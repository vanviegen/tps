package daemon

import (
	"bufio"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/vanviegen/tps/hub"
)

// The chief of a project is who the user talks to about the project as a
// whole — by voice, above all (see web/voice.ts) — rather than to the agent
// of one task. It is a quick model that runs no tools: every reply of its is
// one JSON object (claude's --json-schema, see chiefSchema) holding what to
// say, in a few short parts, and commands for TPS to carry out: start a task,
// message one, read one, list them, merge one, stop an agent. Its next
// message tells it how those went, along with what happened in the project's
// tasks meanwhile (see eventL), which wakes it by itself while someone is
// there to hear it.
//
// What it says waits for a dashboard in voice mode to speak it, a part at a
// time (see Take); with none, it goes straight into its log. Every message it
// gets says what of that was not spoken yet, and drops it: the reply says
// again what still matters, brought up to date, so nothing stale is ever said
// first.
//
// It is a `claude -p` on the host, running while it is in use, its
// conversation kept in a config dir of its own and compacted early (see
// chiefCompactAt), so that it stays small and quick.

// ChiefInfo is what a project keeps of its chief, once it has been talked to.
type ChiefInfo struct {
	Model   string  `json:"model,omitempty"`   // empty is chiefModel
	Effort  string  `json:"effort,omitempty"`  // empty is chiefEffort
	Started bool    `json:"started,omitempty"` // claude has a conversation of its to pick back up
	Spent   float64 `json:"spent,omitempty"`   // USD
	Context int64   `json:"context,omitempty"` // tokens its conversation came to at the last reply
}

const (
	chiefModel  = "sonnet"
	chiefEffort = "low"
	// chiefTid is the chief's key beside the project's tasks (its log, its
	// directory, the page that shows it), and voiceTid the one a dashboard
	// speaking with it watches: no task number is a word.
	chiefTid = "chief"
	voiceTid = "voice"
	// Its conversation is compacted past this many tokens, between replies.
	chiefCompactAt = 30_000
	// A notable event wakes it this long after, so that what comes with it is
	// told in the same message.
	chiefWake = 3 * time.Second
	// How long a reply may take, and how long claude is kept running without
	// one asked of it.
	chiefTimeout = 3 * time.Minute
	chiefIdle    = 20 * time.Minute
	// Replies in a row it may have by its commands alone, the user saying nothing.
	chiefChain = 3
	// Events kept for its next message; older ones are left out of it.
	chiefBacklog = 60
)

// chiefSchema is the shape of every reply (see chiefReply).
const chiefSchema = `{"type":"object","additionalProperties":false,"required":["say","commands"],"properties":{` +
	`"say":{"type":"array","items":{"type":"string"},"description":"What to tell the user now, in order: short parts, one or two spoken sentences each. Replaces whatever was still waiting to be said. Empty to say nothing."},` +
	`"commands":{"type":"array","description":"What TPS is to do, in order. How each went is in your next message.","items":{"type":"object","additionalProperties":false,"required":["cmd"],"properties":{` +
	`"cmd":{"type":"string","enum":["start","message","read","list","merge","stop"]},` +
	`"task":{"type":"string","description":"The task's number, for message, read, merge and stop."},` +
	`"title":{"type":"string","description":"start: the new task's title, a few words."},` +
	`"text":{"type":"string","description":"start: the complete instructions for the new task's agent. message: the message for the task's agent."},` +
	`"phase":{"type":"string","enum":["open","plan","agent","review","human","merging","done","closed"],"description":"list: only the tasks in this phase."},` +
	`"search":{"type":"string","description":"list: only the tasks whose title, description or commit message hold this."}}}}}}`

type chiefReply struct {
	Say      []string       `json:"say"`
	Commands []chiefCommand `json:"commands"`
}

type chiefCommand struct {
	Cmd    string `json:"cmd"`
	Task   string `json:"task,omitempty"`
	Title  string `json:"title,omitempty"`
	Text   string `json:"text,omitempty"`
	Phase  string `json:"phase,omitempty"`
	Search string `json:"search,omitempty"`
}

// sayPart is a part of what the chief says, waiting to be spoken. TPS's own
// (that the chief could not reply, say) is not the chief's to take back.
type sayPart struct {
	ID   string `json:"id"`
	Text string `json:"text"`
	TPS  bool   `json:"tps,omitempty"`
}

// Chief is a project's chief while the daemon runs. Its fields are guarded by
// the manager lock, its log by chatMu.
type Chief struct {
	p       *Project
	proc    *chiefProc
	busy    bool        // a reply is being asked for, or the conversation compacted
	again   bool        // and another reply is wanted after it
	retry   string      // a message that never got its reply, for the next one to carry
	events  []string    // what happened, for its next message
	dropped int         // events left out of it for want of room
	results []string    // how its commands went
	heard   []string    // what the user said
	unsaid  []sayPart   // what waits to be spoken, first first
	said    sayPart     // the part spoken last, which the user may cut off (see Cut)
	board   string      // the open tasks as it was last told them
	chain   int         // replies in a row its commands asked for
	wake    *time.Timer // a notable event's wake-up, while it is pending
	viewers int         // dashboards showing its page
	voices  int         // dashboards in voice mode with it
	usedAt  time.Time   // its last reply
	chatMu  sync.Mutex
}

// chiefL is the project's chief, made the first time it is asked for. A scratch
// project has none: its tasks belong to no project.
func (p *Project) chiefL() *Chief {
	if p.info.Scratch {
		return nil
	}
	if p.chief == nil {
		p.chief = &Chief{p: p}
	}
	return p.chief
}

func (c *Chief) lock()            { c.p.m.mu.Lock() }
func (c *Chief) unlock()          { c.p.m.mu.Unlock() }
func (c *Chief) key() string      { return c.p.pid + "/" + chiefTid }
func (c *Chief) dir() string      { return filepath.Join(c.p.tasksDir(), chiefTid) }
func (c *Chief) chatFile() string { return filepath.Join(c.dir(), "chat.jsonl") }

// mindL is what the chief thinks with.
func (c *Chief) mindL() mind {
	info := cmp.Or(c.p.info.Chief, &ChiefInfo{})
	return mind{cmp.Or(info.Model, chiefModel), cmp.Or(info.Effort, chiefEffort)}
}

// startL makes the chief the project keeps, the first time it is talked to.
func (c *Chief) startL() *ChiefInfo {
	if c.p.info.Chief == nil {
		c.p.info.Chief = &ChiefInfo{}
		_ = os.MkdirAll(c.dir(), 0o755)
		c.p.m.saveL()
	}
	return c.p.info.Chief
}

func (c *Chief) pubL(field string, value any) {
	c.p.m.hub.Set([]string{"projects", c.p.pid, chiefTid, field}, value)
}

func (c *Chief) publishL() {
	m := c.mindL()
	info := cmp.Or(c.p.info.Chief, &ChiefInfo{})
	c.pubL("model", m.model)
	c.pubL("effort", m.effort)
	c.pubL("agentPrompt", chiefPrompt(c.p.info.Name)) // what the log shows as its system message, as a task's does
	c.pubL("working", orNil(c.busy))
	if len(c.unsaid) > 0 {
		c.pubL("unsaid", slices.Clone(c.unsaid)) // the hub keeps it, and c.unsaid is changed in place
	} else {
		c.pubL("unsaid", nil)
	}
	c.pubL("spent", orNil(info.Spent))
	if info.Context > 0 {
		c.pubL("context", map[string]any{"used": info.Context, "limit": chiefCompactAt})
	} else {
		c.pubL("context", nil)
	}
}

// liveL: someone is there to hear the chief, so what happens may wake it.
func (c *Chief) liveL() bool { return c.viewers > 0 || c.voices > 0 }

// watchL is a dashboard opening or leaving the chief's page, or its voice mode.
// What was waiting to be spoken when the last voice goes is read instead.
func (c *Chief) watchL(tid string, count int) {
	switch tid {
	case chiefTid:
		if count > 0 && c.viewers == 0 {
			go c.ensureChat()
		}
		c.viewers = count
	case voiceTid:
		c.voices = count
		if count == 0 && len(c.unsaid) > 0 {
			texts := make([]string, len(c.unsaid))
			for i, part := range c.unsaid {
				texts[i] = part.Text
			}
			c.unsaid = nil
			c.writeL(texts)
		}
	}
	c.publishL()
}

// --- its log ---

func (c *Chief) addEntry(e *ChatEntry) {
	c.chatMu.Lock()
	defer c.chatMu.Unlock()
	c.p.m.hub.Chat(c.key(), hub.Entry{ID: e.ID, K: e.K, V: e})
	writeEntry(c.chatFile(), e)
}

func (c *Chief) updateEntry(e *ChatEntry) {
	c.chatMu.Lock()
	defer c.chatMu.Unlock()
	c.p.m.hub.ChatUpdate(c.key(), hub.Entry{ID: e.ID, K: e.K, V: e})
	writeEntry(c.chatFile(), e)
}

// ensureChat publishes the log, unless the hub holds it already.
func (c *Chief) ensureChat() {
	c.chatMu.Lock()
	defer c.chatMu.Unlock()
	if !c.p.m.hub.ChatLoaded(c.key()) {
		c.p.m.hub.SetChat(c.key(), c.readChat())
	}
}

func (c *Chief) readChat() []hub.Entry {
	f, err := os.Open(c.chatFile())
	if err != nil {
		return nil
	}
	defer f.Close()
	return readEntries(f)
}

// ChatTurn is a turn of the log, for a dashboard opening one the hub folded (see Task.ChatTurn).
func (c *Chief) ChatTurn(n int) []any { return chatTurn(c.readChat(), n) }

func (c *Chief) noteL(text string) {
	e := newEntry("note")
	e.Text = text
	c.addEntry(e)
}

// --- what goes on in the project ---

// tellChiefL tells the project's chief what happened to the task, in a line
// and the text it is about, if any (an agent's summary, say). Notable is what
// the user would want to hear of — the task came back to them, it is done, it
// asks something — which wakes the chief while someone listens.
func (t *Task) tellChiefL(what, detail string, notable bool) {
	if !t.job() {
		t.p.tellChiefL(fmt.Sprintf("#%s %q: %s", t.tid, t.info.Title, what), detail, notable)
	}
}

// tellChief is tellChiefL for a caller that holds no lock.
func (t *Task) tellChief(what, detail string, notable bool) {
	t.lock()
	defer t.unlock()
	t.tellChiefL(what, detail, notable)
}

// tellChiefL tells the project's chief something that happened in the project.
// One that was never talked to has nobody to tell.
func (p *Project) tellChiefL(what, detail string, notable bool) {
	c := p.chiefL()
	if c == nil || p.info.Chief == nil {
		return
	}
	e := newEntry("event")
	e.Text, e.Detail = what, detail
	c.addEntry(e)
	if detail != "" {
		what += "\n" + indent(detail)
	}
	c.events = append(c.events, clock()+" "+what)
	if n := len(c.events) - chiefBacklog; n > 0 {
		c.events, c.dropped = c.events[n:], c.dropped+n
	}
	switch {
	case !notable || !c.liveL() || c.wake != nil:
	case c.busy: // told in the reply after this one
		c.again = true
	default:
		c.wake = time.AfterFunc(chiefWake, func() {
			c.lock()
			defer c.unlock()
			c.wake = nil
			if c.liveL() {
				c.kickL()
			}
		})
	}
}

func (p *Project) tellChief(what, detail string, notable bool) {
	p.m.mu.Lock()
	defer p.m.mu.Unlock()
	p.tellChiefL(what, detail, notable)
}

func clock() string { return time.Now().Format("15:04") }

// chiefPhases are the phases as the chief is told them.
var chiefPhases = map[Phase]string{
	PhasePlan: "Plan", PhaseAgent: "Agent", PhaseReview: "Review", PhaseHuman: "Human", PhaseMuted: "Started (put away)",
	PhaseMerging: "Merging", PhaseMerged: "Done", PhaseClosed: "Not merged",
}

// boardL is the project's open tasks, a line each, as the chief is told them.
func (p *Project) boardL() string {
	var lines []string
	for _, t := range p.byNumberL() {
		if !t.job() && t.info.Schedule == nil && !t.finishedL() {
			lines = append(lines, t.chiefLineL())
		}
	}
	if len(lines) == 0 {
		return "None."
	}
	return strings.Join(lines, "\n")
}

// byNumberL is the project's tasks in the order they were made.
func (p *Project) byNumberL() []*Task {
	tasks := p.taskListL()
	slices.SortFunc(tasks, func(a, b *Task) int {
		x, _ := strconv.Atoi(a.tid)
		y, _ := strconv.Atoi(b.tid)
		return x - y
	})
	return tasks
}

// chiefLineL is the task in a line: where it stands, and what that means.
func (t *Task) chiefLineL() string {
	s := fmt.Sprintf("#%s %q: %s", t.tid, t.info.Title, chiefPhases[t.info.Phase])
	switch {
	case t.workingL():
		s += ", its agent at work"
	case t.info.LimitUntil > 0:
		s += ", waiting for claude's usage limit"
	}
	if (t.info.Phase == PhaseHuman || t.info.Phase == PhaseMuted) && t.info.CommitMessage != "" {
		s += ", ready to merge"
	}
	if len(t.info.WaitFor) > 0 {
		s += ", waits for #" + strings.Join(t.info.WaitFor, ", #")
	}
	if t.info.ByChief {
		s += ", started by you"
	}
	return s
}

// --- the user ---

// Say is a message of the user's to the chief, typed or spoken.
func (c *Chief) Say(text string) error {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	c.lock()
	defer c.unlock()
	c.startL()
	e := newEntry("user")
	e.Text = text
	c.addEntry(e)
	c.heard = append(c.heard, text)
	c.kickL()
	return nil
}

// Take hands a dashboard in voice mode the next part to speak, which is said
// from then on: it goes into the log.
func (c *Chief) Take() *sayPart {
	c.lock()
	defer c.unlock()
	if len(c.unsaid) == 0 {
		return nil
	}
	part := c.unsaid[0]
	c.unsaid = c.unsaid[1:]
	c.said = part
	e := newEntry("text")
	e.ID, e.Text = part.ID, part.Text
	c.addEntry(e)
	c.publishL()
	return &part
}

// Cut is the user speaking over the part being spoken: what they heard of it
// is all they did, which its log entry says and the chief is told.
func (c *Chief) Cut(id, heard string) {
	c.lock()
	defer c.unlock()
	part := c.said
	if part.ID != id || id == "" {
		return
	}
	c.said = sayPart{}
	heard = strings.TrimSpace(heard)
	e := newEntry("text")
	e.ID, e.Text, e.Cut, e.Heard = part.ID, part.Text, true, heard
	c.updateEntry(e)
	if heard == "" {
		c.events = append(c.events, clock()+fmt.Sprintf(" The user spoke over you before hearing a word of %q.", part.Text))
	} else {
		c.events = append(c.events, clock()+fmt.Sprintf(" The user spoke over you: of %q they heard only %q.", part.Text, heard))
	}
}

// Update sets the model and effort the chief runs on, from its next reply.
func (c *Chief) Update(partial map[string]any) {
	c.lock()
	defer c.unlock()
	info := c.startL()
	if model, ok := partial["model"].(string); ok && model != "" {
		info.Model = model
	}
	if effort, ok := partial["effort"].(string); ok && effort != "" {
		info.Effort = effort
	}
	c.p.m.saveL()
	c.publishL()
}

// Forget starts the chief's conversation over: what it remembers goes, and
// its log stays.
func (c *Chief) Forget() error {
	c.lock()
	if c.busy {
		c.unlock()
		return errors.New("The chief is busy; try again once it has replied")
	}
	cp := c.proc
	c.proc, c.board, c.retry = nil, "", ""
	info := c.startL()
	info.Started, info.Context = false, 0
	c.p.m.saveL()
	c.noteL("Conversation started over: the chief remembers nothing of what was said before")
	c.publishL()
	c.unlock()
	if cp != nil {
		cp.stop()
	}
	return os.RemoveAll(filepath.Join(c.dir(), "claude"))
}

// sayL passes on what is said to the user: queued for a dashboard to speak
// while one is in voice mode, and into the log otherwise.
func (c *Chief) sayL(texts []string, tps bool) {
	if len(texts) == 0 {
		return
	}
	if c.voices == 0 {
		c.writeL(texts)
		return
	}
	for _, text := range texts {
		c.unsaid = append(c.unsaid, sayPart{ID: newUUID(), Text: text, TPS: tps})
	}
	c.publishL()
}

// writeL puts what is said in the log, as one message.
func (c *Chief) writeL(texts []string) {
	e := newEntry("text")
	e.Text = strings.Join(texts, "\n\n")
	c.addEntry(e)
}

// --- asking it ---

// askChief is how the chief is asked for a reply: its claude, in the daemon.
var askChief = (*Chief).askClaude

// kickL has the chief reply to what it has been told, now or right after the
// reply under way.
func (c *Chief) kickL() {
	if c.wake != nil {
		c.wake.Stop()
		c.wake = nil
	}
	if c.busy {
		c.again = true
		return
	}
	c.busy = true
	c.publishL()
	go c.run()
}

// run asks for replies until nothing more is wanted, then compacts the
// conversation if it has grown past chiefCompactAt.
func (c *Chief) run() {
	defer c.p.m.work()()
	for {
		c.lock()
		msg := c.messageL()
		c.again = false
		c.unlock()
		reply, err := askChief(c, msg)
		follow := c.handle(msg, reply, err)
		c.lock()
		if follow {
			c.chain++
		}
		if c.again || follow && c.chain <= chiefChain {
			c.unlock()
			continue
		}
		info := c.startL()
		compact := c.proc != nil && info.Context > chiefCompactAt
		c.unlock()
		if compact {
			c.compact()
		}
		c.lock()
		if c.again {
			c.unlock()
			continue
		}
		c.busy, c.chain = false, 0
		c.publishL()
		c.unlock()
		return
	}
}

// messageL is what the chief is told next, taken from what waits for it: the
// open tasks where they changed, what happened, how its commands went, what
// it said that was not heard (which is dropped now), and the user's words.
func (c *Chief) messageL() string {
	var b strings.Builder
	section := func(title, body string) {
		if body != "" {
			fmt.Fprintf(&b, "%s:\n%s\n\n", title, body)
		}
	}
	if c.retry != "" {
		section("Your last message went unanswered (it failed), so here it is again", c.retry)
		c.retry = ""
	}
	if board := c.p.boardL(); board != c.board {
		c.board = board
		section("Open tasks", board)
	}
	events := c.events
	if c.dropped > 0 {
		events = append([]string{fmt.Sprintf("(%d earlier ones left out)", c.dropped)}, events...)
	}
	section("What happened", bullets(events))
	section("Your commands", bullets(c.results))
	var unsaid []string
	kept := c.unsaid[:0]
	for _, part := range c.unsaid {
		if part.TPS {
			kept = append(kept, part)
		} else {
			unsaid = append(unsaid, part.Text)
		}
	}
	c.unsaid = kept
	section("Not said yet, and dropped now (say again what still matters)", bullets(unsaid))
	if len(c.heard) > 0 {
		c.chain = 0
		section("The user says", strings.Join(c.heard, "\n\n"))
	} else {
		b.WriteString("(No word from the user: this is about what happened.)\n")
	}
	c.events, c.dropped, c.results, c.heard = nil, 0, nil, nil
	c.publishL()
	return strings.TrimSpace(b.String())
}

func bullets(lines []string) string {
	if len(lines) == 0 {
		return ""
	}
	return "- " + strings.Join(lines, "\n- ")
}

// handle carries out a reply, and says whether the chief wants another one
// now: what it asked to read, or a command that failed, is for it to act on.
func (c *Chief) handle(msg string, reply chiefReply, err error) (follow bool) {
	if err != nil {
		c.lock()
		c.retry = msg
		c.noteL("The chief could not reply: " + err.Error())
		if c.voices > 0 {
			c.sayL([]string{"Sorry, I could not reply: " + oneLine(err.Error(), 100)}, true)
		}
		c.unlock()
		return false
	}
	c.lock()
	c.usedAt = time.Now()
	var say []string
	for _, s := range reply.Say {
		if s = strings.TrimSpace(s); s != "" {
			say = append(say, s)
		}
	}
	c.sayL(say, false)
	c.unlock()
	for _, cmd := range reply.Commands {
		result, failed := c.do(cmd)
		c.lock()
		c.results = append(c.results, result)
		c.unlock()
		follow = follow || failed || cmd.Cmd == "read" || cmd.Cmd == "list"
	}
	return follow
}

// do carries out one command, logs it, and says how it went.
func (c *Chief) do(cmd chiefCommand) (result string, failed bool) {
	out, err := c.exec(cmd)
	if err != nil {
		out, failed = err.Error(), true
		result = cmd.Cmd + " failed: " + out
	} else {
		result = cmd.Cmd + ": " + out
	}
	e := newEntry("tool")
	e.Name, e.Error = cmd.Cmd, failed
	if cmd.Task != "" {
		e.Text = "#" + cmd.Task
	} else {
		e.Text = cmp.Or(cmd.Title, cmd.Search, cmd.Phase)
	}
	fields := map[string]any{}
	for k, v := range map[string]string{"task": cmd.Task, "title": cmd.Title, "text": cmd.Text, "phase": cmd.Phase, "search": cmd.Search} {
		if v != "" {
			fields[k] = v
		}
	}
	e.Req = reqFields(fields)
	e.Res, e.ResDetail = oneLine(out, 140), strings.TrimSpace(out)
	c.lock()
	c.addEntry(e)
	c.unlock()
	return result, failed
}

func (c *Chief) exec(cmd chiefCommand) (string, error) {
	p := c.p
	var t *Task
	if cmd.Cmd != "start" && cmd.Cmd != "list" {
		var err error
		if t, err = p.m.task(p.pid, strings.TrimPrefix(cmd.Task, "#")); err != nil || t.job() {
			return "", fmt.Errorf("there is no task #%s", cmd.Task)
		}
	}
	switch cmd.Cmd {
	case "start":
		return c.start(cmd.Title, cmd.Text)
	case "message":
		if strings.TrimSpace(cmd.Text) == "" {
			return "", errors.New("the message is empty")
		}
		to, err := t.workable()
		if err == nil {
			err = to.SendChat(cmd.Text)
		}
		if err != nil {
			return "", err
		}
		if to != t {
			return fmt.Sprintf("#%s was done, so its agent carries on in a follow-up task, #%s", t.tid, to.tid), nil
		}
		return "sent to #" + t.tid, nil
	case "read":
		return t.chiefRead(), nil
	case "list":
		return p.chiefList(cmd.Phase, cmd.Search), nil
	case "merge":
		return c.merge(t)
	case "stop":
		return "stopped #" + t.tid, t.StopAgent()
	}
	return "", fmt.Errorf("there is no command %q", cmd.Cmd)
}

// chiefTaskNote ends the instructions of a task the chief starts.
const chiefTaskNote = "(Started by the project's chief on the user's behalf. Where this asks a question, answer it in the message you end your turn on: the chief passes that on to the user, by voice.)"

// start makes a task and sends its agent in, the instructions its plan. It
// finishes by itself where the agent ends on done (see onTurnEnd).
func (c *Chief) start(title, text string) (string, error) {
	title, text = strings.TrimSpace(title), strings.TrimSpace(text)
	if title == "" || text == "" {
		return "", errors.New("a task needs a title and instructions")
	}
	p := c.p
	tid, err := p.CreateTask(map[string]any{"title": title})
	if err != nil {
		return "", err
	}
	t, err := p.m.task(p.pid, tid)
	if err != nil {
		return "", err
	}
	t.lock()
	t.info.ByChief = true
	t.unlock()
	if err := t.Assign("agent", text+"\n\n"+chiefTaskNote); err != nil {
		return "", err
	}
	e := newEntry("task")
	e.Task = &TaskLink{Pid: p.pid, Tid: tid, Title: title, Project: p.info.Name}
	c.addEntry(e)
	return "started #" + tid, nil
}

// merge merges the task as its agent would have it, which is only for work
// that waits for the user, ready to merge: never what an agent is still at.
// That the user asked for it is the chief's to be sure of (see chiefPrompt).
func (c *Chief) merge(t *Task) (string, error) {
	t.lock()
	phase, message := t.info.Phase, t.info.CommitMessage
	t.unlock()
	switch {
	case phase != PhaseHuman && phase != PhaseMuted:
		return "", fmt.Errorf("#%s is in %s, not waiting for the user", t.tid, chiefPhases[phase])
	case message == "":
		return "", fmt.Errorf("#%s has no work ready to merge: its agent wrote no commit message", t.tid)
	}
	if err := t.MoveTo(PhaseMerging); err != nil { // a task put away is parked, and brought back first
		return "", err
	}
	return "#" + t.tid + " is being merged, as: " + oneLine(message, 200), nil
}

// chiefRead is the task as the chief reads it: where it stands, what it is
// about, and the latest of its conversation.
func (t *Task) chiefRead() string {
	t.lock()
	var b strings.Builder
	b.WriteString(t.chiefLineL() + "\n")
	if desc := strings.TrimSpace(t.info.Description); desc != "" {
		fmt.Fprintf(&b, "Instructions:\n%s\n", indent(head(desc, 1500)))
	}
	if t.info.CommitMessage != "" {
		fmt.Fprintf(&b, "Commit message:\n%s\n", indent(t.info.CommitMessage))
	}
	t.unlock()
	var latest []string
	size := 0
	entries := t.readChat()
	for i := len(entries) - 1; i >= 0 && size < 4000; i-- {
		var e ChatEntry
		if raw, ok := entries[i].V.(json.RawMessage); ok {
			_ = json.Unmarshal(raw, &e)
		}
		who := map[string]string{"user": "User", "text": "Agent", "note": "TPS"}[e.K]
		if who == "" || strings.TrimSpace(e.Text) == "" {
			continue
		}
		line := who + ": " + head(strings.TrimSpace(e.Text), 1500)
		size += len(line)
		latest = append(latest, line)
	}
	if len(latest) > 0 {
		slices.Reverse(latest)
		fmt.Fprintf(&b, "The latest of its conversation:\n%s", indent(strings.Join(latest, "\n")))
	}
	return strings.TrimSpace(b.String())
}

// chiefList is the project's tasks, newest first, as the chief asked for them.
func (p *Project) chiefList(phase, search string) string {
	p.m.mu.Lock()
	defer p.m.mu.Unlock()
	search = strings.ToLower(strings.TrimSpace(search))
	var found []*Task
	for _, t := range p.tasks {
		in := t.info.Phase
		switch {
		case t.job() || t.info.Schedule != nil:
			continue
		case phase == "open" && t.finishedL(),
			phase == "done" && in != PhaseMerged,
			phase == "closed" && in != PhaseClosed,
			phase != "" && phase != "open" && phase != "done" && phase != "closed" && string(in) != phase:
			continue
		}
		text := strings.ToLower(t.info.Title + "\n" + t.info.Description + "\n" + t.info.CommitMessage)
		if search == "" || strings.Contains(text, search) {
			found = append(found, t)
		}
	}
	if len(found) == 0 {
		return "no such tasks"
	}
	slices.SortFunc(found, func(a, b *Task) int { return cmp.Compare(b.info.PhaseAt, a.info.PhaseAt) })
	var lines []string
	for _, t := range found[:min(len(found), 25)] {
		lines = append(lines, t.chiefLineL()+", since "+time.UnixMilli(t.info.PhaseAt).Format("Jan 2 15:04"))
	}
	if len(found) > 25 {
		lines = append(lines, fmt.Sprintf("(and %d more)", len(found)-25))
	}
	return "\n" + strings.Join(lines, "\n")
}

// --- its claude ---

// askClaude has the chief's claude reply to a message, starting it on the way
// where it is not running.
func (c *Chief) askClaude(msg string) (chiefReply, error) {
	var reply chiefReply
	cp, err := c.ensureProc()
	if err != nil {
		return reply, err
	}
	r, err := cp.turn(msg)
	c.lock()
	defer c.unlock()
	if err != nil {
		if c.proc == cp {
			c.proc = nil
		}
		go cp.stop()
		return reply, err
	}
	info := c.startL()
	info.Started = true
	info.Spent = math.Round((info.Spent+r.cost)*10000) / 10000
	if r.context > 0 {
		info.Context = r.context
	}
	c.p.m.saveL()
	c.publishL()
	if r.err != "" {
		if authGone(r.err) {
			go c.p.m.loginExpired()
		}
		return reply, errors.New(r.err)
	}
	if err := json.Unmarshal(r.output, &reply); err != nil {
		return reply, fmt.Errorf("its reply could not be read: %w", err)
	}
	return reply, nil
}

// ensureProc is the chief's claude, started anew where it runs on another
// model or effort than the chief is set to now.
func (c *Chief) ensureProc() (*chiefProc, error) {
	c.lock()
	cp, want := c.proc, c.mindL()
	if cp != nil && cp.mind == want {
		c.unlock()
		return cp, nil
	}
	c.proc = nil
	resume := c.startL().Started
	system := chiefPrompt(c.p.info.Name)
	c.unlock()
	if cp != nil {
		cp.stop()
	}
	cp, err := startChiefProc(c.dir(), system, want, resume)
	if err != nil {
		return nil, err
	}
	c.lock()
	c.proc = cp
	c.unlock()
	return cp, nil
}

// compact has claude sum the conversation up, the latest of it kept as it was.
func (c *Chief) compact() {
	c.lock()
	cp := c.proc
	c.unlock()
	r, err := cp.turn("/compact " + chiefCompactNote)
	c.lock()
	defer c.unlock()
	if err != nil {
		c.noteL("Compacting the chief's conversation failed: " + err.Error())
		return
	}
	info := c.startL()
	info.Context = r.context
	info.Spent = math.Round((info.Spent+r.cost)*10000) / 10000
	c.board = "" // the open tasks are told again, rather than left to the summary
	c.p.m.saveL()
	c.publishL()
}

const chiefCompactNote = "Keep what the user wants of each open task and what they asked you to do or keep an eye on, decisions and preferences they stated, and the gist of finished tasks in a line each. Drop the details of what is done."

// stopIdleL stops the chief's claude once it has had nothing to do for a
// while, nobody speaking with it (see sweep).
func (c *Chief) stopIdleL() {
	if c.proc != nil && !c.busy && c.voices == 0 && time.Since(c.usedAt) > chiefIdle {
		go c.proc.stop()
		c.proc = nil
	}
}

// stopL stops the chief's claude, for good or until it is next asked something.
func (c *Chief) stopL() {
	if c.proc != nil {
		go c.proc.stop()
		c.proc = nil
	}
}

// chiefProc is the chief's claude: one `claude -p` on the host, talking
// stream-json, with no tools but the one --json-schema gives it.
type chiefProc struct {
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	mind    mind
	results chan chiefResult
	exited  chan struct{}
	stderr  tailBuffer
	total   float64 // claude's running total of what it spent, as of its last result
	context int64   // tokens its last request sent, or a compaction brought it down to
}

// chiefResult is how a turn of the chief's claude ended.
type chiefResult struct {
	output  json.RawMessage // the reply, per chiefSchema
	err     string          // why the turn failed
	cost    float64         // USD it took
	context int64
}

func startChiefProc(dir, system string, m mind, resume bool) (*chiefProc, error) {
	if _, err := ensureToolbox(); err != nil {
		return nil, err
	}
	config := filepath.Join(dir, "claude")
	if err := os.MkdirAll(config, 0o700); err != nil {
		return nil, err
	}
	args := []string{"-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose",
		"--system-prompt", system, "--tools", "", "--json-schema", chiefSchema,
		"--strict-mcp-config", "--mcp-config", `{"mcpServers":{}}`}
	if m.model != DefaultModel {
		args = append(args, "--model", m.model)
	}
	if m.effort != DefaultModel {
		args = append(args, "--effort", m.effort)
	}
	cp := &chiefProc{mind: m, results: make(chan chiefResult, 1), exited: make(chan struct{})}
	if resume {
		args = append(args, "--continue")
		cp.total = resumedCost(config) // what claude's running total starts from
	}
	cp.cmd = exec.Command(claudeBin(), args...)
	cp.cmd.Dir = dir
	// Its own config dir, where its conversation is kept, and the host's
	// login beside it, as a task's agent has them (see claudeMounts).
	cp.cmd.Env = append(os.Environ(), "CLAUDE_CONFIG_DIR="+config, "CLAUDE_SECURESTORAGE_CONFIG_DIR="+authDir(),
		"DISABLE_AUTOUPDATER=1", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1")
	cp.cmd.Stderr = &cp.stderr
	var err error
	if cp.stdin, err = cp.cmd.StdinPipe(); err != nil {
		return nil, err
	}
	stdout, err := cp.cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cp.cmd.Start(); err != nil {
		return nil, err
	}
	go cp.read(stdout)
	return cp, nil
}

func (cp *chiefProc) read(stdout io.Reader) {
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	for sc.Scan() {
		var ev struct {
			Type    string `json:"type"`
			Subtype string `json:"subtype"`
			Message *struct {
				Usage *usage `json:"usage"`
			} `json:"message"`
			IsError     bool            `json:"is_error"`
			Result      string          `json:"result"`
			Output      json.RawMessage `json:"structured_output"`
			Total       *float64        `json:"total_cost_usd"`
			CompactMeta *compactMeta    `json:"compact_metadata"`
		}
		if json.Unmarshal(sc.Bytes(), &ev) != nil {
			continue
		}
		switch {
		case ev.Type == "assistant" && ev.Message != nil && ev.Message.Usage != nil:
			if n := ev.Message.Usage.context(); n > 0 {
				cp.context = n
			}
		case ev.Type == "system" && ev.Subtype == "compact_boundary" && ev.CompactMeta != nil:
			cp.context = ev.CompactMeta.Post
		case ev.Type == "result":
			r := chiefResult{output: ev.Output, context: cp.context}
			if ev.Total != nil {
				r.cost = max(0, *ev.Total-cp.total)
				cp.total = *ev.Total
			}
			if ev.IsError {
				r.err = cmp.Or(strings.TrimSpace(ev.Result), strings.ReplaceAll(ev.Subtype, "_", " "), "it failed")
			}
			select {
			case cp.results <- r:
			default: // a result nobody waits for, the turn having timed out
			}
		}
	}
	_ = cp.cmd.Wait()
	close(cp.exited)
}

// turn gives claude a message and waits for the turn it starts to end.
func (cp *chiefProc) turn(text string) (chiefResult, error) {
	select {
	case <-cp.results: // what a turn that timed out left
	default:
	}
	raw, _ := json.Marshal(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": []map[string]any{{"type": "text", "text": text}}}})
	if _, err := cp.stdin.Write(append(raw, '\n')); err != nil {
		return chiefResult{}, fmt.Errorf("claude is gone: %s", cmp.Or(cp.stderr.String(), err.Error()))
	}
	select {
	case r := <-cp.results:
		return r, nil
	case <-cp.exited:
		return chiefResult{}, fmt.Errorf("claude exited: %s", cmp.Or(cp.stderr.String(), "it said nothing"))
	case <-time.After(chiefTimeout):
		return chiefResult{}, errors.New("claude took too long to reply")
	}
}

// stop ends claude: its input closed, which it exits on, and killed if it does not.
func (cp *chiefProc) stop() {
	_ = cp.stdin.Close()
	select {
	case <-cp.exited:
	case <-time.After(5 * time.Second):
		_ = cp.cmd.Process.Kill()
	}
}

// tailBuffer keeps the last few kilobytes written to it.
type tailBuffer struct {
	mu sync.Mutex
	s  string
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.s += string(p)
	if len(b.s) > 4000 {
		b.s = b.s[len(b.s)-4000:]
	}
	return len(p), nil
}

func (b *tailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.TrimSpace(b.s)
}
