package server

import (
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/bmux-dev/bmux/internal/config"
	"github.com/bmux-dev/bmux/internal/protocol"
)

// Pane activity never interprets screen text. Agents are recognized by the
// foreground process of their pane; their state comes from `bmux agent`
// reports when an integration sends them, otherwise from output timing: an
// agent that keeps drawing (spinners, streamed text) is working, and one that
// goes quiet is waiting on you. BEL and OSC 9/777 notifications ask for
// attention from any program.

const maxAgentLabelBytes = 40

// agentSeqs numbers agent state changes across every pane of the server, so
// a seq someone saw earlier can only ever match the same pane and state.
var agentSeqs atomic.Uint64

const (
	agentSampleInterval = time.Second
	// Output this soon after input (typing, focus, resize) is a response to
	// that input, such as echo or a redraw, not the agent working on its own.
	inputEchoWindow = 750 * time.Millisecond
)

// Consecutive samples with and without output before the state changes come
// from agents.working-after and agents.waiting-after (2 seconds each by
// default), so one stray redraw never looks like a finished turn.

// Executable or script names of coding agents, mapped to their labels.
var agentCommands = map[string]string{
	"agy": "agy", "aider": "aider", "amp": "amp", "claude": "claude", "codex": "codex",
	"copilot": "copilot", "crush": "crush", "cursor-agent": "cursor", "droid": "droid",
	"gemini": "gemini", "goose": "goose", "grok": "grok", "kimi": "kimi",
	"kiro-cli": "kiro", "omp": "omp", "opencode": "opencode", "pi": "pi", "qwen": "qwen",
}

func agentMatch(command string) string {
	if name, ok := currentSettings().agents[filepath.Base(command)]; ok {
		return name
	}
	// Claude Code's native installer runs .../claude/versions/<version>.
	if dir := filepath.Dir(command); filepath.Base(dir) == "versions" && filepath.Base(filepath.Dir(dir)) == "claude" {
		return "claude"
	}
	return ""
}

// Agents written as scripts appear as their interpreter; only for these is
// the script path (argv[1]) inspected.
func isScriptInterpreter(exe string) bool {
	base := filepath.Base(exe)
	return base == "node" || base == "bun" || base == "deno" || strings.HasPrefix(base, "python")
}

func (s *pane) foregroundAgent() (string, error) {
	group, err := foregroundPTYGroup(s.pty)
	if err != nil {
		return "", err
	}
	if group <= 0 {
		return "", fmt.Errorf("PTY has no foreground process group")
	}
	// An idle shell at its prompt owns the foreground PTY group; skip OS
	// process inspection completely when no foreground job is running.
	shellPid := 0
	if s.cmd != nil && s.cmd.Process != nil {
		shellPid = s.cmd.Process.Pid
		if group == shellPid {
			return "", nil
		}
	}
	return foregroundGroupCommandForShell(group, shellPid, agentMatch)
}

// Caller holds pane.mu. Records pane input so output suppressed by
// inputEchoWindow is neither counted as autonomous work nor as silence.
func (s *pane) noteInputLocked(now time.Time) {
	s.lastInput = now
	s.inputMasked = true
}

// Caller holds pane.mu. Records autonomous output for the agent sampler.
func (s *pane) noteOutputLocked(now time.Time) {
	if now.Sub(s.lastInput) > inputEchoWindow {
		s.outputSeen = true
	} else {
		s.inputMasked = true
	}
}

// observeAgentLocked applies one sample of the pane's foreground agent.
// Caller holds pane.mu.
func (s *pane) observeAgentLocked(detected string) {
	defer s.trackAgentLocked(s.agentViewLocked())
	if detected != s.detected {
		// The recognized agent left the foreground: its reports are stale.
		if detected == "" && s.detected != "" {
			s.agent, s.agentState, s.resume = "", "", nil
			s.resumeUpdated = time.Time{}
			s.quietBlocks = false
		}
		s.detected = detected
		s.busy = false
		s.activeSamples, s.quietSamples = 0, 0
	}
	output := s.outputSeen
	masked := s.inputMasked
	s.outputSeen, s.inputMasked = false, false
	if s.detected == "" && !s.quietBlocks {
		return
	}
	switch {
	case output:
		s.activeSamples, s.quietSamples = s.activeSamples+1, 0
	case masked:
		// Input masked output during this tick: don't treat echo as work,
		// and don't mistake masked output for an agent going quiet.
		s.activeSamples, s.quietSamples = 0, 0
	default:
		s.activeSamples, s.quietSamples = 0, s.quietSamples+1
	}
	settings := currentSettings()
	if s.quietBlocks {
		switch {
		case s.agentState == protocol.AgentWorking && s.quietSamples >= settings.quietSamples:
			s.agentState = protocol.AgentBlocked
			s.noteAttentionLocked()
		case s.agentState == protocol.AgentBlocked && s.activeSamples >= settings.busySamples:
			s.agentState = protocol.AgentWorking
			s.attention = false
		}
	}
	if s.detected == "" {
		return
	}
	switch {
	case !s.busy && s.activeSamples >= settings.busySamples:
		s.busy = true
		if s.agentState == "" {
			s.attention = false
		}
	case s.busy && s.quietSamples >= settings.quietSamples:
		s.busy = false
		if s.agentState == "" {
			s.noteAttentionLocked()
		}
	}
}

