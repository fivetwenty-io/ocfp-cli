# `ocfp bosh inventory`

`ocfp bosh inventory` lists the BOSH directors that a host's Genesis deployment repositories deploy, with each director's version and the deployments it runs. It only reads, and it changes nothing on the host or on any director. We run it on the bastion, where the deployment repositories and the Genesis secrets live.

## Where it looks

The command reads the repositories under `DEPLOYMENTS_DIR`, or under `~/ocfp/deployments` when that variable is unset. A repository is a directory that holds a `.genesis` directory, and its type is the `deployment_type` that `.genesis/config` names. An environment is a `.yml` file at the top of a repository that declares its own name as `genesis.env`, which is how Genesis itself tells an environment from a file that other environments merge in.

The command reads only the environments of one bloc. A deployments directory that several blocs share holds every bloc's environment files, and the command never runs `genesis` against another bloc's. It resolves the bloc from `--bloc`, then `OCFP_BLOC`, then the bloc the host is enrolled for, then the saved current bloc, and then the only bloc the config defines. The host's own enrollment goes before the saved current bloc, because an operator on a shared host may have pointed the saved current bloc at another bloc. The bloc's environments are its mgmt env `<bloc>-mgmt`, its ocf env `<bloc>-ocf`, and any env named under either of them, so the bloc `ocfp-lab` never reads `ocfp-lab-dbell-mgmt`. A host that resolves no bloc writes nothing to stdout and exits 1.

A director is an environment of a repository whose type is `bosh`. The command asks each director through the `genesis` on `PATH`, running `genesis <env> bosh --self env --json` for its version and `genesis <env> bosh --self deployments --json` for its deployments, in the director's repository. It keeps only the version and the deployment names from what bosh prints, and it drops everything Genesis writes to stderr.

A director leaves a deployment out of its list when the login may not read it. The command therefore checks the platform services, which are SHIELD, Prometheus, Doomsday, Concourse, the jumpbox, Blacksmith, the autoscaler, and the scheduler. When one of them has an environment file for the director's environment name and the director doesn't list it, the command asks for it by name with `genesis <env> bosh --self --deployment=<env>-<type> manifest --json`. That is one more call for each service that is missing from the list, and at most four of them run at once. The command reads only whether the director says that it has no such deployment, and it drops the rest of the answer. After any other answer, the director counts as one that can't be read.

## How deployments get their environment

A deployment named `<env>-<type>` belongs to the environment `<env>` when the repository of type `<type>` holds that environment. That is the name Genesis gives every deployment it makes. Any other deployment, such as one deployed by hand, belongs to no environment, and its environment is empty.

## Exodus fields

For each deployment that an environment made, the command reads that environment's exodus by running `genesis <env> lookup --exodus .` in the repository of the deployment's type, so Genesis reads it from whichever vault the environment uses. The raw exodus never leaves the command. Before anything is written, the command keeps only the fields an allowlist names, and it drops every other field.

The allowlist keeps these Genesis fields by their exact names:

- `kit_name`, `kit_version`, `kit_is_dev`, `features`, and `services`

- `dated`, `completed`, and `deployer`

- `version`, which is the Genesis version, and `bosh`, which is the director the deployment targets

- `iaas`, `scale`, `is_director`, `use_create_env`, `manifest_sha1`, and `manifest_type`

It also keeps a field named for an address, which is a name of lowercase words joined by underscores whose last word is `url`, `domain`, `fqdn`, `host`, `hostname`, `ip`, `ips`, `port`, or `address`. An address field is still dropped when any word of its name is a word such as `password`, `secret`, `token`, `key`, `cert`, `ca`, `credential`, `auth`, or `client`.

A kept value is a string, a number, or a boolean, and it's written as text. It must be one line of at most 256 bytes with no control character and no private key block. A value that holds `://` must be exactly one URL with no user, password, query, or fragment. A deployment keeps at most 24 fields and 1,536 bytes of them, with the Genesis fields ahead of the address fields. A deployment whose exodus can't be read, or that keeps no field, has no `exodus` member.

## Bloc facts

Beside the directors, the JSON output states facts about the bloc whose directors it lists, which the command resolves as the section on where it looks describes.

The `secretsMoved` fact is true once `ocfp vault migrate` has recorded the bloc's `vault-migrated` marker in ocfp's state directory, which means the bloc's secrets live in its mgmt vault. It is false while the marker is absent. When the marker can't be read, the output leaves `secretsMoved` out, and a line on stderr says why.

The `stratosPresent` fact is true while the gate marker that the `stratos.deploy` job writes for the bloc's CF is on the host. The job writes that marker only after CF runs every instance of the Stratos console and the console answers through HAProxy, and `teardown.stratos` removes it along with the console. The console is a CF app rather than a deployment of its own, so no director lists it, and the marker is the one record of it that the host can read without signing in to CF. When the marker can't be read, the output leaves `stratosPresent` out, and a line on stderr says why. The text output does not show the bloc facts.

## Output

The text output lists each director with its version, and each of its deployments under it with its environment, or a dash when it has none, followed by its kit and the kit's version when its exodus names them. The JSON output is one line, with the directors in name order and each director's deployments in name order:

```json
{"directors":[{"name":"lab-mgmt","version":"282.0.1 (00000000)","deployments":[{"name":"hand-made","environment":""},{"name":"lab-mgmt-vault","environment":"lab-mgmt","exodus":{"kit_name":"vault","kit_version":"2.1.0","url":"https://10.0.0.6:8200"}}]}],"secretsMoved":true,"stratosPresent":false}
```

The output holds names, versions, and the exodus fields the allowlist keeps. It never holds a certificate, a client, or a credential, and no error or stderr line holds one either.

## Failures

A director that cannot be read, for example because its environment file is left over from a director that is gone, is left out, and a line on stderr names it. A director that hides a platform service from the login, as the section on where it looks describes, is left out the same way. The command still exits 0 for the directors it could read. When the host resolves no bloc, when the bloc has directors and none of them can be read, when `genesis` is not on `PATH`, or when the deployments directory cannot be listed, the command writes nothing to stdout and exits 1. A host with no director writes an empty list and exits 0.

## Logging

Bosh inventory writes no log file and takes no active-command lock, the same as `ocfp version`, because a bastion runs it every few minutes. `ocfp bosh access` runs the same way, and any other `ocfp bosh` command keeps its log file and its lock.
