# Reading and editing a bloc's definition

`ocfp bloc-config show` prints a bloc's definition as JSON, by section and without any secret. Two job verbs edit that definition in the config file on the bastion. They run only from a signed job request, so nobody edits the file by hand to use them.

## Rendering the config file entry

`ocfp bloc-config render` prints one line of JSON with the bloc's own entry under `blocs:` in the config file.

```json
{"format":1,"bloc":"lab","yaml":"provider: pve\ntoken_secret: masked\n","masked":["token_secret"],"leftOut":["pve"]}
```

The `yaml` text is written again from the parsed values, so it carries no comment and its keys are sorted. A value is shown only under a key that ocfp knows holds no secret. Every other value prints as `masked`, including the whole of an unknown map, and `masked` lists those keys. A shown value is masked too when it carries a URL with a user, password, query, or fragment, or a private key. The `leftOut` list names the top-level `cloudflare`, `ingress`, `pve`, and `tailscale` settings that the file holds and that can apply to the bloc.

An answer over 128 KiB is refused with `BLOC_CONFIG_TOO_LARGE` on stderr. A file that can't be read or parsed is refused without quoting any of its lines. An ocfp without this command answers `unknown flag: --output`.

## The two verbs

- `bloc-config.set`

  This verb changes fields of one section. The request's env names the section in `OCFP_BLOC_CONFIG_SECTION`, the section's revision in `OCFP_BLOC_CONFIG_REVISION`, and the fields that change in `OCFP_BLOC_CONFIG_FIELDS`, joined by commas. The new values are the job's input line, a JSON object such as `{"zone":"example.com"}`, so they never sit in the request, its env, or a log. Each value is a string or a list of strings, and an empty one clears the field.

- `bloc-config.set-access`

  This verb changes `allowed_ingress_ips` in the `ingress` section or `egress_ranges` in the `network` section, one at a time. The env also holds the ranges before and after the change in `OCFP_BLOC_CONFIG_BEFORE` and `OCFP_BLOC_CONFIG_AFTER`, joined by commas, and the word `none` stands for an empty list. The record of the job therefore says exactly what changed. `bloc-config.set` refuses both fields.

## What can be edited

| Section | Fields |
|---------|--------|
| `network` | `dns` |
| `ingress` | `provider`, `cloudflare_enabled`, `zone`, `tunnel_name`, `origin`, `apps_domain`, `system_domain`, `tailscale_enabled`, and `tailscale_hostname` |
| `domains` | `base`, `mgmt`, and `ocf` |
| `artifacts` | `enabled`, `flavor`, `template`, `cpu`, `memory_mib`, `disk_size_gib`, `storage_pool`, and `tls_mode` |

A change to `mgmt` or `ocf` names only the entries that change, as `name=domain`, and `name=` removes an entry. Every other section and field is refused by name, and so is every credential and every vault path that leads to one.

## How an edit is made

The verb takes an exclusive lock, which `fqdns.populate`, `ingress.token.set`, and `vault.holders.set` also take before they write the file. It compares the section's revision with the one the request names, and edits a copy of the file. It then loads the copy as ocfp would, and it renames the copy into place only when it loads.

Only the bytes of the values that the request names change, so comments, spacing, blank lines, quoting, and line endings stay as they were. A list keeps the line of every entry that stays. A removed entry takes its own comments with it. A new key goes on the first line of its block, and a block that the bloc doesn't have yet, such as `tailscale` or `artifacts.tls`, is added the same way at the file's own indent.

The verb never renders the file again. It refuses with `BLOC_CONFIG_WRITE_FAILED`, names the reason, and leaves the change to us on the bastion when the edit meets any of these:

- an anchor, an alias, a `<<` merge, or a YAML tag;

- a flow map (`{...}`);

- a key that the file names twice;

- a block that is written as something else, such as `artifacts: ~` or `network: none`;

- a value that runs over more than one line.

Don't edit the file by hand while a change runs. The verb reads the file again right before it replaces it, and refuses when it changed, but a save that lands between that read and the rename is overwritten and is not in the backup.

The new file keeps the old one's mode. The verb refuses a file that belongs to another user than the one ocfp runs as, so that an edit never changes the owner. The last five backups stay beside the file as `.config.yml.backup-<time>`. They hold every secret the file does, so each gets the file's mode or `0600`, whichever is tighter. There is no verb that restores one, so we copy it back on the bastion.

A job that is killed halfway leaves the old file or the new one, never a part of each. It can also leave a `.config-<number>.tmp.yml` beside the file, which holds the whole config. The next edit removes it. When a job is reported lost, we read the section again to see whether the change is in the file.

| Code | Meaning |
|------|---------|
| `BLOC_CONFIG_CHANGED` | The section changed after the requester read it. |
| `BLOC_CONFIG_FIELD_REFUSED` | The verb doesn't edit that section or field. |
| `BLOC_CONFIG_INVALID` | The field can't hold the value, or ocfp refuses to load the edited file. |
| `BLOC_CONFIG_UNREADABLE` | ocfp can't load the file as it stands. |
| `BLOC_CONFIG_BUSY` | Another edit holds the file. |
| `BLOC_CONFIG_WRITE_FAILED` | The file couldn't be edited or replaced. |

Every refusal leaves the file as it was.

## What an edit does not do

An edit changes the config file and nothing that runs. The next run of the stage that reads a field applies it.

| Fields | Stage |
|--------|-------|
| `dns` | `ocfp bootstrap`, for the networks and machines it creates from then on |
| The `ingress` fields | `ocfp bootstrap`, and the `ingress.reconcile` job for the DNS records |
| The `domains` fields | `ocfp vault populate fqdns` |
| The `artifacts` fields | `ocfp bootstrap --artifacts` |
| `allowed_ingress_ips` | `ocfp configure` |
| `egress_ranges` | `ocfp vault populate`, when it creates the DNS challenge token |

`ocfp configure` only adds rules to a security group. A range that we take out of `allowed_ingress_ips` stays open until we delete its rule at the provider. An empty `allowed_ingress_ips` opens SSH on the bastion to every address.

`ocfp init bastion --config`, and a full `ocfp init bastion`, copy the workstation's config file over the one on the bastion, and an edit made here is lost. Before we run either one, we copy the bastion's file back to the workstation.
