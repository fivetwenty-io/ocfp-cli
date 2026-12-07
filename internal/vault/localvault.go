package vault

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/keyfile"
	"github.com/fivetwenty-io/ocfp-cli/internal/logger"
	"go.uber.org/zap"
)

const (
	// orphanEngineGracePeriod is how long an orphaned engine has to exit
	// after SIGTERM before it is sent SIGKILL.
	orphanEngineGracePeriod = 5 * time.Second

	// orphanEnginePollInterval is how often the grace period checks whether
	// the engine has let go of its data.
	orphanEnginePollInterval = time.Second
)

// localInceptionVaultPort returns the port the named bloc's workstation-local
// inception vault listens on (see getVaultInceptionPaths in internal/commands).
// It is bloc-scoped so teardown never evicts a sibling bloc's vault.
func localInceptionVaultPort(blocName string) string {
	return strconv.Itoa(config.InceptionVaultPort(blocName))
}

// runLocalCommand is the subprocess seam for local teardown operations.
// Tests override it to record invocations without spawning processes.
//
//nolint:gochecknoglobals // intentional seam for testing, mirrors sleepFn
var runLocalCommand = func(ctx context.Context, name string, args ...string) error {
	// #nosec G204 - callers pass fixed binaries (tmux/pkill/safe) and a
	// session/target name validated by isValidTmuxSession
	return exec.CommandContext(ctx, name, args...).Run()
}

// localCommandOutput is the seam for the read-only lookups teardown makes,
// such as lsof. Tests override it to script what the lookups find.
//
//nolint:gochecknoglobals // intentional seam for testing, mirrors runLocalCommand
var localCommandOutput = func(ctx context.Context, name string, args ...string) ([]byte, error) {
	// #nosec G204 - callers pass lsof with a port number or a path derived
	// from the validated bloc name
	return exec.CommandContext(ctx, name, args...).Output()
}

// localInceptionVaultDB returns the raft database of the bloc's
// workstation-local inception vault (see getVaultInceptionPaths in
// internal/commands). It is empty when there is no home directory, and an
// error when the bloc's directory cannot be resolved, such as when the bloc
// has a vault in both its XDG and its legacy directory.
func localInceptionVaultDB(blocName string) (string, error) {
	if blocName != "" {
		blocDir, err := config.OcfpBlocDir(blocName)
		if err != nil {
			return "", err
		}

		return filepath.Join(blocDir, "vault", "data", "vault.db"), nil
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return "", nil //nolint:nilerr // no home means no vault.db to tie an engine to, so nothing is killed
	}

	return filepath.Join(home, ".vault", "vault.db"), nil
}

// killOrphanedLocalEngine runs killOrphanedInceptionEngine against the bloc's
// own vault.db. When the bloc's directory cannot be resolved, no listener can
// be tied to the bloc, so nothing is killed and the reason is logged.
func killOrphanedLocalEngine(ctx context.Context, blocName, port string, log *zap.SugaredLogger) {
	vaultDB, err := localInceptionVaultDB(blocName)
	if err != nil {
		log.Warnw("Not looking for an orphaned inception vault engine, because the bloc's vault directory "+
			"cannot be resolved", "port", port, "error", err)

		return
	}

	killOrphanedInceptionEngine(ctx, port, vaultDB, log)
}

// localInceptionRootKeyFile returns the file holding the root token of the
// bloc's workstation-local inception vault (see getVaultInceptionPaths in
// internal/commands).
func localInceptionRootKeyFile(blocName string) (string, error) {
	if blocName != "" {
		blocDir, err := config.OcfpBlocDir(blocName)
		if err != nil {
			return "", err
		}

		return filepath.Join(blocDir, "vault", "root.key"), nil
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("failed to find the home directory: %w", err)
	}

	return filepath.Join(home, "vault.root.key"), nil
}

// keepLocalTargetToken saves the root token safe holds for the local vault's
// target before the target is deleted, which may remove the only copy of the
// token. It reads the token only from the bloc's own target, and only when
// that target points at the bloc's port. A token root.key lacks goes into
// root.key; a token that differs from what root.key holds goes into a
// root.key.saferc-<timestamp> copy beside it.
func keepLocalTargetToken(blocName, target, port string, log *zap.SugaredLogger) error {
	token := keyfile.TargetToken(target, port)
	if token == "" {
		token = keyfile.TargetToken(keyfile.LocalTargetName(target), port)
	}

	if token == "" {
		return nil
	}

	rootKeyFile, err := localInceptionRootKeyFile(blocName)
	if err != nil {
		return err
	}

	_, err = keyfile.PreserveTargetToken(rootKeyFile, target, token, time.Now(), log)

	return err
}

