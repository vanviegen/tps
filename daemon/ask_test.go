package daemon

import (
	"testing"
	"time"
)

// ask-human leaves an ask for the daemon to publish, the newest replacing the
// last; one with buttons waits for the user to press one, and takes the ask
// away then.
func TestAskHuman(t *testing.T) {
	task, _ := testTask(t)
	st := &guestTool{root: task.servicesDir()}
	resetServices(st.root) // makes the dir, as the container's mount is there
	shown := func() humanAsk {
		task.lock()
		defer task.unlock()
		task.syncAskL()
		ask, _ := task.p.m.hub.Get("projects", task.p.pid, "tasks", task.tid, "ask").(humanAsk)
		return ask
	}
	if code := st.askHuman([]string{"Look at *this*"}); code != 0 || shown().Text != "Look at *this*" {
		t.Fatalf("shown: %d, %+v", code, shown())
	}
	if st.askHuman(nil); shown().Text != "" {
		t.Errorf("after withdrawing: %+v", shown())
	}
	if code := st.askHuman([]string{"Review", "--button", "Fine", "--bogus", "x"}); code != 2 || shown().Text != "" {
		t.Errorf("an unknown option: %d, %+v", code, shown())
	}

	done := make(chan int)
	go func() { done <- st.askHuman([]string{"Review", "--button", "Fine", "--button", "Not so"}) }()
	var ask humanAsk
	for deadline := time.Now().Add(5 * time.Second); ask.ID == "" && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		ask = shown()
	}
	if len(ask.Buttons) != 2 {
		t.Fatalf("asked: %+v", ask)
	}
	if task.AnswerAsk(ask.ID, "Something else") == nil {
		t.Error("a button the ask has not was taken")
	}
	if err := task.AnswerAsk(ask.ID, "Not so"); err != nil {
		t.Fatal(err)
	}
	if shown().ID != "" {
		t.Error("an answered ask is still shown")
	}
	if code := <-done; code != 102 {
		t.Errorf("answered: %d", code)
	}
	if exists(task.servicesDir() + "/" + askFile) {
		t.Error("the ask was left behind")
	}

	// A word from the user in the chat dismisses the ask.
	go func() { done <- st.askHuman([]string{"Review again", "--button", "Fine"}) }()
	for deadline := time.Now().Add(5 * time.Second); shown().ID == "" && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
	}
	task.lock()
	task.dismissAskL()
	task.unlock()
	if shown().ID != "" {
		t.Error("a dismissed ask is still shown")
	}
	if code := <-done; code != 1 {
		t.Errorf("dismissed: %d", code)
	}

	st.askHuman([]string{"Gone soon"})
	resetServices(task.servicesDir())
	if shown().ID != "" {
		t.Error("the ask outlived a reset")
	}
}
