package bastion

import (
	"context"
	"path"
	"strings"

	gossh "golang.org/x/crypto/ssh"

	"github.com/fivetwenty-io/ocfp-cli/internal/bastion/ssh"
	"github.com/fivetwenty-io/ocfp-cli/internal/guestboot"
)

// CodeBastionHostKeyRegenerateFailed refuses when the bastion holds host
// keys it inherited from its template and replacing them failed. Nothing
// is recorded, because a template's keys are shared by every bastion built
// from it and identify none of them.
const CodeBastionHostKeyRegenerateFailed = "BASTION_HOST_KEY_REGENERATE_FAILED"

const (
	// hostPublicKeysCommand lists every host public key the bastion holds,
	// one authorized_keys line each, with the comment ssh-keygen wrote.
	hostPublicKeysCommand = "cat /etc/ssh/ssh_host_*_key.pub"

	// templateHostSuffix ends the hostname of every template the PVE seed
	// builds, such as ubuntu-resolute-bastion-template. cloud-init's seed
	// boot comments the keys it generates root@<that hostname>.
	templateHostSuffix = "-template"

	// hostKeyStoreSubdir is where ocfp-dataset keeps the host keys under
	// the data disk's mount point, and restores them from at every boot.
	hostKeyStoreSubdir = "system/ssh"

	// defaultDataMountpoint is the data disk's mount point when the bloc
	// config names none.
	defaultDataMountpoint = "/data"
)

// templateHostKeyComment reports whether an authorized_keys comment names
// a template, which is how a key the template seed's boot generated reads.
// The host part after the last @ decides, and a comment with no @ is all
// host part.
func templateHostKeyComment(comment string) bool {
	host := strings.TrimSpace(comment)
	if at := strings.LastIndex(host, "@"); at >= 0 {
		host = host[at+1:]
	}

	return strings.HasSuffix(strings.ToLower(host), templateHostSuffix)
}

// templateHostKeys returns the SHA256 fingerprints of the keys in output,
// authorized_keys lines as hostPublicKeysCommand prints them, whose comment
// names a template. A line that does not parse is skipped.
func templateHostKeys(output string) []string {
	var found []string

	for line := range strings.Lines(output) {
		key, comment, _, _, err := gossh.ParseAuthorizedKey([]byte(line))
		if err != nil {
			continue
		}

		if templateHostKeyComment(comment) {
			found = append(found, gossh.FingerprintSHA256(key))
		}
	}

	return found
}

// hostKeyStore is where the bastion's data disk keeps its host keys.
func (m *Manager) hostKeyStore() string {
	mount := strings.TrimSpace(m.config.Bastion.Data.Mountpoint)
	if mount == "" {
		mount = defaultDataMountpoint
	}

	return path.Join(mount, hostKeyStoreSubdir)
}

// hostKeyRegenerateBody is the root shell script that replaces the host
// keys in etc, the live /etc/ssh, and in store, the data disk's copy.
//
// It generates a new rsa, ecdsa, and ed25519 key in a private directory and
// checks each one before it touches either place. The data disk goes first,
// because ocfp-dataset restores it over /etc/ssh at every boot: once the
// store holds the new keys, no later boot can bring the template's back,
// even if the script stops before it reaches /etc/ssh. Each file moves in
// by a rename, so sshd never sees a half-written key, and every other
// ssh_host_* file, such as a template's dsa key, is removed from both
// places. A bastion without a data disk has no store, and only /etc/ssh
// changes. sshd checks its configuration against the new keys and then
// restarts, which leaves the sessions already open alone.
func hostKeyRegenerateBody(etc, store string) string {
	return strings.NewReplacer(
		"{{ETC}}", quoteShellArg(etc),
		"{{STORE}}", quoteShellArg(store),
		"{{COMMENT}}", quoteShellArg(guestboot.HostKeyComment),
	).Replace(hostKeyRegenerateTemplate)
}

