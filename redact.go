package main

import (
	"regexp"
	"slices"
	"strings"
	"unicode"
)

// Redaction hides credentials in transcript text before it leaves trail:
// in an export someone may share, and in MCP results, which an agent sends
// to its model provider. It is pattern matching, so it catches the common
// shapes of keys and tokens, not every secret a transcript can hold.

const redacted = "[redacted]"

type redactRule struct {
	// has, when set, skips text that holds none of these: a plain search is
	// far quicker than the pattern.
	has []string
	// in, when set, finds the commands the rule looks inside.
	in *regexp.Regexp
	re *regexp.Regexp
	// group is the submatch that holds the secret, or the first of several
	// ways to write it; 0 is the whole match.
	group int
	// keep, when set, vetoes a match that only looks like a secret.
	keep func(secret string) bool
}

// quoted is a value in quotes, or in the escaped quotes of a command inside
// JSON, to the closing quote or the end of the line. It can't start with what
// follows a closing quote in code, as in "PASSWORD=" + x.
const quoted = `(?:\\"([^\s,;)+\]}"\\][^"\\\n]+)|"([^\s,;)+\]}"\\](?:[^"\\\n]|\\.)+)|'([^\s,;)+\]}'][^'\n]+))`

const (
	envPassword = `\b(?:[A-Z][A-Z0-9_]*_)?(?:[A-Z0-9]*PASSWORD|PASSWD|PASSPHRASE)=`
	envToken    = `\b(?:(?:[A-Z][A-Z0-9_]*)?(?:SECRET|TOKEN)|[A-Z][A-Z0-9_]*_KEY)=`
	secretName  = `(?i)[A-Za-z0-9_.-]*(?:password|passwd|secret|token|api[_-]?key|access[_-]?key|private[_-]?key|credential|auth)[A-Za-z0-9_-]*["']?\s*(?::=|=|:)\s*`
	curlUser    = `\s(?:-[A-Za-z#]*[uU]|--user|--proxy-user)[\s=]*`
	// The rest of a command: to the end of the line, a pipe or the next
	// command, stepping over quoted text and continued lines.
	cmdRest = `\b(?:\\\n|"[^"]*"|'[^']*'|[^\n|;&])*`
)

var (
	mysqlCmd  = regexp.MustCompile(`\b(?:mysql|mysqldump|mysqladmin|mysqlimport|mariadb|mariadb-dump|mariadb-admin)` + cmdRest)
	curlCmd   = regexp.MustCompile(`\bcurl` + cmdRest)
	firstWord = regexp.MustCompile("^[^\\s\"'`,;(){}\\[\\]<>]*")
)

