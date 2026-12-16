package daemon

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// An agent may ask for OpenRouter spending with '/tps/guest-tool openrouter
// <usd> <reason>': to reach models its own agent does not offer, or to test something
// that calls an LLM API. What it gets is the task's key, made on this host's
// OpenRouter account with the management key the user set for the host at the
// first request, so the agent keeps the one key it has. A request names how
// much the key should have left to spend, and its limit is raised by what it
// lacks of that: nothing, where the agent merely asks for the key again. The
// task's OpenRouter budget is how much may be handed out so without asking; a
// raise beyond it waits for the user, who is shown the reason and may raise
// the budget or turn the request down.
//
// The tool asks with a request of the kind "openrouter" (see requests.go),
// whose body is an orRequest; one at a time is taken up.

type orRequest struct {
	Amount float64 `json:"amount"`
	Reason string  `json:"reason"`
}

// orAnswer is the answer to such a request: a key and its limit, or why there is none.
type orAnswer struct {
	Key   string  `json:"key,omitempty"`
	Limit float64 `json:"limit,omitempty"`
	Error string  `json:"error,omitempty"`
}

// setOpenRouterKey sets the management key this host's agent keys are made
// with; empty takes it away.
func (m *Manager) setOpenRouterKey(key string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if key = strings.TrimSpace(key); key != m.orKey {
		m.orKey, m.dictKey = key, "" // that key is of the account the old one manages
	}
	m.saveL()
	m.hub.Set([]string{"openrouter"}, m.orKey != "")
}

var openRouterClient = &http.Client{Timeout: 30 * time.Second}

// orKey is a task's OpenRouter key: Hash is what OpenRouter's API names it by,
// and Limit the USD of spending it allows.
type orKey struct {
	Key   string  `json:"key"`
	Hash  string  `json:"hash"`
	Limit float64 `json:"limit"`
}

// openRouterKey makes a key limited to spending limit USD, or, given the hash
// of one made before, sets that one's limit; and returns the key and its hash
// (the key itself only when it was made).
func openRouterKey(mgmtKey, hash, name string, limit float64) (key, keyHash string, err error) {
	method, path, fields := "POST", "", map[string]any{"name": name, "limit": limit}
	if hash != "" {
		method, path, fields = "PATCH", "/"+hash, map[string]any{"limit": limit}
	}
	var out struct {
		Key  string `json:"key"`
		Data struct {
			Hash string `json:"hash"`
		} `json:"data"`
	}
	if err := openRouterAPI(mgmtKey, method, "/keys"+path, fields, &out); err != nil {
		return "", "", err
	}
	if hash == "" && (out.Key == "" || out.Data.Hash == "") {
		return "", "", errors.New("OpenRouter answered without a key")
	}
	return out.Key, cmp.Or(hash, out.Data.Hash), nil
}

// openRouterLeft is what the key of that hash has left to spend.
func openRouterLeft(mgmtKey, hash string) (float64, error) {
	var out struct {
		Data struct {
			Left float64 `json:"limit_remaining"`
		} `json:"data"`
	}
	err := openRouterAPI(mgmtKey, "GET", "/keys/"+hash, nil, &out)
	return out.Data.Left, err
}

// openRouterAPI calls OpenRouter's API at path, under /api/v1, with key, with
// fields as the body unless nil, and decodes the answer into out, or puts it
// there as it is where out is a *[]byte.
func openRouterAPI(key, method, path string, fields map[string]any, out any) error {
	var body io.Reader
	if fields != nil {
		data, _ := json.Marshal(fields)
		body = bytes.NewReader(data)
	}
	req, _ := http.NewRequest(method, "https://openrouter.ai/api/v1"+path, body)
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := openRouterClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode/100 != 2 {
		var e struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(data, &e)
		return fmt.Errorf("OpenRouter answered %s %s", resp.Status, e.Error.Message)
	}
	if raw, ok := out.(*[]byte); ok {
		*raw = data
		return nil
	}
	return json.Unmarshal(data, out)
}

