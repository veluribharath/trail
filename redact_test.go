package main

import (
	"strings"
	"testing"
)

func TestRedact(t *testing.T) {
	gone := map[string]string{
		"aws":       "aws_access_key_id = AKIA" + "IOSFODNN7EXAMPLE",
		"github":    "git push https://ghp_" + "0123456789abcdefghijABCDEFGHIJ0123@github.com/x/y",
		"pat":       "GH_TOKEN=github_pat_" + "11ABCDEFG0123456789_abcdefghijklmnopqrstuvwxyz",
		"anthropic": "export ANTHROPIC_API_KEY=sk-" + "ant-api03-abcdefghijklmnopqrstuvwxyz0123456789",
		"openai":    `{"key": "sk-` + `proj-abcdefghijklmnopqrstuvwxyz012345"}`,
		"slack":     "xox" + "b-1234567890-abcdefghijklmn",
		"stripe":    "sk_" + "live_abcdefghijklmnop1234",
		"google":    "AIza" + "SyA1234567890abcdefghijklmnopqrstuv",
		"jwt":       "Authorization: Bearer eyJhbGciOiJIUzI1NiJ9." + "eyJzdWIiOiIxMjM0NTY3ODkwIn0.dozjgNryP4J3jVmNHl0w5N_XgL0n3I9PlFUP0THsR8U",
		"bearer":    "curl -H 'Authorization: Bearer 3f9a8b7c6d5e4f3a2b1c'",
		"url":       "DATABASE_URL=postgres://app:hunter2secret@db.internal:5432/app",
		"password":  `password: "Tr0ub4dor&3"`,
		"secret":    "CLIENT_SECRET=a8f5f167f44f4964e6c998dee827110c",
		"entropy":   "value Zk9xR2pLbW5PcFFyU3R1VndYeVo0NTY3ODkwMTIz end",
		"pem":       "-----BEGIN RSA PRIVATE " + "KEY-----\nMIIEowIBAAKCAQEA\n-----END RSA PRIVATE KEY-----",
		"pem cut":   "-----BEGIN OPENSSH PRIVATE " + "KEY-----\nb3BlbnNzaC1rZXktdjEAAAAA",
	}
	secrets := map[string]string{
		"aws": "AKIAIOSFODNN7EXAMPLE", "github": "ghp_0123", "pat": "github_pat_11", "anthropic": "sk-ant-api03",
		"openai": "sk-proj", "slack": "xoxb-", "stripe": "sk_live_", "google": "AIzaSy", "jwt": "eyJhbGci",
		"bearer": "3f9a8b7c", "url": "hunter2", "password": "Tr0ub4dor", "secret": "a8f5f167",
		"entropy": "Zk9xR2pL", "pem": "MIIEow", "pem cut": "b3BlbnNz",
	}
	for name, in := range gone {
		out := Redact(in)
		if strings.Contains(out, secrets[name]) || !strings.Contains(out, redacted) {
			t.Errorf("%s: %q -> %q", name, in, out)
		}
	}
	if got := Redact("postgres://app:hunter2secret@db"); got != "postgres://app:"+redacted+"@db" {
		t.Errorf("url keeps the user and host: %q", got)
	}

	kept := []string{
		"token := os.Getenv(\"GITHUB_TOKEN\")",
		"password = request.form.password",
		"apiKey: process.env.API_KEY",
		"max_tokens=4096, input_tokens: 12345",
		"commit 9fceb02d0ae598e95dc970b74767f19372d61af8",
		"session 0199aaaa-bbbb-7ccc-8ddd-eeeeffff0000",
		"author: veluribharath",
		"Bearer token missing",
		"func TestRedactKeepsOrdinaryCode(t *testing.T)",
		"/home/me/projects/MyApp2/src/components/Header.tsx",
		"PWD=/home/me/app2",
		"token_file=/run/secrets/api2",
		"AuthorDate: 2026-10-01T10:00:00",
	}
	for _, in := range kept {
		if out := Redact(in); out != in {
			t.Errorf("over-redacted %q -> %q", in, out)
		}
	}
}

// Passwords made of ordinary words, where the place says what they are.
func TestRedactByPlace(t *testing.T) {
	word := "correcthorse" + "battery"
	for _, in := range []string{
		"PGPASSWORD=" + word + " psql -h db",
		"export DB_PASSWORD='" + word + "'",
		"MYSQL_ROOT_PASSWORD=" + word,
		"DEPLOY_TOKEN=" + word,
		"STRIPE_KEY=" + word,
		"mysql -u root -p" + word + " shop",
		"mysqldump --single-transaction \\\n  -p'" + word + "' shop > x.sql",
		"sshpass -p " + word + " ssh box",
		"curl -s -u admin:" + word + " https://x.example",
		"curl --user=admin:" + word + " https://x.example",
		"tool --password=" + word,
		"Authorization: Bearer " + word,
		`-H "Authorization: Basic ` + word + `"`,
		"sent bearer " + word + "staple",
	} {
		if out := Redact(in); strings.Contains(out, word) || !strings.Contains(out, redacted) {
			t.Errorf("%q -> %q", in, out)
		}
	}
	if out := Redact("PASSWORD=abc1 API_KEY=xyz9"); out != "PASSWORD="+redacted+" API_KEY="+redacted {
		t.Errorf("short values: %q", out)
	}
	for _, in := range []string{
		`PGPASSWORD="$DB_PASS" psql`,
		"API_KEY=os.environ['X']",
		"API_KEY=process.env.API_KEY",
		"MAX_TOKENS=4096",
		"SSH_KEY=~/.ssh/id_ed25519",
		"mysql -u root -p shop",
		"mysql --port 3306 --protocol=tcp",
		"mkdir -p a/b && cp -p x y",
		"curl -u admin https://x.example:8443/path",
		"Authorization: Bearer $TOKEN",
		"Authorization: Bearer <token>",
		"the token authentication middleware",
		"USE_TOKEN=true",
	} {
		if out := Redact(in); out != in {
			t.Errorf("over-redacted %q -> %q", in, out)
		}
	}
}