var redactRules = []redactRule{
	// A PEM private key, to its END line or, when the text was cut, to the end.
	{re: regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY( BLOCK)?-----.*?(-----END [A-Z0-9 ]*PRIVATE KEY( BLOCK)?-----|$)`)},
	{re: regexp.MustCompile(`\b(?:AKIA|ASIA|AGPA|AIDA|AROA|ANPA|ANVA|AIPA)[A-Z0-9]{16}\b`)},
	{re: regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,})`)},
	{re: regexp.MustCompile(`\bglpat-[A-Za-z0-9_-]{20,}`)},
	{re: regexp.MustCompile(`\bxox[abposr]-[A-Za-z0-9-]{10,}`)},
	{re: regexp.MustCompile(`https://hooks\.slack\.com/services/[A-Za-z0-9/_-]+`)},
	{re: regexp.MustCompile(`\b[sr]k_(?:live|test)_[A-Za-z0-9]{16,}`)},
	{re: regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{20,}`)}, // Anthropic, OpenAI and others
	{re: regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{35}`)},
	{re: regexp.MustCompile(`\b(?:npm_[A-Za-z0-9]{36}|hf_[A-Za-z0-9]{30,}|pypi-[A-Za-z0-9_-]{50,})`)},
	{re: regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}`)}, // JWT
	// Credentials in a URL: keep the scheme and user, hide the password.
	{re: regexp.MustCompile(`\b[a-zA-Z][a-zA-Z0-9+.-]*://[^/\s:@"']+:([^/\s@"']+)@`), group: 1},
	// In a header, whatever follows the scheme is the credential.
	{re: regexp.MustCompile(`(?i)\bauthorization["']?\s*[:=]\s*["']?(?:bearer|basic|token)\s+([A-Za-z0-9._~+/=-]{8,})`), group: 1, keep: placeholder},
	{re: regexp.MustCompile(`(?i)\b(?:bearer|basic|token)\s+([A-Za-z0-9._~+/=-]{12,})`), group: 1, keep: func(v string) bool { return wordLike(v) && !longRun.MatchString(v) }},
	// Passwords given on a command line. Each pair takes a quoted value whole,
	// spaces and all, then a bare one up to the next space.
	{has: []string{"mysql", "mariadb"}, in: mysqlCmd, re: regexp.MustCompile(`\s-p` + quoted), group: 1, keep: placeholder},
	{has: []string{"mysql", "mariadb"}, in: mysqlCmd, re: regexp.MustCompile(`\s-p["']?([^\s"']+)`), group: 1, keep: placeholder},
	{has: []string{"sshpass"}, re: regexp.MustCompile(`\bsshpass\s+-p\s*` + quoted), group: 1, keep: placeholder},
	{has: []string{"sshpass"}, re: regexp.MustCompile(`\bsshpass\s+-p\s*["']?([^\s"']+)`), group: 1, keep: placeholder},
	{has: []string{"curl"}, in: curlCmd, re: regexp.MustCompile(curlUser + `(?:\\"[^\s:"'\\]+:([^"\\\n]+)|"[^\s:"'\\]+:((?:[^"\\\n]|\\.)+)|'[^\s:"'\\]+:([^'\n]+))`), group: 1, keep: placeholder},
	{has: []string{"curl"}, in: curlCmd, re: regexp.MustCompile(curlUser + `[^\s:"'\\]+:` + quoted), group: 1, keep: placeholder},
	{has: []string{"curl"}, in: curlCmd, re: regexp.MustCompile(curlUser + `["']?[^\s:"']+:([^\s"']+)`), group: 1, keep: placeholder},
	{re: regexp.MustCompile(`(?i)(?:^|[\s"'` + "`" + `(\[,=])--?(?:password|passwd)(?:=|\s+)` + quoted), group: 1, keep: placeholder},
	{re: regexp.MustCompile(`(?i)(?:^|[\s"'` + "`" + `(\[,=])--?(?:password|passwd)=["']?([^\s"']{3,})`), group: 1, keep: placeholder},
	// Environment variables. NAME=value with a name like this is a setting,
	// not code, so an ordinary word is a secret too.
	{has: []string{"PASSW", "PASSPHRASE="}, re: regexp.MustCompile(envPassword + quoted), group: 1, keep: placeholder},
	{has: []string{"PASSW", "PASSPHRASE="}, re: regexp.MustCompile(envPassword + `["']?([^\s"'` + "`" + `;,(){}\[\]<>]{3,})`), group: 1, keep: placeholder},
	{has: []string{"SECRET=", "TOKEN=", "_KEY="}, re: regexp.MustCompile(envToken + quoted), group: 1, keep: func(v string) bool { return placeholder(v) || strings.Trim(v, "0123456789") == "" }},
	{has: []string{"SECRET=", "TOKEN=", "_KEY="}, re: regexp.MustCompile(envToken + `["']?([^\s"'` + "`" + `;,(){}\[\]<>]{4,})`), group: 1, keep: func(v string) bool { return placeholder(v) || strings.Trim(v, "0123456789") == "" }},
	// key = value, key: value, KEY=value, "key": "value" for names that say secret.
	// A quoted value is often a message ("Enter your password"), so its first
	// word has to look like a secret for the rest to go with it.
	{re: regexp.MustCompile(secretName + quoted), group: 1, keep: func(v string) bool {
		first := firstWord.FindString(v)
		return len(first) < 6 || wordLike(first)
	}},
	{re: regexp.MustCompile(secretName + `["']?([^\s"'` + "`" + `,;(){}\[\]<>]{6,})`), group: 1, keep: wordLike},
	// A long run that mixes upper case, lower case and digits is almost
	// always a key. Git hashes are lower case and survive.
	{re: regexp.MustCompile(`[A-Za-z0-9+=-]{32,}`), keep: notRandom},
}