// orRoomL is what is left of the task's OpenRouter budget.
func (t *Task) orRoomL() float64 {
	if t.info.ORBudget == nil {
		return -t.info.ORGranted
	}
	return *t.info.ORBudget - t.info.ORGranted
}

// checkORRequestL takes up a request the tool left that nothing is answering
// yet (see takeORRequest).
func (t *Task) checkORRequestL() {
	if t.orBusy || t.info.ORAsk > 0 {
		return
	}
	reqs := readRequests(t.servicesDir(), "openrouter", false)
	if len(reqs) == 0 {
		return
	}
	var req orRequest
	err := json.Unmarshal(reqs[0].Body, &req)
	switch {
	case err != nil || req.Amount <= 0 || req.Reason == "":
		t.answerOR(orAnswer{Error: "the request names no amount of USD, or no reason"})
	case t.p.m.orKey == "":
		t.note("The agent asked for OpenRouter access, which this host has no management key for")
		t.answerOR(orAnswer{Error: "this host has no OpenRouter management key, so TPS cannot make keys here"})
	default:
		t.orBusy = true
		go t.takeORRequest(req)
	}
}

// takeORRequest answers a request for a key with req.Amount USD left to
// spend: with the key as it is, where it has that left; with its limit raised
// by what it lacks, where the budget has room for that; and otherwise with the
// question for the user.
func (t *Task) takeORRequest(req orRequest) {
	t.lock()
	mgmtKey, k := t.p.m.orKey, t.info.ORKey
	t.unlock()
	var err error
	left := 0.0
	if k != nil {
		left, err = openRouterLeft(mgmtKey, k.Hash)
	}
	raise := math.Ceil((req.Amount-left)*100) / 100 // in whole cents
	t.lock()
	defer t.unlock()
	switch {
	case err != nil:
		t.noteErr("Reading what the OpenRouter key has left failed", err)
		t.answerOR(orAnswer{Error: err.Error()})
	case raise <= 0:
		t.answerOR(orAnswer{Key: k.Key, Limit: k.Limit})
	case raise > t.orRoomL()+0.005 && t.info.Scheduled != "":
		t.note(fmt.Sprintf("The agent asked for $%g more of OpenRouter spending, more than this scheduled run's OpenRouter budget has left; refused, nobody being there to raise it", raise))
		t.answerOR(orAnswer{Error: "that is more than this scheduled run's OpenRouter budget has left, and nobody is there to raise it"})
	case raise > t.orRoomL()+0.005:
		t.note(fmt.Sprintf("The agent asks for $%g more of OpenRouter spending, more than the task's OpenRouter budget has left", raise))
		t.info.ORAsk, t.info.ORReason = raise, req.Reason
		t.p.m.saveL()
		t.publishL()
		t.tellChiefL(fmt.Sprintf("its agent asks the user for $%g more OpenRouter budget, for:", raise), req.Reason, true)
	default:
		go t.grantOpenRouter(raise) // keeps orBusy
		return
	}
	t.orBusy = false
}

// answerOR answers the request taken up: the oldest one standing.
func (t *Task) answerOR(a orAnswer) {
	if reqs := readRequests(t.servicesDir(), "openrouter", false); len(reqs) > 0 {
		_ = answerRequest(t.servicesDir(), reqs[0].ID, a)
	}
}

// GrantOpenRouter is the user raising the OpenRouter budget to what the
// request waiting for them needs, or more.
func (t *Task) GrantOpenRouter(budget any) error {
	t.lock()
	amount := t.info.ORAsk
	if amount == 0 {
		t.unlock()
		return errors.New("The agent's request has been answered already")
	}
	t.info.ORBudget = parseBudget(budget)
	if room := t.orRoomL(); amount > room+0.005 {
		t.unlock()
		return fmt.Errorf("That OpenRouter budget leaves $%.2f for a request of $%g", max(room, 0), amount)
	}
	t.info.ORAsk, t.info.ORReason = 0, ""
	t.orBusy = true
	t.p.m.saveL()
	t.publishL()
	t.unlock()
	go t.grantOpenRouter(amount)
	return nil
}

