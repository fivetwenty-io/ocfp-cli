package boshinventory

import (
	"encoding/json"
	"regexp"
	"slices"
	"strconv"
)

// Held is what a director said about one deployment that it was asked for by
// name.
type Held int

const (
	// HeldUnread is no word on the deployment: an answer that says neither
	// of the below, or no answer. A manifest is one too, since only a
	// deployment that the director's list leaves out is asked for.
	HeldUnread Held = iota

	// HeldNot is the director's own word that it holds no deployment of
	// the name.
	HeldNot

	// HeldHidden is a director that does not let the login ask.
	HeldHidden
)

// The director's answers to a request for one deployment. It looks the name
// up before it checks what the login may read, so a deployment that is not
// there is a 404 for every login. An address that it does not serve is a 404
// as well, but only the missing deployment carries the code.
const (
	statusUnauthorized     = 401
	statusNotFound         = 404
	codeDeploymentNotFound = 70000
)

// failedAnswer finds the director's answer in the error bosh prints for a
// request that failed. The answer's body is the last thing in it, and it can
// end in a line break of its own.
var failedAnswer = regexp.MustCompile(`(?s)Director responded with non-successful status code '(\d{3})' response '(.*)'`)

// HeldArgs are the words that follow the environment's name when genesis
// asks a director for deployment by name. target is the flag that picks the
// director: --self for the one that the environment deploys, --parent for the
// one that deploys it, and none for an environment that is no director. bosh
// asks with a single request, and it starts no task. The director's list
// cannot tell the same, because it leaves out what the login may not read.
//
// The answer can be the deployment's manifest, which holds credentials, so
// the output goes to HeldFrom and to no log.
func HeldArgs(deployment string, target ...string) []string {
	return slices.Concat([]string{"bosh"}, target, []string{"--deployment=" + deployment, "manifest", "--json"})
}

// HeldFrom reads genesis's exit code and standard output for HeldArgs.
func HeldFrom(exit int, out []byte) Held {
	if exit == 0 {
		return HeldUnread
	}

	var doc struct {
		Lines []string `json:"Lines"`
	}

	if decodeBosh(out, &doc) != nil {
		return HeldUnread
	}

	var answers [][]string

	for _, line := range doc.Lines {
		m := failedAnswer.FindStringSubmatch(line)
		if m != nil {
			answers = append(answers, m)
		}
	}

	// bosh sends one request, so more than one answer is not its output.
	if len(answers) != 1 {
		return HeldUnread
	}

	return heldOf(answers[0][1], answers[0][2])
}

// heldOf reads one answer of the director, from its status and its body.
func heldOf(status, body string) Held {
	n, err := strconv.Atoi(status)
	if err != nil {
		return HeldUnread
	}

	if n == statusUnauthorized {
		return HeldHidden
	}

	var said struct {
		Code int `json:"code"`
	}

	if n == statusNotFound && json.Unmarshal([]byte(body), &said) == nil && said.Code == codeDeploymentNotFound {
		return HeldNot
	}

	return HeldUnread
}

// LoginRefused reports whether out, what bosh printed with --json for a
// command that sends one request, says that the director answered and
// refused the login.
func LoginRefused(exit int, out []byte) bool {
	return HeldFrom(exit, out) == HeldHidden
}
