# `ocfp envfiles`

`ocfp envfiles` reads the Genesis env files and ops files of the deployment repositories on the host, under `DEPLOYMENTS_DIR` or `~/ocfp/deployments`. It changes nothing, writes no log file, and takes no active-command lock. A save is a job verb, `envfiles.commit`, described below.

Each verb answers with one line of JSON, either `{"ok": ...}` or `{"code": "ENVFILE_..."}`. A verb that takes a request reads it as one JSON object on stdin.

| Verb | Request | Answer |
|---|---|---|
| `list` | none | Every env and ops file, with its state against git |
| `read` | `{"path": "bosh/lab.yml"}`, with an optional `rev` | The file, or the file at a commit beside its parent |
| `log` | `{"path": "bosh/lab.yml"}` | Up to 50 commits that changed the file |
| `params` | `{"deployment": "bosh", "env": "lab-mgmt"}` | The inheritance chain, the ops files, and each param with the file that set it |

## What is masked

A value is replaced with `[redacted]` when its key names a secret, or when it holds a private key or a password inside a URL. A reference to a secret, such as a `vault` or `grab` operator with no literal default, is shown. A file that does not parse as YAML is withheld whole.

## Saving a file

The job verb `envfiles.commit` writes one file and commits that one path. It needs wire contract 4. The job's env names `ENVFILE_PATH`, `ENVFILE_BASE` (the `sha256` the read answered), `ENVFILE_SUBJECT` (up to 48 characters), and `ENVFILE_AUTHOR` (the id of the person, which becomes the commit author with no address). The new content is the job's input line, gzip compressed and then base64 encoded, up to 128 KiB.

Each `[redacted]` value takes back the value that the file holds, matched by its YAML path and text. The repository's hooks run. The commit stays on the host, and nothing is pushed.

| Refusal | When |
|---|---|
| `ENVFILE_CHANGED` | The file no longer has the base hash |
| `ENVFILE_UNCOMMITTED` | The file holds changes that are not committed |
| `ENVFILE_WITHHELD` | The file cannot be masked, so it cannot be edited here |
| `ENVFILE_UNPARSEABLE` | The new content is not YAML |
| `ENVFILE_SECRET_LITERAL` | The new content adds a literal secret |
| `ENVFILE_MASK_UNMATCHED` | A masked value was moved, copied, or renamed |
| `ENVIRONMENT_BUSY` | Another job, or a person's genesis, is changing an environment that the file reaches |
| `ENVFILE_UNCHANGED` | The content is the same as the file |
| `ENVFILE_COMMIT_FAILED` | Git or a hook refused the commit, and the file was put back |

## Limits

A file of more than 256 KiB is listed and not opened. No symlink below the deployments directory is followed. The `params` view merges maps key by key and does not evaluate graft operators, so it is not Genesis's full merge.