// RejectOpenRouter is the user turning the request down.
func (t *Task) RejectOpenRouter() error {
	t.lock()
	defer t.unlock()
	if t.info.ORAsk == 0 {
		return errors.New("The agent's request has been answered already")
	}
	t.info.ORAsk, t.info.ORReason = 0, ""
	t.p.m.saveL()
	t.publishL()
	t.answerOR(orAnswer{Error: "the user turned the request down"})
	t.note("OpenRouter request rejected")
	return nil
}

// grantOpenRouter raises the task's key's limit by amount, or makes the key
// when there is none yet.
func (t *Task) grantOpenRouter(amount float64) {
	t.lock()
	mgmtKey := t.p.m.orKey
	name := fmt.Sprintf("TPS %s: %s", t.p.info.Name, oneLine(t.info.Title, 40))
	k := orKey{Limit: amount}
	if t.info.ORKey != nil {
		k = *t.info.ORKey
		k.Limit += amount
	}
	t.unlock()
	key, hash, err := openRouterKey(mgmtKey, k.Hash, name, k.Limit)
	k.Key, k.Hash = cmp.Or(key, k.Key), hash
	t.lock()
	defer t.unlock()
	t.orBusy = false
	if err != nil {
		t.noteErr("Making or raising the OpenRouter key failed", err)
		t.answerOR(orAnswer{Error: err.Error()})
		return
	}
	t.info.ORKey = &k
	t.info.ORGranted += amount
	t.p.m.saveL()
	t.publishL()
	t.answerOR(orAnswer{Key: k.Key, Limit: k.Limit})
	t.note(fmt.Sprintf("The agent's OpenRouter key allows $%g more, $%g in all", amount, k.Limit))
}

// openRouter is the tool's side: ask for a key and wait for the answer. A
// request already standing is waited for rather than made again, so running
// the same command after a wait ran out picks up where it left off.
func (st *guestTool) openRouter(args []string) int {
	if len(args) != 2 || strings.TrimSpace(args[1]) == "" {
		return st.fail(errors.New("openrouter: how many USD of spending should the key allow, and what for?"))
	}
	amount, err := strconv.ParseFloat(args[0], 64)
	if err != nil || amount <= 0 {
		return st.fail(fmt.Errorf("openrouter: '%s' is not an amount of USD", args[0]))
	}
	var id string
	if standing := readRequests(st.root, "openrouter", true); len(standing) > 0 {
		id = standing[0].ID
	} else if id, err = st.put("openrouter", orRequest{amount, strings.TrimSpace(args[1])}); err != nil {
		return st.fail(err)
	}
	for deadline := time.Now().Add(orWait); time.Now().Before(deadline); time.Sleep(500 * time.Millisecond) {
		var a orAnswer
		if !st.answer(id, &a) {
			continue
		}
		st.drop(id)
		if a.Key == "" {
			return st.fail(fmt.Errorf("no key: %s", cmp.Or(a.Error, "the answer could not be read")))
		}
		fmt.Fprintf(os.Stderr, "The task's OpenRouter API key for https://openrouter.ai/api/v1, limited to $%g of spending in all:\n", a.Limit)
		fmt.Println(a.Key)
		return 0
	}
	fmt.Fprintf(os.Stderr, "The user has not answered the request in half an hour: carry on without the key. The request stands, and running the same command later picks the answer up.\n")
	return 124
}

// orWait is how long the tool waits for the user to answer before the agent
// carries on without the key (see BASH_MAX_TIMEOUT_MS in claude.go).
const orWait = 30 * time.Minute
