package server

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/bmux-dev/bmux/internal/config"
)

const (
	osc7577MaxPayloadBytes = 16 << 10
	osc7577TimeWindow      = 60 * time.Second
	osc7577MaxCwdBytes     = 4096
)

type oscResumeRecord struct {
	argv    []string
	cwd     string
	pid     int
	birth   string
	updated time.Time
}

type osc7577Report struct {
	pid   int
	clear bool
	argv  []string
	cwd   string
}

// generateOSC7577Token generates a 256-bit random per-pane token encoded with
// unpadded base64url (43 chars in [A-Za-z0-9_-]).
func generateOSC7577Token() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}

// decodeOSC7577Base64 decodes standard Base64 (with or without '=' padding),
// rejecting whitespace, URL-safe characters, and invalid UTF-8.
func decodeOSC7577Base64(s string) (string, bool) {
	if s == "" {
		return "", true
	}
	hasPad := false
	for i := range len(s) {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '+' || c == '/' {
			if hasPad {
				return "", false
			}
			continue
		}
		if c == '=' {
			hasPad = true
			continue
		}
		return "", false
	}
	var (
		decoded []byte
		err     error
	)
	if hasPad {
		if len(s)%4 != 0 {
			return "", false
		}
		decoded, err = base64.StdEncoding.Strict().DecodeString(s)
	} else {
		decoded, err = base64.RawStdEncoding.Strict().DecodeString(s)
	}
	if err != nil || !utf8.Valid(decoded) {
		return "", false
	}
	return string(decoded), true
}

func isASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func validOSC7577Cwd(cwd string) bool {
	if cwd == "" || len(cwd) > osc7577MaxCwdBytes || !strings.HasPrefix(cwd, "/") || filepath.Clean(cwd) != cwd {
		return false
	}
	for _, r := range cwd {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// parseOSC7577 parses and authenticates an OSC 7577 payload against the pane's
// secret token and current server clock.
func parseOSC7577(payload []byte, token string, now time.Time) (osc7577Report, bool) {
	if token == "" || len(payload) == 0 || len(payload) > osc7577MaxPayloadBytes {
		return osc7577Report{}, false
	}
	idx := bytes.LastIndex(payload, []byte(":mac="))
	if idx < 1 {
		return osc7577Report{}, false
	}
	body := payload[:idx]
	macHex := payload[idx+len(":mac="):]
	if len(macHex) != 64 {
		return osc7577Report{}, false
	}
	for _, b := range macHex {
		if (b < '0' || b > '9') && (b < 'a' || b > 'f') {
			return osc7577Report{}, false
		}
	}

	h := sha256.New()
	h.Write(body)
	h.Write([]byte{':'})
	h.Write([]byte(token))
	var sum [sha256.Size]byte
	h.Sum(sum[:0])
	var expected [64]byte
	hex.Encode(expected[:], sum[:])
	if subtle.ConstantTimeCompare(macHex, expected[:]) != 1 {
		return osc7577Report{}, false
	}

	var (
		rep  osc7577Report
		seen = make(map[string]bool, 6)
	)
	for _, part := range strings.Split(string(body), ":") {
		k, v, ok := strings.Cut(part, "=")
		if !ok || k == "" || k == "mac" || seen[k] {
			return osc7577Report{}, false
		}
		seen[k] = true
		switch k {
		case "pid":
			if !isASCIIDigits(v) {
				return osc7577Report{}, false
			}
			pid, err := strconv.Atoi(v)
			if err != nil || pid <= 0 {
				return osc7577Report{}, false
			}
			rep.pid = pid
		case "time":
			if !isASCIIDigits(v) {
				return osc7577Report{}, false
			}
			ts, err := strconv.ParseInt(v, 10, 64)
			if err != nil {
				return osc7577Report{}, false
			}
			diff := now.Unix() - ts
			window := int64(osc7577TimeWindow / time.Second)
			if diff < -window || diff > window {
				return osc7577Report{}, false
			}
		case "clear":
			if v != "1" {
				return osc7577Report{}, false
			}
			rep.clear = true
		case "argv":
			if v == "" {
				return osc7577Report{}, false
			}
			parts := strings.Split(v, ",")
			if len(parts) > config.MaxResumeArgs {
				return osc7577Report{}, false
			}
			argv := make([]string, len(parts))
			for i, p := range parts {
				decoded, ok := decodeOSC7577Base64(p)
				if !ok {
					return osc7577Report{}, false
				}
				argv[i] = decoded
			}
			if validateResume(argv) != nil {
				return osc7577Report{}, false
			}
			rep.argv = argv
		case "cwd":
			decoded, ok := decodeOSC7577Base64(v)
			if !ok || !validOSC7577Cwd(decoded) {
				return osc7577Report{}, false
			}
			rep.cwd = decoded
		}
	}

	if !seen["pid"] || !seen["time"] {
		return osc7577Report{}, false
	}
	if seen["argv"] == seen["clear"] {
		return osc7577Report{}, false
	}
	if seen["clear"] && seen["cwd"] {
		return osc7577Report{}, false
	}
	return rep, true
}

// trackOSC7577 handles OSC 7577 (Program Resume Protocol) sequences inside the
// pane emulator. Because the callback runs under pane.mu, it validates the
// MAC, timestamp, and fields in memory without blocking or inspecting OS state.
func (s *pane) trackOSC7577() {
	s.term.RegisterOscHandler(7577, func(data []byte) bool {
		prefix, payload, ok := bytes.Cut(data, []byte{';'})
		if !ok || string(prefix) != "7577" || s.oscToken == "" {
			return true
		}
		settings := currentSettings()
		if !settings.osc7577 {
			return true
		}
		now := time.Now()
		rep, ok := parseOSC7577(payload, s.oscToken, now)
		if !ok {
			return true
		}
		if rep.clear {
			if s.oscResume != nil && s.oscResume.pid == rep.pid {
				s.oscResume = nil
			}
			return true
		}
		if len(rep.argv) == 0 || !settings.osc7577Allowed(rep.argv[0]) {
			return true
		}
		s.oscResume = &oscResumeRecord{
			argv:    rep.argv,
			cwd:     rep.cwd,
			pid:     rep.pid,
			updated: now,
		}
		return true
	})
}
