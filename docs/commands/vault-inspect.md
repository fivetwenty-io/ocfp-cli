# `ocfp vault certificates`, `ocfp vault tree`, `ocfp vault seal-status`, and `ocfp vault sealed-shares`

The first three of these commands describe a bloc's vault without giving any of its values. `ocfp vault certificates` lists the certificates and when each one expires, `ocfp vault tree` lists one path at a time, as the names of the folders, secrets, and keys there, and `ocfp vault seal-status` says whether the vault is sealed. The fourth, `ocfp vault sealed-shares`, gives the vault's unseal shares, each one encrypted to the person who holds it. We run them on the bastion, which already has a vault target for the bloc, and they need no access beyond it. None of them changes anything.

## What they read

The first two commands read the bloc's own paths and no others:

- `secret/config/<bloc>`, the bloc's config tree

- `secret/ocfp/<bloc>/ca` and `secret/ocfp/<bloc>/ca-public`, the bloc's internal CA

- `secret/exodus/<env>`, for the environments named `<bloc>-mgmt` or `<bloc>-ocf` and any environment named under either

- `secret/<env, with each dash a slash>`, where Genesis keeps the kits' secrets for those same environments, such as `secret/lab/mgmt/bosh` for the BOSH director of the bloc `lab`

The bastion's vault token can often read more than this. When it can read less, `ocfp vault tree` still names the path, and listing that path fails with `VAULT_READ_DENIED`.

The first three commands never read or name anything under `vault/seal`, which is where a vault's kit keeps its unseal keys. `ocfp vault sealed-shares` reads one record there and never the keys themselves. The commands also don't follow an environment that sets `genesis.secrets_path` or `genesis.secrets_mount`. A bloc whose name is `config` or `exodus`, or begins with one of them and a dash, gets no kit secrets, because Genesis would keep them among the paths that all blocs share. The same goes for a bloc named `ocfp` or `ocfp-aws`, and for one whose name begins with `ocfp-aws-mgmt-` or `ocfp-aws-ocf-`. Any other bloc whose name begins with `ocfp-` gets them, such as those at `secret/ocfp/lab/mgmt` for the bloc `ocfp-lab`.

The bloc is the command's argument, then `--bloc`, then `OCFP_BLOC`, then the bloc the host is enrolled for, then the saved current bloc, and then the only bloc the config defines. When the argument and `--bloc` name different blocs, the command refuses before it reads anything.

## `ocfp vault certificates`

The output is one line of JSON, with the certificate that expires soonest first:

```json
{"readAt":"2026-12-24T00:00:00Z","certificates":[{"fingerprint":"9f2c...","subject":"CN=director","issuer":"CN=lab-ca","serial":"ff","notBefore":"2025-12-24T00:00:00Z","notAfter":"2027-01-03T00:00:00Z","ca":false,"selfSigned":false,"signedBy":"","key":"ECDSA P-256","names":["director.example.com","10.0.0.6"],"locations":[{"path":"secret/exodus/lab-mgmt/bosh","key":"ca_cert","env":"lab-mgmt","kit":"bosh","chain":false}]}],"unread":[],"truncated":false}
```

A certificate that several paths hold is listed once, with each place under `locations`. A location's `chain` is true when the certificate follows another one in the same value.

The `signedBy` member is the fingerprint of the certificate in the same list whose key signed this one. It is empty for a self-signed certificate, and for one whose CA isn't in the list. When a CA key has several certificates, it names the one that expires last.

A location's `env` and `kit` name the Genesis deployment that the path belongs to. The command takes them from the exodus paths of the bloc's environments, so both are empty for a path outside any deployment, for a deployment that hasn't finished its first deploy, and for a path that two deployments could own.

A path that the vault refuses to the token is named under `unread` with the code `VAULT_READ_DENIED`, and a certificate that does not parse is named there with `CERTIFICATE_MALFORMED`. When the list reaches a bound, such as 1,000 certificates or 90 seconds of reading, `truncated` is true and the list holds what was read by then.

## `ocfp vault tree`

The command reads the path from stdin, so that the path never shows in a process list:

```sh
echo '{"path":"secret/config/lab"}' | ocfp vault tree lab
```

```json
{"path":"secret/config/lab","folders":["secret/config/lab/cpi"],"secrets":["secret/config/lab/mgmt"],"keys":[],"version":0,"updatedAt":"","truncated":false}
```

An empty path lists the bloc's own paths that hold anything. The `keys`, `version`, and `updatedAt` members describe the secret at the path itself, and the last two stay `0` and empty on a KV v1 mount, which keeps no versions.

## `ocfp vault seal-status`

