package jobexec

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

// The bounds of an environment file read.
const (
	// EnvFileMaxBytes is the largest file that is read. A larger one is
	// listed and not opened.
	EnvFileMaxBytes = 256 << 10

	// EnvFileMaxFiles is the most files one list names.
	EnvFileMaxFiles = 2000

	// EnvFileMaxCommits is the most commits one history holds.
	EnvFileMaxCommits = 50
)

// The kinds of a listed environment file, and its states against git.
const (
	envKindEnv  = "env"
	envKindOps  = "ops"
	envKindLink = "link"

	envStateClean       = "clean"
	envStateModified    = "modified"
	envStateUntracked   = "untracked"
	envStateUnversioned = "unversioned"

	envOpsDir = "ops"
)

// envFilePath is the only form of a path that a read takes, which is an env
// file or an ops file of one deployment repository. No part of it may start
// with a dot.
var envFilePath = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*/(ops/)?[A-Za-z0-9][A-Za-z0-9._-]*\.yml$`)

// envFileError is a refusal of an environment file read. It never holds a
// byte of a file.
type envFileError struct{ code string }

func (e envFileError) Error() string { return "environment file refused: " + e.code }

var (
	errEnvPath     = envFileError{"ENVFILE_PATH_INVALID"}
	errEnvNotFound = envFileError{"ENVFILE_NOT_FOUND"}
	errEnvLinked   = envFileError{"ENVFILE_LINKED"}
	errEnvTooLarge = envFileError{"ENVFILE_TOO_LARGE"}
	errEnvRev      = envFileError{"ENVFILE_REV_INVALID"}
)

// EnvFileCode returns the code of a refused environment file read, and the
// empty string for any other error.
func EnvFileCode(err error) string {
	var e envFileError
	if errors.As(err, &e) {
		return e.code
	}

	return ""
}

// EnvFileRequest names what one read is of. A file is named by Path, and
// Rev asks for it as a commit held it. Params are asked for by Deployment
// and Env.
type EnvFileRequest struct {
	Path       string `json:"path,omitempty"`
	Rev        string `json:"rev,omitempty"`
	Deployment string `json:"deployment,omitempty"`
	Env        string `json:"env,omitempty"`
}

// EnvFileEntry is one file of a list.
type EnvFileEntry struct {
	Path  string `json:"path"`
	Kind  string `json:"kind"`
	State string `json:"state,omitempty"`
	Size  int64  `json:"size"`
}

// EnvFileList is every env and ops file under the deployments directory.
type EnvFileList struct {
	Files []EnvFileEntry `json:"files"`
	Cut   bool           `json:"cut,omitempty"`
}

// EnvFileContent is one file with its literal secrets masked. SHA256 names
// this version of the file for a save, and is made by envVersion, so it
// tells nothing of a masked value. Previous is set for a read at a commit,
// and holds the file as the commit's first parent had it.
type EnvFileContent struct {
	Path          string `json:"path"`
	Content       string `json:"content"`
	SHA256        string `json:"sha256"`
	Size          int    `json:"size"`
	State         string `json:"state,omitempty"`
	Masked        int    `json:"masked,omitempty"`
	Withheld      bool   `json:"withheld,omitempty"`
	Rev           string `json:"rev,omitempty"`
	Previous      string `json:"previous,omitempty"`
	MaskedChanged bool   `json:"maskedChanged,omitempty"`
}

// EnvFiles reads the Genesis environment files of the deployment
// repositories under Root. A deployment is a directory directly under Root
// that holds .genesis. Below Root no symlink is followed.
type EnvFiles struct{ Root string }

// HostEnvFiles reads the environment files of the host it runs on.
func HostEnvFiles() EnvFiles { return EnvFiles{Root: hostDeploymentsDir()} }

// open resolves Root, which may itself be a link, and opens it so that no
// read can leave it. It returns a nil root when the directory is absent.
func (e EnvFiles) open() (*os.Root, string, error) {
	dir, err := filepath.EvalSymlinks(e.Root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, "", nil
	}

	if err != nil {
		return nil, "", fmt.Errorf("resolve the deployments directory: %w", err)
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, "", fmt.Errorf("open the deployments directory: %w", err)
	}

	return root, dir, nil
}

// deploymentNames returns the deployment directories under root.
func deploymentNames(root *os.Root) ([]string, error) {
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return nil, fmt.Errorf("read the deployments directory: %w", err)
	}

	var out []string

	for _, d := range entries {
		if d.IsDir() && isDeployment(root, d.Name()) {
			out = append(out, d.Name())
		}
	}

	return out, nil
}

// isDeployment reports whether name is a directory of root, and not a link,
// that holds a .genesis directory.
func isDeployment(root *os.Root, name string) bool {
	info, err := root.Lstat(name)
	if err != nil || !info.IsDir() {
		return false
	}

	info, err = root.Lstat(path.Join(name, ".genesis"))

	return err == nil && info.IsDir()
}

// List names every env file and ops file of every deployment.
func (e EnvFiles) List(ctx context.Context) (EnvFileList, error) {
	out := EnvFileList{Files: []EnvFileEntry{}}

	root, dir, err := e.open()
	if err != nil || root == nil {
		return out, err
	}
	defer func() { _ = root.Close() }()

	names, err := deploymentNames(root)
	if err != nil {
		return out, err
	}

	for _, name := range names {
		states := gitStates(ctx, dir, name)

		for _, sub := range []string{name, path.Join(name, envOpsDir)} {
			if info, err := root.Lstat(sub); err != nil || !info.IsDir() {
				continue
			}

			entries, err := fs.ReadDir(root.FS(), sub)
			if err != nil {
				continue
			}

			for _, f := range entries {
				p := path.Join(sub, f.Name())
				if !envFilePath.MatchString(p) || f.IsDir() {
					continue
				}

				entry := EnvFileEntry{Path: p, Kind: envKindEnv}
				if sub != name {
					entry.Kind = envKindOps
				}

				switch {
				case f.Type()&fs.ModeSymlink != 0:
					entry.Kind = envKindLink
				case !f.Type().IsRegular():
					continue
				default:
					if info, err := f.Info(); err == nil {
						entry.Size = info.Size()
					}

					entry.State = states.of(strings.TrimPrefix(p, name+"/"))
				}

				if len(out.Files) == EnvFileMaxFiles {
					out.Cut = true

					return out, nil
				}

				out.Files = append(out.Files, entry)
			}
		}
	}

	return out, nil
}

// checkPath refuses a path of another form, or one that reaches its file
// through a link. A file that is absent is left to the caller.
func checkPath(root *os.Root, p string) error {
	if !envFilePath.MatchString(p) {
		return errEnvPath
	}

	parts := strings.Split(p, "/")
	for i := range parts {
		info, err := root.Lstat(path.Join(parts[:i+1]...))
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}

		if err != nil {
			return errEnvNotFound
		}

		if info.Mode()&fs.ModeSymlink != 0 {
			return errEnvLinked
		}

		if i < len(parts)-1 && !info.IsDir() || i == len(parts)-1 && !info.Mode().IsRegular() {
			return errEnvNotFound
		}
	}

	return nil
}

// readEnvFile returns the bytes of the file at p under root.
func readEnvFile(root *os.Root, p string) ([]byte, error) {
	body, _, err := readEnvFileInfo(root, p)

	return body, err
}

// readEnvFileInfo returns the file beside how it stood before it was read,
// so a write during the read leaves the older version named.
func readEnvFileInfo(root *os.Root, p string) ([]byte, fs.FileInfo, error) {
	err := checkPath(root, p)
	if err != nil {
		return nil, nil, err
	}

	deployment, _, _ := strings.Cut(p, "/")
	if !isDeployment(root, deployment) {
		return nil, nil, errEnvNotFound
	}

	f, err := root.Open(p)
	if err != nil {
		return nil, nil, errEnvNotFound
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return nil, nil, fmt.Errorf("stat an environment file: %w", err)
	}

	body, err := io.ReadAll(io.LimitReader(f, EnvFileMaxBytes+1))
	if err != nil {
		return nil, nil, fmt.Errorf("read an environment file: %w", err)
	}

	if len(body) > EnvFileMaxBytes {
		return nil, nil, errEnvTooLarge
	}

	return body, info, nil
}

// envVersion names one version of a file. It is made of the masked text and
// of the file's size, mode, and time of writing, and never of the plain
// bytes, so nobody can test a guess of a masked value against it. info is
// nil for a file as a commit held it, which no save is made over.
func envVersion(masked string, info fs.FileInfo) string {
	h := sha256.New()
	if info != nil {
		_, _ = fmt.Fprintf(h, "%d %d %d\n", info.Size(), info.ModTime().UnixNano(), info.Mode())
	}

	_, _ = io.WriteString(h, masked)

	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// Read returns one file with its literal secrets masked, as it is on disk or
// as the commit req.Rev held it.
func (e EnvFiles) Read(ctx context.Context, req EnvFileRequest) (EnvFileContent, error) {
	root, dir, err := e.open()
	if err != nil {
		return EnvFileContent{}, err
	}

	if root == nil {
		if !envFilePath.MatchString(req.Path) {
			return EnvFileContent{}, errEnvPath
		}

		return EnvFileContent{}, errEnvNotFound
	}
	defer func() { _ = root.Close() }()

	if req.Rev != "" {
		return readAtRev(ctx, root, dir, req)
	}

	body, info, err := readEnvFileInfo(root, req.Path)
	if err != nil {
		return EnvFileContent{}, err
	}

	deployment, rest, _ := strings.Cut(req.Path, "/")
	m := maskEnvFile(body)

	return EnvFileContent{
		Path: req.Path, Content: m.text, SHA256: envVersion(m.text, info), Size: len(body),
		State: gitStates(ctx, dir, deployment).of(rest), Masked: m.count, Withheld: m.withheld,
	}, nil
}
