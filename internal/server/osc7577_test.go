package server

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/bmux-dev/bmux/internal/config"
	"github.com/bmux-dev/bmux/internal/protocol"
)

func signOSC7577(body, token string) []byte {
	sum := sha256.Sum256([]byte(body + ":" + token))
	return []byte(body + ":mac=" + hex.EncodeToString(sum[:]))
}

func b64Argv(args ...string) string {
	encoded := make([]string, len(args))
	for i, arg := range args {
		encoded[i] = base64.StdEncoding.EncodeToString([]byte(arg))
	}
	return strings.Join(encoded, ",")
}

func TestParseOSC7577(t *testing.T) {
	const token = "AbCdEfGhIjKlMnOpQrStUvWxYz0123456789_-abcde"
	now := time.Unix(1_750_000_000, 0)
	ts := fmt.Sprintf("%d", now.Unix())

	t.Run("valid argv with spaces utf8 cwd and future ext key", func(t *testing.T) {
		cwd := "/tmp/my project/café"
		cwdB64 := base64.RawStdEncoding.EncodeToString([]byte(cwd)) // unpadded valid
		argvB64 := base64.StdEncoding.EncodeToString([]byte("/opt/homebrew/bin/nvim")) + "," +
			base64.RawStdEncoding.EncodeToString([]byte("-S")) + "," +
			base64.StdEncoding.EncodeToString([]byte("my session.vim"))
		body := fmt.Sprintf("ext=v2:time=%s:cwd=%s:pid=4242:argv=%s", ts, cwdB64, argvB64)
		rep, ok := parseOSC7577(signOSC7577(body, token), token, now)
		if !ok {
			t.Fatal("expected valid report to parse")
		}
		if rep.pid != 4242 || rep.clear || rep.cwd != cwd ||
			!reflect.DeepEqual(rep.argv, []string{"/opt/homebrew/bin/nvim", "-S", "my session.vim"}) {
			t.Fatalf("unexpected report: %+v", rep)
		}
	})

	t.Run("valid empty trailing arg and clear=1", func(t *testing.T) {
		body := fmt.Sprintf("pid=123:time=%s:argv=%s,", ts, base64.StdEncoding.EncodeToString([]byte("printf")))
		rep, ok := parseOSC7577(signOSC7577(body, token), token, now)
		if !ok || !reflect.DeepEqual(rep.argv, []string{"printf", ""}) {
			t.Fatalf("empty trailing arg failed: ok=%v rep=%+v", ok, rep)
		}

		clearBody := fmt.Sprintf("pid=123:time=%s:clear=1", ts)
		rep, ok = parseOSC7577(signOSC7577(clearBody, token), token, now)
		if !ok || !rep.clear || rep.pid != 123 || len(rep.argv) != 0 || rep.cwd != "" {
			t.Fatalf("clear=1 failed: ok=%v rep=%+v", ok, rep)
		}
	})

	t.Run("timestamp window boundaries", func(t *testing.T) {
		for _, delta := range []int64{-60, 0, 60} {
			body := fmt.Sprintf("pid=10:time=%d:argv=%s", now.Unix()+delta, b64Argv("nvim"))
			if _, ok := parseOSC7577(signOSC7577(body, token), token, now); !ok {
				t.Fatalf("delta %d should be within +-60s window", delta)
			}
		}
		for _, delta := range []int64{-61, 61} {
			body := fmt.Sprintf("pid=10:time=%d:argv=%s", now.Unix()+delta, b64Argv("nvim"))
			if _, ok := parseOSC7577(signOSC7577(body, token), token, now); ok {
				t.Fatalf("delta %d should be outside +-60s window", delta)
			}
		}
	})

	tooMany := make([]string, config.MaxResumeArgs+1)
	for i := range tooMany {
		tooMany[i] = "x"
	}

	validCwd := base64.StdEncoding.EncodeToString([]byte("/tmp/work"))
	validArgv := b64Argv("nvim")
	goodBody := fmt.Sprintf("pid=42:time=%s:argv=%s", ts, validArgv)
	goodSigned := signOSC7577(goodBody, token)

	badCases := []struct {
		name    string
		payload []byte
		token   string
	}{
		{"empty payload", nil, token},
		{"empty token", goodSigned, ""},
		{"wrong token", goodSigned, "wrong-token"},
		{"oversized payload", signOSC7577("pid=1:time="+ts+":argv="+strings.Repeat("x", osc7577MaxPayloadBytes), token), token},
		{"bad mac", []byte(goodBody + ":mac=" + strings.Repeat("0", 64)), token},
		{"uppercase mac", append([]byte(goodBody+":mac="), []byte(strings.ToUpper(string(goodSigned[len(goodSigned)-64:])))...), token},
		{"short mac", []byte(goodBody + ":mac=abcd"), token},
		{"mac not last", func() []byte {
			first := signOSC7577(fmt.Sprintf("pid=42:time=%s", ts), token)
			return signOSC7577(string(first)+":argv="+validArgv, token)
		}(), token},
		{"duplicate pid", signOSC7577(fmt.Sprintf("pid=42:pid=43:time=%s:argv=%s", ts, validArgv), token), token},
		{"missing pid", signOSC7577(fmt.Sprintf("time=%s:argv=%s", ts, validArgv), token), token},
		{"missing time", signOSC7577(fmt.Sprintf("pid=42:argv=%s", validArgv), token), token},
		{"pid zero", signOSC7577(fmt.Sprintf("pid=0:time=%s:argv=%s", ts, validArgv), token), token},
		{"pid signed plus", signOSC7577(fmt.Sprintf("pid=+42:time=%s:argv=%s", ts, validArgv), token), token},
		{"pid non-numeric", signOSC7577(fmt.Sprintf("pid=abc:time=%s:argv=%s", ts, validArgv), token), token},
		{"both argv and clear", signOSC7577(fmt.Sprintf("pid=42:time=%s:argv=%s:clear=1", ts, validArgv), token), token},
		{"neither argv nor clear", signOSC7577(fmt.Sprintf("pid=42:time=%s", ts), token), token},
		{"clear=0", signOSC7577(fmt.Sprintf("pid=42:time=%s:clear=0", ts), token), token},
		{"clear with cwd", signOSC7577(fmt.Sprintf("pid=42:time=%s:cwd=%s:clear=1", ts, validCwd), token), token},
		{"empty argv value", signOSC7577(fmt.Sprintf("pid=42:time=%s:argv=", ts), token), token},
		{"relative argv0", signOSC7577(fmt.Sprintf("pid=42:time=%s:argv=%s", ts, b64Argv("./nvim")), token), token},
		{"parent argv0", signOSC7577(fmt.Sprintf("pid=42:time=%s:argv=%s", ts, b64Argv("../nvim")), token), token},
		{"non-clean abs argv0", signOSC7577(fmt.Sprintf("pid=42:time=%s:argv=%s", ts, b64Argv("/usr/bin/../evil")), token), token},
		{"root argv0", signOSC7577(fmt.Sprintf("pid=42:time=%s:argv=%s", ts, b64Argv("/")), token), token},
		{"trailing slash argv0", signOSC7577(fmt.Sprintf("pid=42:time=%s:argv=%s", ts, b64Argv("/usr/bin/")), token), token},
		{"control char in arg", signOSC7577(fmt.Sprintf("pid=42:time=%s:argv=%s", ts, b64Argv("nvim", "a\nb")), token), token},
		{"relative cwd", signOSC7577(fmt.Sprintf("pid=42:time=%s:cwd=%s:argv=%s", ts, base64.StdEncoding.EncodeToString([]byte("work")), validArgv), token), token},
		{"non-clean cwd", signOSC7577(fmt.Sprintf("pid=42:time=%s:cwd=%s:argv=%s", ts, base64.StdEncoding.EncodeToString([]byte("/tmp/../etc")), validArgv), token), token},
		{"empty cwd", signOSC7577(fmt.Sprintf("pid=42:time=%s:cwd=:argv=%s", ts, validArgv), token), token},
		{"control char cwd", signOSC7577(fmt.Sprintf("pid=42:time=%s:cwd=%s:argv=%s", ts, base64.StdEncoding.EncodeToString([]byte("/tmp/\x07")), validArgv), token), token},
		{"invalid utf8 arg", signOSC7577(fmt.Sprintf("pid=42:time=%s:argv=%s", ts, base64.StdEncoding.EncodeToString([]byte{0xff, 0xfe})), token), token},
		{"url-safe base64 rejected", signOSC7577(fmt.Sprintf("pid=42:time=%s:argv=%s", ts, base64.RawURLEncoding.EncodeToString([]byte("?>?>?"))), token), token},
		{"too many args", signOSC7577(fmt.Sprintf("pid=42:time=%s:argv=%s", ts, b64Argv(tooMany...)), token), token},
		{"argv exceeds max bytes", signOSC7577(fmt.Sprintf("pid=42:time=%s:argv=%s", ts, b64Argv("nvim", strings.Repeat("a", config.MaxResumeBytes))), token), token},
		{"missing equals", signOSC7577(fmt.Sprintf("pid=42:time=%s:bogus:argv=%s", ts, validArgv), token), token},
	}

	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			if rep, ok := parseOSC7577(tc.payload, tc.token, now); ok {
				t.Fatalf("expected rejection for %s, got %+v", tc.name, rep)
			}
		})
	}
}

