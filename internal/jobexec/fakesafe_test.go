package jobexec

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// fakeSafeRC is the file in its home that tells the fake safe the address
// of its vault, as ~/.saferc tells the real one.
const fakeSafeRC = ".saferc"

// kv2Version is one version of a secret in a kv2Server.
type kv2Version struct {
	Data      map[string]any
	Deleted   bool
	Destroyed bool
}

// kv2Secret is a secret in a kv2Server. first is the number of its oldest
// version.
type kv2Secret struct {
	created  time.Time
	first    int
	versions []*kv2Version
}

// kv2Server is a vault over HTTP whose one mount, secret/, is KV v2, or KV
// v1 with v1 set. fail answers a request that it names, as "METHOD path",
// with a 500.
type kv2Server struct {
	mu      sync.Mutex
	secrets map[string]*kv2Secret
	v1      bool
	fail    func(req string) bool
	writes  []string
	now     time.Time
}

// put writes a new version of the secret at p.
func (s *kv2Server) put(p string, data map[string]any) {
	sec, ok := s.secrets[p]
	if !ok {
		sec = &kv2Secret{created: s.now, first: 1}
		s.secrets[p] = sec
	}

	sec.versions = append(sec.versions, &kv2Version{Data: data})
}

// states is the state and the k key of each version of the secret at p, the
// oldest first, as "<number> <state> <value>".
func (s *kv2Server) states(p string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()

	sec, ok := s.secrets[p]
	if !ok {
		return nil
	}

	out := make([]string, 0, len(sec.versions))

	for i, v := range sec.versions {
		state := "alive"

		switch {
		case v.Destroyed:
			state = "destroyed"
		case v.Deleted:
			state = "deleted"
		}

		line := strconv.Itoa(sec.first+i) + " " + state
		if !v.Destroyed {
			line += " " + fmt.Sprint(v.Data["k"])
		}

		out = append(out, line)
	}

	return out
}

// paths are the paths that hold a secret, in order.
func (s *kv2Server) paths() []string {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := make([]string, 0, len(s.secrets))
	for p := range s.secrets {
		out = append(out, p)
	}

	slices.Sort(out)

	return out
}

// found reports whether a plain read of p finds a secret, which is what a
// vault's kit asks before it builds one.
func (s *kv2Server) found(p string) bool {
	got := s.states(p)

	return len(got) > 0 && strings.Contains(got[len(got)-1], " alive ")
}

func (s *kv2Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	reply := func(status int, data any) {
		w.WriteHeader(status)

		if data != nil {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
		}
	}

	path := strings.TrimPrefix(r.URL.Path, "/v1/")
	if path == "sys/mounts" {
		version := "2"
		if s.v1 {
			version = "1"
		}

		reply(http.StatusOK, map[string]any{"secret/": map[string]any{"type": "kv", "options": map[string]any{"version": version}}})

		return
	}

	if s.fail != nil && s.fail(r.Method+" "+path) {
		reply(http.StatusInternalServerError, nil)

		return
	}

	rest, _ := strings.CutPrefix(path, "secret/")
	part, p, _ := strings.Cut(rest, "/")

	if r.Method != http.MethodGet && r.Method != "LIST" {
		s.writes = append(s.writes, r.Method+" "+path)
	}

	if r.Method == "LIST" || r.URL.Query().Get("list") == "true" {
		reply(http.StatusOK, map[string]any{"keys": s.children("secret/" + strings.Trim(p, "/"))})

		return
	}

	s.serve(r, part, "secret/"+p, reply)
}

// children are the names under p.
func (s *kv2Server) children(p string) []string {
	seen := map[string]bool{}

	for k := range s.secrets {
		rest, ok := strings.CutPrefix(k, strings.Trim(p, "/")+"/")
		if !ok {
			continue
		}

		head, _, deeper := strings.Cut(rest, "/")
		if deeper {
			head += "/"
		}

		seen[head] = true
	}

	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}

	slices.Sort(out)

	return out
}

// serve answers a request for the secret at p, whose API path has part
// after the mount.
func (s *kv2Server) serve(r *http.Request, part, p string, reply func(int, any)) {
	sec, held := s.secrets[p]

	var body struct {
		Data     map[string]any `json:"data"`
		Versions []int          `json:"versions"`
	}

	b, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(b, &body)

	switch {
	case part == "data" && len(body.Data) > 0:
		s.put(p, body.Data)
		reply(http.StatusOK, map[string]any{"version": len(s.secrets[p].versions)})
	case !held:
		reply(http.StatusNotFound, nil)
	case part == "metadata" && r.Method == http.MethodDelete:
		delete(s.secrets, p)
		reply(http.StatusNoContent, nil)
	case part == "metadata":
		versions := map[string]any{}

		for i, v := range sec.versions {
			gone := ""
			if v.Deleted {
				gone = "2026-12-02T00:00:00Z"
			}

			versions[strconv.Itoa(sec.first+i)] = map[string]any{"created_time": sec.created, "deletion_time": gone, "destroyed": v.Destroyed}
		}

		reply(http.StatusOK, map[string]any{"created_time": sec.created, "versions": versions})
	case part == "data":
		i := len(sec.versions) - 1
		if n, err := strconv.Atoi(r.URL.Query().Get("version")); err == nil {
			i = n - sec.first
		}

		if i < 0 || i >= len(sec.versions) || sec.versions[i].Deleted || sec.versions[i].Destroyed {
			reply(http.StatusNotFound, map[string]any{"data": nil, "metadata": map[string]any{"version": sec.first + i}})

			return
		}

		reply(http.StatusOK, map[string]any{"data": sec.versions[i].Data, "metadata": map[string]any{"version": sec.first + i}})
	default:
		for _, n := range body.Versions {
			v := sec.versions[n-sec.first]

			switch part {
			case "delete":
				v.Deleted = true
			case "undelete":
				v.Deleted = false
			case "destroy":
				v.Destroyed, v.Data = true, nil
			}
		}

		reply(http.StatusNoContent, nil)
	}
}

