package main

import (
	"bytes"
	"embed"
	"encoding/json"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

//go:embed web
var webFS embed.FS

type Server struct {
	index    *Index
	search   *Search
	semantic *Semantic // nil unless trail runs with -semantic
	retro    *RetroCache
	notes    *NoteStore
	home     string
	version  string
	hosts    []string // names besides localhost that the page may be opened by
}

func (s *Server) Handler() http.Handler {
	if s.retro == nil {
		s.retro = NewRetroCache(s.index)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/sessions", s.handleSessions)
	mux.HandleFunc("GET /api/session", s.handleSession)
	mux.HandleFunc("GET /api/commits", s.handleCommits)
	mux.HandleFunc("GET /api/commit", s.handleCommit)
	mux.HandleFunc("GET /api/live", s.handleLive)
	mux.HandleFunc("GET /api/search", s.handleSearch)
	mux.HandleFunc("GET /api/export", s.handleExport)
	mux.HandleFunc("GET /api/retro", s.handleRetro)
	mux.HandleFunc("GET /api/compare", s.handleCompare)
	mux.HandleFunc("PUT /api/notes", s.handleSetNotes)
	mux.HandleFunc("GET /api/blame", s.handleBlame)
	mux.HandleFunc("GET /api/stats", s.handleStats)
	mux.HandleFunc("GET /api/ping", s.handlePing)
	sub, _ := fs.Sub(webFS, "web")
	mux.Handle("GET /", noCache(http.FileServer(http.FS(sub))))
	return s.secure(mux)
}

func (s *Server) handleSessions(w http.ResponseWriter, r *http.Request) {
	maxAge := 5 * time.Second
	if r.URL.Query().Get("refresh") == "1" {
		maxAge = 0
	}
	status := s.index.Scan(maxAge)
	s.search.Kick()
	if s.semantic != nil {
		s.semantic.Kick()
	}
	notes, err := s.notes.All()
	resp := map[string]any{
		"home":      s.home,
		"version":   s.version,
		"providers": status,
		"sessions":  s.index.Sessions(),
		"notes":     notes,
	}
	if err != nil {
		resp["notesError"] = err.Error()
	}
	writeJSON(w, resp)
}

// handleSetNotes replaces one session's notes and bookmarks. It is the only
// request that writes anything, and it writes only trail's own notes file.
// Browsers send a JSON PUT across sites only after a CORS preflight, which
// this server never answers, and secure refuses cross-site fetches.
func (s *Server) handleSetNotes(w http.ResponseWriter, r *http.Request) {
	if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		fail(w, http.StatusUnsupportedMediaType, "send notes as application/json")
		return
	}
	key := r.URL.Query().Get("id")
	if s.index.Get(key) == nil {
		fail(w, http.StatusNotFound, "That session is no longer on disk. Refresh the list.")
		return
	}
	var n SessionNotes
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&n); err != nil {
		fail(w, http.StatusBadRequest, "couldn't read the notes: "+err.Error())
		return
	}
	stored, err := s.notes.Set(key, n)
	if err != nil {
		fail(w, http.StatusBadRequest, "couldn't save the notes: "+err.Error())
		return
	}
	writeJSON(w, map[string]any{"notes": stored})
}

func (s *Server) handleSession(w http.ResponseWriter, r *http.Request) {
	t, err := s.index.Load(r.URL.Query().Get("id"))
	if err != nil {
		fail(w, http.StatusNotFound, "That session is no longer on disk. Refresh the list.")
		return
	}
	writeJSON(w, t)
}

// handleSearch answers from whatever is indexed so far; while transcripts are
// still being read the result says so, and the page asks again.
func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	s.index.Scan(5 * time.Second)
	s.search.Kick()
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 200 {
		limit = 30
	}
	q, only := ParseQuery(r.URL.Query().Get("q")), r.URL.Query().Get("id")
	q.redact = r.URL.Query().Get("redact") == "1"
	res := s.search.Run(q, only, limit)
	if s.semantic != nil {
		s.semantic.Kick()
		res = s.semantic.Blend(r.Context(), q, res, only, limit)
	}
	writeJSON(w, res)
}