// watchAgents samples foreground processes outside every state lock.
func (s *session) watchAgents() {
	ticker := time.NewTicker(agentSampleInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-ticker.C:
		}
		if s.stopping.Load() {
			return
		}
		s.sampleAgents()
	}
}

func (s *session) sampleAgents() {
	detect := currentSettings().detect
	s.mu.Lock()
	panes := make([]*pane, 0, len(s.panes))
	for _, p := range s.panes {
		panes = append(panes, p)
	}
	s.mu.Unlock()
	for _, p := range panes {
		p.mu.Lock()
		exited := p.info.Exited
		quietBlocks := p.quietBlocks
		hasOSC := p.oscResume != nil
		p.mu.Unlock()
		if exited {
			continue
		}
		if hasOSC {
			p.checkOSCResume()
		}
		if !detect && !quietBlocks {
			continue
		}
		var detected string
		if detect {
			var err error
			detected, err = p.foregroundAgent()
			if err != nil {
				continue // keep the last sample; the shell may be starting or gone
			}
		}
		p.mu.Lock()
		p.observeAgentLocked(detected)
		p.mu.Unlock()
	}
}

// checkOSCResume verifies that any active OSC 7577 record still belongs to a
// live process in this pane's OS session, clearing stale records once the
// process exits. Must not be called with pane.mu held.
func (s *pane) checkOSCResume() *oscResumeRecord {
	for {
		s.mu.Lock()
		rec := s.oscResume
		if rec == nil {
			s.mu.Unlock()
			return nil
		}
		pid, birth := rec.pid, rec.birth
		s.mu.Unlock()

		verifiedBirth, ok := s.owner.verifyProcess(pid, birth)

		s.mu.Lock()
		if s.oscResume != rec {
			s.mu.Unlock()
			continue
		}
		if !ok {
			s.oscResume = nil
			s.mu.Unlock()
			return nil
		}
		if rec.birth == "" {
			rec.birth = verifiedBirth
		}
		out := &oscResumeRecord{
			argv:    append([]string(nil), rec.argv...),
			cwd:     rec.cwd,
			pid:     rec.pid,
			birth:   rec.birth,
			updated: rec.updated,
		}
		s.mu.Unlock()
		return out
	}
}

// Caller holds pane.mu. A pane someone is looking at never collects attention.
func (s *pane) noteAttentionLocked() {
	if !s.viewed.Load() {
		s.attention = true
	}
}

// trackNotifications marks unseen desktop-notification requests. OSC 9;4 is
// ConEmu progress reporting, not a notification. Handlers return false so the
// emulator keeps its own handling.
func (s *pane) trackNotifications() {
	s.term.RegisterOscHandler(9, func(data []byte) bool {
		_, arg, _ := strings.Cut(string(data), ";")
		if arg != "4" && !strings.HasPrefix(arg, "4;") {
			s.noteAttentionLocked()
		}
		return false
	})
	s.term.RegisterOscHandler(777, func(data []byte) bool {
		_, arg, _ := strings.Cut(string(data), ";")
		if arg == "notify" || strings.HasPrefix(arg, "notify;") {
			s.noteAttentionLocked()
		}
		return false
	})
}

// trackPrompts records where shell prompts start, from OSC 133;A (FinalTerm
// shell integration, sent by fish, zsh and bash setups, starship, Ghostty's
// and iTerm's scripts). The emulator keeps the mark on its line through
// scrolling and reflow. Handlers return false so the sequence is otherwise
// ignored as before.
func (s *pane) trackPrompts() {
	s.term.RegisterOscHandler(133, func(data []byte) bool {
		_, arg, _ := strings.Cut(string(data), ";")
		if arg == "A" || strings.HasPrefix(arg, "A;") {
			s.term.MarkPrompt()
		}
		return false
	})
}

func validateAgentLabel(label string) error {
	if len(label) > maxAgentLabelBytes {
		return fmt.Errorf("agent name must be at most %d bytes", maxAgentLabelBytes)
	}
	for _, r := range label {
		if !unicode.IsPrint(r) {
			return fmt.Errorf("agent name must be printable text")
		}
	}
	return nil
}

func validateResume(argv []string) error {
	if err := config.ValidResume(argv); err != nil {
		return fmt.Errorf("resume command %w", err)
	}
	return nil
}

// reportAgent applies a state report from the process running in this pane.
// A turn that finishes (working -> idle) or blocks while nobody is viewing the
// pane needs attention; starting new work means it no longer waits on anyone.
// A resume command, when given, replaces the one saved for restarts.
func (s *pane) reportAgent(state, label string, resume []string) error {
	return s.applyAgentReport(state, label, resume, false)
}

