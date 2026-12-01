package server

import (
	"fmt"
	"image/color"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/bmux-dev/bmux/internal/config"
)

// serverSettings are the config file's server-side settings. One server runs
// per process, so they are process-wide and swapped atomically on reload;
// samplers and saves read the current value each time.
type serverSettings struct {
	detect                    bool
	agents                    map[string]string // program name -> agent label
	busySamples, quietSamples int
	restore                   bool
	osc7577                   bool
	osc7577AllowNames         map[string]bool
	osc7577AllowPaths         map[string]bool
	resume                    map[string][]string // per-agent override; empty = none
	passThrough               map[string]bool     // programs that get navigation keys
	scrollback                int                 // history lines kept per pane
	scrollbackMaxBytes        int                 // hard per-pane byte budget; 0 = unlimited
	updateCheck               bool                // look for new releases
	updateChannel             string              // "stable" or "beta"
	hooks                     map[string][]string // event -> shell commands
	// paneFG and paneBG are the theme's default colors in panes, nil where the
	// terminal's own show; themeBG is a themed pane's background even when
	// ui.pane-background leaves it to the terminal.
	paneFG, paneBG, themeBG color.Color
}

var (
	activeSettings atomic.Pointer[serverSettings]
	// configRevision counts reloads; frames carry it so clients reload too.
	configRevision atomic.Uint64
)

func init() { activeSettings.Store(settingsFrom(config.Default())) }

func currentSettings() *serverSettings { return activeSettings.Load() }

// UpdateChannel returns the configured release channel ("stable" or "beta").
func (s *Server) UpdateChannel() string { return currentSettings().updateChannel }

func samplesFor(d time.Duration) int {
	return max(1, int((d+agentSampleInterval-1)/agentSampleInterval))
}

func settingsFrom(cfg config.Config) *serverSettings {
	agents := make(map[string]string, len(agentCommands)+len(cfg.Agents.Extra))
	for program, label := range agentCommands {
		agents[program] = label
	}
	for _, program := range cfg.Agents.Extra {
		agents[program] = program
	}
	passThrough := make(map[string]bool, len(cfg.Keys.PassThrough))
	for _, program := range cfg.Keys.PassThrough {
		passThrough[program] = true
	}
	var allowNames, allowPaths map[string]bool
	if len(cfg.Restore.OSC7577Allow) > 0 {
		allowNames = make(map[string]bool)
		allowPaths = make(map[string]bool)
		for _, entry := range cfg.Restore.OSC7577Allow {
			if strings.ContainsRune(entry, '/') {
				allowPaths[entry] = true
			} else {
				allowNames[entry] = true
			}
		}
	}
	settings := &serverSettings{
		detect:             cfg.Agents.Detect,
		agents:             agents,
		busySamples:        samplesFor(cfg.Agents.WorkingAfter.Duration),
		quietSamples:       samplesFor(cfg.Agents.WaitingAfter.Duration),
		restore:            cfg.Restore.Enabled,
		osc7577:            cfg.Restore.OSC7577,
		osc7577AllowNames:  allowNames,
		osc7577AllowPaths:  allowPaths,
		resume:             cfg.Restore.Resume,
		passThrough:        passThrough,
		scrollback:         cfg.Scrollback.Lines,
		scrollbackMaxBytes: cfg.Scrollback.MaxMB << 20,
		updateCheck:        cfg.Update.Check,
		updateChannel:      cfg.Update.Channel,
		hooks:              cfg.Hooks,
	}
	if p, foreground, background := cfg.PaneColors(); foreground {
		settings.paneFG, settings.themeBG = rgbColor(p.Foreground), rgbColor(p.Background)
		if background {
			settings.paneBG = settings.themeBG
		}
	}
	return settings
}

// resumeFor is an agent's resume command: the config file's override when
// set (an empty list disables resuming it), else the built-in one.
func (s *serverSettings) resumeFor(agent string) ([]string, bool) {
	if argv, ok := s.resume[agent]; ok {
		return argv, len(argv) > 0
	}
	argv, ok := agentContinue[agent]
	return argv, ok
}

func (s *serverSettings) osc7577Allowed(cmd string) bool {
	if !s.osc7577 {
		return false
	}
	if len(s.osc7577AllowNames) == 0 && len(s.osc7577AllowPaths) == 0 {
		return true
	}
	if strings.ContainsRune(cmd, '/') {
		return s.osc7577AllowPaths[cmd] || s.osc7577AllowNames[filepath.Base(cmd)]
	}
	return s.osc7577AllowNames[cmd]
}

// LoadSettings reads the config file and applies its server-side settings.
// Invalid settings keep their defaults; the returned error describes them.
func (s *Server) LoadSettings(path string) error {
	cfg, err := config.Load(path, os.Getenv)
	activeSettings.Store(settingsFrom(cfg))
	s.applyPaneColors()
	s.persistMu.Lock()
	s.configPath = path
	s.persistMu.Unlock()
	return err
}

// ReloadSettings rereads the config file and tells attached clients to
// reload theirs, by bumping the revision their frames carry.
func (s *Server) ReloadSettings() error {
	s.persistMu.Lock()
	path := s.configPath
	s.persistMu.Unlock()
	if path == "" {
		return fmt.Errorf("this server has no config file")
	}
	err := s.LoadSettings(path)
	configRevision.Add(1)
	items := s.bumpRevisions()
	s.publishUpdate()
	if !currentSettings().detect {
		for _, item := range items {
			item.forgetDetectedAgents()
		}
	}
	return err
}

// bumpRevisions makes every session send attached clients a new frame, and
// returns the sessions.
func (s *Server) bumpRevisions() []*session {
	s.mu.Lock()
	items := make([]*session, 0, len(s.sessions))
	for _, item := range s.sessions {
		items = append(items, item)
	}
	s.mu.Unlock()
	for _, item := range items {
		item.mu.Lock()
		item.revision++
		item.mu.Unlock()
		item.notify()
	}
	return items
}

// forgetDetectedAgents drops detection results once detection is turned off;
// reported agents stay.
func (s *session) forgetDetectedAgents() {
	s.mu.Lock()
	panes := make([]*pane, 0, len(s.panes))
	for _, p := range s.panes {
		panes = append(panes, p)
	}
	s.mu.Unlock()
	for _, p := range panes {
		p.mu.Lock()
		p.detected, p.busy, p.activeSamples, p.quietSamples = "", false, 0, 0
		p.mu.Unlock()
	}
}