func FuzzParseOSC7577(f *testing.F) {
	const token = "fuzz-token-0123456789abcdefghijklmnopqrstuvwxyz"
	now := time.Unix(1_750_000_000, 0)
	f.Add(signOSC7577(fmt.Sprintf("pid=123:time=%d:cwd=%s:argv=%s", now.Unix(), base64.StdEncoding.EncodeToString([]byte("/tmp")), b64Argv("nvim", "-R")), token))
	f.Add(signOSC7577(fmt.Sprintf("pid=123:time=%d:clear=1", now.Unix()), token))
	f.Add([]byte("pid=1:time=0:clear=1:mac=" + strings.Repeat("a", 64)))
	f.Add([]byte(":mac="))

	f.Fuzz(func(t *testing.T, data []byte) {
		rep, ok := parseOSC7577(data, token, now)
		if !ok {
			return
		}
		if rep.pid <= 0 {
			t.Fatalf("accepted non-positive pid %d", rep.pid)
		}
		if rep.clear == (len(rep.argv) > 0) {
			t.Fatalf("clear=%v argv=%v violated XOR", rep.clear, rep.argv)
		}
		if rep.cwd != "" && !validOSC7577Cwd(rep.cwd) {
			t.Fatalf("accepted invalid cwd %q", rep.cwd)
		}
		if validateResume(rep.argv) != nil {
			t.Fatalf("accepted invalid argv %v", rep.argv)
		}
	})
}

