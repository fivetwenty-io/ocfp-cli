# `ocfp bosh inventory`

`ocfp bosh inventory` lists the BOSH directors that a host's Genesis deployment repositories deploy, with each director's version and the deployments it runs. It only reads, and it changes nothing on the host or on any director. We run it on the bastion, where the deployment repositories and the Genesis secrets live.

## Where it looks

The command reads the repositories under `DEPLOYMENTS_DIR`, or under `~/ocfp/deployments` when that variable is unset. A repository is a directory that holds a `.genesis` directory, and its type is the `deployment_type` that `.genesis/config` names. An environment is a `.yml` file at the top of a repository that declares its own name as `genesis.env`, which is how Genesis itself tells an environment from a file that other environments merge in.

A director is an environment of a repository whose type is `bosh`. The command asks each director through the `genesis` on `PATH`, running `genesis <env> bosh --self env --json` for its version and `genesis <env> bosh --self deployments --json` for its deployments, in the director's repository. It keeps only the version and the deployment names from what bosh prints, and it drops everything Genesis writes to stderr.

## How deployments get their environment

A deployment named `<env>-<type>` belongs to the environment `<env>` when the repository of type `<type>` holds that environment. That is the name Genesis gives every deployment it makes. Any other deployment, such as one deployed by hand, belongs to no environment, and its environment is empty.

## Output

The text output lists each director with its version, and each of its deployments under it with its environment, or a dash when it has none. The JSON output is one line, with the directors in name order and each director's deployments in name order:

```json
{"directors":[{"name":"lab-mgmt","version":"282.0.1 (00000000)","deployments":[{"name":"hand-made","environment":""},{"name":"lab-mgmt-vault","environment":"lab-mgmt"}]}]}
```

The output holds names and versions only. It never holds a director's address, certificate, client, or credential, and no error or stderr line holds one either.

## Failures

A director that cannot be read, for example because its environment file is left over from a director that is gone, is left out, and a line on stderr names it. The command still exits 0 for the directors it could read. When the host has directors and none of them can be read, when `genesis` is not on `PATH`, or when the deployments directory cannot be listed, the command writes nothing to stdout and exits 1. A host with no director writes an empty list and exits 0.

## Logging

Bosh inventory writes no log file and takes no active-command lock, the same as `ocfp version`, because a bastion runs it every few minutes. Any other `ocfp bosh` command keeps its log file and its lock.
