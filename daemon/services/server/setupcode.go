package server

import (
	"crypto/rand"
	"crypto/subtle"
	"strings"

	"unbalance/daemon/common"
	"unbalance/daemon/lib"
	"unbalance/daemon/logger"
)

const (
	// setupCodeAlphabet leaves out 0, 1, I and O, which are easy to misread.
	// Its 32 characters divide 256 evenly, so each random byte maps to a
	// character without bias.
	setupCodeAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	setupCodeLength   = 8
	// maxSetupFailures is how many wrong codes, from any client, the daemon
	// accepts before it replaces the code.
	maxSetupFailures = 20
)

// newSetupCode returns setupCodeLength random characters from
// setupCodeAlphabet, about 40 bits.
func newSetupCode() (string, error) {
	buf := make([]byte, setupCodeLength)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}

	for i, b := range buf {
		buf[i] = setupCodeAlphabet[int(b)%len(setupCodeAlphabet)]
	}

	return string(buf), nil
}

// formatSetupCode splits a code in two halves joined by a dash, the way the
// settings page and the code file show it.
func formatSetupCode(code string) string {
	half := len(code) / 2
	return code[:half] + "-" + code[half:]
}

// normalizeSetupCode turns what a user typed into the stored form, so case,
// the dash and surrounding spaces do not matter.
func normalizeSetupCode(input string) string {
	return strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(input), "-", ""))
}

// prepareSetupCode runs at start. While authentication is required and no
// password exists, it writes a fresh code; otherwise it removes a code file
// left over from an earlier run.
func (s *Server) prepareSetupCode() {
	s.setupMu.Lock()
	defer s.setupMu.Unlock()

	if s.authRequired() && !s.authConfigured() {
		s.replaceSetupCodeLocked()
		return
	}

	s.removeSetupCodeLocked()
}

// replaceSetupCodeLocked makes a new code and writes it to the code file. The
// previous code stops working even when the write fails, and then no code
// works until the daemon restarts, so the error is logged with the path.
// The caller holds setupMu.
func (s *Server) replaceSetupCodeLocked() {
	s.setupCode = ""
	s.setupFailures = 0

	code, err := newSetupCode()
	if err == nil {
		err = writeSetupCodeFile(s.ctx.SetupCodeFile, code)
	}
	if err != nil {
		logger.Red("unable to write the setup code to %s: %s", s.ctx.SetupCodeFile, err)
		return
	}

	s.setupCode = code
	where := ""
	if s.setupCodeIsOfficial() {
		where = " and on the plugin's settings page"
	}
	logger.Blue("password setup is pending: the setup code is in %s%s", s.ctx.SetupCodeFile, where)
}

// setupCodeIsOfficial reports whether the code is where the plugin's settings
// page looks for it.
func (s *Server) setupCodeIsOfficial() bool {
	return s.ctx.SetupCodeFile == common.DefaultSetupCodeFile
}

// removeSetupCodeLocked forgets the code and deletes its file. The caller
// holds setupMu.
func (s *Server) removeSetupCodeLocked() {
	s.setupCode = ""
	s.setupFailures = 0

	if err := lib.RemovePrivateFile(s.ctx.SetupCodeFile, isSetupCodeFile); err != nil {
		logger.Red("unable to remove the setup code file %s: %s", s.ctx.SetupCodeFile, err)
	}
}

// setupCodeMatchesLocked compares input with the current code in constant
// time. With no current code nothing matches. The caller holds setupMu.
func (s *Server) setupCodeMatchesLocked(input string) bool {
	if s.setupCode == "" {
		return false
	}

	return subtle.ConstantTimeCompare([]byte(normalizeSetupCode(input)), []byte(s.setupCode)) == 1
}

// writeSetupCodeFile writes the formatted code readable by its owner only, in a
// directory only its owner can enter (see lib.WritePrivateFile).
func writeSetupCodeFile(location, code string) error {
	return lib.WritePrivateFile(location, []byte(formatSetupCode(code)+"\n"), isSetupCodeFile)
}

// isSetupCodeFile recognizes a file that writeSetupCodeFile wrote, so a wrong
// --setup-code-file can never replace or delete anything else.
func isSetupCodeFile(data []byte) bool {
	line, ok := strings.CutSuffix(string(data), "\n")
	if !ok || len(line) != setupCodeLength+1 {
		return false
	}
	code := normalizeSetupCode(line)
	return len(code) == setupCodeLength && formatSetupCode(code) == line && strings.Trim(code, setupCodeAlphabet) == ""
}
