package server

import (
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/bmux-dev/bmux/internal/protocol"
)

// activity lists each pane's activity without its seq, which tests of seq
// itself check separately.
func activity(t *testing.T, s *session) map[int]protocol.PaneActivity {
	t.Helper()
	result := make(map[int]protocol.PaneActivity)
	for _, a := range s.status().Activity {
		a.Seq = 0
		result[a.Pane] = a
	}
	return result
}

func TestAttentionRequestsOnlyMarkUnviewedPanes(t *testing.T) {
	s := editorNavigationSession(t) // pane 1 left, pane 2 right and focused
	left, right := s.panes[1], s.panes[2]
	s.setViewing(true)

	for _, tc := range []struct {
		name, output string
		want         bool
	}{
		{"bell", "\a", true},
		{"OSC 9 notification", "\x1b]9;Claude needs your permission\a", true},
		{"OSC 777 notification", "\x1b]777;notify;Codex;turn complete\x1b\\", true},
		{"OSC 9;4 progress", "\x1b]9;4;1;50\a", false},
		{"OSC 777 other", "\x1b]777;preexec\a", false},
		{"OSC terminated by BEL", "\x1b]2;title\a", false},
	} {
		left.mu.Lock()
		left.attention = false
		left.mu.Unlock()
		left.apply([]byte(tc.output))
		if got := activity(t, s)[1].Attention; got != tc.want {
			t.Fatalf("%s: attention = %v, want %v", tc.name, got, tc.want)
		}
	}

	right.apply([]byte("\a"))
	if _, ok := activity(t, s)[2]; ok {
		t.Fatal("bell in the pane being viewed asked for attention")
	}

	// Losing terminal focus means nobody is looking, even at the focused pane.
	s.setViewing(false)
	right.apply([]byte("\a"))
	if !activity(t, s)[2].Attention {
		t.Fatal("bell while the client was unfocused was lost")
	}
	s.setViewing(true)
	if _, ok := activity(t, s)[2]; ok {
		t.Fatal("viewing the focused pane did not clear its attention")
	}

	// Moving focus to a pane marks it seen.
	left.apply([]byte("\a"))
	if err := s.input(protocol.Request{Op: "select-pane", PaneID: 1}); err != nil {
		t.Fatal(err)
	}
	if _, ok := activity(t, s)[1]; ok {
		t.Fatal("focusing a pane did not clear its attention")
	}
}

func TestAgentReportsDriveStateAndAttention(t *testing.T) {
	s := editorNavigationSession(t)
	s.setViewing(true) // pane 2 is viewed; pane 1 is not

	report := func(pane int, state, label string) {
		t.Helper()
		if err := s.reportAgent(pane, state, label, nil); err != nil {
			t.Fatal(err)
		}
	}
	report(1, protocol.AgentWorking, "claude")
	if got := activity(t, s)[1]; got != (protocol.PaneActivity{Pane: 1, Agent: "claude", State: protocol.AgentWorking, Window: 1, Index: 1}) {
		t.Fatalf("working: %+v", got)
	}
	report(1, protocol.AgentIdle, "")
	if got := activity(t, s)[1]; got != (protocol.PaneActivity{Pane: 1, Agent: "claude", State: protocol.AgentIdle, Attention: true, Window: 1, Index: 1}) {
		t.Fatalf("finished turn: %+v", got)
	}
	report(1, protocol.AgentWorking, "")
	report(1, protocol.AgentBlocked, "")
	if got := activity(t, s)[1]; got.State != protocol.AgentBlocked || !got.Attention {
		t.Fatalf("blocked: %+v", got)
	}
	report(1, protocol.AgentWorking, "")
	if activity(t, s)[1].Attention {
		t.Fatal("new work kept a stale attention flag")
	}
	report(1, protocol.AgentIdle, "")
	report(1, protocol.AgentIdle, "")
	if !activity(t, s)[1].Attention {
		t.Fatal("repeated idle cleared attention")
	}

	// The viewed pane reports state but never needs attention.
	report(2, protocol.AgentBlocked, "codex")
	if got := activity(t, s)[2]; got.State != protocol.AgentBlocked || got.Attention || got.Agent != "codex" {
		t.Fatalf("viewed blocked pane: %+v", got)
	}

	report(1, "clear", "")
	if _, ok := activity(t, s)[1]; ok {
		t.Fatal("clear left agent activity behind")
	}
	// An idle report without a preceding turn is not a completion.
	report(1, protocol.AgentIdle, "pi")
	if activity(t, s)[1].Attention {
		t.Fatal("idle without a finished turn asked for attention")
	}
	for _, bad := range []struct{ state, label string }{{"done", ""}, {"", ""}, {protocol.AgentIdle, "bad\x1bname"}, {protocol.AgentIdle, string(make([]byte, 41))}} {
		if err := s.reportAgent(1, bad.state, bad.label, nil); err == nil {
			t.Fatalf("accepted state %q label %q", bad.state, bad.label)
		}
	}
	for _, bad := range [][]string{{"./claude"}, {"/usr/bin/../claude"}, {""}, {"claude", "a\nb"}, make([]string, 65)} {
		if err := s.reportAgent(1, protocol.AgentIdle, "", bad); err == nil {
			t.Fatalf("accepted resume command %q", bad)
		}
	}
	if err := s.reportAgent(99, protocol.AgentIdle, "", nil); err == nil {
		t.Fatal("report for a missing pane was accepted")
	}
}

