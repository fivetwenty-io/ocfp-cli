# `ocfp bosh access`

`ocfp bosh access` prints how a reader reaches each BOSH director of a bloc with that director's read-only UAA client. For each director it gives the director's URL and CA certificate, its UAA's URL and CA certificate, and the client's id and secret, as one line of JSON. We run it on the bastion, where the deployment repositories and the Genesis secrets live. The output carries a credential, so only the program that asked for it should read it.

## The read-only client

The client is the bosh kit's bloc worker client, a UAA client whose only authority is `bosh.read`. It can list and read what a director holds, but it cannot deploy, delete, or change anything, and it cannot read a task's debug or CPI output. The command never reads the director's admin client.

The kit writes what the command reads into each director's exodus under these keys:

- `url` and `ca_cert`, which every director's exodus holds

- `uaa_url` and `uaa_ca_cert`, the address and the CA of the director's own UAA

- `bloc_worker_client_id` and `bloc_worker_client_secret`, the read-only client

A director deployed by a bosh kit that does not write the client keys is refused, as the section on failures describes.

## Where it looks

The bloc is the command's argument, then `--bloc`, then `OCFP_BLOC`, then the bloc the host is enrolled for, then the saved current bloc, and then the only bloc the config defines. When the argument and `--bloc` name different blocs, the command refuses before it reads anything.

The command finds the bloc's directors the way `ocfp bosh inventory` does. They are the environments of the `bosh` repositories under `DEPLOYMENTS_DIR`, or under `~/ocfp/deployments` when that variable is unset, named `<bloc>-mgmt`, `<bloc>-ocf`, or any env named under either of them, so the bloc `ocfp-lab` never reads `ocfp-lab-dbell-mgmt`. A mgmt director that the `bosh.mgmt.create` job has not deployed yet, or is building now, is left out without being asked.

For each director, the command reads its exodus by running `genesis <env> lookup --exodus .` in the director's repository, so Genesis reads it from whichever vault the environment uses. It keeps only the six keys above and drops every other field.

## Output

The JSON output is one line, with the directors in name order:

```json
{"directors":[{"name":"lab-mgmt","url":"https://10.0.0.6:25555","caCert":"-----BEGIN CERTIFICATE-----\n...","uaaUrl":"https://10.0.0.6:8443","uaaCaCert":"-----BEGIN CERTIFICATE-----\n...","clientId":"bloc_worker","clientSecret":"..."}]}
```

The command writes JSON only, so `--output json` is its default and its only format. A bloc with no director writes `{"directors":[]}` and exits 0.

## Failures

The command answers every director of the bloc or none of them, and a failure writes nothing to stdout.

When a director's exodus lacks one of the six keys, or holds a value that cannot be used, the command refuses with exit 2 and writes the code `DIRECTOR_ACCESS_MISSING` to stderr, naming each director and the keys it lacks:

```text
bosh access: DIRECTOR_ACCESS_MISSING: the director lab-ocf has no usable bloc_worker_client_secret in its exodus
```

A URL is usable when it is `https` with a host, and has no user, path, query, or fragment. A CA certificate is usable when it holds one or more PEM certificates and nothing else, so a private key never passes for one. A client id is usable when it is letters, digits, dots, underscores, and dashes, and a secret is usable when it is not empty and holds no space or control character.

When a director's exodus cannot be read, when no bloc resolves, or when `genesis` is not on `PATH`, the command exits 1. When some directors lack keys and another's exodus cannot be read, the read failure wins, and the command exits 1.

## Logging

No log line, stderr line, or error names a value from the exodus. They name directors and keys only. Bosh access also writes no log file and takes no active-command lock, the same as `ocfp bosh inventory`, so no file on the host ever holds the record.
