package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The fixtures in testdata/current are hand-written in the shape Codex 0.180
// and Claude Code 2.1.358 write.
const (
	curCodex     = "codex:01a20000-0000-7000-8000-000000000001"
	curCodexFork = "codex:01a20000-0000-7000-8000-000000000003"
	curClaude    = "claude:c0000000-0000-4000-8000-000000000001"
	curFork      = "claude:c0000000-0000-4000-8000-000000000002"
)

func currentIndex(t *testing.T, dir string) *Index {
	t.Helper()
	idx := NewIndex(&claudeProvider{dir: filepath.Join(dir, "claude")}, &codexProvider{dir: filepath.Join(dir, "codex")})
	idx.Scan(0)
	return idx
}

func mustLoad(t *testing.T, idx *Index, key string) *Transcript {
	t.Helper()
	tr, err := idx.Load(key)
	if err != nil {
		t.Fatalf("%s: %v", key, err)
	}
	for i, e := range tr.Events {
		for _, c := range e.Changes {
			if tr.Changes[c].Event != i {
				t.Errorf("%s: change %d points at event %d, not %d", key, c, tr.Changes[c].Event, i)
			}
		}
	}
	// The summary parse agrees with the full one.
	s := idx.Get(key)
	if s.Edits != tr.Session.Edits || s.inherited != tr.Session.inherited || s.Messages != tr.Session.Messages || s.Prompt != tr.Session.Prompt {
		t.Errorf("%s: summary %+v\nfull %+v", key, s, tr.Session)
	}
	return tr
}

func changeList(tr *Transcript) string {
	var out []string
	for _, e := range tr.Events {
		for _, i := range e.Changes {
			c := tr.Changes[i]
			out = append(out, fmt.Sprintf("%s %s %d", c.Op, c.Rel, len(c.Hunks)))
		}
	}
	return strings.Join(out, ", ")
}

func TestCodexExecTool(t *testing.T) {
	idx := currentIndex(t, "testdata/current")
	tr := mustLoad(t, idx, curCodex)
	if got, want := changeList(tr), "delete old.go 0, add price.go 1, move cart.go 2, add note.md 1, add DOCS.md 1"; got != want {
		t.Errorf("edits\n got %s\nwant %s", got, want)
	}
	for _, c := range tr.Changes {
		if c.Op == "move" && (c.MoveTo != "/work/shop/basket.go" || c.Hunks[0].New != "package shop\nvar p = Price()\n// end") {
			t.Errorf("move: %+v", c)
		}
	}
	var failed []string
	for _, e := range tr.Events {
		if e.Error {
			failed = append(failed, e.Tool+":"+e.Output)
		}
	}
	if got := strings.Join(failed, "|"); got != "apply_patch:no such file|exec_command:FAIL shop\n|apply_patch:apply_patch verification failed: nothing to do" {
		t.Errorf("failed steps: %q", got)
	}
	for _, e := range tr.Events {
		if e.Tool == "exec_command" && shellCommand(e) != "go test ./..." {
			t.Errorf("command: %q", shellCommand(e))
		}
	}
	// Three responses, the subagent's included and its copied history not.
	want := (600*2+400*2.5+5000*0.1+50*10)/1e6 + (1000*2+6000*0.1+30*10)/1e6 + (1000*2+10*10)/1e6
	if u := tr.Session.Usage; u == nil || u.Responses != 3 || !near(u.Cost, want) || u.CacheWrite != 400 {
		t.Errorf("usage %+v, want cost %v", u, want)
	}
}

func TestCodexSubagentsAndForks(t *testing.T) {
	idx := currentIndex(t, "testdata/current")
	var keys []string
	for _, s := range idx.Sessions() {
		if s.Provider == "codex" {
			keys = append(keys, s.Key)
		}
	}
	if len(keys) != 2 {
		t.Fatalf("the subagent should be inside its parent, not listed: %v", keys)
	}
	tr := mustLoad(t, idx, curCodex)
	if tr.Session.Prompt != "Rename the price helper" {
		t.Errorf("prompt %q", tr.Session.Prompt)
	}
	var side []string
	for _, e := range tr.Events {
		if e.Sidechain {
			side = append(side, e.Kind)
		}
	}
	if strings.Join(side, " ") != "user tool tool assistant" {
		t.Errorf("subagent steps: %v", side)
	}
	if last := tr.Events[len(tr.Events)-1]; last.Sidechain || last.Text != "Renamed." {
		t.Errorf("the parent's later steps come after the subagent: %+v", last)
	}

	// A fork's file holds only what came after: the rest is read from the
	// original, and counted there.
	fk := mustLoad(t, idx, curCodexFork)
	if fk.Session.Prompt != "Now try it with decimals" || fk.Events[0].Text != "Rename the price helper" || len(fk.Changes) != 4 {
		t.Errorf("fork: prompt %q, first %q, %d changes", fk.Session.Prompt, fk.Events[0].Text, len(fk.Changes))
	}
	if fk.Session.inherited != 4 || fk.Session.Usage.Responses != 1 {
		t.Errorf("fork counts the original's work: %d inherited, %+v", fk.Session.inherited, fk.Session.Usage)
	}
}

