package bastion

import (
	"fmt"
	"sync"

	"github.com/fivetwenty-io/ocfp-cli/internal/bastion/provision"
)

// toldNotices holds what this run has already told the operator. Phases can
// run in parallel, so it has a lock.
type toldNotices struct {
	mu   sync.Mutex
	told map[string]struct{}
}

// first reports whether text is new, and remembers it.
func (n *toldNotices) first(text string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()

	if _, ok := n.told[text]; ok {
		return false
	}

	if n.told == nil {
		n.told = map[string]struct{}{}
	}

	n.told[text] = struct{}{}

	return true
}

// tellOnce prints a line for the operator, unless this run has printed the
// same one before. It reports whether it printed it.
func (m *Manager) tellOnce(format string, args ...any) bool {
	text := fmt.Sprintf(format, args...)
	if !m.notices.first(text) {
		return false
	}

	m.progressf("%s\n", text)

	return true
}

// passOnNotices tells the operator what a script marked for them, and
// returns the rest of its output. The output of a script that succeeds is
// only in the debug log, so nobody would see the notices otherwise.
func (m *Manager) passOnNotices(scriptName, out string) string {
	notices, rest := provision.OperatorNotices(out)

	for _, text := range notices {
		if m.tellOnce("%s", text) {
			m.log.Warnw("A script on the bastion left something for the operator", "script", scriptName, "notice", text)
		}
	}

	return rest
}
