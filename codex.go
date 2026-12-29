package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// codexProvider reads Codex CLI rollouts:
// <dir>/sessions/YYYY/MM/DD/rollout-<timestamp>-<id>.jsonl
type codexProvider struct {
	dir string

	namesMu   sync.Mutex
	namesSize int64
	namesMod  time.Time
	names     map[string]string

	threadsMu sync.Mutex
	heads     map[string]codexHead // by path: how each rollout starts
	paths     map[string]string    // thread id -> path
	children  map[string][]string  // path -> its subagents' rollouts
}

// codexHead is what a rollout's first line says about where it came from. A
// subagent's names the thread that started it, and a fork's names the thread
// it continues.
type codexHead struct {
	id, parent string
}

// SessionNames reads <dir>/session_index.jsonl, where Codex records thread
// names: one {"id", "thread_name", "updated_at"} line per rename, appended,
// with the latest non-empty name for an id winning. The rollout itself never
// carries the name. The file is re-read only when it changes.
func (p *codexProvider) SessionNames() map[string]string {
	p.namesMu.Lock()
	defer p.namesMu.Unlock()
	path := filepath.Join(p.dir, "session_index.jsonl")
	fi, err := os.Stat(path)
	if err != nil {
		p.names, p.namesSize, p.namesMod = nil, 0, time.Time{}
		return nil
	}
	if p.names != nil && fi.Size() == p.namesSize && fi.ModTime().Equal(p.namesMod) {
		return p.names
	}
	f, err := os.Open(path)
	if err != nil {
		return p.names
	}
	defer f.Close()
	names := map[string]string{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for sc.Scan() {
		var e struct {
			ID         string `json:"id"`
			ThreadName string `json:"thread_name"`
		}
		if json.Unmarshal(sc.Bytes(), &e) != nil || e.ID == "" {
			continue
		}
		if name := strings.TrimSpace(e.ThreadName); name != "" {
			names[e.ID] = name
		}
	}
	p.names, p.namesSize, p.namesMod = names, fi.Size(), fi.ModTime()
	return names
}

func (p *codexProvider) Name() string { return "codex" }
func (p *codexProvider) Root() string { return filepath.Join(p.dir, "sessions") }

func (p *codexProvider) Discover() ([]string, error) {
	var out []string
	err := filepath.WalkDir(p.Root(), func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return filepath.SkipAll
			}
			return nil
		}
		if !d.IsDir() && strings.HasSuffix(path, ".jsonl") {
			out = append(out, path)
		}
		return nil
	})
	return p.link(out), err
}

// link works out which rollouts are subagents of others, and returns the rest:
// a subagent is shown inside the session that started it. One whose parent is
// gone stays a session of its own.
func (p *codexProvider) link(files []string) []string {
	p.threadsMu.Lock()
	defer p.threadsMu.Unlock()
	heads := make(map[string]codexHead, len(files))
	paths := make(map[string]string, len(files))
	for _, f := range files {
		h, ok := p.heads[f]
		if !ok {
			if h, ok = readCodexHead(f); !ok {
				continue // still being created; look again next time
			}
		}
		heads[f] = h
		if h.id != "" {
			paths[h.id] = f
		}
	}
	children := map[string][]string{}
	var out []string
	for _, f := range files {
		// A subagent can start subagents: file them all under the first.
		top := f
		for hops := 0; hops < 16; hops++ {
			up := paths[heads[top].parent]
			if up == "" || up == top {
				break
			}
			top = up
		}
		if top == f || heads[top].parent != "" && paths[heads[top].parent] != "" {
			out = append(out, f)
			continue
		}
		children[top] = append(children[top], f)
	}
	p.heads, p.paths, p.children = heads, paths, children
	return out
}

// subagents lists the rollouts of the subagents a session started.
func (p *codexProvider) subagents(path string) []string {
	p.threadsMu.Lock()
	defer p.threadsMu.Unlock()
	return p.children[path]
}

