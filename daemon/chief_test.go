package daemon

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

// chiefTest is a test task's project with a chief that has been talked to,
// its claude stood in for by reply, which gets every message the chief is sent.
func chiefTest(t *testing.T, reply func(msg string) chiefReply) (*Chief, *Task) {
	t.Helper()
	task, _ := testTask(t)
	task.info.Title = "First"
	p := task.p
	p.info.Tasks = map[string]*TaskInfo{task.tid: task.info}
	p.m.mu.Lock()
	c := p.chiefL()
	c.startL()
	p.m.mu.Unlock()
	old := askChief
	askChief = func(c *Chief, msg string) (chiefReply, error) { return reply(msg), nil }
	t.Cleanup(func() {
		until(t, c, "the chief to be done", func() bool { return !c.busy })
		askChief = old
	})
	return c, task
}

// until waits for cond, which is asked under the manager lock.
func until(t *testing.T, c *Chief, what string, cond func() bool) {
	t.Helper()
	for i := 0; ; i++ {
		c.lock()
		ok := cond()
		c.unlock()
		if ok {
			return
		}
		if i == 100 {
			t.Fatalf("waited in vain for %s", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// chiefLog is the chief's log as its file has it.
func chiefLog(t *testing.T, c *Chief) []ChatEntry {
	t.Helper()
	f, err := os.Open(c.chatFile())
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var log []ChatEntry
	for _, he := range readEntries(f) {
		var e ChatEntry
		if err := json.Unmarshal(he.V.(json.RawMessage), &e); err != nil {
			t.Fatal(err)
		}
		log = append(log, e)
	}
	return log
}

// A message tells the open tasks only where they changed, and what was not
// spoken yet of the chief's own, which it drops: TPS's own parts stay.
func TestChiefMessage(t *testing.T) {
	c, task := chiefTest(t, nil)
	c.lock()
	task.tellChiefL("Agent → Human", "", true)
	c.unsaid = []sayPart{{ID: "a", Text: "Old news."}, {ID: "b", Text: "Sorry, I could not reply.", TPS: true}}
	c.heard = []string{"How is it going?"}
	first := c.messageL()
	second := c.messageL()
	unsaid := c.unsaid
	c.unlock()
	for _, want := range []string{"Open tasks:\n#1 \"First\": Agent\n", `#1 "First": Agent → Human`, "dropped now (say again what still matters):\n- Old news.\n", "The user says:\nHow is it going?"} {
		if !strings.Contains(first, want) {
			t.Errorf("the message lacks %q:\n%s", want, first)
		}
	}
	if strings.Contains(first, "Sorry, I could not reply.") || len(unsaid) != 1 || unsaid[0].ID != "b" {
		t.Errorf("TPS's own part was dropped: %+v\n%s", unsaid, first)
	}
	if second != "(No word from the user: this is about what happened.)" {
		t.Errorf("what was told once was told again:\n%s", second)
	}
}

// A reply's commands are carried out and their results told in the next
// message, which a list asks for by itself; what is said goes into the log
// with nobody in voice mode.
func TestChiefRun(t *testing.T) {
	var msgs []string
	replies := []chiefReply{
		{Say: []string{"Let me look."}, Commands: []chiefCommand{{Cmd: "list", Phase: "open"}, {Cmd: "read", Task: "9"}}},
		{Say: []string{"One task: First."}},
	}
	c, _ := chiefTest(t, func(msg string) chiefReply {
		msgs = append(msgs, msg)
		r := replies[0]
		replies = replies[1:]
		return r
	})
	if err := c.Say("What is going on?"); err != nil {
		t.Fatal(err)
	}
	until(t, c, "the replies", func() bool { return !c.busy })
	if len(msgs) != 2 || !strings.Contains(msgs[1], "Your commands:\n- list: \n#1 \"First\": Agent, since ") || !strings.Contains(msgs[1], "- read failed: there is no task #9") {
		t.Fatalf("messages: %q", msgs)
	}
	var kinds []string
	for _, e := range chiefLog(t, c) {
		kinds = append(kinds, e.K+":"+e.Name+e.Text)
	}
	if got := strings.Join(kinds, " | "); got != "user:What is going on? | text:Let me look. | tool:listopen | tool:read#9 | text:One task: First." {
		t.Errorf("log: %s", got)
	}
}

// In voice mode, what is said waits to be taken a part at a time; a part the
// user spoke over is told to the chief with what they heard of it, and what
// was still waiting when the voice goes is written into the log.
func TestChiefVoice(t *testing.T) {
	var msgs []string
	c, _ := chiefTest(t, func(msg string) chiefReply {
		msgs = append(msgs, msg)
		return chiefReply{Say: []string{"One.", "Two.", "Three."}}
	})
	c.lock()
	c.watchL(voiceTid, 1)
	c.unlock()
	if err := c.Say("Count."); err != nil {
		t.Fatal(err)
	}
	until(t, c, "the reply", func() bool { return !c.busy })
	part := c.Take()
	if part == nil || part.Text != "One." {
		t.Fatalf("took %+v", part)
	}
	c.Cut(part.ID, "On")
	if err := c.Say("Stop."); err != nil {
		t.Fatal(err)
	}
	until(t, c, "the reply", func() bool { return !c.busy })
	if len(msgs) != 2 || !strings.Contains(msgs[1], `of "One." they heard only "On"`) || !strings.Contains(msgs[1], "- Two.\n- Three.") {
		t.Fatalf("messages: %q", msgs)
	}
	c.lock()
	c.watchL(voiceTid, 0)
	c.unlock()
	log := chiefLog(t, c)
	if e := log[1]; e.Text != "One." || !e.Cut || e.Heard != "On" {
		t.Errorf("the part spoken over: %+v", e)
	}
	if e := log[len(log)-1]; e.Text != "One.\n\nTwo.\n\nThree." || c.unsaid != nil {
		t.Errorf("what was left unsaid: %+v", e)
	}
}

// The chief merges only work that waits for the user, ready to merge: never
// what an agent is still at.
func TestChiefMerge(t *testing.T) {
	c, task := chiefTest(t, nil)
	merge := func(want string) {
		t.Helper()
		if _, err := c.exec(chiefCommand{Cmd: "merge", Task: "1"}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("merge: %v, not %q", err, want)
		}
	}
	merge("#1 is in Agent, not waiting for the user")
	if err := task.ensureWorkspace(); err != nil {
		t.Fatal(err)
	}
	writeWork(t, task, "b.txt", "two\n")
	task.lock()
	task.info.Phase = PhaseHuman
	task.unlock()
	merge("its agent wrote no commit message")
	task.lock()
	task.info.CommitMessage = "Add b.txt"
	task.unlock()
	if _, err := c.exec(chiefCommand{Cmd: "merge", Task: "1"}); err != nil {
		t.Fatal(err)
	}
	until(t, c, "the merge", func() bool { return task.info.Phase == PhaseMerged })
	until(t, c, "the chief to hear of it", func() bool { return strings.Contains(strings.Join(c.events, "\n"), `#1 "First": merged, as:`) })
}

// A task the chief started finishes on a done, its answer told to the chief.
func TestChiefTaskDone(t *testing.T) {
	c, task := chiefTest(t, nil)
	task.info.ByChief = true
	if err := task.ensureWorkspace(); err != nil {
		t.Fatal(err)
	}
	task.onTurnEnd(TurnEnd{Text: "It is 42.\n\n[done]: Answered the question."})
	if task.info.Phase != PhaseMerged {
		t.Errorf("the chief's task went %s", task.info.Phase)
	}
	c.lock()
	events := strings.Join(c.events, "\n")
	c.unlock()
	if !strings.Contains(events, "ended its turn, saying:\n    It is 42.") || !strings.Contains(events, "done, with nothing to merge") {
		t.Errorf("events: %s", events)
	}
}