func TestAgentSeqChangesExactlyWhenStateDoes(t *testing.T) {
	s := editorNavigationSession(t)
	seq := func(pane int) uint64 {
		t.Helper()
		for _, a := range s.status().Activity {
			if a.Pane == pane {
				return a.Seq
			}
		}
		return 0
	}
	report := func(pane int, state string) uint64 {
		t.Helper()
		if err := s.reportAgent(pane, state, "omp", nil); err != nil {
			t.Fatal(err)
		}
		return seq(pane)
	}
	working := report(1, protocol.AgentWorking)
	if working == 0 {
		t.Fatal("an agent pane has no seq")
	}
	if again := report(1, protocol.AgentWorking); again != working {
		t.Fatalf("repeating a state changed seq %d -> %d", working, again)
	}
	blocked := report(1, protocol.AgentBlocked)
	if blocked <= working {
		t.Fatalf("blocking kept or lowered seq: %d -> %d", working, blocked)
	}
	// Seqs are never shared between panes, so a stale one can't match elsewhere.
	if other := report(2, protocol.AgentBlocked); other == blocked || other == 0 {
		t.Fatalf("pane 2 seq %d, pane 1 seq %d", other, blocked)
	}
	if err := s.reportAgent(1, "clear", "", nil); err != nil {
		t.Fatal(err)
	}
	if relabeled := report(1, protocol.AgentBlocked); relabeled == blocked {
		t.Fatal("an agent coming back after clear reused its old seq")
	}
}

func TestAgentReportRequestTargetsSessionIDWithoutTouchingRecency(t *testing.T) {
	srv, s := viewportSession(t)
	before := srv.request(protocol.Request{Op: "list"}).Sessions[0]
	if r := srv.request(protocol.Request{Op: "agent-report", Name: "view", SessionID: s.id, PaneID: 1, Kind: protocol.AgentBlocked, Text: "claude"}); r.Error != "" {
		t.Fatal(r.Error)
	}
	after := srv.request(protocol.Request{Op: "list"}).Sessions[0]
	want := []protocol.PaneActivity{{Pane: 1, Agent: "claude", State: protocol.AgentBlocked, Attention: true, Window: 1, Index: 1}}
	if len(after.Activity) == 1 {
		after.Activity[0].Seq = 0
	}
	if !reflect.DeepEqual(after.Activity, want) || !after.Used.Equal(before.Used) {
		t.Fatalf("list after report: %+v", after)
	}
	// A stale ID must not fall back to a session that now has the old name.
	if r := srv.request(protocol.Request{Op: "agent-report", Name: "view", SessionID: s.id + 1000, PaneID: 1, Kind: protocol.AgentIdle}); r.Error == "" {
		t.Fatal("report with an unknown session ID was accepted")
	}
}

