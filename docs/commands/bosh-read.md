# `ocfp bosh read`

`ocfp bosh read <kind> [bloc] --director <name>` prints one listing that a BOSH director shows only to its administrator, as one line of JSON. We run it on the bastion, where the deployment repositories and the Genesis secrets live.

## The admin client

The command uses the director's admin client, which is the login genesis uses for its own operations. It reads `url`, `ca_cert`, `uaa_url`, `uaa_ca_cert`, `admin_username`, and `admin_password` from the director environment's exodus. It never prints or logs the client, and no command does.

Because this client can change anything on a director, the command limits what it is used for. The kinds are a closed list, each kind is a fixed set of GET requests with no path or query from the caller, and none of them starts a director task. The output holds only named fields, so anything else a director answers is dropped.

## Kinds

| Kind | What it lists |
|------|---------------|
| `orphan-disks` | Orphaned disks |
| `orphaned-vms` | Orphaned VMs |
| `orphaned-networks` | Orphaned networks |
| `snapshots` | Disk snapshots of each deployment |
| `variables` | The names and ids of each deployment's variables, never their values |
| `problems` | The problems the last cloud check of each deployment found |
| `resurrection` | Whether the resurrector is paused |
| `cleanup` | What a cleanup would remove |
| `cleanup-all` | What a cleanup with `--all` would remove |

The `problems` kind does not scan. A new scan is the `bosh.cloudcheck` job.

## Output

```json
{"director":"lab-mgmt","kind":"orphan-disks","items":[{"cid":"disk-1","size":1024,"az":"z1","deployment":"cf","instance":"db/0","orphanedAt":"..."}],"skipped":[],"truncated":false}
```

A kind that asks each deployment names in `skipped` those that did not answer. A listing holds at most 2,000 items, and `truncated` is `true` when there were more.

## Failures

A failure writes nothing to stdout. When the director's exodus lacks one of the keys, the command writes `bosh read: DIRECTOR_ACCESS_MISSING: ...` to stderr and exits 2. An unknown kind, a director the bloc does not have, an exodus that cannot be read, and a director that refuses or does not answer all exit 1.
