# `ocfp pve guests`

This command lists the VMs and templates on Proxmox VE that belong to one bloc, and what Proxmox VE did to them lately. We run it on the bastion, which already has the bloc's Proxmox VE token, and it needs no access beyond that. It only reads, and it changes nothing.

## Which guests it lists

One Proxmox VE cluster can hold several blocs, and the bloc's token may see all of them. A name, a VMID, or a deployment tag can look like the bloc's own and still be somebody else's, so the command lists a guest only when it can prove whose it is.

| Kind | What it is | What proves it |
|------|------------|----------------|
| `bosh` | A VM that one of the bloc's directors made | Its `bosh-owner--` tag holds the UUID that the director gives for itself |
| `director` | The VM of the bloc's management director | The same tag holds the director ID in the create-env state that Genesis keeps |
| `parker` | A VM that holds the disks a director keeps without a VM | Its `director--` tag holds the UUID of one of the bloc's directors |
| `holder` | A VM that keeps the bloc's data disks from a teardown until the next bootstrap | Its name is `ocfpkeep-<bloc>`, it has the tags `ocfp-disk-holder` and `ocfp-keeps--<bloc>`, and it has no other mark of an owner. Another bloc of the same name has a holder that looks the same, and only the bloc's state file says which one bootstrap takes disks from |
| `stemcell` | A template that one of the bloc's directors uses, perhaps along with the directors of other blocs | The same |
| `bastion` | The bastion that the command runs on | It has ocfp's tags for the bloc, and one of its network cards is one of this host's |
| `artifacts` | The bloc's artifacts VM | It has ocfp's tags for the bloc, and nothing on the cluster shows a second bloc with the same name |

A guest that bears some of the bloc's marks without this proof is counted in `unclear` and is never named. Any other guest is neither named nor counted.

## The output

The output is one line of JSON:

```json
{"readAt":"2027-01-01T12:00:00Z","bloc":"lab","guests":[{"vmid":3201,"name":"router","node":"pve2","state":"running","kind":"bosh","director":"lab-ocf","deployment":"lab-ocf-cf","group":"router","index":"1","cpus":4,"cpuPercent":3.1,"memory":8589934592,"memoryUsed":2147483648,"uptimeSeconds":86400,"tags":["deployment--lab-ocf-cf"],"disks":[{"slot":"scsi0","storage":"local-lvm","size":34359738368}],"seen":"5f0c1d7e2a9b4c3d8e6f7a1b2c3d4e5f","tasksKnown":true}],"tasks":[{"id":"5d41402abc4b2a76","vmid":3201,"node":"pve2","type":"qmstart","startedAt":"2027-01-01T07:55:00Z","endedAt":"2027-01-01T07:55:05Z","outcome":"ok","byBloc":true}],"unclear":0,"directorsUnread":[],"everyGuest":true,"everyTask":true,"truncated":false}
```

A guest's `state` is `running`, `stopped`, or `unknown`, and it is `unknown` when its node does not answer. The sizes are in bytes, and `cpuPercent` is the share of the guest's own CPUs that it uses. A value that Proxmox VE doesn't give is `null` and never zero. The `cpuPercent`, `memoryUsed`, and `uptimeSeconds` of a guest that isn't running are always `null`. When a guest's config can't be read, its `disks` are `null` and its `tasksKnown` is false.

A guest's `seen` stands for the guest as this read found it. It changes when the guest's state, node, lock, or config does, and not when its use of CPU or memory does. A job that changes a guest takes this value and refuses when the guest is another by then. It is empty when Proxmox VE gave no config to take it from, and no job changes such a guest.

The `tasks` are newest first, and they are `null` when they can't be read. The `outcome` of a task is `running`, `ok`, `warnings`, or `failed`. The command leaves out what Proxmox VE says about a failure, because those words can name anything on the cluster. A `type` that the command doesn't know is `other`. The `byBloc` member is true when the task ran with the bloc's own token. Proxmox VE gives a VMID again once its guest is gone, so the command leaves out the work that was done to an earlier guest with the same VMID. It tells the two apart by the time in the guest's config that says when the guest was made. A guest that was restored from a backup starts at the restore, because the config that came back can give an older time.