// fakeSafe is a safe that knows --version and `-T <target> copy --deep`,
// which does to the vault what the real one does. It writes its arguments
// and its environment to safe-calls in its home. It prints every value it
// reads, as the real one does with DEBUG set. The files safe-version and
// safe-fails in its home give its version, and make a copy end with exit 1
// after its first write.
func fakeSafe() int {
	home := os.Getenv("HOME")
	args := os.Args[1:]

	f, err := os.OpenFile(filepath.Join(home, "safe-calls"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return 3
	}

	_, _ = fmt.Fprintf(f, "args %q\nenv %q\n", args, os.Environ())
	_ = f.Close()

	if len(args) == 1 && args[0] == "--version" {
		version, err := os.ReadFile(filepath.Join(home, "safe-version"))
		if err != nil {
			version = []byte("safe v1.28.1\n  commit 0000000\n")
		}

		_, _ = os.Stdout.Write(version)

		return 0
	}

	if len(args) != 6 || args[0] != "-T" || !slices.Equal(args[2:4], []string{"copy", "--deep"}) {
		return 2
	}

	rc, err := os.ReadFile(filepath.Join(home, fakeSafeRC))
	if err != nil {
		return 3
	}

	err = fakeDeepCopy(strings.TrimSpace(string(rc)), args[4], args[5], filepath.Join(home, "safe-fails"))
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)

		return 1
	}

	return 0
}

// fakeCall sends one request to the fake vault, and returns its data.
func fakeCall(addr, method, part, path, query string, body any) (map[string]any, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}

	url := addr + "/v1/secret/" + part + "/" + strings.TrimPrefix(path, "secret/") + query

	req, err := http.NewRequest(method, url, bytes.NewReader(b)) //nolint:noctx // the helper ends itself
	if err != nil {
		return nil, err
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}

	defer func() { _ = resp.Body.Close() }()

	raw, _ := io.ReadAll(resp.Body)
	_, _ = fmt.Fprintf(os.Stderr, "%s %s\n%s\n", method, url, raw)

	if resp.StatusCode >= http.StatusBadRequest {
		return nil, fmt.Errorf("%s %s: %d", method, path, resp.StatusCode)
	}

	var out struct {
		Data map[string]any `json:"data"`
	}

	_ = json.Unmarshal(raw, &out)

	return out.Data, nil
}

// fakeDeepCopy copies every version at from to to, which it wipes first. It
// brings a deleted version back to read it, and deletes it again. Versions
// that the vault no longer records become destroyed ones.
func fakeDeepCopy(addr, from, to, failFile string) error {
	meta, err := fakeCall(addr, http.MethodGet, "metadata", from, "", nil)
	if err != nil {
		return err
	}

	versions, _ := meta["versions"].(map[string]any)

	numbers := make([]int, 0, len(versions))
	for n := range versions {
		i, _ := strconv.Atoi(n)
		numbers = append(numbers, i)
	}

	slices.Sort(numbers)

	var (
		datas              []any
		deleted, destroyed []int
	)

	for n := 1; n <= numbers[len(numbers)-1]; n++ {
		v, _ := versions[strconv.Itoa(n)].(map[string]any)
		if v == nil || v["destroyed"] == true {
			datas = append(datas, map[string]any{"TO_DESTROY": "TO_DESTROY"})
			destroyed = append(destroyed, n)

			continue
		}

		one := map[string]any{"versions": []int{n}}

		if v["deletion_time"] != "" {
			deleted = append(deleted, n)

			_, err = fakeCall(addr, http.MethodPost, "undelete", from, "", one)
			if err != nil {
				return err
			}
		}

		got, err := fakeCall(addr, http.MethodGet, "data", from, "?version="+strconv.Itoa(n), nil)
		if err != nil {
			return err
		}

		datas = append(datas, got["data"])

		if v["deletion_time"] != "" {
			_, err = fakeCall(addr, http.MethodPost, "delete", from, "", one)
			if err != nil {
				return err
			}
		}
	}

	_, _ = fakeCall(addr, http.MethodDelete, "metadata", to, "", nil)

	for _, d := range datas {
		_, err = fakeCall(addr, http.MethodPost, "data", to, "", map[string]any{"data": d})
		if err != nil {
			return err
		}

		if _, err := os.Stat(failFile); err == nil {
			return os.ErrDeadlineExceeded
		}
	}

	for part, list := range map[string][]int{"destroy": destroyed, "delete": deleted} {
		if len(list) == 0 {
			continue
		}

		_, err = fakeCall(addr, http.MethodPost, part, to, "", map[string]any{"versions": list})
		if err != nil {
			return err
		}
	}

	return nil
}
