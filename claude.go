package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// claudeProvider reads Claude Code transcripts:
// <dir>/projects/<encoded-cwd>/<session-id>.jsonl
type claudeProvider struct{ dir string }

func (p *claudeProvider) Name() string { return "claude" }
func (p *claudeProvider) Root() string { return filepath.Join(p.dir, "projects") }

func (p *claudeProvider) Discover() ([]string, error) {
	projects, err := os.ReadDir(p.Root())
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []string
	for _, proj := range projects {
		if !proj.IsDir() {
			continue
		}
		files, err := os.ReadDir(filepath.Join(p.Root(), proj.Name()))
		if err != nil {
			continue
		}
		for _, f := range files {
			n := f.Name()
			// agent-*.jsonl are subagent transcripts from older versions; they
			// are shown inside their parent session as sidechain events.
			if f.IsDir() || !strings.HasSuffix(n, ".jsonl") || strings.HasPrefix(n, "agent-") {
				continue
			}
			out = append(out, filepath.Join(p.Root(), proj.Name(), n))
		}
	}
	return out, nil
}

type claudeLine struct {
	Type        string `json:"type"`
	Timestamp   string `json:"timestamp"`
	SessionID   string `json:"sessionId"`
	Cwd         string `json:"cwd"`
	GitBranch   string `json:"gitBranch"`
	IsSidechain bool   `json:"isSidechain"`
	IsMeta      bool   `json:"isMeta"`
	UUID        string `json:"uuid"`
	// Text Claude Code wrote in the user's place when it compacted the
	// conversation.
	IsCompactSummary bool `json:"isCompactSummary"`
	// A forked session starts with a copy of the original. These name the
	// session a copied line came from.
	RequestSessionID string `json:"requestSessionId"`
	ForkedFrom       struct {
		SessionID string `json:"sessionId"`
	} `json:"forkedFrom"`
	Message json.RawMessage `json:"message"`

	// Session names. /rename writes custom-title; Claude Code names sessions
	// on its own with ai-title; versions before that wrote summary lines.
	CustomTitle string `json:"customTitle"`
	AITitle     string `json:"aiTitle"`
	Summary     string `json:"summary"`
	LeafUUID    string `json:"leafUuid"`
}

type claudeMessage struct {
	ID      string          `json:"id"`
	Role    string          `json:"role"`
	Model   string          `json:"model"`
	Content json.RawMessage `json:"content"`
	Usage   *claudeUsage    `json:"usage"`
}

// claudeUsage is the API's usage object, which Claude Code copies onto every
// line it writes for a response (one line per content block).
type claudeUsage struct {
	InputTokens   int64 `json:"input_tokens"`
	CacheCreation int64 `json:"cache_creation_input_tokens"`
	CacheRead     int64 `json:"cache_read_input_tokens"`
	OutputTokens  int64 `json:"output_tokens"`
	OutputDetails struct {
		ThinkingTokens int64 `json:"thinking_tokens"`
	} `json:"output_tokens_details"`
	CacheSplit *struct {
		FiveMin int64 `json:"ephemeral_5m_input_tokens"`
		OneHour int64 `json:"ephemeral_1h_input_tokens"`
	} `json:"cache_creation"`
	ServerToolUse struct {
		WebSearch int64 `json:"web_search_requests"`
	} `json:"server_tool_use"`
	Speed        string `json:"speed"`
	InferenceGeo string `json:"inference_geo"`
}

func (u *claudeUsage) step(model string) step {
	st := step{model: model, fast: u.Speed == "fast", usOnly: u.InferenceGeo == "us", searches: u.ServerToolUse.WebSearch}
	st.Input, st.CacheRead, st.Output = u.InputTokens, u.CacheRead, u.OutputTokens
	st.Reasoning = u.OutputDetails.ThinkingTokens
	st.CacheWrite = u.CacheCreation
	if c := u.CacheSplit; c != nil && c.FiveMin+c.OneHour == u.CacheCreation {
		st.CacheWrite, st.CacheWrite1h = c.FiveMin, c.OneHour
	}
	return st
}