func writeOSC7577Emitter(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "emit-osc7577.sh")
	script := `#!/bin/sh
# Usage: emit-osc7577.sh <pid> <cwd_b64> <argv_b64> [clear]
pid="$1"
cwd_b64="$2"
argv_b64="$3"
clear="$4"
ts=$(date +%s)
if [ "$clear" = "clear" ]; then
  body="pid=${pid}:time=${ts}:clear=1"
elif [ -n "$cwd_b64" ]; then
  body="pid=${pid}:time=${ts}:cwd=${cwd_b64}:argv=${argv_b64}"
else
  body="pid=${pid}:time=${ts}:argv=${argv_b64}"
fi
if command -v sha256sum >/dev/null 2>&1; then
  mac=$(printf '%s:%s' "$body" "$OSC7577_TOKEN" | sha256sum | awk '{print $1}')
elif command -v shasum >/dev/null 2>&1; then
  mac=$(printf '%s:%s' "$body" "$OSC7577_TOKEN" | shasum -a 256 | awk '{print $1}')
else
  mac=$(printf '%s:%s' "$body" "$OSC7577_TOKEN" | openssl dgst -sha256 -r | awk '{print $1}')
fi
printf '\033]7577;%s:mac=%s\033\\' "$body" "$mac"
`
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestOSC7577TokenInjectionAndStripping(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("OSC7577_TOKEN", "inherited-bad-token")

	srv := New("/bin/sh")
	defer srv.Close()
	if r := srv.request(protocol.Request{Op: "create", Name: "tok", Dir: t.TempDir(), Width: 80, Height: 24}); r.Error != "" {
		t.Fatal(r.Error)
	}
	s := srv.sessions["tok"]
	if err := s.input(protocol.Request{Op: "split", Direction: "horizontal"}); err != nil {
		t.Fatal(err)
	}
	tok1, tok2 := s.panes[1].oscToken, s.panes[2].oscToken
	tokenPattern := regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
	if !tokenPattern.MatchString(tok1) || !tokenPattern.MatchString(tok2) || tok1 == tok2 || tok1 == "inherited-bad-token" {
		t.Fatalf("unexpected pane tokens: p1=%q p2=%q", tok1, tok2)
	}

	// Verify the shell inside pane 1 received the 43-char token and not the inherited one.
	cmd := `if [ -n "$OSC7577_TOKEN" ] && [ "$OSC7577_TOKEN" != "inherited-bad-token" ]; then printf 'TOK_LEN_%d\n' "${#OSC7577_TOKEN}"; fi` + "\n"
	if err := s.input(protocol.Request{Op: "paste", PaneID: 1, Text: cmd}); err != nil {
		t.Fatal(err)
	}
	awaitFrame(t, s.panes[1], func(f *protocol.TerminalFrame) bool {
		return strings.Contains(frameText(f), "TOK_LEN_43")
	})
}

