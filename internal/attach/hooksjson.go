package attach

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
)

// Claude Code keeps hooks in settings.json as hooks.<Event>, an array of matcher groups, each
// with a "hooks" array of handlers. TIDED owns the handlers whose command is `<tided> agent hook`
// and nothing else in the file.

// isTidedHook reports whether a handler's command runs `tided agent hook`.
func isTidedHook(command string) bool {
	words, simple := splitCommand(command)
	if !simple || len(words) != 3 || words[1] != "agent" || words[2] != "hook" {
		return false
	}
	base := strings.TrimSuffix(strings.ToLower(filepath.Base(strings.ReplaceAll(words[0], `\`, "/"))), ".exe")
	return base == "tided"
}

// hookHandler is one handler of a matcher group.
type hookHandler struct {
	Type    string `json:"type"`
	If      string `json:"if"`
	Command string `json:"command"`
	Timeout int    `json:"timeout"`
}

// hookGroup is the matcher group TIDED adds for an event.
type hookGroup struct {
	Matcher string        `json:"matcher"`
	Hooks   []hookHandler `json:"hooks"`
}

// HookEvents are the Claude Code events the hook answers.
var HookEvents = []string{"PostToolUse", "PostToolUseFailure"}

func tidedHookGroup(bin string) hookGroup {
	cmd := joinCommand([]string{bin, "agent", "hook"})
	return hookGroup{Matcher: "Bash", Hooks: []hookHandler{
		{Type: "command", If: "Bash(curl *)", Command: cmd, Timeout: 10},
		{Type: "command", If: "Bash(wget *)", Command: cmd, Timeout: 10},
	}}
}

// eventArray finds hooks.<event> in doc. ok is false when it is absent.
func eventArray(doc []byte, root int, event string) (open int, ok bool, err error) {
	hooks, found, err := member(doc, root, "hooks")
	if err != nil || !found {
		return 0, false, err
	}
	if doc[hooks.valStart] != '{' {
		return 0, false, leftAlone(`"hooks" is not an object`)
	}
	ev, found, err := member(doc, hooks.valStart, event)
	if err != nil || !found {
		return 0, false, err
	}
	if doc[ev.valStart] != '[' {
		return 0, false, leftAlone(`"hooks.%s" is not an array`, event)
	}
	return ev.valStart, true, nil
}

// removeOneTidedHandler makes one deletion in event's array: the first matcher group whose
// handlers are all TIDED's, whole, or the first handler of TIDED's in a group it shares.
func removeOneTidedHandler(doc []byte, root int, event string) (out []byte, removed bool, err error) {
	arr, ok, err := eventArray(doc, root, event)
	if err != nil || !ok {
		return doc, false, err
	}
	groups, _, err := children(doc, arr)
	if err != nil {
		return nil, false, err
	}
	for gi, g := range groups {
		if doc[g.valStart] != '{' {
			continue
		}
		inner, found, err := member(doc, g.valStart, "hooks")
		if err != nil {
			return nil, false, err
		}
		if !found || doc[inner.valStart] != '[' {
			continue
		}
		handlers, _, err := children(doc, inner.valStart)
		if err != nil {
			return nil, false, err
		}
		own, first := 0, -1
		for hi, h := range handlers {
			var decoded struct {
				Command string `json:"command"`
			}
			if json.Unmarshal(doc[h.valStart:h.end], &decoded) != nil || !isTidedHook(decoded.Command) {
				continue
			}
			if own++; first < 0 {
				first = hi
			}
		}
		switch {
		case own == 0:
			continue
		case own == len(handlers):
			out, err = removeChild(doc, arr, gi) // the whole group is TIDED's
		default:
			out, err = removeChild(doc, inner.valStart, first)
		}
		return out, err == nil, err
	}
	return doc, false, nil
}

// removeTidedHandlers deletes every handler of events that is TIDED's. It returns the document
// after each deletion; the last one is the result.
func removeTidedHandlers(doc []byte, root int, events []string) (steps [][]byte, err error) {
	for _, event := range events {
		for {
			out, removed, err := removeOneTidedHandler(doc, root, event)
			if err != nil {
				return nil, err
			}
			if !removed {
				break
			}
			doc = out
			steps = append(steps, out)
		}
	}
	return steps, nil
}

func last(doc []byte, steps [][]byte) []byte {
	if len(steps) == 0 {
		return doc
	}
	return steps[len(steps)-1]
}

// SetHooks returns doc with TIDED's matcher group first in each event's array and no other
// TIDED handler left, creating "hooks" and the event arrays that are missing. steps holds the
// document after each single replacement, for Diff; it is empty when doc already holds exactly
// that.
func SetHooks(doc []byte, events []string, bin string) (out []byte, steps [][]byte, err error) {
	if len(bytes.TrimSpace(doc)) == 0 {
		doc = []byte("{}\n")
	}
	root, err := checkDocument(doc)
	if err != nil {
		return nil, nil, err
	}
	st := styleOf(doc)
	group := tidedHookGroup(bin)
	if hooksInPlace(doc, events, group) {
		return doc, nil, nil
	}
	steps, err = removeTidedHandlers(doc, root, events)
	if err != nil {
		return nil, nil, err
	}
	out = last(doc, steps)
	for _, event := range events {
		arr, ok, err := eventArray(out, root, event)
		if err != nil {
			return nil, nil, err
		}
		if !ok {
			// SetMember creates what is missing; its own check covers that step.
			out, _, err = SetMember(out, []string{"hooks", event}, []hookGroup{group})
		} else {
			out, err = insertFirst(out, arr, "", group, 2, st)
		}
		if err != nil {
			return nil, nil, err
		}
		steps = append(steps, out)
	}
	if err := verifyHooks(doc, out, events, &group); err != nil {
		return nil, nil, err
	}
	return out, steps, nil
}

// hooksInPlace reports whether each event's first group is exactly TIDED's and no other handler
// of TIDED's is present.
func hooksInPlace(doc []byte, events []string, group hookGroup) bool {
	tree, err := decodeTree(doc)
	if err != nil {
		return false
	}
	want, _ := json.Marshal(group)
	for _, event := range events {
		groups, _ := lookup(tree, []string{"hooks", event})
		list, _ := groups.([]any)
		if len(list) == 0 || countTidedHandlers(list) != len(group.Hooks) {
			return false
		}
		first, _ := json.Marshal(list[0])
		if !sameJSON(first, json.RawMessage(want)) {
			return false
		}
	}
	return true
}

// DeleteHooks returns doc without TIDED's handlers. Arrays and objects that held them stay.
func DeleteHooks(doc []byte, events []string) (out []byte, steps [][]byte, err error) {
	if len(bytes.TrimSpace(doc)) == 0 {
		return doc, nil, nil
	}
	root, err := checkDocument(doc)
	if err != nil {
		return nil, nil, err
	}
	steps, err = removeTidedHandlers(doc, root, events)
	if err != nil {
		return nil, nil, err
	}
	out = last(doc, steps)
	if err := verifyHooks(doc, out, events, nil); err != nil {
		return nil, nil, err
	}
	return out, steps, nil
}

// HasHooks reports whether doc holds a TIDED handler for every one of events.
func HasHooks(doc []byte, events []string) bool {
	tree, err := decodeTree(doc)
	if err != nil {
		return false
	}
	for _, event := range events {
		groups, _ := lookup(tree, []string{"hooks", event})
		if list, _ := groups.([]any); countTidedHandlers(list) == 0 {
			return false
		}
	}
	return true
}

func countTidedHandlers(groups []any) (n int) {
	for _, g := range groups {
		gm, _ := g.(map[string]any)
		handlers, _ := gm["hooks"].([]any)
		for _, h := range handlers {
			hm, _ := h.(map[string]any)
			if cmd, _ := hm["command"].(string); isTidedHook(cmd) {
				n++
			}
		}
	}
	return n
}

// stripTidedHandlers returns the groups without TIDED's handlers, and without a group those
// handlers were all of.
func stripTidedHandlers(groups []any) []any {
	out := []any{}
	for _, g := range groups {
		gm, ok := g.(map[string]any)
		if !ok {
			out = append(out, g)
			continue
		}
		handlers, ok := gm["hooks"].([]any)
		if !ok {
			out = append(out, g)
			continue
		}
		kept := []any{}
		for _, h := range handlers {
			hm, _ := h.(map[string]any)
			if cmd, _ := hm["command"].(string); isTidedHook(cmd) {
				continue
			}
			kept = append(kept, h)
		}
		if len(kept) == len(handlers) {
			out = append(out, g)
			continue
		}
		if len(kept) == 0 {
			continue
		}
		copied := make(map[string]any, len(gm))
		for k, v := range gm {
			copied[k] = v
		}
		copied["hooks"] = kept
		out = append(out, copied)
	}
	return out
}

// verifyHooks proves a hook edit touched TIDED's handlers only: with those taken out of both
// documents, and the containers the installer may have created dropped when empty, they hold the
// same data. When want is set, each event's first group is that group.
func verifyHooks(before, after []byte, events []string, want *hookGroup) error {
	if !json.Valid(after) {
		return leftAlone("the edit would not leave valid JSON")
	}
	a, errA := decodeTree(before)
	b, errB := decodeTree(after)
	if errA != nil || errB != nil {
		return leftAlone("the edit could not be checked")
	}
	if want != nil {
		enc, _ := json.Marshal(want)
		for _, event := range events {
			groups, _ := lookup(b, []string{"hooks", event})
			list, _ := groups.([]any)
			if len(list) == 0 {
				return leftAlone("the hook for %s is missing after the edit", event)
			}
			first, _ := json.Marshal(list[0])
			if !sameJSON(first, json.RawMessage(enc)) {
				return leftAlone("the hook for %s does not hold the entry after the edit", event)
			}
		}
	}
	if !reflect.DeepEqual(withoutTidedHooks(a, events), withoutTidedHooks(b, events)) {
		return leftAlone("the edit would change another entry")
	}
	return nil
}

func withoutTidedHooks(tree any, events []string) any {
	root, ok := tree.(map[string]any)
	if !ok {
		return tree
	}
	hooks, ok := root["hooks"].(map[string]any)
	if !ok {
		return tree
	}
	newHooks := make(map[string]any, len(hooks))
	for k, v := range hooks {
		newHooks[k] = v
	}
	for _, event := range events {
		list, ok := newHooks[event].([]any)
		if !ok {
			continue
		}
		if kept := stripTidedHandlers(list); len(kept) == 0 {
			delete(newHooks, event)
		} else {
			newHooks[event] = kept
		}
	}
	out := make(map[string]any, len(root))
	for k, v := range root {
		out[k] = v
	}
	if len(newHooks) == 0 {
		delete(out, "hooks")
	} else {
		out["hooks"] = newHooks
	}
	return out
}