A guest's `tasksKnown` is false when nothing says when the guest was made, and then none of its tasks are listed. This is so when its config can't be read or gives no time, and also when the time is that of one of the bloc's templates, because the VM may have got it from the template it was cloned from.

Proxmox VE keeps only the latest tasks in the list that this command reads. A backup job that covers many guests is one task without a VMID, so it doesn't show here.

## The nodes of the cluster

With `--nodes`, the line ends with a `nodes` member that lists every node of the cluster in the order of their names. Without the flag the member isn't there at all, so a program that knows only the older form still reads the answer.

```json
"nodes":[{"name":"pve1","state":"online","cpus":16,"cpuPercent":25,"memory":107374182400,"memoryUsed":21474836480,"guests":2},{"name":"pve2","state":"online","cpus":null,"cpuPercent":null,"memory":null,"memoryUsed":null,"guests":0}]
```

A node's `state` is `online`, `offline`, or `unknown`. The `guests` member counts the bloc's own guests on the node, apart from templates. A node that holds none of them has only its name and its state, because how busy it is would tell the reader about somebody else's guests. The four figures of such a node are `null`.

A figure is also `null`, and never zero, when Proxmox VE doesn't give it or the node isn't online. The whole `nodes` member is `null` when the nodes can't be read, and the guests are still listed.

## Where a guest can go

With `--move` and the VMID of one of the bloc's guests, the line has the `nodes` member and after it a `move` member. This is a read as well, and it moves nothing. The [`pve.migrate`](pve-power.md) job makes the move, and it checks everything again.

```json
"move":{"vmid":3201,"targets":[{"node":"pve1"},{"node":"pve3","reason":"no-room"},{"node":"pve4","reason":"offline"}]}
```

The `targets` are the other nodes of the cluster, and the guest can go to each one that has no `reason`. A reason never holds a figure, because the figure would tell the reader about somebody else's guests.

| Reason | Why the guest can't go to the node |
|--------|------------------------------------|
| `offline` | The node isn't online |
| `no-room` | The node has fewer CPUs than the guest, or its unused memory, less 5 percent of the whole, doesn't cover the guest's full memory, or Proxmox VE doesn't give one of these figures |
| `storage-missing` | A storage that the guest uses isn't shared, enabled, and active there |
| `bridge-missing` | A bridge that the guest uses doesn't exist there |
| `other-cpu` | The guest runs on a copy of its node's CPU, and the model or the flags of the other node's CPU differ |
| `unread` | The node didn't answer one of these checks, or it doesn't say which CPU it has |
| `refused` | Proxmox VE itself rules the node out |

Some guests can't go to any node. Their `move` has a `held` member that says why, and their `targets` are empty.

| Held | What holds the guest on its node |
|------|----------------------------------|
| `ha-managed` | The high availability manager looks after the guest and would move it back |
| `local-volume` | A disk, an ISO, an unused disk, or a snapshot is on a storage that the node doesn't share |
| `local-device` | The guest uses a device or a file of its node |
| `local-snippet` | The guest reads a cloud-init snippet or a hook script from a storage that the node doesn't share |
| `state` | The guest is neither running nor stopped |
| `protected` | The guest is a holder of parked disks or a stemcell, which the director's CPI looks after |

The whole `move` member is `null` when something about the guest can't be read, or when the VMID isn't that of one of the bloc's guests.

## The backups of the artifacts VM

With `--backups` and the VMID of the artifacts VM, the line ends with a `backups` member. This is a read as well, and it starts no backup. It has to ask every storage that may hold backups, so it can take longer than the plain read.

```json
"backups":{"vmid":101,"running":null,"asked":{"startedAt":"2027-01-01T07:00:00Z","endedAt":"2027-01-01T07:40:00Z","outcome":"good"},"last":{"at":"2027-01-01T07:00:00Z","storage":"pbs","size":53687091200,"ours":true,"encrypted":"yes","verified":"ok"},"kept":[{"at":"2027-01-01T07:00:00Z","storage":"pbs","size":53687091200,"ours":true,"encrypted":"yes","verified":"ok"}],"everyBackup":true,"leftOut":[],"storages":[{"name":"local","encrypted":"no","oneNode":true,"reason":"not-encrypted"},{"name":"pbs","encrypted":"yes","oneNode":false}]}
```