// Without its parent, a subagent's rollout is a session of its own.
func TestCodexOrphanSubagent(t *testing.T) {
	dir := t.TempDir()
	os.CopyFS(dir, os.DirFS("testdata/current"))
	files, _ := filepath.Glob(filepath.Join(dir, "codex/sessions/*/*/*/*0001.jsonl"))
	os.Remove(files[0])
	idx := currentIndex(t, dir)
	tr := mustLoad(t, idx, "codex:01a20000-0000-7000-8000-000000000002")
	if changeList(tr) != "add DOCS.md 1" || tr.Session.Usage.Responses != 1 {
		t.Errorf("%s %+v", changeList(tr), tr.Session.Usage)
	}
}

func TestClaudeCurrent(t *testing.T) {
	idx := currentIndex(t, "testdata/current")
	tr := mustLoad(t, idx, curClaude)
	var got []string
	for _, e := range tr.Events {
		if e.Kind == "user" && !e.Sidechain {
			got = append(got, e.Text)
		}
	}
	// Commands are kept; notifications and the compaction summary aren't
	// something the person typed.
	if strings.Join(got, "|") != "/clear|/fix-issue 42 with tests" || tr.Session.Prompt != "/fix-issue 42 with tests" {
		t.Errorf("prompts %q, session prompt %q", got, tr.Session.Prompt)
	}
	if got := changeList(tr); got != "write issue.go 1, write issue_test.go 1" {
		t.Errorf("edits: %s", got)
	}
	if u := tr.Session.Usage; u.Responses != 5 {
		t.Errorf("responses: %+v", u)
	}
	if last := tr.Events[len(tr.Events)-1]; last.Text != "Fixed, with tests." {
		t.Errorf("subagent steps belong before the parent's later ones: %+v", last)
	}
}

func TestClaudeFork(t *testing.T) {
	idx := currentIndex(t, "testdata/current")
	fk := mustLoad(t, idx, curFork)
	if fk.Session.Edits != 2 || fk.Session.inherited != 1 || fk.Session.Usage.Responses != 1 {
		t.Errorf("fork: edits %d, inherited %d, usage %+v", fk.Session.Edits, fk.Session.inherited, fk.Session.Usage)
	}
	srch := NewSearch(idx)
	srch.Sync()
	st := (&Server{index: idx, search: srch}).stats("all", "", "claude")
	if st.Totals.Edits != 3 || st.Totals.Usage.Responses != 6 || st.Totals.Tools != 4 {
		t.Errorf("totals count a fork's copied history: %+v %+v", st.Totals, st.Totals.Usage)
	}

	// Once the original is deleted, the copy is the only record.
	dir := t.TempDir()
	os.CopyFS(dir, os.DirFS("testdata/current"))
	os.Remove(filepath.Join(dir, "claude/projects/-work-shop", strings.TrimPrefix(curClaude, "claude:")+".jsonl"))
	if s := currentIndex(t, dir).Get(curFork); s.inherited != 0 || s.Usage.Responses != 4 {
		t.Errorf("orphan fork: %+v %+v", s, s.Usage)
	}
}

// A subagent writing to its own file is news about the session it belongs to.
func TestSubagentChangesReachParent(t *testing.T) {
	dir := t.TempDir()
	os.CopyFS(dir, os.DirFS("testdata/current"))
	idx := currentIndex(t, dir)
	kids := map[string]string{}
	kids[curClaude], _ = first(filepath.Glob(filepath.Join(dir, "claude/projects/*/*/subagents/*.jsonl")))
	kids[curCodex], _ = first(filepath.Glob(filepath.Join(dir, "codex/sessions/*/*/*/*0002.jsonl")))
	lines := map[string]string{
		curClaude: `{"type":"assistant","uuid":"new1","timestamp":"2026-12-20T10:30:40Z","isSidechain":true,"message":{"id":"new1","role":"assistant","content":[{"type":"text","text":"One more thing."}]}}`,
		curCodex:  `{"timestamp":"2026-12-20T10:00:39Z","ordinal":60,"type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"One more thing."}]}}`,
	}
	for key, path := range kids {
		before := mustLoad(t, idx, key)
		stamp, _ := idx.Stamp(before.Session)
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintln(f, lines[key])
		f.Close()
		if now, _ := idx.Stamp(before.Session); now == stamp {
			t.Errorf("%s: stamp didn't change", key)
		}
		after, _ := idx.Load(key)
		if after.Size == before.Size || len(after.Events) != len(before.Events)+1 {
			t.Errorf("%s: size %d -> %d, events %d -> %d", key, before.Size, after.Size, len(before.Events), len(after.Events))
		}
	}
}