func TestOSC7577RestartWithCwdAndAbsolutePath(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "state", "sessions.json")
	root := realDir(t, t.TempDir())
	sub1 := filepath.Join(root, "sub1")
	sub2 := filepath.Join(root, "sub2")
	for _, d := range []string{sub1, sub2} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	sub1, sub2 = realDir(t, sub1), realDir(t, sub2)
	emitter := writeOSC7577Emitter(t)

	first := persistentServer(t, path)
	if r := first.request(protocol.Request{Op: "create", Name: "osc", Dir: root, Width: 120, Height: 40}); r.Error != "" {
		t.Fatal(r.Error)
	}
	sess := first.sessions["osc"]
	if err := sess.input(protocol.Request{Op: "split", Direction: "horizontal"}); err != nil {
		t.Fatal(err)
	}

	// Pane 1 uses a plain command name and reports sub1 as cwd.
	cwd1B64 := base64.StdEncoding.EncodeToString([]byte(sub1))
	argv1B64 := b64Argv("printf", "OSC_%s\\n", "RESTORED_PLAIN")
	// Pane 2 uses a clean absolute path (/bin/sh) and reports sub2 as cwd.
	cwd2B64 := base64.StdEncoding.EncodeToString([]byte(sub2))
	argv2B64 := b64Argv("/bin/sh", "-c", "printf 'OSC_ABS_RESTORED\\n'")

	if err := sess.input(protocol.Request{Op: "paste", PaneID: 1, Text: fmt.Sprintf("%s $$ %s %s && printf 'EMITTED_%%s\\n' 1\n", emitter, cwd1B64, argv1B64)}); err != nil {
		t.Fatal(err)
	}
	if err := sess.input(protocol.Request{Op: "paste", PaneID: 2, Text: fmt.Sprintf("%s $$ %s %s && printf 'EMITTED_%%s\\n' 2\n", emitter, cwd2B64, argv2B64)}); err != nil {
		t.Fatal(err)
	}
	awaitFrame(t, sess.panes[1], func(f *protocol.TerminalFrame) bool { return strings.Contains(frameText(f), "EMITTED_1") })
	awaitFrame(t, sess.panes[2], func(f *protocol.TerminalFrame) bool { return strings.Contains(frameText(f), "EMITTED_2") })
	first.Close()

	state := readState(t, path)
	want := []paneSnapshot{
		{ID: 1, Dir: sub1, Resume: []string{"printf", "OSC_%s\\n", "RESTORED_PLAIN"}, Reported: true},
		{ID: 2, Dir: sub2, Resume: []string{"/bin/sh", "-c", "printf 'OSC_ABS_RESTORED\\n'"}, Reported: true},
	}
	if got := state.Sessions[0].Panes; !reflect.DeepEqual(got, want) {
		t.Fatalf("saved panes:\n got %+v\nwant %+v", got, want)
	}

	second := persistentServer(t, path)
	defer second.Close()
	restored := second.sessions["osc"]
	if restored == nil {
		t.Fatal("session was not restored")
	}
	awaitCwd(t, restored.panes[1], sub1)
	awaitCwd(t, restored.panes[2], sub2)
	awaitFrame(t, restored.panes[1], func(f *protocol.TerminalFrame) bool { return strings.Contains(frameText(f), "OSC_RESTORED_PLAIN") })
	awaitFrame(t, restored.panes[2], func(f *protocol.TerminalFrame) bool { return strings.Contains(frameText(f), "OSC_ABS_RESTORED") })
}