func TestDirectionalMoveWithoutNeighborIsPublishedAsEdge(t *testing.T) {
	s := editorNavigationSession(t) // pane 2 focused on the right
	edge := func() (uint64, string) {
		f, _ := s.snapshot(map[int]int{}, map[int]int{}, 0, true)
		return f.Edge, f.EdgeDirection
	}
	if n, _ := edge(); n != 0 {
		t.Fatalf("new session edge = %d", n)
	}
	// select-pane shares navigate-pane's geometry without foreground-process
	// inspection, which forwards the key while a starting shell is unreadable.
	if err := s.input(protocol.Request{Op: "select-pane", Direction: "left"}); err != nil {
		t.Fatal(err)
	}
	if focusedPaneID(s) != 1 {
		t.Fatal("navigation did not move left")
	}
	if n, _ := edge(); n != 0 {
		t.Fatal("a move that found a neighbor was reported as an edge")
	}
	if err := s.input(protocol.Request{Op: "select-pane", Direction: "left"}); err != nil {
		t.Fatal(err)
	}
	if n, direction := edge(); n != 1 || direction != "left" || focusedPaneID(s) != 1 {
		t.Fatalf("left edge: %d %q focus=%d", n, direction, focusedPaneID(s))
	}
	// Editor hand-off at the edge (bmux focus) reports through the same count.
	if err := s.input(protocol.Request{Op: "focus-pane", PaneID: 1, Direction: "up"}); err != nil {
		t.Fatal(err)
	}
	if n, direction := edge(); n != 2 || direction != "up" {
		t.Fatalf("focus-pane edge: %d %q", n, direction)
	}
}