const hostKeyRegenerateTemplate = `set -euo pipefail
etc={{ETC}}
store={{STORE}}
work="$(mktemp -d "${etc}/.ocfp-host-keys.XXXXXX")"
trap 'rm -rf -- "${work}"' EXIT

for type in rsa ecdsa ed25519; do
  ssh-keygen -q -t "${type}" -N "" -C {{COMMENT}} -f "${work}/ssh_host_${type}_key" </dev/null >/dev/null
  ssh-keygen -y -f "${work}/ssh_host_${type}_key" >/dev/null
done

install_keys() {
  dir="$1"
  for file in "${work}"/ssh_host_*; do
    name="$(basename "${file}")"
    cp -p "${file}" "${dir}/.${name}.ocfp-new"
    mv -f "${dir}/.${name}.ocfp-new" "${dir}/${name}"
  done
  for old in "${dir}"/ssh_host_*; do
    if [ -e "${old}" ] && [ ! -e "${work}/$(basename "${old}")" ]; then
      rm -f -- "${old}"
    fi
  done
}

if [ -d "${store}" ]; then
  install_keys "${store}"
  echo "replaced the host keys on the data disk at ${store}"
fi

install_keys "${etc}"
echo "replaced the host keys in ${etc}"

sshd -t </dev/null
systemctl try-restart ssh.service </dev/null 2>/dev/null || systemctl try-restart sshd.service </dev/null
`

// quoteShellArg single-quotes s for a POSIX shell.
func quoteShellArg(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// hostKeyRegenerateScript runs hostKeyRegenerateBody as root on the
// bastion. The body travels in a quoted here-document, so nothing in it is
// expanded before root's shell reads it.
func (m *Manager) hostKeyRegenerateScript() string {
	return "sudo bash -s <<'OCFP_HOST_KEYS'\n" +
		hostKeyRegenerateBody("/etc/ssh", m.hostKeyStore()) +
		"OCFP_HOST_KEYS\n"
}

// replaceTemplateHostKeys checks the bastion's host keys for any its
// template generated, and replaces all of them, on the bastion and on its
// data disk, when it finds one. It reports whether it replaced them.
//
// A template built before the seed removed its host keys handed the same
// keys to every bastion cloned from it, and ocfp-dataset then saved them to
// each bastion's data disk. Those keys identify no one bastion, so the
// phase never records them. Replacing them here needs no operator step,
// and a bastion whose keys are its own is left alone, so a recycled or
// rebuilt bastion keeps the keys it already has.
func (m *Manager) replaceTemplateHostKeys(ctx context.Context) (bool, error) {
	result, err := m.sshClient.ExecuteCommand(ctx, hostPublicKeysCommand)
	if err != nil || result == nil || result.ExitCode != 0 {
		return false, refuseHostKey(CodeBastionHostKeyReadFailed,
			"the bastion's host public keys could not be read to check them for keys its template generated, "+
				"so nothing was recorded")
	}

	template := templateHostKeys(result.Stdout)
	if len(template) == 0 {
		return false, nil
	}

	m.log.Warnw("The bastion holds host keys its template generated, which every bastion built from that "+
		"template shares; replacing them on the bastion and on its data disk",
		"bloc", m.config.Name, "template_keys", strings.Join(template, ", "))

	err = m.executeScript(ctx, m.hostKeyRegenerateScript(), "bastion-host-key-regenerate")
	if err != nil {
		m.log.Errorw("Could not replace the bastion's template host keys", "error", err)

		return false, refuseHostKey(CodeBastionHostKeyRegenerateFailed,
			"the bastion holds host keys its template generated, and replacing them failed, so nothing was "+
				"recorded; the next init replaces them again")
	}

	return true, nil
}

// trustReplacedHostKey records key in known_hosts for the address the bloc
// build dialed, in place of the template's key, once the bastion proved it
// holds key. A failure only warns: the record does not depend on it, and a
// later connection reports the stale entry with the command that clears it.
func (m *Manager) trustReplacedHostKey(key gossh.PublicKey) {
	locate := m.knownHostsFile
	if locate == nil {
		locate = ssh.KnownHostsFile
	}

	knownHostsPath, err := locate()
	if err != nil {
		m.log.Warnw("Could not locate known_hosts to trust the bastion's new host key", "error", err)

		return
	}

	removed, err := ssh.ReplaceKnownHostKey(knownHostsPath, m.sshAddress, key)
	if err != nil {
		m.log.Warnw("Could not trust the bastion's new host key in known_hosts",
			"known_hosts", knownHostsPath, "address", m.sshAddress, "error", err)

		return
	}

	old := make([]string, 0, len(removed))
	for _, entry := range removed {
		old = append(old, entry.Fingerprint)
	}

	m.log.Infow("Trusted the bastion's new host key in known_hosts in place of its template's",
		"known_hosts", knownHostsPath, "address", m.sshAddress,
		"old", strings.Join(old, ", "), "new", gossh.FingerprintSHA256(key))
}