// claudeUsages keeps one usage per response: the last line written for it,
// since a response still streaming can be logged with partial counts.
type claudeUsages struct {
	order []string
	byID  map[string]*claudeResponse
}

type claudeResponse struct {
	st        step
	ev        int  // last event the response produced, or -1
	inherited bool // billed to the session this one was forked from
}

func (c *claudeUsages) see(msg *claudeMessage, ev int, inherited bool) {
	if msg.Usage == nil || strings.HasPrefix(msg.Model, "<") {
		return
	}
	id := msg.ID
	if id == "" {
		id = "#" + itoa(len(c.order)) // no id to dedupe on: count each line
	}
	if c.byID == nil {
		c.byID = map[string]*claudeResponse{}
	}
	r := c.byID[id]
	if r == nil {
		r = &claudeResponse{ev: -1}
		c.byID[id] = r
		c.order = append(c.order, id)
	}
	r.st, r.inherited = msg.Usage.step(msg.Model), inherited
	if ev >= 0 {
		r.ev = ev
	}
}

func (c *claudeUsages) apply(t *Transcript) {
	for _, id := range c.order {
		r := c.byID[id]
		if r.inherited {
			// The step shows what it cost; the total doesn't count it.
			total := t.Session.Usage
			t.Session.Usage = nil
			t.addUsage(r.st, r.ev)
			t.Session.Usage = total
			continue
		}
		t.addUsage(r.st, r.ev)
	}
}

// claudeSubagents lists a session's subagent transcripts, which newer
// versions keep in <session-id>/subagents/ next to the session file.
func claudeSubagents(path string) []string {
	files, _ := filepath.Glob(filepath.Join(strings.TrimSuffix(path, ".jsonl"), "subagents", "*.jsonl"))
	return files
}

// Stamp covers the subagents' files too: what they do is part of the session.
func (p *claudeProvider) Stamp(path string) (string, bool) {
	if _, err := os.Stat(path); err != nil {
		return "", false
	}
	stamp := fileStamp(path)
	for _, f := range claudeSubagents(path) {
		stamp += ";" + fileStamp(f)
	}
	return stamp, true
}

// addClaudeSubagents puts each subagent's steps, edits and usage inside the
// session, and counts what it read in Size.
func (p *claudeProvider) addClaudeSubagents(t *Transcript, path string, full bool, seen *claudeSeen) {
	var kids []*Transcript
	for _, name := range claudeSubagents(path) {
		b, err := readComplete(name)
		if err != nil {
			continue
		}
		t.Size += int64(len(b))
		if c, _ := p.parseFile(bytes.NewReader(b), name, full, seen); c != nil {
			kids = append(kids, c)
		}
	}
	sort.SliceStable(kids, func(i, j int) bool { return kids[i].Session.Started.Before(kids[j].Session.Started) })
	for _, c := range kids {
		t.addSidechain(c)
	}
}

// claudeSeen is what a session file holds that a subagent's file may repeat:
// a subagent can start with a copy of the conversation so far.
type claudeSeen struct {
	uuids     map[string]bool
	responses map[string]*claudeResponse
}

type claudeBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Thinking  string          `json:"thinking"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
}

func (p *claudeProvider) Parse(path string, full bool) (*Transcript, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return p.ParseLines(f, path, full)
}

func (p *claudeProvider) ParseLines(f io.Reader, path string, full bool) (*Transcript, error) {
	seen := &claudeSeen{}
	t, err := p.parseFile(f, path, full, seen)
	p.addClaudeSubagents(t, path, full, seen)
	t.finish()
	return t, err
}

// parseFile reads one file, a session's or a subagent's. Lines and responses
// already in seen are skipped, and an empty seen is filled with this file's.
func (p *claudeProvider) parseFile(f io.Reader, path string, full bool, seen *claudeSeen) (*Transcript, error) {
	id := strings.TrimSuffix(filepath.Base(path), ".jsonl")
	t := &Transcript{Session: &Session{ID: id, Provider: "claude", Path: path}}
	s := t.Session
	calls := map[string]int{} // tool_use id -> event index
	var custom, generated string
	uuids := map[string]bool{}
	type summary struct{ leaf, text string }
	var summaries []summary
	var usages claudeUsages
	bareCommand := false      // s.Prompt is a command with no arguments
	here := map[string]bool{} // session id -> its file is in this folder
	inherited := func(ln *claudeLine) bool {
		from := ln.RequestSessionID
		if from == "" {
			from = ln.ForkedFrom.SessionID
		}
		if from == "" || from == id || from == ln.SessionID {
			return false
		}
		// With the original gone, this copy is the only record.
		ok, known := here[from]
		if !known {
			_, err := os.Stat(filepath.Join(filepath.Dir(path), from+".jsonl"))
			ok = err == nil && filepath.Base(from) == from
			here[from] = ok
		}
		return ok
	}

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1<<20), 64<<20)
	for sc.Scan() {
		var ln claudeLine
		if json.Unmarshal(sc.Bytes(), &ln) != nil || (ln.UUID != "" && seen.uuids[ln.UUID]) {
			continue
		}
		if ln.Cwd != "" && s.Cwd == "" {
			s.Cwd = ln.Cwd
		}
		if ln.GitBranch != "" && ln.GitBranch != "HEAD" {
			s.Branch = ln.GitBranch
		}
		if ln.UUID != "" {
			uuids[ln.UUID] = true
		}
		// A title line belongs to the session it names; skip any that name
		// another session. The latest line of each kind wins.
		ownLine := ln.SessionID == "" || ln.SessionID == id
		switch ln.Type {
		case "custom-title":
			if ownLine && strings.TrimSpace(ln.CustomTitle) != "" {
				custom = ln.CustomTitle
			}
			continue
		case "ai-title":
			if ownLine && strings.TrimSpace(ln.AITitle) != "" {
				generated = ln.AITitle
			}
			continue
		case "summary":
			if strings.TrimSpace(ln.Summary) != "" {
				summaries = append(summaries, summary{ln.LeafUUID, ln.Summary})
			}
			continue
		case "user", "assistant":
		default:
			continue
		}
		if ln.IsMeta || ln.IsCompactSummary || len(ln.Message) == 0 {
			continue
		}
		ts := parseTime(ln.Timestamp)
		t.touch(ts)
		copied := inherited(&ln)

		var msg claudeMessage
		if json.Unmarshal(ln.Message, &msg) != nil {
			continue
		}
		if msg.Model != "" && !strings.HasPrefix(msg.Model, "<") {
			s.Model = msg.Model
		}

		// Content is either a plain string or a list of blocks.
		var blocks []claudeBlock
		if len(msg.Content) > 0 && msg.Content[0] == '"' {
			var text string
			json.Unmarshal(msg.Content, &text)
			blocks = []claudeBlock{{Type: "text", Text: text}}
		} else {
			json.Unmarshal(msg.Content, &blocks)
		}

		for _, b := range blocks {
			switch b.Type {
			case "text":
				text := strings.TrimSpace(b.Text)
				if text == "" {
					continue
				}
				if ln.Type == "user" {
					// A command comes wrapped in tags, in either order, so
					// unwrap it before looking for injected text.
					cmd := cleanClaudeCommand(text)
					if cmd == text && isClaudeNoise(text) {
						continue
					}
					bare := cmd != text && !strings.Contains(cmd, " ")
					text = cmd
					// "/clear" says little about a session: a later prompt
					// describes it better.
					if (s.Prompt == "" || bareCommand && !bare) && !ln.IsSidechain {
						s.Prompt, bareCommand = oneLine(text, promptChars), bare
					}
				}
				s.Messages++
				if full {
					t.Events = append(t.Events, Event{Kind: ln.Type, Time: ts, Text: text, Sidechain: ln.IsSidechain, inherited: copied})
				}
			case "thinking":
				if full && strings.TrimSpace(b.Thinking) != "" {
					t.Events = append(t.Events, Event{Kind: "thinking", Time: ts, Text: b.Thinking, Sidechain: ln.IsSidechain, inherited: copied})
				}
			case "tool_use":
				changes := claudeChanges(b.Name, b.Input)
				if !full {
					// Summary only needs the change count and file list.
					for _, c := range changes {
						c.inherited = copied
						t.addChange(c, -1)
					}
					continue
				}
				ev := Event{Kind: "tool", Time: ts, Tool: b.Name, Sidechain: ln.IsSidechain, inherited: copied,
					Summary: claudeToolSummary(b.Name, b.Input, s.Cwd), Input: clip(claudeToolInput(b.Name, b.Input), maxToolText)}
				t.Events = append(t.Events, ev)
				idx := len(t.Events) - 1
				calls[b.ID] = idx
				for _, c := range changes {
					c.Time, c.inherited = ts, copied
					t.addChange(c, idx)
				}
			case "tool_result":
				if !full {
					continue
				}
				if idx, ok := calls[b.ToolUseID]; ok {
					t.Events[idx].Output = clip(blockText(b.Content), maxToolText)
					t.Events[idx].Error = b.IsError
				}
			}
		}
		if ln.Type == "assistant" && (msg.ID == "" || seen.responses[msg.ID] == nil) {
			usages.see(&msg, len(t.Events)-1, copied)
		}
	}
	usages.apply(t)
	if seen.uuids == nil {
		seen.uuids, seen.responses = uuids, usages.byID
	}
	if s.Cwd == "" {
		s.Cwd = decodeClaudeDir(filepath.Base(filepath.Dir(path)))
	}
	// Changes recorded during the scan used the cwd known at that moment;
	// recompute now that it is settled.
	for i := range t.Changes {
		t.Changes[i].Rel = relTo(s.Cwd, t.Changes[i].Path)
	}
	s.Resume = "cd " + shellQuote(s.Cwd) + " && claude --resume " + id

	// A name you gave beats one Claude Code generated, which beats an old
	// summary. Older versions sometimes wrote summaries of one conversation
	// into another's file, so a summary only counts if its leaf message is in
	// this file.
	switch {
	case custom != "":
		s.Title, s.TitleKind = oneLine(custom, 90), "renamed"
	case generated != "":
		s.Title, s.TitleKind = oneLine(generated, 90), "generated"
	default:
		for i := len(summaries) - 1; i >= 0; i-- {
			if summaries[i].leaf == "" || uuids[summaries[i].leaf] {
				s.Title, s.TitleKind = oneLine(summaries[i].text, 90), "summary"
				break
			}
		}
	}
	return t, sc.Err()
}

// claudeChanges turns an editing tool call into file changes.
func claudeChanges(tool string, raw json.RawMessage) []FileChange {
	var in struct {
		FilePath  string `json:"file_path"`
		OldString string `json:"old_string"`
		NewString string `json:"new_string"`
		Content   string `json:"content"`
		Edits     []struct {
			OldString string `json:"old_string"`
			NewString string `json:"new_string"`
		} `json:"edits"`
	}
	if json.Unmarshal(raw, &in) != nil || in.FilePath == "" {
		return nil
	}
	switch tool {
	case "Edit":
		return []FileChange{{Path: in.FilePath, Op: "edit", Hunks: []Hunk{{Old: in.OldString, New: in.NewString}}}}
	case "MultiEdit":
		c := FileChange{Path: in.FilePath, Op: "edit"}
		for _, e := range in.Edits {
			c.Hunks = append(c.Hunks, Hunk{Old: e.OldString, New: e.NewString})
		}
		return []FileChange{c}
	case "Write":
		return []FileChange{{Path: in.FilePath, Op: "write", Hunks: []Hunk{{New: in.Content}}}}
	}
	return nil
}

func claudeToolSummary(tool string, raw json.RawMessage, cwd string) string {
	var in map[string]any
	if json.Unmarshal(raw, &in) != nil {
		return ""
	}
	str := func(k string) string { v, _ := in[k].(string); return v }
	switch {
	case str("file_path") != "":
		return relTo(cwd, str("file_path"))
	case str("command") != "":
		return oneLine(str("command"), 120)
	case str("pattern") != "":
		return str("pattern")
	case str("url") != "":
		return str("url")
	case str("query") != "":
		return oneLine(str("query"), 120)
	case str("description") != "":
		return oneLine(str("description"), 120)
	case str("prompt") != "":
		return oneLine(str("prompt"), 120)
	case str("subject") != "":
		return oneLine(str("subject"), 120)
	case str("skill") != "":
		return str("skill")
	}
	keys := make([]string, 0, len(in))
	for k := range in {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if len(keys) > 0 {
		if v, ok := in[keys[0]].(string); ok {
			return oneLine(v, 120)
		}
	}
	return ""
}

// claudeToolInput shows a shell command as the command itself; everything
// else as indented JSON.
func claudeToolInput(tool string, raw json.RawMessage) string {
	if tool == "Bash" {
		var in struct {
			Command string `json:"command"`
		}
		if json.Unmarshal(raw, &in) == nil && in.Command != "" {
			return "$ " + in.Command
		}
	}
	return prettyJSON(raw)
}

// isClaudeNoise reports user-role text that the harness injected rather than
// the person typing it.
func isClaudeNoise(text string) bool {
	for _, p := range []string{"<system-reminder>", "<local-command-stdout>", "<local-command-stderr>",
		"Caveat: The messages below", "[Request interrupted", "<command-message>",
		"<local-command-caveat>", "<task-notification>", "This session is being continued from a previous conversation"} {
		if strings.HasPrefix(text, p) {
			return true
		}
	}
	return false
}

// cleanClaudeCommand turns "<command-name>/foo</command-name><command-args>x</command-args>"
// into "/foo x". Newer versions put a <command-message> before the name.
func cleanClaudeCommand(text string) string {
	if !strings.HasPrefix(text, "<command-name>") && !strings.HasPrefix(text, "<command-message>") {
		return text
	}
	name := between(text, "<command-name>", "</command-name>")
	args := between(text, "<command-args>", "</command-args>")
	if name == "" {
		return text
	}
	return strings.TrimSpace(name + " " + args)
}

func between(s, a, b string) string {
	i := strings.Index(s, a)
	if i < 0 {
		return ""
	}
	s = s[i+len(a):]
	j := strings.Index(s, b)
	if j < 0 {
		return ""
	}
	return strings.TrimSpace(s[:j])
}

// blockText flattens a tool_result content field (string or text blocks).
func blockText(raw json.RawMessage) string {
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
	if json.Unmarshal(raw, &parts) != nil {
		return string(raw)
	}
	var b strings.Builder
	for _, p := range parts {
		if p.Type == "image" {
			b.WriteString("[image]\n")
			continue
		}
		b.WriteString(p.Text)
		b.WriteString("\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

func prettyJSON(raw json.RawMessage) string {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return string(raw)
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return string(raw)
	}
	return string(b)
}

// decodeClaudeDir is a lossy fallback for sessions with no cwd recorded:
// Claude Code names project folders by replacing path separators with "-".
func decodeClaudeDir(name string) string {
	if strings.HasPrefix(name, "-") {
		return "/" + strings.ReplaceAll(name[1:], "-", "/")
	}
	return name
}

func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	for _, r := range s {
		if !(r == '/' || r == '.' || r == '_' || r == '-' || r == '~' ||
			(r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')) {
			return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
		}
	}
	return s
}