func TestAttachedClientFocusControlsViewing(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := New("/bin/sh")
	finished := make(chan error, 1)
	go func() { finished <- srv.Serve(l) }()
	defer func() {
		srv.Close()
		if err := <-finished; err != nil {
			t.Error(err)
		}
	}()
	if r := srv.request(protocol.Request{Op: "create", Name: "agents", Dir: t.TempDir()}); r.Error != "" {
		t.Fatal(r.Error)
	}
	s := srv.sessions["agents"]
	viewers := func(want int) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			s.mu.Lock()
			got := s.viewers
			s.mu.Unlock()
			if got == want {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("viewers = %d, want %d", got, want)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	c, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	enc, dec := json.NewEncoder(c), json.NewDecoder(c)
	var r protocol.Response
	if err := enc.Encode(protocol.Request{Version: protocol.Version, Op: "attach", Name: "agents", Width: 50, Height: 8}); err != nil {
		t.Fatal(err)
	}
	if err := dec.Decode(&r); err != nil || r.Error != "" {
		t.Fatalf("attach: %+v %v", r, err)
	}
	acked := make(chan int, 16)
	go func() {
		var resp protocol.Response
		for dec.Decode(&resp) == nil {
			if resp.Ack > 0 {
				acked <- resp.Ack
			}
		}
	}()
	viewers(0) // attached but not focused yet
	for _, focused := range []bool{true, true, false, true} {
		if err := enc.Encode(protocol.Request{Op: "focus", Focused: focused}); err != nil {
			t.Fatal(err)
		}
	}
	// Requests on an attach connection are handled strictly in FIFO order, so
	// waiting for a subsequent ack guarantees all four focus updates landed.
	if err := enc.Encode(protocol.Request{Op: "resize", Width: 50, Height: 8, Seq: 1}); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(5 * time.Second)
waitAck:
	for {
		select {
		case a := <-acked:
			if a >= 1 {
				break waitAck
			}
		case <-deadline:
			t.Fatal("timed out waiting for focus barrier ack")
		}
	}
	s.mu.Lock()
	gotViewers := s.viewers
	s.mu.Unlock()
	if gotViewers != 1 {
		t.Fatalf("viewers = %d, want 1", gotViewers)
	}
	s.panes[1].apply([]byte("\a"))
	if _, ok := activity(t, s)[1]; ok {
		t.Fatal("bell in a pane on screen asked for attention")
	}
	c.Close()
	viewers(0)
	s.panes[1].apply([]byte("\a"))
	if !activity(t, s)[1].Attention {
		t.Fatal("bell after the client left was not kept for later")
	}
}

func TestAgentMatchRecognizesInstalledLayouts(t *testing.T) {
	for command, want := range map[string]string{
		"agy":                     "agy",
		"/home/me/.local/bin/agy": "agy",
		"opencode":                "opencode",
		"/opt/homebrew/Caskroom/codex/0.162.0/bin/codex": "codex",
		"/Users/me/.local/share/claude/versions/2.1.296": "claude",
		"/opt/homebrew/bin/pi":                           "pi",
		"2.1.296":                                        "",
		"/usr/local/bin/node":                            "",
		"/bin/bash":                                      "",
		"/opt/tool/versions/1.0":                         "",
	} {
		if got := agentMatch(command); got != want {
			t.Errorf("agentMatch(%q) = %q, want %q", command, got, want)
		}
	}
	if !isScriptInterpreter("/opt/homebrew/bin/node") || !isScriptInterpreter("python3.12") || isScriptInterpreter("/bin/sh") {
		t.Error("script interpreter classification")
	}
}

func TestAgentOutputTimingSeparatesWorkingFromWaiting(t *testing.T) {
	p := &pane{}
	sample := func(output bool) {
		if output {
			p.noteOutputLocked(time.Now())
		}
		p.observeAgentLocked("opencode")
	}
	state := func() protocol.PaneActivity {
		a, _ := p.activityLocked(1)
		return a
	}
	var last protocol.PaneActivity
	expect := func(step string, want protocol.PaneActivity) {
		t.Helper()
		want.Pane = 1
		if want.Agent == "" {
			want.Agent = "opencode"
		}
		got := state()
		if changed := got.State != last.State || got.Agent != last.Agent; changed == (got.Seq == last.Seq) {
			t.Fatalf("%s: seq %d after %d, though the state changed: %v", step, got.Seq, last.Seq, changed)
		}
		last = got
		got.Seq = 0
		if got != want {
			t.Fatalf("%s: %+v, want %+v", step, got, want)
		}
	}
	sample(false)
	expect("detected at rest", protocol.PaneActivity{State: protocol.AgentIdle})
	sample(true)
	sample(false)
	expect("one stray redraw", protocol.PaneActivity{State: protocol.AgentIdle})
	sample(true)
	sample(true)
	expect("sustained output", protocol.PaneActivity{State: protocol.AgentWorking})
	sample(false)
	expect("one quiet sample", protocol.PaneActivity{State: protocol.AgentWorking})
	sample(false)
	expect("went quiet unseen", protocol.PaneActivity{State: protocol.AgentIdle, Attention: true})
	sample(true)
	sample(true)
	expect("working again", protocol.PaneActivity{State: protocol.AgentWorking})

	p.viewed.Store(true)
	sample(false)
	sample(false)
	expect("went quiet while viewed", protocol.PaneActivity{State: protocol.AgentIdle})
	p.viewed.Store(false)

	// Echo and redraws right after input are not the agent working.
	p.lastInput = time.Now()
	sample(true)
	sample(true)
	expect("input echo", protocol.PaneActivity{State: protocol.AgentIdle})
	p.lastInput = time.Time{}

	// Reports take precedence over output timing.
	if err := p.reportAgent(protocol.AgentWorking, "reviewer", nil); err != nil {
		t.Fatal(err)
	}
	sample(true)
	sample(true)
	sample(false)
	sample(false)
	expect("reported working", protocol.PaneActivity{Agent: "reviewer", State: protocol.AgentWorking})

	// Leaving the foreground drops the stale report and the row.
	p.observeAgentLocked("")
	if a, ok := p.activityLocked(1); ok {
		t.Fatalf("agent exit left a row: %+v", a)
	}
}

func TestSampledForegroundAgentAppearsAndLeaves(t *testing.T) {
	s := editorNavigationSession(t)
	// A copy of this test binary named like an agent; system binaries such
	// as /bin/sleep refuse to run once copied on macOS.
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	binary, err := os.ReadFile(executable)
	if err != nil {
		t.Fatal(err)
	}
	agentDir := realDir(t, t.TempDir())
	agent := filepath.Join(t.TempDir(), "opencode")
	if err := os.WriteFile(agent, binary, 0o755); err != nil {
		t.Fatal(err)
	}
	// The agent runs in its own directory; the pane's shell stays where it is.
	command := "(cd " + strconv.Quote(agentDir) + " && BMUX_TEST_EDITOR_HELPER=1 exec " + strconv.Quote(agent) + " -test.run '^TestEditorNavigationHelper$')\n"
	if err := s.input(protocol.Request{Op: "paste", PaneID: 1, Text: command}); err != nil {
		t.Fatal(err)
	}
	await := func(step string, done func(protocol.PaneActivity, bool) bool) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for {
			s.sampleAgents()
			a, ok := activity(t, s)[1]
			if done(a, ok) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: %+v present=%v", step, a, ok)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	await("agent detected", func(a protocol.PaneActivity, ok bool) bool { return ok && a.Agent == "opencode" })
	if _, ok := activity(t, s)[2]; ok {
		t.Fatal("detection leaked into another pane")
	}
	// A restart reopens the agent where it ran, not where the shell is.
	snap, _ := s.persistentState()
	if got := snap.Panes[0]; got.Dir != agentDir || got.Agent != "opencode" || !reflect.DeepEqual(got.Resume, []string{"opencode", "--continue"}) {
		t.Fatalf("saved agent pane: %+v, want dir %s", got, agentDir)
	}
	if err := s.input(protocol.Request{Op: "key", PaneID: 1, Code: 'q'}); err != nil {
		t.Fatal(err)
	}
	await("agent exit", func(a protocol.PaneActivity, ok bool) bool { return !ok })
}

func TestForegroundAgentSkipsIdleShell(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	s, err := newSession("idle", t.TempDir(), "/bin/sh", 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	defer s.stop()
	p := s.panes[1]
	// Wait briefly for the shell to take ownership of its foreground PTY group.
	deadline := time.Now().Add(3 * time.Second)
	for {
		group, err := foregroundPTYGroup(p.pty)
		if err == nil && group == p.cmd.Process.Pid {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("idle shell never owned foreground group: group=%d pid=%d err=%v", group, p.cmd.Process.Pid, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	detected, err := p.foregroundAgent()
	if err != nil || detected != "" {
		t.Fatalf("idle shell foregroundAgent() = (%q, %v), want (\"\", nil)", detected, err)
	}
}

func TestQuietBlocksInfersBlockedMidTurnAndResumes(t *testing.T) {
	var hookEvents []string
	p := &pane{
		agentHook: func(state string) { hookEvents = append(hookEvents, state) },
	}
	sample := func(output bool) {
		if output {
			p.noteOutputLocked(time.Now())
		}
		p.observeAgentLocked("agy")
	}
	state := func() protocol.PaneActivity {
		a, _ := p.activityLocked(1)
		return a
	}
	resume := []string{"agy", "--resume", "conv-1"}

	// 1. Grace tick on working report: first sample consumes the grace outputSeen=true,
	// first quiet sample doesn't trip, second quiet sample trips to blocked.
	if err := p.applyAgentReport(protocol.AgentWorking, "agy", resume, true); err != nil {
		t.Fatal(err)
	}
	seq0 := state().Seq
	sample(false) // consumes grace outputSeen
	if got := state(); got.State != protocol.AgentWorking || got.Attention || got.Seq != seq0 {
		t.Fatalf("grace tick changed state: %+v", got)
	}
	sample(false) // quietSamples = 1
	if got := state(); got.State != protocol.AgentWorking || got.Attention {
		t.Fatalf("one quiet sample tripped blocked: %+v", got)
	}
	sample(false) // quietSamples = 2 -> blocked
	got := state()
	if got.State != protocol.AgentBlocked || !got.Attention || got.Seq <= seq0 || got.Agent != "agy" {
		t.Fatalf("expected inferred blocked with attention: %+v (prev seq %d)", got, seq0)
	}
	if !reflect.DeepEqual(hookEvents, []string{"blocked"}) {
		t.Fatalf("agentHook events = %v, want [blocked]", hookEvents)
	}
	seqBlocked := got.Seq

	// 2. Viewing clears Attention while keeping State: AgentBlocked.
	p.viewed.Store(true)
	p.mu.Lock()
	p.attention = false
	p.mu.Unlock()
	if got := state(); got.State != protocol.AgentBlocked || got.Attention {
		t.Fatalf("viewed blocked pane: %+v", got)
	}
	p.viewed.Store(false)

	// 3. A single stray redraw or output within inputEchoWindow keeps blocked.
	p.lastInput = time.Now()
	sample(true)
	sample(true)
	if got := state(); got.State != protocol.AgentBlocked {
		t.Fatalf("input echo cleared blocked: %+v", got)
	}
	p.lastInput = time.Time{}
	sample(true)
	sample(false)
	if got := state(); got.State != protocol.AgentBlocked {
		t.Fatalf("single stray redraw cleared blocked: %+v", got)
	}

	// 4. Sustained output (busySamples = 2) returns to working and keeps quietBlocks active.
	sample(true)
	sample(true)
	got = state()
	if got.State != protocol.AgentWorking || got.Attention || got.Seq <= seqBlocked {
		t.Fatalf("sustained output did not resume working: %+v (blocked seq %d)", got, seqBlocked)
	}
	if !p.quietBlocks {
		t.Fatal("quietBlocks should stay active after resuming working")
	}
	// Another quiet pause transitions to blocked again.
	sample(false)
	sample(false)
	if got := state(); got.State != protocol.AgentBlocked || !got.Attention {
		t.Fatalf("subsequent quiet pause did not block again: %+v", got)
	}

	// 5. A new quietBlocks working report (e.g. PostToolUse) immediately returns blocked to working.
	if err := p.applyAgentReport(protocol.AgentWorking, "agy", resume, true); err != nil {
		t.Fatal(err)
	}
	if got := state(); got.State != protocol.AgentWorking || got.Attention {
		t.Fatalf("PostToolUse did not immediately return to working: %+v", got)
	}

	// Transition back to inferred blocked, clear attention as if user glanced, then Stop -> idle.
	sample(false)
	sample(false)
	sample(false)
	if got := state(); got.State != protocol.AgentBlocked {
		t.Fatalf("expected blocked before Stop: %+v", got)
	}
	p.mu.Lock()
	p.attention = false
	p.mu.Unlock()

	// 6. Stop (idle) returns to idle, clears quietBlocks, and raises attention when unseen.
	if err := p.applyAgentReport(protocol.AgentIdle, "agy", resume, false); err != nil {
		t.Fatal(err)
	}
	if got := state(); got.State != protocol.AgentIdle || !got.Attention {
		t.Fatalf("Stop from inferred blocked: %+v", got)
	}
	if p.quietBlocks {
		t.Fatal("Stop did not clear quietBlocks")
	}
	sample(false)
	sample(false)
	if got := state(); got.State != protocol.AgentIdle {
		t.Fatalf("quiet samples after Stop changed state: %+v", got)
	}

	// 7. Explicit blocked clears quietBlocks so sustained output does not auto-clear it.
	if err := p.applyAgentReport(protocol.AgentWorking, "agy", resume, true); err != nil {
		t.Fatal(err)
	}
	if err := p.applyAgentReport(protocol.AgentBlocked, "agy", resume, false); err != nil {
		t.Fatal(err)
	}
	if p.quietBlocks {
		t.Fatal("explicit blocked did not clear quietBlocks")
	}
	sample(true)
	sample(true)
	if got := state(); got.State != protocol.AgentBlocked {
		t.Fatalf("sustained output cleared explicit blocked: %+v", got)
	}

	// 8. Foreground agent exit clears quietBlocks along with the report.
	if err := p.applyAgentReport(protocol.AgentWorking, "agy", resume, true); err != nil {
		t.Fatal(err)
	}
	p.observeAgentLocked("")
	if p.quietBlocks {
		t.Fatal("foreground exit did not clear quietBlocks")
	}
	if a, ok := p.activityLocked(1); ok {
		t.Fatalf("agent exit left activity: %+v", a)
	}

	// 9. Protocol round-trip sets quietBlocks on the pane, and
	// 10. sampleAgents() still transitions a quietBlocks pane when agents.detect = false.
	srv, s := viewportSession(t)
	useConfig(t, srv, "[agents]\ndetect = false\n")
	if r := srv.request(protocol.Request{
		Op: "agent-report", Name: "view", SessionID: s.id, PaneID: 1,
		Kind: protocol.AgentWorking, Text: "agy", Args: resume, QuietBlocks: true,
	}); r.Error != "" {
		t.Fatal(r.Error)
	}
	pane1 := s.panes[1]
	pane1.mu.Lock()
	qb := pane1.quietBlocks
	pane1.mu.Unlock()
	if !qb {
		t.Fatal("protocol agent-report with QuietBlocks=true did not set pane.quietBlocks")
	}
	s.sampleAgents() // consumes grace tick
	s.sampleAgents() // quietSamples = 1
	s.sampleAgents() // quietSamples = 2 -> blocked
	if got := activity(t, s)[1]; got.State != protocol.AgentBlocked || !got.Attention || got.Agent != "agy" {
		t.Fatalf("sampleAgents with detect=false did not infer blocked: %+v", got)
	}
}

func TestTypingWhileWorkingDoesNotMarkQuietOrBlocked(t *testing.T) {
	var hookEvents []string
	p := &pane{
		agentHook: func(state string) { hookEvents = append(hookEvents, state) },
	}
	state := func() protocol.PaneActivity {
		a, _ := p.activityLocked(1)
		return a
	}

	// a. Typing while agy is working (quietBlocks) masks output within inputEchoWindow
	// without counting those ticks as silence.
	if err := p.applyAgentReport(protocol.AgentWorking, "agy", []string{"agy", "--resume", "conv-1"}, true); err != nil {
		t.Fatal(err)
	}
	p.observeAgentLocked("agy") // consumes grace outputSeen
	for range 4 {
		now := time.Now()
		p.noteInputLocked(now)
		p.noteOutputLocked(now.Add(100 * time.Millisecond))
		p.observeAgentLocked("agy")
		if got := state(); got.State != protocol.AgentWorking || got.Attention {
			t.Fatalf("typing while working transitioned to %+v", got)
		}
	}
	if len(hookEvents) != 0 {
		t.Fatalf("unexpected hook events while typing: %v", hookEvents)
	}

	// b. Once typing stops, autonomous output keeps agy working, and clean quiet
	// ticks still detect a genuine mid-turn block.
	p.noteOutputLocked(p.lastInput.Add(inputEchoWindow * 2))
	p.observeAgentLocked("agy")
	if got := state(); got.State != protocol.AgentWorking || got.Attention {
		t.Fatalf("autonomous output after typing did not keep working: %+v", got)
	}
	p.observeAgentLocked("agy")
	p.observeAgentLocked("agy")
	if got := state(); got.State != protocol.AgentBlocked || !got.Attention {
		t.Fatalf("clean quiet ticks after typing stopped did not block: %+v", got)
	}
	if !reflect.DeepEqual(hookEvents, []string{"blocked"}) {
		t.Fatalf("agentHook events = %v, want [blocked]", hookEvents)
	}

	// d. Typing while blocked does not clear blocked.
	for range 4 {
		now := time.Now()
		p.noteInputLocked(now)
		p.noteOutputLocked(now.Add(100 * time.Millisecond))
		p.observeAgentLocked("agy")
		if got := state(); got.State != protocol.AgentBlocked {
			t.Fatalf("typing while blocked cleared blocked: %+v", got)
		}
	}

	// c. Autonomous output arriving after input in the same tick still counts as active output.
	for range 2 {
		now := time.Now()
		p.noteInputLocked(now)
		p.noteOutputLocked(now.Add(inputEchoWindow * 2))
		p.observeAgentLocked("agy")
	}
	if got := state(); got.State != protocol.AgentWorking || got.Attention {
		t.Fatalf("autonomous output after input in same tick did not resume working: %+v", got)
	}

	// e. Unhooked detected agents stay working while user types, and stay idle if already idle.
	u := &pane{}
	u.noteOutputLocked(time.Now())
	u.observeAgentLocked("opencode")
	u.noteOutputLocked(time.Now())
	u.observeAgentLocked("opencode")
	if got, _ := u.activityLocked(1); got.State != protocol.AgentWorking {
		t.Fatalf("unhooked agent did not become working: %+v", got)
	}
	for range 4 {
		now := time.Now()
		u.noteInputLocked(now)
		u.noteOutputLocked(now.Add(100 * time.Millisecond))
		u.observeAgentLocked("opencode")
		if got, _ := u.activityLocked(1); got.State != protocol.AgentWorking {
			t.Fatalf("typing while unhooked agent working flipped state: %+v", got)
		}
	}
	// Clean quiet ticks return unhooked agent to idle; typing while idle keeps it idle.
	u.observeAgentLocked("opencode")
	u.observeAgentLocked("opencode")
	if got, _ := u.activityLocked(1); got.State != protocol.AgentIdle {
		t.Fatalf("clean quiet ticks did not return unhooked agent to idle: %+v", got)
	}
	for range 4 {
		now := time.Now()
		u.noteInputLocked(now)
		u.noteOutputLocked(now.Add(100 * time.Millisecond))
		u.observeAgentLocked("opencode")
		if got, _ := u.activityLocked(1); got.State != protocol.AgentIdle {
			t.Fatalf("typing while unhooked agent idle started working: %+v", got)
		}
	}
}