The command asks the vault that holds the bloc's secrets for its seal status. A vault answers that to anyone, so the command sends no token, and it never asks for an unseal key:

```json
{"readAt":"2026-12-24T00:00:00Z","bloc":"lab","vault":"management","env":"lab-mgmt","kit":"openbao","sealType":"shamir","initialized":true,"sealed":true,"shares":5,"threshold":3,"progress":1}
```

A sealed vault is an answer and not a failure, so the command exits 0. The `threshold` is how many of the `shares` open the vault, and `progress` is how many it has taken so far.

The `bloc` member is the bloc's name as `--bloc` takes it. The `vault` member says which vault it is. An `inception` vault runs on the bastion, and `ocfp vault start --bloc lab` opens it. A `management` vault is deployed by the environment in `env` with the kit in `kit`, and the `kit` is empty when the bloc's config can't be read.

The `sealType` is `shamir` for a vault that opens when people give it their key shares, and `auto` for one that opens itself with a key it gets from elsewhere. The shares of an `auto` vault are recovery shares, which don't open it, so a sealed one means that something is wrong with its key or with where the key comes from.

The kits' `unseal` addon can't open a management vault that Genesis also keeps its own secrets in, which is how a bloc runs after `ocfp vault migrate`. Genesis stops before it starts the addon when that vault is sealed. [`ocfp vault unseal`](vault-unseal.md) opens it without Genesis. The addon works only while Genesis keeps its own secrets in another vault, such as the inception vault before the migration.

A management vault can have several nodes, and each one has its own seal. This command reads the one node that the bloc's vault address reaches.

## `ocfp vault sealed-shares`

A sealed vault answers nothing, so each holder needs a copy of their unseal share before the day the vault is sealed. This command gives those copies while the vault is open:

```json
{"readAt":"2026-12-24T00:00:00Z","bloc":"lab","env":"lab-mgmt","kit":"openbao","threshold":3,"handedOffAt":"2026-12-20T00:00:00Z","shares":[{"number":1,"holder":"Holder One <one@example.com>","fingerprint":"0123456789ABCDEF0123456789ABCDEF01234567","share":"wcFMA..."}]}
```

The shares come from the record that the last step of the `vault.mgmt.migrate` verb writes at `vault/seal/handoff`, under the management vault's own secrets. Each `share` is encrypted to the OpenPGP public key of its `fingerprint`, and the `threshold` is how many of them open the vault. The holder is the name on that key.

We write a holder's share to a file and send it to them, and only their private key opens it:

```sh
ocfp vault sealed-shares lab | jq -r '.shares[] | select(.number == 1) | .share' > share1.b64
```

On their own machine, the holder checks that it opens without showing it:

```sh
base64 -d < share1.b64 | gpg --decrypt > /dev/null && echo "share 1 opens"
```

The command checks that every share is encrypted before it prints one. When anything in the record is out of place, it prints none of it and fails with `VAULT_SHARES_INVALID`. A bloc that moved to its management vault with `ocfp vault migrate` has no such record, so the command fails there with `VAULT_SHARES_NONE`. Its shares are the unseal keys that the init addon printed.

## Failures

A failure writes nothing to stdout. When the read has a code, the command writes it to stderr and exits 2, and any other failure, such as a request that is not of the right form, exits 1.

| Code | What it means |
|------|---------------|
| `VAULT_ACCESS_MISSING` | The host has no vault target or token for the bloc |
| `VAULT_SEALED` | The vault is sealed or not initialized |
| `VAULT_READ_DENIED` | The token may not read the path |
| `VAULT_UNREACHABLE` | The vault did not answer, or took more than 5 seconds to answer any command but `ocfp vault certificates` |
| `VAULT_READ_FAILED` | The read failed in some other way |
| `VAULT_PATH_INVALID` | The path is not a plain vault path |
| `VAULT_PATH_OUTSIDE_BLOC` | The path is not one of the bloc's own |
| `VAULT_PATH_UNKNOWN` | The path holds nothing |
| `VAULT_SHARES_NONE` | No encrypted shares were ever handed off in the bloc's management vault |
| `VAULT_SHARES_INVALID` | The record of the encrypted shares isn't the one that the migration writes |
| `BLOC_CONFIG_UNREADABLE` | The bloc's config can't be read, so `ocfp vault sealed-shares` can't tell which kit keeps the record |

## Logging

A vault gives a secret's values with its key names, so `ocfp vault certificates` and `ocfp vault tree` hold values in memory while they read. No value, and nothing about a value such as its length, is in the output, an error, or a log line. The shares that `ocfp vault sealed-shares` prints are the one exception, and it prints them only in their encrypted form. All four commands also write no log file and take no active-command lock, the same as `ocfp bosh access`.