// lsofPIDs lists the PIDs lsof prints for args. lsof exits 1 with no output
// when it finds nothing, which is an empty answer; ok is false when lsof
// could not answer at all.
func lsofPIDs(ctx context.Context, args ...string) ([]string, bool) {
	out, err := localCommandOutput(ctx, "lsof", args...)
	if err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 || strings.TrimSpace(string(out)) != "" {
			return nil, false
		}
	}

	var pids []string

	for line := range strings.SplitSeq(string(out), "\n") {
		pid := strings.TrimSpace(line)
		if _, convErr := strconv.Atoi(pid); convErr == nil && pid != "" {
			pids = append(pids, pid)
		}
	}

	return pids, true
}

// killOrphanedInceptionEngine stops an engine that outlived its safe: one
// still listening on the bloc's API port and holding the bloc's raft data.
// A listener counts only when it also holds this bloc's vault.db, so a
// sibling bloc's vault on a colliding port, or anything else listening
// there, is never touched, and neither is this process. When lsof cannot
// answer, or there is no raft data to tie a listener to the bloc, nothing is
// killed. The engine gets SIGTERM, a grace period to let go of its data, and
// then SIGKILL.
func killOrphanedInceptionEngine(ctx context.Context, port, vaultDB string, log *zap.SugaredLogger) {
	if vaultDB == "" {
		return
	}

	listeners, ok := lsofPIDs(ctx, "-nP", "-t", "-iTCP:"+port, "-sTCP:LISTEN")
	if !ok || len(listeners) == 0 {
		return
	}

	holders, ok := lsofPIDs(ctx, "-t", vaultDB)
	if !ok {
		return
	}

	self := strconv.Itoa(os.Getpid())

	var orphans []string

	for _, pid := range listeners {
		if pid != self && slices.Contains(holders, pid) {
			orphans = append(orphans, pid)
		}
	}

	for _, pid := range orphans {
		log.Infow("Stopping an orphaned inception vault engine", "pid", pid, "port", port)

		//nolint:noinlineerr // errors are passed to the logger for context
		if err := runLocalCommand(ctx, "kill", "-TERM", pid); err != nil {
			log.Debugw("Orphaned engine did not take SIGTERM", "pid", pid, "error", err)
		}
	}

	for waited := time.Duration(0); len(orphans) > 0 && waited < orphanEngineGracePeriod; waited += orphanEnginePollInterval {
		sleepFn(orphanEnginePollInterval)

		holders, ok = lsofPIDs(ctx, "-t", vaultDB)
		if !ok {
			continue
		}

		orphans = slices.DeleteFunc(orphans, func(pid string) bool { return !slices.Contains(holders, pid) })
	}

	for _, pid := range orphans {
		log.Warnw("Orphaned inception vault engine ignored SIGTERM; killing it", "pid", pid, "port", port)

		//nolint:noinlineerr // errors are passed to the logger for context
		if err := runLocalCommand(ctx, "kill", "-KILL", pid); err != nil {
			log.Debugw("Orphaned engine is already gone", "pid", pid, "error", err)
		}
	}
}