func readCodexHead(path string) (h codexHead, ok bool) {
	f, err := os.Open(path)
	if err != nil {
		return h, false
	}
	defer f.Close()
	line, err := bufio.NewReaderSize(io.LimitReader(f, 64<<20), 64<<10).ReadBytes('\n')
	if err != nil && !json.Valid(line) {
		return h, false
	}
	var ln codexLine
	var m codexItem
	if json.Unmarshal(line, &ln) != nil {
		return h, true
	}
	if ln.Type != "session_meta" {
		return codexHead{id: ln.ID}, true // legacy: the meta is the line itself
	}
	json.Unmarshal(ln.Payload, &m)
	return codexHead{id: m.ID, parent: m.parent()}, true
}

// Stamp covers the subagents' rollouts too: what they do is part of the
// session.
func (p *codexProvider) Stamp(path string) (string, bool) {
	if _, err := os.Stat(path); err != nil {
		return "", false
	}
	stamp := fileStamp(path)
	for _, f := range p.subagents(path) {
		stamp += ";" + fileStamp(f)
	}
	return stamp, true
}

type codexLine struct {
	Timestamp string          `json:"timestamp"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
	// Legacy rollouts (before the typed envelope) put the session meta on the
	// first line and response items directly on later lines.
	ID string `json:"id"`
	// Position in the thread, which goes on counting in a fork's own file.
	Ordinal int64 `json:"ordinal"`
}

type codexItem struct {
	Type      string          `json:"type"`
	Role      string          `json:"role"`
	Content   json.RawMessage `json:"content"`
	Summary   json.RawMessage `json:"summary"`
	Name      string          `json:"name"`
	Arguments string          `json:"arguments"`
	Input     string          `json:"input"`
	CallID    string          `json:"call_id"`
	Output    json.RawMessage `json:"output"`
	Action    json.RawMessage `json:"action"`
	Message   string          `json:"message"` // event_msg user_message / agent_message
	// session_meta / turn_context
	ID    string `json:"id"`
	Cwd   string `json:"cwd"`
	Model string `json:"model"`
	Git   struct {
		Branch string `json:"branch"`
	} `json:"git"`
	Timestamp string `json:"timestamp"`
	// session_meta of a subagent. Its rollout opens with a copy of the
	// parent's history, up to HistoryStart.
	ParentThread string          `json:"parent_thread_id"`
	Source       json.RawMessage `json:"source"`
	HistoryStart int64           `json:"subagent_history_start_ordinal"`
	// session_meta of a fork, whose rollout holds only what came after it.
	HistoryBase *struct {
		Thread string `json:"thread_id"`
		End    int64  `json:"end_ordinal_exclusive"`
	} `json:"history_base"`
	// event_msg item_completed
	Item *codexDone `json:"item"`
	// event_msg token_count
	Info *struct {
		Total *codexTokens `json:"total_token_usage"`
		Last  *codexTokens `json:"last_token_usage"`
	} `json:"info"`
}

// parent is the thread that started this one as a subagent, or "".
func (it *codexItem) parent() string {
	if it.ParentThread != "" {
		return it.ParentThread
	}
	var src struct {
		Subagent struct {
			Spawn struct {
				Parent string `json:"parent_thread_id"`
			} `json:"thread_spawn"`
		} `json:"subagent"`
	}
	json.Unmarshal(it.Source, &src) // "cli" and other plain strings don't fit
	return src.Subagent.Spawn.Parent
}

// codexDone is something Codex itself did for a tool call. Newer models get
// one tool, exec, that runs JavaScript, and edit files and run commands from
// inside it, so these items are the clean record of what happened. Direct
// calls get one too, under the call's own id.
type codexDone struct {
	Type    string `json:"type"` // FileChange, CommandExecution and others
	ID      string `json:"id"`
	Status  string `json:"status"`
	Changes map[string]struct {
		Type     string `json:"type"` // add, update or delete
		Content  string `json:"content"`
		Diff     string `json:"unified_diff"`
		MovePath string `json:"move_path"`
	} `json:"changes"`
	Stdout   string          `json:"stdout"`
	Stderr   string          `json:"stderr"`
	Command  json.RawMessage `json:"command"`
	Output   string          `json:"aggregated_output"`
	ExitCode *int            `json:"exit_code"`
}

func (d *codexDone) failed() bool {
	return d.Status == "failed" || d.Status == "declined" || d.ExitCode != nil && *d.ExitCode != 0
}

// fileChanges lists what a FileChange item did, in path order.
func (d *codexDone) fileChanges() []FileChange {
	paths := make([]string, 0, len(d.Changes))
	for path := range d.Changes {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	var out []FileChange
	for _, path := range paths {
		c := d.Changes[path]
		switch c.Type {
		case "add":
			out = append(out, FileChange{Path: path, Op: "add", Hunks: []Hunk{{New: strings.TrimSuffix(c.Content, "\n")}}})
		case "delete":
			out = append(out, FileChange{Path: path, Op: "delete"})
		case "update":
			// The diff's hunks have the same shape as apply_patch's.
			patch := parsePatch("*** Begin Patch\n*** Update File: "+path+"\n"+c.Diff+"\n*** End Patch", "")
			if len(patch) == 0 {
				continue
			}
			ch := patch[0]
			ch.Path = path
			if c.MovePath != "" {
				ch.Op, ch.MoveTo = "move", c.MovePath
			}
			out = append(out, ch)
		}
	}
	return out
}

// codexTokens follows the Responses API: input includes cached input and
// cache writes, and output includes reasoning.
type codexTokens struct {
	Input     int64 `json:"input_tokens"`
	Cached    int64 `json:"cached_input_tokens"`
	Written   int64 `json:"cache_write_input_tokens"`
	Output    int64 `json:"output_tokens"`
	Reasoning int64 `json:"reasoning_output_tokens"`
	Total     int64 `json:"total_tokens"`
}

func (c *codexTokens) step(model string) step {
	st := step{model: model}
	st.CacheRead = min(c.Cached, c.Input)
	st.CacheWrite = min(c.Written, c.Input-st.CacheRead)
	st.Input = c.Input - st.CacheRead - st.CacheWrite
	st.Output, st.Reasoning = c.Output, c.Reasoning
	return st
}

func (p *codexProvider) Parse(path string, full bool) (*Transcript, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return p.ParseLines(f, path, full)
}

func (p *codexProvider) ParseLines(f io.Reader, path string, full bool) (*Transcript, error) {
	t, err := p.parseRollout(f, path, full, 0, 0)
	for _, name := range p.subagents(path) {
		b, rerr := readComplete(name)
		if rerr != nil {
			continue
		}
		t.Size += int64(len(b))
		if c, _ := p.parseRollout(bytes.NewReader(b), name, full, 0, 0); c != nil {
			t.addSidechain(c)
		}
	}
	t.finish()
	return t, err
}

// addBase puts the history a fork continues in front of it. Those steps belong
// to the original session, which counts their usage and edits.
func (p *codexProvider) addBase(t *Transcript, thread string, end int64, full bool, depth int) {
	p.threadsMu.Lock()
	path := p.paths[thread]
	p.threadsMu.Unlock()
	if path == "" || end <= 0 || depth >= 8 {
		return
	}
	b, err := readComplete(path)
	if err != nil {
		return
	}
	base, _ := p.parseRollout(bytes.NewReader(b), path, full, end, depth+1)
	for i := range base.Events {
		base.Events[i].inherited = true
	}
	for i := range base.Changes {
		base.Changes[i].inherited = true
		base.Changes[i].Rel = relTo(t.Session.Cwd, base.Changes[i].Path)
	}
	t.insert(0, base)
}

// parseRollout reads one rollout file, without the subagents it started. When
// before is set, lines from that ordinal on are left out.
func (p *codexProvider) parseRollout(f io.Reader, path string, full bool, before int64, depth int) (*Transcript, error) {
	t := &Transcript{Session: &Session{Provider: "codex", Path: path}}
	s := t.Session
	var meta *codexItem              // the file's own, which comes first
	known := map[string]bool{}       // ids of the model's tool calls
	withChanges := map[string]bool{} // and of those whose edits are recorded
	calls := map[string]int{}
	var fallback []Event // event_msg messages, used only if no response items carry text
	fallbackPrompt := ""
	sawItems := false
	var lastTotal codexTokens

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1<<20), 64<<20)
	first := true
	for sc.Scan() {
		var ln codexLine
		if json.Unmarshal(sc.Bytes(), &ln) != nil {
			continue
		}
		var it codexItem
		kind := ln.Type
		if len(ln.Payload) > 0 {
			json.Unmarshal(ln.Payload, &it)
		} else {
			json.Unmarshal(sc.Bytes(), &it)
			switch {
			case first && ln.ID != "":
				kind = "session_meta"
			case it.Type != "":
				kind = "response_item"
			}
		}
		first = false
		if before > 0 && ln.Ordinal >= before {
			break
		}
		if meta != nil && ln.Ordinal < meta.HistoryStart {
			continue // the parent's history, copied into a subagent's rollout
		}
		ts := parseTime(ln.Timestamp)
		if ts.IsZero() {
			ts = parseTime(it.Timestamp)
		}

		switch kind {
		case "session_meta":
			// A rollout that starts with a copy of another thread's history
			// has that thread's meta in it too.
			if meta != nil && it.ID != meta.ID {
				continue
			}
			if meta == nil {
				own := it
				meta = &own
			}
			if it.ID != "" {
				s.ID = it.ID
			}
			if it.Cwd != "" {
				s.Cwd = it.Cwd
			}
			if it.Git.Branch != "" {
				s.Branch = it.Git.Branch
			}
			t.touch(ts)
			continue
		case "turn_context":
			if it.Model != "" {
				s.Model = it.Model
			}
			if it.Cwd != "" && s.Cwd == "" {
				s.Cwd = it.Cwd
			}
			continue
		case "event_msg":
			// Codex reports usage after each model request: the request's own
			// counts and the running total. It can repeat a report (when only
			// the rate limits changed), so one whose total hasn't moved is
			// skipped.
			if it.Type == "token_count" && it.Info != nil && it.Info.Last != nil {
				if tot := it.Info.Total; tot == nil || *tot != lastTotal {
					if tot != nil {
						lastTotal = *tot
					}
					ev := -1
					if full {
						ev = len(t.Events) - 1
					}
					t.addUsage(it.Info.Last.step(s.Model), ev)
				}
				continue
			}
			if it.Type == "item_completed" && it.Item != nil {
				p.addDone(t, it.Item, ts, full, calls, known, withChanges)
				t.touch(ts)
				continue
			}
			if it.Type == "user_message" || it.Type == "agent_message" {
				role := "user"
				if it.Type == "agent_message" {
					role = "assistant"
				}
				text := strings.TrimSpace(it.Message)
				if text != "" && !isCodexNoise(text) {
					if role == "user" && fallbackPrompt == "" {
						fallbackPrompt = oneLine(text, promptChars)
					}
					fallback = append(fallback, Event{Kind: role, Time: ts, Text: text})
				}
			}
			continue
		case "response_item":
		default:
			continue
		}
		t.touch(ts)

		switch it.Type {
		case "message":
			if it.Role != "user" && it.Role != "assistant" {
				continue
			}
			text := strings.TrimSpace(codexText(it.Content))
			if text == "" || (it.Role == "user" && isCodexNoise(text)) {
				continue
			}
			sawItems = true
			s.Messages++
			if it.Role == "user" && s.Prompt == "" {
				s.Prompt = oneLine(text, promptChars)
			}
			if full {
				t.Events = append(t.Events, Event{Kind: it.Role, Time: ts, Text: text})
			}
		case "reasoning":
			if full {
				if text := strings.TrimSpace(codexText(it.Summary)); text != "" {
					t.Events = append(t.Events, Event{Kind: "thinking", Time: ts, Text: text})
				}
			}
		case "function_call", "custom_tool_call", "local_shell_call":
			name, input, summary, patch := codexCall(it)
			changes := parsePatch(patch, s.Cwd)
			known[it.CallID] = true
			withChanges[it.CallID] = len(changes) > 0
			if !full {
				for _, c := range changes {
					t.addChange(c, -1)
				}
				continue
			}
			t.Events = append(t.Events, Event{Kind: "tool", Time: ts, Tool: name, Summary: summary,
				Input: clip(input, maxToolText), callID: it.CallID})
			idx := len(t.Events) - 1
			if it.CallID != "" {
				calls[it.CallID] = idx
			}
			for _, c := range changes {
				c.Time = ts
				t.addChange(c, idx)
			}
		case "function_call_output", "custom_tool_call_output":
			if !full {
				continue
			}
			if idx, ok := calls[it.CallID]; ok {
				out, failed := codexOutput(it.Output)
				t.Events[idx].Output = clip(out, maxToolText)
				t.Events[idx].Error = t.Events[idx].Error || failed
			}
		case "agent_message":
			// Between agents: a task handed to a subagent, or its report.
			if text := strings.TrimSpace(codexText(it.Content)); full && text != "" {
				t.Events = append(t.Events, Event{Kind: "user", Time: ts, Text: text, Sidechain: true})
			}
		}
	}

	if !sawItems {
		s.Prompt = fallbackPrompt
		for _, e := range fallback {
			s.Messages++
			if full {
				t.Events = append(t.Events, e)
			}
		}
	}
	if s.ID == "" {
		// rollout-2025-01-02T03-04-05-<uuid>.jsonl
		base := strings.TrimSuffix(filepath.Base(path), ".jsonl")
		if len(base) >= 36 {
			s.ID = base[len(base)-36:]
		} else {
			s.ID = base
		}
	}
	for i := range t.Changes {
		t.Changes[i].Rel = relTo(s.Cwd, t.Changes[i].Path)
	}
	s.Resume = "codex resume " + s.ID
	if s.Cwd != "" {
		s.Resume = "cd " + shellQuote(s.Cwd) + " && " + s.Resume
	}
	if meta != nil && meta.HistoryBase != nil {
		p.addBase(t, meta.HistoryBase.Thread, meta.HistoryBase.End, full, depth)
	}
	return t, sc.Err()
}

// addDone records a file change or command Codex carried out.
func (p *codexProvider) addDone(t *Transcript, d *codexDone, ts time.Time, full bool, calls map[string]int, known, withChanges map[string]bool) {
	var changes []FileChange
	ev := Event{Kind: "tool", Time: ts, Error: d.failed()}
	switch d.Type {
	case "FileChange":
		if !d.failed() && !withChanges[d.ID] {
			changes = d.fileChanges()
		}
		var files []string
		for _, c := range changes {
			files = append(files, relTo(t.Session.Cwd, c.Path))
		}
		ev.Tool, ev.Summary = "apply_patch", oneLine(strings.Join(files, ", "), 120)
		ev.Output = clip(strings.TrimSpace(d.Stdout+"\n"+d.Stderr), maxToolText)
	case "CommandExecution":
		var argv []string
		if json.Unmarshal(d.Command, &argv) != nil {
			var one string
			json.Unmarshal(d.Command, &one)
			argv = []string{one}
		}
		cmd := strings.Join(argv, " ")
		if script, ok := shellScript(argv); ok {
			cmd = script
		}
		ev.Tool, ev.Summary = "exec_command", oneLine(cmd, 120)
		ev.Input, ev.Output = clip("$ "+cmd, maxToolText), clip(d.Output, maxToolText)
	default:
		return
	}
	idx := -1
	if full {
		if i, ok := calls[d.ID]; ok {
			// The model's own call, already a step: fill in what it lacks.
			t.Events[i].Error = t.Events[i].Error || ev.Error
			idx = i
		} else if !known[d.ID] {
			t.Events = append(t.Events, ev)
			idx = len(t.Events) - 1
		}
	}
	for _, c := range changes {
		c.Time = ts
		t.addChange(c, idx)
	}
}

func isCodexNoise(text string) bool {
	for _, p := range []string{"<environment_context>", "<user_instructions>", "# AGENTS.md", "<permissions",
		"<user_shell_command>", "<turn_aborted>"} {
		if strings.HasPrefix(text, p) {
			return true
		}
	}
	return false
}

// codexText flattens message content or reasoning summary parts.
func codexText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	if raw[0] == '"' {
		var s string
		json.Unmarshal(raw, &s)
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	json.Unmarshal(raw, &parts)
	var out []string
	for _, p := range parts {
		if strings.TrimSpace(p.Text) != "" {
			out = append(out, p.Text)
		}
	}
	return strings.Join(out, "\n\n")
}

// codexCall extracts a display name, raw input, one-line summary and any
// apply_patch body from a tool call item.
func codexCall(it codexItem) (name, input, summary, patch string) {
	name = it.Name
	switch it.Type {
	case "custom_tool_call":
		input = it.Input
		if name == "apply_patch" {
			patch = it.Input
			summary = patchSummary(patch)
		} else {
			summary = oneLine(it.Input, 120)
		}
		return
	case "local_shell_call":
		name = "shell"
		var a struct {
			Command []string `json:"command"`
		}
		json.Unmarshal(it.Action, &a)
		input = strings.Join(a.Command, " ")
		summary, patch = shellSummary(a.Command)
		return
	}
	input = it.Arguments
	var args struct {
		Command json.RawMessage `json:"command"`
		Cmd     string          `json:"cmd"`
		Input   string          `json:"input"`
	}
	if json.Unmarshal([]byte(it.Arguments), &args) == nil {
		var argv []string
		if len(args.Command) > 0 {
			if args.Command[0] == '[' {
				json.Unmarshal(args.Command, &argv)
			} else {
				var one string
				json.Unmarshal(args.Command, &one)
				argv = []string{one}
			}
		} else if args.Cmd != "" {
			argv = []string{args.Cmd}
		}
		if len(argv) > 0 {
			input = strings.Join(argv, " ")
			summary, patch = shellSummary(argv)
			return
		}
		if name == "apply_patch" && args.Input != "" {
			patch = args.Input
			input = patch
			summary = patchSummary(patch)
			return
		}
	}
	summary = oneLine(it.Arguments, 120)
	return
}

var (
	shellName = regexp.MustCompile(`(?i)^(?:.*[/\\])?(?:(?:ba|z|da|k|fi)?sh|pwsh|powershell)(?:\.exe)?$`)
	shellFlag = regexp.MustCompile(`^(?:-[a-z]*c|-(?i:command))$`)
)

// shellScript returns what a shell was asked to run: "ls" for bash -lc ls.
func shellScript(argv []string) (string, bool) {
	if len(argv) == 3 && shellName.MatchString(argv[0]) && shellFlag.MatchString(argv[1]) {
		return argv[2], true
	}
	return "", false
}

// shellSummary recognises apply_patch invoked through the shell tool, either
// as ["apply_patch", "<patch>"] or a heredoc inside "bash -lc".
func shellSummary(argv []string) (summary, patch string) {
	if len(argv) >= 2 && argv[0] == "apply_patch" {
		return patchSummary(argv[1]), argv[1]
	}
	joined := strings.Join(argv, " ")
	if i := strings.Index(joined, "*** Begin Patch"); i >= 0 && strings.Contains(joined, "apply_patch") {
		body := joined[i:]
		if j := strings.Index(body, "*** End Patch"); j >= 0 {
			body = body[:j+len("*** End Patch")]
		}
		return patchSummary(body), body
	}
	cmd := joined
	if script, ok := shellScript(argv); ok {
		cmd = script
	}
	return oneLine(cmd, 120), ""
}

func patchSummary(patch string) string {
	var files []string
	for _, l := range strings.Split(patch, "\n") {
		for _, p := range []string{"*** Update File: ", "*** Add File: ", "*** Delete File: "} {
			if strings.HasPrefix(l, p) {
				files = append(files, strings.TrimSpace(l[len(p):]))
			}
		}
	}
	return oneLine(strings.Join(files, ", "), 120)
}

func codexOutput(raw json.RawMessage) (string, bool) {
	var text string
	if len(raw) > 0 && raw[0] == '"' {
		json.Unmarshal(raw, &text)
	} else {
		text = codexText(raw)
		if text == "" {
			text = string(raw)
		}
	}
	// Older rollouts wrap shell output as {"output": "...", "metadata": {"exit_code": N}}.
	var wrapped struct {
		Output   string `json:"output"`
		Metadata struct {
			ExitCode *int `json:"exit_code"`
		} `json:"metadata"`
	}
	if strings.HasPrefix(strings.TrimSpace(text), "{") && json.Unmarshal([]byte(text), &wrapped) == nil && wrapped.Metadata.ExitCode != nil {
		return wrapped.Output, *wrapped.Metadata.ExitCode != 0
	}
	return text, codexFailed(text)
}

var codexExit = regexp.MustCompile(`(?m)^(?:Exit code:|Process exited with code) (-?\d+)\s*$`)

// codexFailed reads the lines Codex puts above a tool's output, which say how
// it ended.
func codexFailed(text string) bool {
	if strings.HasPrefix(text, "Script failed") || strings.HasPrefix(text, "apply_patch verification failed") {
		return true
	}
	head, _, ok := strings.Cut(text, "\nOutput:")
	if !ok {
		return false
	}
	m := codexExit.FindStringSubmatch(head)
	return m != nil && m[1] != "0"
}

// parsePatch reads the Codex apply_patch format into file changes. Each "@@"
// section becomes one hunk: context and removed lines form Old, context and
// added lines form New.
func parsePatch(patch, cwd string) []FileChange {
	if !strings.Contains(patch, "*** Begin Patch") {
		return nil
	}
	var out []FileChange
	var cur *FileChange
	var oldB, newB strings.Builder
	flushHunk := func() {
		if cur != nil && (oldB.Len() > 0 || newB.Len() > 0) {
			cur.Hunks = append(cur.Hunks, Hunk{Old: strings.TrimSuffix(oldB.String(), "\n"), New: strings.TrimSuffix(newB.String(), "\n")})
		}
		oldB.Reset()
		newB.Reset()
	}
	flushFile := func() {
		flushHunk()
		if cur != nil {
			out = append(out, *cur)
			cur = nil
		}
	}
	abs := func(p string) string {
		p = strings.TrimSpace(p)
		if filepath.IsAbs(p) || cwd == "" {
			return p
		}
		return filepath.Join(cwd, p)
	}
	// A header with no path (a patch cut off mid-line) names no file; its
	// lines are skipped rather than filed under the working directory.
	file := func(l, prefix, op string) *FileChange {
		if strings.TrimSpace(l[len(prefix):]) == "" {
			return nil
		}
		return &FileChange{Path: abs(l[len(prefix):]), Op: op}
	}
	for _, l := range strings.Split(patch, "\n") {
		switch {
		case strings.HasPrefix(l, "*** Update File: "):
			flushFile()
			cur = file(l, "*** Update File: ", "update")
		case strings.HasPrefix(l, "*** Add File: "):
			flushFile()
			cur = file(l, "*** Add File: ", "add")
		case strings.HasPrefix(l, "*** Delete File: "):
			flushFile()
			if c := file(l, "*** Delete File: ", "delete"); c != nil {
				out = append(out, *c)
			}
		case strings.HasPrefix(l, "*** Move to: "):
			if cur != nil && strings.TrimSpace(l[len("*** Move to: "):]) != "" {
				cur.Op = "move"
				cur.MoveTo = abs(l[len("*** Move to: "):])
			}
		case strings.HasPrefix(l, "*** End Patch"):
			flushFile()
		case strings.HasPrefix(l, "***"):
			// Begin Patch, End of File
		case strings.HasPrefix(l, "@@"):
			flushHunk()
		case cur == nil:
		case strings.HasPrefix(l, "+"):
			newB.WriteString(l[1:] + "\n")
		case strings.HasPrefix(l, "-"):
			oldB.WriteString(l[1:] + "\n")
		case strings.HasPrefix(l, " "):
			oldB.WriteString(l[1:] + "\n")
			newB.WriteString(l[1:] + "\n")
		case l == "":
			if cur.Op != "add" {
				oldB.WriteString("\n")
				newB.WriteString("\n")
			}
		}
	}
	flushFile()
	return out
}
