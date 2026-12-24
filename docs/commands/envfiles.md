# `ocfp envfiles`

`ocfp envfiles` reads the Genesis env files and ops files of the deployment repositories on the host, under `DEPLOYMENTS_DIR` or `~/ocfp/deployments`. It changes nothing, writes no log file, and takes no active-command lock.

Each verb answers with one line of JSON, either `{"ok": ...}` or `{"code": "ENVFILE_..."}`. A verb that takes a request reads it as one JSON object on stdin.

| Verb | Request | Answer |
|---|---|---|
| `list` | none | Every env and ops file, with its state against git |
| `read` | `{"path": "bosh/lab.yml"}`, with an optional `rev` | The file, or the file at a commit beside its parent |
| `log` | `{"path": "bosh/lab.yml"}` | Up to 50 commits that changed the file |
| `params` | `{"deployment": "bosh", "env": "lab-mgmt"}` | The inheritance chain, the ops files, and each param with the file that set it |

## What is masked

A value is replaced with `[redacted]` when its key names a secret, or when it holds a private key or a password inside a URL. A reference to a secret, such as a `vault` or `grab` operator with no literal default, is shown. A file that does not parse as YAML is withheld whole.

## Limits

A file of more than 256 KiB is listed and not opened. No symlink below the deployments directory is followed. The `params` view merges maps key by key and does not evaluate graft operators, so it is not Genesis's full merge.