func TestOSC7577ClearProcessExitAndWrongSessionPID(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	srv := New("/bin/sh")
	defer srv.Close()
	// Disable agent detection to verify OSC 7577 liveness cleanup works independently.
	useConfig(t, srv, "[agents]\ndetect = false\n")

	root := realDir(t, t.TempDir())
	emitter := writeOSC7577Emitter(t)
	if r := srv.request(protocol.Request{Op: "create", Name: "life", Dir: root, Width: 100, Height: 30}); r.Error != "" {
		t.Fatal(r.Error)
	}
	sess := srv.sessions["life"]
	argvB64 := b64Argv("printf", "SHOULD_CLEAR\\n")

	// 1. Report + clear=1 from shell PID removes the record.
	if err := sess.input(protocol.Request{
		Op:     "paste",
		PaneID: 1,
		Text:   fmt.Sprintf("%s $$ '' %s && %s $$ '' '' clear && printf 'CLEARED_%%s\\n' OK\n", emitter, argvB64, emitter),
	}); err != nil {
		t.Fatal(err)
	}
	awaitFrame(t, sess.panes[1], func(f *protocol.TerminalFrame) bool { return strings.Contains(frameText(f), "CLEARED_OK") })
	if snap, ok := sess.persistentState(); !ok || len(snap.Panes[0].Resume) != 0 {
		t.Fatalf("clear=1 left resume behind: %+v", snap.Panes[0])
	}

	// 2. Child process exits without clear=1: record is cleaned up on sampleAgents().
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	childCmd := fmt.Sprintf("sh -c 'echo $$ > %s; %s $$ \"\" %s; exec sleep 30' &\n", pidFile, emitter, argvB64)
	if err := sess.input(protocol.Request{Op: "paste", PaneID: 1, Text: childCmd}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		snap, ok := sess.persistentState()
		if ok && len(snap.Panes[0].Resume) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for child OSC 7577 record")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := sess.input(protocol.Request{Op: "paste", PaneID: 1, Text: fmt.Sprintf("kill $(cat %s) && wait && printf 'CHILD_%%s\\n' DEAD\n", pidFile)}); err != nil {
		t.Fatal(err)
	}
	awaitFrame(t, sess.panes[1], func(f *protocol.TerminalFrame) bool { return strings.Contains(frameText(f), "CHILD_DEAD") })
	sess.sampleAgents()
	if snap, ok := sess.persistentState(); !ok || len(snap.Panes[0].Resume) != 0 {
		t.Fatalf("exited process kept stale resume: %+v", snap.Panes[0])
	}

	// 3. Wrong-session PID (pid=1) signed with valid token is never persisted.
	if err := sess.input(protocol.Request{
		Op:     "paste",
		PaneID: 1,
		Text:   fmt.Sprintf("%s 1 '' %s && printf 'PID1_%%s\\n' SENT\n", emitter, argvB64),
	}); err != nil {
		t.Fatal(err)
	}
	awaitFrame(t, sess.panes[1], func(f *protocol.TerminalFrame) bool { return strings.Contains(frameText(f), "PID1_SENT") })
	if snap, ok := sess.persistentState(); !ok || len(snap.Panes[0].Resume) != 0 {
		t.Fatalf("wrong-session pid=1 was persisted: %+v", snap.Panes[0])
	}
}