// TeardownLocalInception decommissions the inception vault running on the
// host executing this process. It is called by `ocfp init bastion` (which
// runs on the operator workstation) once the bastion-side inception vault
// is up, populated, and verified — from that point the workstation vault is
// obsolete and its tmux session would otherwise linger forever, since
// `ocfp vault migrate` runs on the bastion and can never reach it.
//
// It stops the tmux session, kills local `safe local` proxy processes on
// the inception port, stops an engine that outlived its safe while still
// holding the bloc's raft data, and deletes the now-stale local safe targets
// unless one is current, which it leaves for the operator with a warning. It
// deliberately does NOT remove the vault data directory: that data is the
// last local copy of bootstrap-era secrets and is kept as a snapshot.
//
// Before it stops or deletes anything, it keeps the root token the bloc's
// own safe target holds, since deleting the target may remove the only copy.
// When the token cannot be kept it returns the error and changes nothing.
// After that, the steps are best-effort; a session or target that is already
// gone is not an error.
func TeardownLocalInception(ctx context.Context, blocName string) error {
	session := "inception-vault"
	target := "inception"

	if blocName != "" {
		session = blocName + "-inception-vault"
		target = blocName + "-inception"
	}

	if !isValidTmuxSession(session) {
		return fmt.Errorf("%w: %s", ErrInvalidTmuxSession, session)
	}

	port := localInceptionVaultPort(blocName)

	log := logger.Get()
	log.Infow("Decommissioning local inception vault", "session", session, "target", target, "port", port)

	// Deleting the target removes safe's copy of the root token, which may be
	// the only one, so the token is kept first. When that fails nothing is
	// stopped or deleted.
	keepErr := keepLocalTargetToken(blocName, target, port, log)
	if keepErr != nil {
		return fmt.Errorf("failed to keep the root token from safe's target before decommissioning "+
			"the local inception vault: %w", keepErr)
	}

	//nolint:noinlineerr // errors are passed to the logger for context
	if err := runLocalCommand(ctx, "tmux", "kill-session", "-t", session); err != nil {
		log.Debugw("Local inception vault tmux session not running", "session", session, "error", err)
	}

	//nolint:noinlineerr // errors are passed to the logger for context
	if err := runLocalCommand(ctx, "pkill", "-f", "safe local.*--port "+port); err != nil {
		log.Debugw("No local safe processes to kill", "port", port, "error", err)
	}

	killOrphanedLocalEngine(ctx, blocName, port, log)

	forgetLocalTargets(ctx, target, log)

	log.Infow("Local inception vault decommissioned", "session", session)

	return nil
}

// ErrStopNeedsBloc says a stop of the inception vault named no bloc. A
// host with no bloc runs no inception vault that a migration moved.
var ErrStopNeedsBloc = errors.New("stopping the inception vault needs the bloc's name")

// StopLocalInception stops the bloc's inception vault on the host it runs
// on, once the bloc's secrets have moved to its mgmt vault. It asks the
// vault's tmux session to stop, gives it a moment, closes the session, and
// then stops an engine that outlived its safe while still holding the
// bloc's raft data. It keeps the data directory, the root token, and both
// of the bloc's safe targets, so the vault can be started again from the
// same data. A session that is already gone is not an error, and the
// caller checks that the vault no longer answers.
func StopLocalInception(ctx context.Context, blocName string) error {
	if blocName == "" {
		return ErrStopNeedsBloc
	}

	session := blocName + "-inception-vault"
	if !isValidTmuxSession(session) {
		return fmt.Errorf("%w: %s", ErrInvalidTmuxSession, session)
	}

	port := localInceptionVaultPort(blocName)

	log := logger.Get()
	log.Infow("Stopping the local inception vault", "session", session, "port", port)

	//nolint:noinlineerr // errors are passed to the logger for context
	if err := runLocalCommand(ctx, "tmux", "send-keys", "-t", session, "C-c"); err != nil {
		log.Debugw("Local inception vault tmux session took no interrupt", "session", session, "error", err)
	}

	sleepFn(gracefulShutdownWaitSeconds * time.Second)

	//nolint:noinlineerr // errors are passed to the logger for context
	if err := runLocalCommand(ctx, "tmux", "kill-session", "-t", session); err != nil {
		log.Debugw("Local inception vault tmux session not running", "session", session, "error", err)
	}

	killOrphanedLocalEngine(ctx, blocName, port, log)

	log.Infow("Local inception vault stopped, with its data and safe targets kept", "session", session)

	return nil
}

// forgetLocalTargets removes the bloc's own inception target and the one
// safe local registered while it ran, and never a target that is current. A
// current target is the operator's selection, so it stays, and the warning
// says how to switch away from it and then remove it.
func forgetLocalTargets(ctx context.Context, target string, log *zap.SugaredLogger) {
	for _, name := range []string{keyfile.LocalTargetName(target), target} {
		if keyfile.TargetIsCurrent(name) {
			log.Warnw("The local inception vault was torn down, but safe's current target still names it, so "+
				"the target was left in place; run 'safe target <other>' to switch to another target, then "+
				"'safe target delete "+name+"' to remove it", "target", name)

			continue
		}

		// safe fails a delete when SAFE_TARGET names a target it does not
		// know, so the delete runs without it.
		//nolint:noinlineerr // errors are passed to the logger for context
		if err := runLocalCommand(ctx, "env", "-u", "SAFE_TARGET", "safe", "target", "delete", name); err != nil {
			log.Debugw("Local safe target not present", "target", name, "error", err)
		}
	}
}