// handleExport sends one session as an offline HTML file. It's a download,
// so the browser asks where to save it; trail itself writes nothing. Anything
// that looks like a credential is hidden unless the request says redact=0.
func (s *Server) handleExport(w http.ResponseWriter, r *http.Request) {
	t, err := s.index.Load(r.URL.Query().Get("id"))
	if err != nil {
		fail(w, http.StatusNotFound, "That session is no longer on disk. Refresh the list.")
		return
	}
	var notes *SessionNotes
	if r.URL.Query().Get("notes") != "0" {
		notes = s.notes.Get(t.Session.Key)
	}
	var b bytes.Buffer
	if err := ExportHTMLNotes(r.Context(), &b, t, s.home, s.version, r.URL.Query().Get("redact") != "0", notes); err != nil {
		fail(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="`+exportName(t.Session)+`"`)
	w.Header().Set("Cache-Control", "no-store")
	w.Write(b.Bytes())
}

// handleRetro suggests instruction-file rules for one project. root must be
// a folder sessions are filed under, so it never reads an arbitrary path.
func (s *Server) handleRetro(w http.ResponseWriter, r *http.Request) {
	s.index.Scan(5 * time.Second)
	res, ok := s.retro.Build(r.URL.Query().Get("root"))
	if !ok {
		fail(w, http.StatusNotFound, "No sessions are filed under that folder. Refresh the list.")
		return
	}
	writeJSON(w, res)
}

// handleCompare sends two sessions' transcripts with the comparison of them.
func (s *Server) handleCompare(w http.ResponseWriter, r *http.Request) {
	var ts [2]*Transcript
	for i, k := range []string{"a", "b"} {
		t, err := s.index.Load(r.URL.Query().Get(k))
		if err != nil {
			fail(w, http.StatusNotFound, "One of these sessions is no longer on disk. Refresh the list.")
			return
		}
		ts[i] = t
	}
	writeJSON(w, map[string]any{"a": ts[0], "b": ts[1], "compare": Compare(ts[0], ts[1])})
}

// handlePing lets trail -mcp check that a window it found is trail, reading
// the same agent folders, before it searches through it.
func (s *Server) handlePing(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]any{"app": "trail", "version": s.version, "sources": s.index.Sources()})
}

// handleStats aggregates sessions by project, file, tool and agent. Tool and
// file numbers come from the search index, so while it is still reading
// transcripts the result says how far it got, and the page asks again.
func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	s.index.Scan(5 * time.Second)
	s.search.Kick()
	writeJSON(w, s.stats(r.URL.Query().Get("days"), r.URL.Query().Get("root"), r.URL.Query().Get("agents")))
}

// stats answers for the last days days ("" or "all" for everything).
func (s *Server) stats(days, root, agents string) *Stats {
	q := StatsQuery{Root: root, Agents: parseAgents(agents), To: time.Now()}
	if n, err := strconv.Atoi(days); err == nil && n > 0 {
		q.From = bucketStart(q.To.AddDate(0, 0, -n+1), "day")
	}
	per, total, pending := s.search.sessionStats()
	st := BuildStats(s.index.Sessions(), per, q)
	st.Total, st.Read = total, total-pending
	if total == 0 {
		// The first sync hasn't started counting yet.
		st.Total, st.Read = len(s.index.files()), 0
	}
	return st
}

func (s *Server) handleCommits(w http.ResponseWriter, r *http.Request) {
	t, err := s.index.Load(r.URL.Query().Get("id"))
	if err != nil {
		fail(w, http.StatusNotFound, "That session is no longer on disk. Refresh the list.")
		return
	}
	writeJSON(w, SessionCommits(r.Context(), t))
}

func (s *Server) handleCommit(w http.ResponseWriter, r *http.Request) {
	sess := s.index.Get(r.URL.Query().Get("id"))
	if sess == nil {
		fail(w, http.StatusNotFound, "That session is no longer on disk. Refresh the list.")
		return
	}
	patch, err := CommitPatch(r.Context(), sess.Cwd, r.URL.Query().Get("sha"))
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, map[string]string{"patch": patch})
}

// handleBlame attributes a file's lines to sessions. A relative path is read
// against the session named by id. Only files a session edited, or in a
// project folder some session ran in, can be read, so the page can't be used
// to read anything else.
func (s *Server) handleBlame(w http.ResponseWriter, r *http.Request) {
	p := strings.TrimSpace(r.URL.Query().Get("path"))
	if p == "~" || strings.HasPrefix(p, "~/") {
		p = filepath.Join(s.home, p[1:])
	}
	if p == "" {
		fail(w, http.StatusBadRequest, "Name a file.")
		return
	}
	if !filepath.IsAbs(p) {
		sess := s.index.Get(r.URL.Query().Get("id"))
		if sess == nil {
			fail(w, http.StatusBadRequest, "Give the file's full path, or a path inside a session's folder.")
			return
		}
		p = filepath.Join(sess.Cwd, p)
	}
	// Resolve the file itself too: a link inside a session folder must not
	// lead to a file outside every one.
	if r, err := filepath.EvalSymlinks(p); err == nil {
		p = r
	} else {
		p = realPath(filepath.Clean(p))
	}
	if !s.blameable(p) {
		fail(w, http.StatusForbidden, "trail only reads files your sessions edited, or inside project folders they ran in.")
		return
	}
	writeJSON(w, Blame(r.Context(), s.index, p))
}

// secretDirs hold credentials. Blame never reads inside them, whichever
// folder a session ran in.
var secretDirs = map[string]bool{".ssh": true, ".aws": true, ".azure": true, ".gnupg": true, ".kube": true, ".docker": true, ".password-store": true, "gcloud": true}

// blameable says whether blame may read the file at p, a path with its links
// resolved.
func (s *Server) blameable(p string) bool {
	for _, part := range strings.Split(filepath.ToSlash(p), "/") {
		if secretDirs[strings.ToLower(part)] {
			return false
		}
	}
	resolve := func(dir string) string {
		if d, err := filepath.EvalSymlinks(dir); err == nil {
			return d
		}
		return dir
	}
	home := s.home
	if home != "" {
		home = resolve(home)
	}
	for _, sess := range s.index.Sessions() {
		for _, dir := range []string{sess.Root, sess.Worktree, sess.Cwd} {
			if dir == "" || !filepath.IsAbs(dir) {
				continue
			}
			// A session run in the home folder, or above it, doesn't open
			// up everything there.
			if dir = resolve(dir); holdsHome(dir, home) {
				continue
			}
			if rel, err := filepath.Rel(dir, p); err == nil && rel != "." && !outside(rel) {
				return true
			}
		}
		for _, f := range sess.Files {
			if filepath.Base(f) != filepath.Base(p) {
				continue
			}
			if !filepath.IsAbs(f) {
				f = filepath.Join(sess.Cwd, f)
			}
			if realPath(filepath.Clean(f)) == p {
				return true
			}
		}
	}
	return false
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.Encode(v)
}

func fail(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func noCache(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		h.ServeHTTP(w, r)
	})
}

// secure keeps the page from loading anything off-box and refuses cross-site
// reads of the API, since transcripts can contain secrets. It also refuses
// requests addressed to a name trail doesn't know: a website can point its own
// name at this machine (DNS rebinding), and the browser then treats trail's
// pages as that site's.
func (s *Server) secure(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		if !s.knownHost(r.Host) {
			fail(w, http.StatusForbidden, "trail doesn't answer to the name in this address. Open it by IP address or as localhost, or start trail with -allow-host and the name.")
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/") {
			if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
				fail(w, http.StatusForbidden, "cross-site request refused")
				return
			}
		}
		h.ServeHTTP(w, r)
	})
}

// knownHost checks a request's Host header. An IP address is always fine,
// since rebinding needs a name, and so is any port, which an SSH tunnel may
// change.
func (s *Server) knownHost(host string) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.TrimSuffix(strings.ToLower(strings.Trim(host, "[]")), ".")
	if ip, _, _ := strings.Cut(host, "%"); net.ParseIP(ip) != nil {
		return true
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	for _, h := range s.hosts {
		if h != "" && host == strings.TrimSuffix(strings.ToLower(h), ".") {
			return true
		}
	}
	return false
}

// serverHosts lists the names the page may be opened by: the one trail
// listens on, those given with -allow-host, and, when other machines can
// reach it, this machine's own.
func serverHosts(listen, allow string) []string {
	hosts := []string{listen}
	for _, h := range strings.Split(allow, ",") {
		if h = strings.TrimSpace(h); h != "" {
			hosts = append(hosts, h)
		}
	}
	if ip := net.ParseIP(listen); listen != "localhost" && (ip == nil || !ip.IsLoopback()) {
		if name, err := os.Hostname(); err == nil && name != "" {
			hosts = append(hosts, name, name+".local")
		}
	}
	return hosts
}

func homeDir() string {
	h, _ := os.UserHomeDir()
	return h
}