// Redact returns s with anything that looks like a credential replaced.
func Redact(s string) string {
	if s == "" {
		return s
	}
	for _, r := range redactRules {
		s = r.apply(s)
	}
	return s
}

func (r redactRule) apply(s string) string {
	if r.has != nil && !slices.ContainsFunc(r.has, func(h string) bool { return strings.Contains(s, h) }) {
		return s
	}
	if r.in == nil {
		return r.hide(s)
	}
	return r.in.ReplaceAllStringFunc(s, r.hide)
}

func (r redactRule) hide(s string) string {
	ms := r.re.FindAllStringSubmatchIndex(s, -1)
	if ms == nil {
		return s
	}
	var b strings.Builder
	last := 0
	for _, m := range ms {
		g := r.group
		for g > 0 && 2*g+3 < len(m) && m[2*g] < 0 {
			g++ // the next way of writing the value
		}
		start, end := m[2*g], m[2*g+1]
		if start < 0 || start < last || (r.keep != nil && r.keep(s[start:end])) {
			continue
		}
		b.WriteString(s[last:start])
		b.WriteString(redacted)
		last = end
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

// longRun is letters only, longer than the words that follow "token" in prose.
var longRun = regexp.MustCompile(`^[A-Za-z]{20,}$`)

// placeholder reports whether a value where a secret belongs only refers to
// one: a variable, a path, or a lookup in code.
func placeholder(v string) bool {
	if strings.Contains(v, redacted) || strings.HasPrefix(v, "$") || strings.HasPrefix(v, "%") || strings.HasPrefix(v, "<") {
		return true
	}
	if strings.ContainsRune(v, '/') && strings.ContainsAny(v[:1], "/~.") {
		return true
	}
	for _, p := range []string{"os.", "process.env", "import.meta", "env.", "secrets.", "config.", "settings."} {
		if strings.HasPrefix(v, p) {
			return true
		}
	}
	switch strings.ToLower(v) {
	case "true", "false", "null", "none", "nil", "undefined":
		return true
	}
	return false
}

// wordLike reports whether a value after "token =" or "Bearer" is code
// rather than a secret: a name, a field, or a placeholder.
func wordLike(v string) bool {
	if strings.Contains(v, redacted) || strings.HasPrefix(v, "$") || strings.HasPrefix(v, "%") {
		return true
	}
	digits, upper := 0, 0
	if strings.Trim(v, "0123456789") == "" {
		return true // a count or a port: max_tokens=4096
	}
	if strings.ContainsRune(v, '/') && strings.ContainsAny(v[:1], "/~.") {
		return true // a path: token_file=/run/secrets/x
	}
	if dateLike.MatchString(v) {
		return true // AuthorDate: 2026-10-01T10:00
	}
	for _, c := range v {
		switch {
		case unicode.IsDigit(c):
			digits++
		case unicode.IsUpper(c):
			upper++
		case unicode.IsLower(c), c == '_', c == '.', c == '-':
		default:
			return false // symbols: likely a password
		}
	}
	// os.environ, process.env.API_KEY, my_api_key, getToken, YOUR_KEY_HERE
	if digits == 0 && (upper == 0 || strings.Contains(v, ".") || upper == len(v)-strings.Count(v, "_") || len(v) < 16) {
		return true
	}
	return false
}

var dateLike = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}`)

func notRandom(v string) bool {
	var lower, upper, digit bool
	for _, c := range v {
		switch {
		case c >= 'a' && c <= 'z':
			lower = true
		case c >= 'A' && c <= 'Z':
			upper = true
		case c >= '0' && c <= '9':
			digit = true
		}
	}
	return !(lower && upper && digit)
}

// RedactTranscript redacts a transcript in place: its title and prompt, every
// step's text, tool input and output, and the before and after of each edit.
func RedactTranscript(t *Transcript) {
	s := t.Session
	s.Title, s.Prompt = Redact(s.Title), Redact(s.Prompt)
	for i := range t.Events {
		e := &t.Events[i]
		e.Text, e.Summary, e.Input, e.Output = Redact(e.Text), Redact(e.Summary), Redact(e.Input), Redact(e.Output)
	}
	for i := range t.Changes {
		for j := range t.Changes[i].Hunks {
			h := &t.Changes[i].Hunks[j]
			h.Old, h.New = Redact(h.Old), Redact(h.New)
		}
	}
}
