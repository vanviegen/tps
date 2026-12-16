package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Asking a human: '/tps/guest-tool ask-human <text> [--button <label>]...
// [--service-name <name> | --service-command <command>]' puts a text in front
// of the user, at the bottom of the task's chat, for a human to look at
// something: visual changes to review, from the agent or a script such as the
// test. It is askFile in the services dir, replacing the one before; the
// daemon reads it on its services tick and publishes it. The tool waits, up to
// askWait, for the button the user presses (the daemon writes it to
// askFile+".answer"), which it prints and exits with the code of (see
// askButtonCode), or for the service it started to end, and then takes the
// ask away. Without buttons or a service it leaves the ask standing, until
// it is replaced or withdrawn by running the tool without arguments. It lasts
// as long as the container does (see resetServices). A chat message from the
// user dismisses it (see dismissAskL): the tool then exits 1, saying so, and
// the agent, whose shell the wait held, has the message right after.

const askFile = ".ask-human"

const askWait = 14 * 24 * time.Hour

// The exit code of the first button, the next one's one more, up to
// askButtonsMax of them: clear of what a service tends to exit with, and of
// 124 for no answer.
const askButtonCode, askButtonsMax = 101, 20

// The service --service-command runs as.
const askService = "ask-human"

type humanAsk struct {
	ID      string   `json:"id"`
	Text    string   `json:"text"`
	Buttons []string `json:"buttons,omitempty"`
}

type askAnswer struct {
	ID     string `json:"id"`
	Button string `json:"button"`
}

func readAsk(dir string) (ask humanAsk, answer askAnswer) {
	_ = json.Unmarshal([]byte(readFile(filepath.Join(dir, askFile))), &ask)
	_ = json.Unmarshal([]byte(readFile(filepath.Join(dir, askFile+".answer"))), &answer)
	return
}

// --- the tool's side ---

func (st *guestTool) askHuman(args []string) int {
	if len(args) == 0 {
		st.withdrawAsk("")
		return 0
	}
	ask := humanAsk{ID: strconv.FormatInt(time.Now().UnixNano(), 36), Text: strings.TrimSpace(args[0])}
	if ask.Text == "" {
		return st.fail(errors.New("ask-human: what is the human to be asked?"))
	}
	var service string
	var argv []string
	for rest := args[1:]; len(rest) > 0; rest = rest[2:] {
		if len(rest) < 2 {
			return st.fail(fmt.Errorf("ask-human: %s takes a value", rest[0]))
		}
		switch rest[0] {
		case "--button":
			ask.Buttons = append(ask.Buttons, rest[1])
		case "--service-name", "--service-command":
			if service != "" {
				return st.fail(errors.New("ask-human: one service at most"))
			}
			if rest[0] == "--service-command" {
				service, argv = askService, []string{rest[1]}
				continue
			}
			if service = rest[1]; strings.TrimSpace(readFile(st.declared(service))) == "" {
				return st.fail(fmt.Errorf("ask-human: Containerfile.dev declares no service '%s'", service))
			}
		default:
			return st.fail(fmt.Errorf("ask-human: unknown option '%s'", rest[0]))
		}
	}
	if len(ask.Buttons) > askButtonsMax {
		return st.fail(fmt.Errorf("ask-human: %d buttons at most", askButtonsMax))
	}
	var dir string
	if service != "" {
		var err error
		if dir, err = st.dir(service); err != nil {
			return st.fail(err)
		}
		if serviceAlive(dir) {
			stopService(dir)
		}
		if err := st.launch(service, argv); err != nil {
			return st.fail(err)
		}
	}
	st.withdrawAsk("")
	data, _ := json.Marshal(ask)
	if err := writeAtomic(filepath.Join(st.root, askFile), data, 0o644); err != nil {
		return st.fail(err)
	}
	if service == "" && len(ask.Buttons) == 0 {
		fmt.Printf("Shown. Run '%s ask-human' to remove it once it is no longer relevant.\n", guestToolPath)
		return 0
	}
	// Interrupted, the tool takes its ask with it: nobody would hear the answer.
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	for deadline := time.Now().Add(askWait); ; time.Sleep(300 * time.Millisecond) {
		select {
		case sig := <-sigs:
			st.withdrawAsk(ask.ID)
			return 128 + int(sig.(syscall.Signal))
		default:
		}
		shown, answer := readAsk(st.root)
		switch {
		case shown.ID != ask.ID:
			fmt.Fprintln(os.Stderr, "The ask was replaced or removed.")
			return 1
		case answer.ID == ask.ID:
			st.withdrawAsk(ask.ID)
			if service != "" && serviceAlive(dir) {
				stopService(dir)
			}
			if answer.Button == "" {
				fmt.Fprintln(os.Stderr, "Dismissed: the user wrote in the chat instead, and their message follows.")
				return 1
			}
			fmt.Println(answer.Button)
			return askButtonCode + slices.Index(ask.Buttons, answer.Button)
		case service != "" && (!serviceAlive(dir) || !time.Now().Before(deadline)):
			st.withdrawAsk(ask.ID)
			return st.wait(dir, service, 0)
		case !time.Now().Before(deadline):
			st.withdrawAsk(ask.ID)
			fmt.Fprintln(os.Stderr, "Nobody answered.")
			return 124
		}
	}
}

// withdrawAsk takes away the ask shown, or with an id, only if it is that one.
func (st *guestTool) withdrawAsk(id string) {
	if shown, _ := readAsk(st.root); id == "" || shown.ID == id {
		os.Remove(filepath.Join(st.root, askFile))
		os.Remove(filepath.Join(st.root, askFile+".answer"))
	}
}

// --- the daemon's side ---

// syncAskL publishes the ask the container puts to the user, if any that is
// not answered yet.
func (t *Task) syncAskL() {
	ask, answer := readAsk(t.servicesDir())
	if ask.ID == "" || answer.ID == ask.ID {
		t.pubL("ask", nil)
		return
	}
	t.pubL("ask", ask)
	if t.askTold != ask.ID {
		t.askTold = ask.ID
		t.tellChiefL("asks the user to look at something in the dashboard:", ask.Text, true)
	}
}

// dismissAskL answers the ask shown, if any, with no button: the user wrote
// in the chat instead, which is the answer.
func (t *Task) dismissAskL() {
	ask, answer := readAsk(t.servicesDir())
	if ask.ID == "" || answer.ID == ask.ID {
		return
	}
	data, _ := json.Marshal(askAnswer{ID: ask.ID})
	if writeAtomic(filepath.Join(t.servicesDir(), askFile+".answer"), data, 0o644) == nil {
		t.syncAskL()
	}
}

// AnswerAsk is the user pressing a button of the ask.
func (t *Task) AnswerAsk(id, button string) error {
	t.lock()
	defer t.unlock()
	ask, answer := readAsk(t.servicesDir())
	if ask.ID != id || answer.ID == id || !slices.Contains(ask.Buttons, button) {
		return errors.New("That has been answered already")
	}
	data, _ := json.Marshal(askAnswer{id, button})
	if err := writeAtomic(filepath.Join(t.servicesDir(), askFile+".answer"), data, 0o644); err != nil {
		return err
	}
	t.syncAskL()
	return nil
}