| Member | What it says |
|--------|--------------|
| `running` | A backup of this VM goes on now, whoever started it. Its `startedAt` is `null` when no task says when it began, as with a backup job that covers many guests. |
| `asked` | How the last backup went that the bloc's own token asked for. It is `null` when nothing shows one. |
| `last` | The newest backup of this VM, whoever made it |
| `kept` | The backups that carry ocfp's own note for this bloc, newest first. An earlier VM's with the same VMID count too. It is `null` when they couldn't be counted. |
| `everyBackup` | Each storage answered, and the token may see every backup of this VM |
| `leftOut` | The disks that are set to be left out of backups |
| `storages` | The storages of the VM's node that take backups. It is `null` when they couldn't be read. |

The VM was never backed up only when `last` is `null` and `everyBackup` is true. When `everyBackup` is false, there may be a backup that we can't see. Proxmox VE leaves out a backup that the token may not see, and it doesn't say so.

The `outcome` of `asked` is one of five words. It is `running` while the backup goes on. It is `good` only when the work ended without a warning and a storage lists the backup with ocfp's note and a size. It is `warnings` or `failed` when Proxmox VE says so. In any other case it is `unknown`, which is also what we get when Proxmox VE has forgotten the work and only the backup is left.

A backup's `at` is when it was begun, and its `ours` is true when it has ocfp's note. The `verified` member is `ok` or `failed` once a Proxmox Backup Server has checked the backup, and it isn't there before that. A backup belongs to a VMID and not to a VM, so one from before this VM was made shows only in `kept`. Two clusters that share a storage can each have a VM with the same VMID, and `last` can't tell those apart.

`encrypted` is `yes`, `no`, or `unknown`. A storage encrypts backups when it is a Proxmox Backup Server whose config has an encryption key. We read only whether the key is set, and never the key. A storage's `oneNode` is true when the other nodes don't share it, and losing the node then loses the backup as well.

A storage may take a backup when it has no `reason`. A reason never holds a figure, because the figure would tell the reader about somebody else's data.

| Reason | Why the storage may not take a backup |
|--------|---------------------------------------|
| `inactive` | The storage is disabled or doesn't work at the moment |
| `not-encrypted` | Its backups aren't encrypted, and a backup of this VM holds the object store's credentials and private key |
| `encryption-unknown` | Its config can't be read, so nobody knows whether its backups are encrypted |
| `no-room` | Its free space, less a tenth of the whole, doesn't cover the full size of the VM's disks, or one of these figures isn't known |

The whole `backups` member is `null` when the VM can't be read, or when the VMID isn't that of the bloc's artifacts VM.

## When the list is not whole

Four members say that something may be missing:

- `directorsUnread` names each of the bloc's directors whose ID could not be read, either because the director did not answer or because Genesis keeps no create-env state on this host. Their guests are in `unclear`, or they are missing.

- `everyGuest` is false when the token may not see every guest of the cluster.

- `everyTask` is false when the token may not see the tasks of every user, or when the tasks could not be read.

- `truncated` is true when the list reached its bound, which is 2,000 guests or 200 tasks.

## Failures

A failure writes nothing to stdout. When the read has a code, the command writes it to stderr and exits 2, and any other failure, such as an output format it doesn't know, exits 1.

| Code | What it means |
|------|---------------|
| `PVE_CONFIG_MISSING` | The bloc's config doesn't say how to reach Proxmox VE, or the file in its `api_ca_file` can't be used, and the line then says why |
| `PVE_BLOC_UNREADABLE` | The bloc's deployments on this host can't be read |
| `PVE_ACCESS_REFUSED` | Proxmox VE refused the bloc's token |
| `PVE_PRIVILEGE_MISSING` | The token may not read the cluster's guests |
| `PVE_UNREACHABLE` | Proxmox VE didn't answer, or the whole read took more than 60 seconds |
| `PVE_READ_FAILED` | Proxmox VE answered with an error |
| `PVE_ANSWER_UNREADABLE` | Proxmox VE gave an answer in a form that the command doesn't know |

The output and the errors never hold any part of the token. A guest's config can hold a password, so the command takes only the disks, the network addresses, and the creation time from it. It writes no log file.