func TestOSC7577ConfigEnableAndAllowlist(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	root := realDir(t, t.TempDir())
	emitter := writeOSC7577Emitter(t)

	srv := New("/bin/sh")
	defer srv.Close()
	if r := srv.request(protocol.Request{Op: "create", Name: "cfg", Dir: root, Width: 100, Height: 30}); r.Error != "" {
		t.Fatal(r.Error)
	}
	sess := srv.sessions["cfg"]

	// Emit for /usr/local/bin/nvim while defaults are active.
	nvimB64 := b64Argv("/usr/local/bin/nvim", "main.go")
	if err := sess.input(protocol.Request{Op: "paste", PaneID: 1, Text: fmt.Sprintf("%s $$ '' %s && printf 'NVIM_%%s\\n' SENT\n", emitter, nvimB64)}); err != nil {
		t.Fatal(err)
	}
	awaitFrame(t, sess.panes[1], func(f *protocol.TerminalFrame) bool { return strings.Contains(frameText(f), "NVIM_SENT") })

	// Allowlist naming "nvim" permits "/usr/local/bin/nvim" by basename.
	useConfig(t, srv, "[restore]\nosc7577-allow = [\"nvim\"]\n")
	if snap, _ := sess.persistentState(); !reflect.DeepEqual(snap.Panes[0].Resume, []string{"/usr/local/bin/nvim", "main.go"}) {
		t.Fatalf("basename allowlist rejected nvim: %+v", snap.Panes[0])
	}

	// Exact path allowlist for a different path rejects "/usr/local/bin/nvim".
	useConfig(t, srv, "[restore]\nosc7577-allow = [\"/usr/bin/nvim\"]\n")
	if snap, _ := sess.persistentState(); len(snap.Panes[0].Resume) != 0 {
		t.Fatalf("mismatched path allowlist should reject: %+v", snap.Panes[0])
	}

	// Allowlist re-matching exact path accepts it again, then osc7577=false blocks saving it.
	useConfig(t, srv, "[restore]\nosc7577-allow = [\"/usr/local/bin/nvim\"]\n")
	if snap, _ := sess.persistentState(); !reflect.DeepEqual(snap.Panes[0].Resume, []string{"/usr/local/bin/nvim", "main.go"}) {
		t.Fatalf("exact path allowlist should accept: %+v", snap.Panes[0])
	}
	useConfig(t, srv, "[restore]\nosc7577 = false\n")
	if snap, _ := sess.persistentState(); len(snap.Panes[0].Resume) != 0 {
		t.Fatalf("osc7577=false should suppress saving OSC resume: %+v", snap.Panes[0])
	}

	// New panes created while osc7577=false do not receive an OSC7577_TOKEN.
	if r := srv.request(protocol.Request{Op: "create", Name: "off", Dir: root, Width: 80, Height: 24}); r.Error != "" {
		t.Fatal(r.Error)
	}
	if got := srv.sessions["off"].panes[1].oscToken; got != "" {
		t.Fatalf("new pane got oscToken %q while osc7577=false", got)
	}
}