func (s *pane) applyAgentReport(state, label string, resume []string, quietBlocks bool) error {
	label = strings.TrimSpace(label)
	if err := validateAgentLabel(label); err != nil {
		return err
	}
	if err := validateResume(resume); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.trackAgentLocked(s.agentViewLocked())
	switch state {
	case "clear":
		s.agent, s.agentState, s.quietBlocks, s.inputMasked, s.attention, s.resume = "", "", false, false, false, nil
		s.resumeUpdated = time.Time{}
		return nil
	case protocol.AgentWorking, protocol.AgentBlocked, protocol.AgentIdle:
	default:
		return fmt.Errorf("agent state must be working, blocked, idle or clear")
	}
	if label != "" {
		s.agent = label
	} else if s.agent == "" {
		s.agent = "agent"
	}
	if len(resume) > 0 {
		s.resume = append([]string(nil), resume...)
		s.resumeUpdated = time.Now()
	}
	finished := (s.agentState == protocol.AgentWorking || s.quietBlocks) && state == protocol.AgentIdle
	s.agentState = state
	s.quietBlocks = state == protocol.AgentWorking && quietBlocks
	if s.quietBlocks {
		// Treat the partial tick containing this report as active so a hook
		// firing right after user input or right before a tick won't trip early.
		s.activeSamples, s.quietSamples = 0, 0
		s.outputSeen, s.inputMasked = true, false
	}
	switch {
	case state == protocol.AgentWorking:
		s.attention = false
	case state == protocol.AgentBlocked || finished:
		s.noteAttentionLocked()
	}
	return nil
}

// agentViewLocked is the agent and state the pane shows: reported ones win
// over the sampled foreground agent and its output timing. Caller holds
// pane.mu.
func (s *pane) agentViewLocked() (agent, state string) {
	agent, state = s.agent, s.agentState
	if agent == "" {
		agent = s.detected
	}
	if state == "" && s.detected != "" {
		state = protocol.AgentIdle
		if s.busy {
			state = protocol.AgentWorking
		}
	}
	return agent, state
}

// trackAgentLocked gives the pane a new seq when its agent or state differs
// from the view captured before a change, and runs the agent-blocked hook
// when it becomes blocked, or agent-idle when a turn finishes. Caller holds
// pane.mu.
func (s *pane) trackAgentLocked(agent, state string) {
	now, nowState := s.agentViewLocked()
	if now == agent && nowState == state {
		return
	}
	s.agentSeq = agentSeqs.Add(1)
	if s.agentHook == nil || now == "" {
		return
	}
	switch {
	case nowState == protocol.AgentBlocked && state != protocol.AgentBlocked:
		s.agentHook("blocked")
	case nowState == protocol.AgentIdle && state == protocol.AgentWorking:
		s.agentHook("idle")
	}
}

// Caller holds pane.mu.
func (s *pane) activityLocked(id int) (protocol.PaneActivity, bool) {
	a := protocol.PaneActivity{Pane: id, Attention: s.attention, Seq: s.agentSeq}
	a.Agent, a.State = s.agentViewLocked()
	return a, a.Agent != "" || a.Attention
}

// Caller holds session.mu. Only the focused pane of the active window of a
// session with a terminal-focused client is viewed; becoming viewed clears its
// attention. Viewed is also the focus that apps see: a change sends focus in
// or out, which the emulator delivers only to apps that enabled focus events
// (?1004).
func (s *session) updateViewedLocked() {
	focused := s.focusedLocked()
	for id, p := range s.panes {
		viewed := id == focused && s.viewers > 0
		if p.viewed.Swap(viewed) != viewed && !s.stopping.Load() {
			_ = p.input(protocol.Request{Op: "focus", Focused: viewed})
		}
		if viewed {
			p.mu.Lock()
			p.attention = false
			p.mu.Unlock()
		}
	}
}

// setViewing records an attached client gaining or losing terminal focus.
func (s *session) setViewing(viewing bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if viewing {
		s.viewers++
	} else {
		s.viewers = max(0, s.viewers-1)
	}
	s.updateViewedLocked()
}

func (s *session) reportAgent(paneID int, state, label string, resume []string) error {
	return s.applyAgentReport(paneID, state, label, resume, false)
}

func (s *session) applyAgentReport(paneID int, state, label string, resume []string, quietBlocks bool) error {
	s.mu.Lock()
	if s.stopped || s.stopping.Load() {
		s.mu.Unlock()
		return fmt.Errorf("session has been terminated")
	}
	p := s.panes[paneID]
	s.mu.Unlock()
	if p == nil {
		return fmt.Errorf("pane not found")
	}
	return p.applyAgentReport(state, label, resume, quietBlocks)
}

// Caller holds session.mu. Panes are listed window by window, each in layout
// order, so background windows' agents still show.
func (s *session) activityLocked() []protocol.PaneActivity {
	var result []protocol.PaneActivity
	for i, w := range s.windows {
		var ids []int
		w.root.leaves(&ids)
		for j, id := range ids {
			p := s.panes[id]
			if p == nil {
				continue
			}
			p.mu.Lock()
			a, ok := p.activityLocked(id)
			p.mu.Unlock()
			if ok {
				a.Window, a.Index = i+1, j+1
				result = append(result, a)
			}
		}
	}
	return result
}