func TestRedactTranscript(t *testing.T) {
	key := "sk-" + "ant-api03-abcdefghijklmnopqrstuvwxyz0123456789"
	tr := &Transcript{
		Session: &Session{Title: "use " + key, Prompt: key},
		Events:  []Event{{Text: key, Input: key, Output: key, Summary: key}},
		Changes: []FileChange{{Hunks: []Hunk{{Old: key, New: key}}}},
	}
	RedactTranscript(tr)
	e, h := tr.Events[0], tr.Changes[0].Hunks[0]
	for _, s := range []string{tr.Session.Title, tr.Session.Prompt, e.Text, e.Input, e.Output, e.Summary, h.Old, h.New} {
		if strings.Contains(s, "sk-ant") {
			t.Errorf("left a key: %q", s)
		}
	}
}

// A secret is hidden whole, wherever on the line it is and however quoted.
func TestRedactWhole(t *testing.T) {
	for in, want := range map[string]string{
		`TOKEN=correcthorse`:                                  `TOKEN=[redacted]`,
		`export SECRET=correcthorse`:                          `export SECRET=[redacted]`,
		`PGPASSWORD="correct horse battery" psql -h db`:       `PGPASSWORD="[redacted]" psql -h db`,
		`PGPASSWORD='correct horse battery' psql -h db`:       `PGPASSWORD='[redacted]' psql -h db`,
		`{"cmd":"PGPASSWORD=\"correct horse battery\" psql"}`: `{"cmd":"PGPASSWORD=\"[redacted]\" psql"}`,
		`PASSWORD="say \"correct horse\" twice" run`:          `PASSWORD="[redacted]" run`,
		`PASSWORD="correct horse bat`:                         `PASSWORD="[redacted]`,
		`DEPLOY_TOKEN="correct horse battery" run`:            `DEPLOY_TOKEN="[redacted]" run`,
		`password: "Tr0ub4dor&3 horse battery", user: "me"`:   `password: "[redacted]", user: "me"`,
		`tool --password="correct horse battery" -v`:          `tool --password="[redacted]" -v`,
		`tool --password "correct horse battery" -v`:          `tool --password "[redacted]" -v`,
		`--password=correcthorse -v`:                          `--password=[redacted] -v`,
		`["tool","--password=correcthorse","-v"]`:             `["tool","--password=[redacted]","-v"]`,
		`mysql -u root -p'correct horse' shop`:                `mysql -u root -p'[redacted]' shop`,
		`sshpass -p "correct horse" ssh box`:                  `sshpass -p "[redacted]" ssh box`,
		`curl -u "me:correct horse" https://x.example`:        `curl -u "me:[redacted]" https://x.example`,
		`curl -u me:'correct horse' https://x.example`:        `curl -u me:'[redacted]' https://x.example`,
		`curl -U px:correcthorse -u me:batterystaple x.test`:  `curl -U px:[redacted] -u me:[redacted] x.test`,
		`curl -u a:correcthorse x.test -: -u b:battery y`:     `curl -u a:[redacted] x.test -: -u b:[redacted] y`,
		`curl "https://x.test?a=1&b=2" -su me:correcthorse`:   `curl "https://x.test?a=1&b=2" -su me:[redacted]`,
		"curl -d '{\n\"a\": 1\n}' -u me:correcthorse x.test":  "curl -d '{\n\"a\": 1\n}' -u me:[redacted] x.test",
	} {
		if out := Redact(in); out != want {
			t.Errorf("%q\n got %q\nwant %q", in, out, want)
		}
	}
	for _, in := range []string{
		`TOKEN="$(gh auth token)"`,
		`SECRET=$1`,
		`TOKEN=1234`,
		`fmt.Println("TOKEN=" + tok, "and more words here")`,
		`{"a":"PASSWORD=","b":"some other words"}`,
		`password: "Enter your password"`,
		`password: 'Password is required'`,
		`curl https://x.test; docker run -u 1000:1000 img`,
		`ssh -p 2222 -u me:x box`,
		`pass --password to the tool`,
	} {
		if out := Redact(in); out != in {
			t.Errorf("over-redacted %q -> %q", in, out)
		}
	}
	// Hiding one value must not stop the next from being seen.
	if out := Redact(`password: "first token=Zz9!correcthorse"`); strings.Contains(out, "correcthorse") {
		t.Errorf("nested: %q", out)
	}
}