func first(paths []string, err error) (string, error) {
	if err != nil || len(paths) == 0 {
		return "", errors.New("no match")
	}
	return paths[0], nil
}

func TestHostCheck(t *testing.T) {
	idx := exportIndex()
	h := (&Server{index: idx, search: NewSearch(idx), hosts: serverHosts("127.0.0.1", "devbox.example, other")}).Handler()
	for host, want := range map[string]int{
		"127.0.0.1:7878": 200, "localhost:9999": 200, "LOCALHOST": 200, "[::1]:7878": 200, "192.168.1.20:7878": 200,
		"devbox.example:7878": 200, "other": 200, "trail.localhost:7878": 200,
		"evil.example:7878": 403, "127.0.0.1.evil.example": 403, "localhost.evil.example:7878": 403, "": 403,
	} {
		for _, path := range []string{"/", "/api/sessions"} {
			r := httptest.NewRequest("GET", path, nil)
			r.Host = host
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != want {
				t.Errorf("Host %q %s: %d, want %d", host, path, w.Code, want)
			}
		}
	}
	name, _ := os.Hostname()
	if got := serverHosts("0.0.0.0", ""); name != "" && !contains(got, name) {
		t.Errorf("a server other machines can reach answers to this one's name: %v", got)
	}
	if got := serverHosts("127.0.0.1", ""); len(got) != 1 {
		t.Errorf("a local server doesn't: %v", got)
	}
}

// A session run in the home folder must not open all of it to blame.
func TestBlameLimits(t *testing.T) {
	home := realPath(filepath.Join(t.TempDir(), "x"))
	proj := filepath.Join(home, "code", "app")
	write := func(p string) string {
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte("some line here\n"), 0o644)
		return p
	}
	claude := t.TempDir()
	writeRecallSessions(t, claude, home, []pastSession{{"h1", "tidy up", "done", []string{"todo.txt"}}})
	writeRecallSessions(t, claude, proj, []pastSession{{"p1", "build", "done", []string{"a.go"}}})
	idx := recallIndex(claude)
	idx.Scan(0)
	h := (&Server{index: idx, search: NewSearch(idx), home: home}).Handler()
	for path, want := range map[string]int{
		write(filepath.Join(home, "todo.txt")):            200, // edited there
		write(filepath.Join(home, "diary.txt")):           403,
		write(filepath.Join(home, ".ssh", "id_ed25519")):  403,
		write(filepath.Join(proj, "a.go")):                200,
		write(filepath.Join(proj, "..env")):               200, // only looks like a parent folder
		write(filepath.Join(proj, ".aws", "credentials")): 403,
		write(filepath.Join(home, "code", "other.go")):    403,
	} {
		r := httptest.NewRequest("GET", "/api/blame?path="+path, nil)
		r.Host = "localhost"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Errorf("%s: %d, want %d", path, w.Code, want)
		}
	}
}

func TestExportEndpointRedacts(t *testing.T) {
	key := "sk-" + "ant-api03-abcdefghijklmnopqrstuvwxyz0123456789"
	claude := t.TempDir()
	writeRecallSessions(t, claude, "/work/app", []pastSession{{"k1", "use " + key, "done", nil}})
	idx := recallIndex(claude)
	idx.Scan(0)
	notes := NewNoteStore("")
	notes.all["claude:k1"] = &SessionNotes{Note: "the key is " + key}
	h := (&Server{index: idx, search: NewSearch(idx), notes: notes}).Handler()
	for query, kept := range map[string]bool{"": false, "&redact=1": false, "&redact=0": true} {
		r := httptest.NewRequest("GET", "/api/export?id=claude:k1"+query, nil)
		r.Host = "localhost"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusOK || strings.Contains(w.Body.String(), key) != kept {
			t.Errorf("%q: status %d, key in the file: %v", query, w.Code, !kept)
		}
	}
}

// flakyProvider fails to list its sessions when told to.
type flakyProvider struct {
	*claudeProvider
	err error
}

func (p *flakyProvider) Discover() ([]string, error) {
	if p.err != nil {
		return nil, p.err
	}
	return p.claudeProvider.Discover()
}

func TestScanKeepsSessionsOnReadError(t *testing.T) {
	p := &flakyProvider{claudeProvider: &claudeProvider{dir: "testdata/claude"}}
	idx := NewIndex(p)
	idx.Scan(0)
	n := len(idx.Sessions())
	p.err = errors.New("database is locked")
	st := idx.Scan(0)
	if n == 0 || len(idx.Sessions()) != n || st[0].Error == "" {
		t.Errorf("%d sessions, then %d; error %q", n, len(idx.Sessions()), st[0].Error)
	}
	p.err, p.claudeProvider.dir = nil, t.TempDir()
	if idx.Scan(0); len(idx.Sessions()) != 0 {
		t.Error("sessions that are really gone should go")
	}
}

func TestRecallRoot(t *testing.T) {
	home := realPath(filepath.Join(t.TempDir(), "x"))
	t.Setenv("HOME", home)
	claude := t.TempDir()
	parent, repo, plain := filepath.Join(home, "code"), filepath.Join(home, "code", "new"), filepath.Join(home, "scratch")
	os.MkdirAll(filepath.Join(repo, ".git"), 0o755)
	os.MkdirAll(plain, 0o755)
	writeRecallSessions(t, claude, home, []pastSession{{"h1", "tidy up", "done", nil}})
	writeRecallSessions(t, claude, parent, []pastSession{{"p1", "look around", "done", nil}})
	idx := recallIndex(claude)
	idx.Scan(0)
	for cwd, want := range map[string]string{
		repo:                         repo,  // a repository, not the folder above it
		plain:                        plain, // not the home folder
		home:                         home,
		filepath.Join(parent, "sub"): parent,
	} {
		if got, err := recallRoot(idx, cwd); err != nil || got != want {
			t.Errorf("%s: %s %v, want %s", cwd, got, err, want)
		}
	}
}

// refusingEmbedder answers like a server whose model can't take some texts.
type refusingEmbedder struct {
	conceptEmbedder
	refuse string
}

func (e *refusingEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	for _, s := range texts {
		if strings.Contains(s, e.refuse) {
			return nil, &embedRefused{"the input length exceeds the context length"}
		}
	}
	return e.conceptEmbedder.Embed(ctx, texts)
}

func TestSemanticSkipsRefusedText(t *testing.T) {
	_, _, sem := newSemanticFixture(t, &refusingEmbedder{refuse: "dark mode"}, "fake", t.TempDir())
	if err := sem.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if st := sem.Status(); st.Embedded != st.Total || st.Error != "" {
		t.Errorf("status %+v", st)
	}
	// A server that refuses everything is broken, and that should show.
	_, _, sem = newSemanticFixture(t, &refusingEmbedder{refuse: ""}, "fake", t.TempDir())
	if err := sem.Sync(context.Background()); err == nil || sem.Status().Error == "" {
		t.Error("a missing model should be reported")
	}
}

func TestCurrentModelsPriced(t *testing.T) {
	for _, m := range []string{"claude-opus-5-6", "claude-sonnet-5-6", "claude-fable-5-2", "claude-mythos-5-2", "gpt-6.3-astra", "gpt-6.2-sol", "gpt-6.1-terra", "gpt-6-luna"} {
		if prices.lookup(m) == nil {
			t.Errorf("%s has no price", m)
		}
	}
}

// Only a real shell's -c is unwrapped to the command it runs.
func TestCodexShellUnwrap(t *testing.T) {
	for _, c := range []struct {
		argv []string
		want string
	}{
		{[]string{"/bin/bash", "-lc", "go test ./..."}, "go test ./..."},
		{[]string{"zsh", "-c", "ls"}, "ls"},
		{[]string{"/usr/bin/fish", "-c", "ls"}, "ls"},
		{[]string{"pwsh", "-Command", "ls"}, "ls"},
		{[]string{"ssh", "-i", "key.pem"}, "ssh -i key.pem"},
		{[]string{"trash", "-f", "old.txt"}, "trash -f old.txt"},
		{[]string{"bash", "-x", "run.sh"}, "bash -x run.sh"},
		{[]string{"ssh", "-c", "aes128-ctr"}, "ssh -c aes128-ctr"},
	} {
		cmd, _ := json.Marshal(c.argv)
		tr := &Transcript{Session: &Session{}}
		(&codexProvider{}).addDone(tr, &codexDone{Type: "CommandExecution", ID: "x", Command: cmd}, time.Time{}, true, map[string]int{}, map[string]bool{}, map[string]bool{})
		if e := tr.Events[0]; e.Summary != c.want || e.Input != "$ "+c.want {
			t.Errorf("%v: summary %q, input %q", c.argv, e.Summary, e.Input)
		}
		if s, _ := shellSummary(c.argv); s != c.want {
			t.Errorf("%v: a direct call shows %q", c.argv, s)
		}
	}
}
