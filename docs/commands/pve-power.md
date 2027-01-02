# The `pve.start`, `pve.shutdown`, `pve.reboot`, `pve.migrate`, and `pve.backup` jobs

These five jobs start, shut down, and reboot one VM of a bloc on Proxmox VE, move it to another node, or start a backup of it. The bastion's worker runs them, and each one acts on a single VM that we name by its VMID. They use the bloc's own token, which has to hold `VM.PowerMgmt`, `VM.Migrate` for a move, and `VM.Backup` and the `Datastore` privileges for a backup. None of them forces a VM off, and none of them deletes anything.

## The request

| Variable | What it holds |
|----------|---------------|
| `OCFP_PVE_VMID` | The VMID of the VM |
| `OCFP_PVE_SEEN` | The `seen` value that [`ocfp pve guests`](pve-guests.md) gave for it |
| `OCFP_PVE_NAME` | The name of the VM, which a shutdown, a reboot, and a move need and the other two don't take |
| `OCFP_PVE_TARGET` | The node that a move takes the VM to, which no other job takes |
| `OCFP_PVE_STORAGE` | The storage that a backup goes to, which no other job takes |

The `seen` value ties the request to the VM as somebody saw it. When the VM has changed since then, or its VMID belongs to another VM by now, the job refuses with `PVE_GUEST_CHANGED`.

The name confirms that somebody means this VM, and it proves nothing about whose VM it is. It has to start with a letter, a digit, or an underscore, and it holds up to 128 letters, digits, and the characters `_`, `.`, `+`, and `-`. When the VM has another name as the job reads it, the job refuses with `PVE_NAME_MISMATCH`. A VM whose name has other characters can't be shut down, rebooted, or moved this way.

## Which VM may take which action

| Kind | Start | Shut down | Reboot | Move | Back up |
|------|-------|-----------|--------|------|---------|
| `bosh` | Yes | No, we stop the instance with BOSH | No, we restart the instance with BOSH | Yes | No |
| `director` | Yes | No | No | Yes | No |
| `artifacts` | Yes | Yes | Yes | Yes | Yes |
| `bastion` | No | No | No | Yes | No |
| `parker`, `stemcell`, and `holder` | No | No | No | No | No |

BOSH would bring back a VM that we shut down behind its back, so a change of a running BOSH VM goes through BOSH. Every deployment of the bloc depends on the management director, and the job itself runs on the bastion.

## What a job checks first

The job reads everything again, and it takes nothing from the request but the VMID, the `seen` value, the name, the node, and the storage.

1. The bloc's config has to have the certificate of Proxmox VE verified, because a job that changes something must know which server it talks to. The certificate has to chain to the CA in the bloc's `api_ca_file`, or to one that the bastion itself trusts when that key isn't set. [Trusting Proxmox's own CA](../pve.md#trusting-proxmoxs-own-ca) says how to set it.
2. The VM has to be the bloc's own, by the same proof that `ocfp pve guests` asks for.
3. The job takes the lock of the director that made the VM and the lock of the VM's own deployment. For the artifacts VM it takes a lock that a teardown of the bloc respects.
4. It then reads the VM a second time. The VM has to be as it was seen, and Proxmox VE must have no lock on it and no work going on.

A start needs one more proof. A director can keep an orphaned VM beside the VM that replaced it, and two running machines would then have one address. The job starts a BOSH VM only when its director says that an instance uses that VM, that the VM isn't orphaned, and that nothing is changing the deployment. When the director doesn't answer, the VM stays stopped.

The management director's own VM has no director that we could ask, so it has to be the one in the create-env state that Genesis keeps. Without that state the job refuses with `PVE_STATE_MISSING`. This is the same case that a create of the director refuses with `MGMT_VM_EXISTS`, and the section "A management director with no state" in [deployment-records.md](../deployment-records.md) says what to do.

## Moving a VM to another node

A move takes a VM to another node of the same cluster. A running VM keeps running and may pause for a moment, and a stopped VM stays stopped. [`ocfp pve guests --move`](pve-guests.md#where-a-guest-can-go) says beforehand where a VM can go, and the job asks the same questions again right before its request.

1. A BOSH VM has to be the present VM of an instance, and the management director's VM has to be the one in the create-env state.
2. The director that made a BOSH VM has to have no lock and no unfinished task on the VM's deployment. The management director's own VM moves only while that director works on nothing at all, and nobody may deploy until the move has ended. A director that is stopped needs no such check.
3. Nothing may hold the VM on its node, such as a disk or an ISO on a storage that only that node has. The job never copies a disk, because Proxmox VE would give the copy another name, and BOSH would then lose the disk.
4. The target has to be online, and it has to have the room, the storages, and the bridges that the VM needs. When a running VM uses a copy of its node's CPU, both nodes have to have the same CPU.

A VM that the high availability manager looks after is refused with `PVE_GUEST_PROTECTED`, and every other reason here that concerns the VM's node or the target gives `PVE_TARGET_REFUSED`.

The job follows a move for up to an hour. It succeeds only when it has read the VM on the target, in the state that it had before and with no lock. When a move doesn't end well, the message names the node where Proxmox VE shows the VM.

The bastion can move itself while this job runs on it, because a running VM keeps its memory and its programs. After the bastion has moved, the bloc's config still names the old node in `region`. The recycle of the bastion and the rollback of a bootstrap refuse a VM on another node than that, and so do the scaling commands and the clean-up of templates for their own VMs. So the job's last message asks for `region` to be set to the new node.

The artifacts VM can be on another node than the bastion, and `region` stays as it is when only that VM moves. The commands that read or change its disks and its options find it on its new node, and so does a teardown. Only the rollback of a bootstrap refuses it there.

## Backing up the artifacts VM

A backup holds both disks of the artifacts VM, and so the object store's credentials and its private key. [`ocfp pve guests --backups`](pve-guests.md#the-backups-of-the-artifacts-vm) says beforehand which storages may take one, and the job asks the same questions again right before its request.

1. No disk of the VM may be set to be left out of backups. A backup without the data disk would look whole and hold none of the releases. The job refuses with `PVE_BACKUP_INCOMPLETE`.
2. Fewer than three backups of this VM may carry ocfp's own note, and the job refuses with `PVE_BACKUP_LIMIT` when there are more or when it can't count them. It names the ones that are there, and somebody has to delete one in Proxmox VE, because ocfp never deletes a backup. Every storage that may hold backups has to answer for the count, also one that only another node has. So when a node with such a storage of its own is down, no backup can be started until the node is back.
3. The storage has to work on the VM's node, and its backups have to be known to be encrypted. It also needs room for the full size of the VM's disks with a tenth of the storage left free. Otherwise the job refuses with `PVE_STORAGE_REFUSED`.

The job asks for the backup in `snapshot` mode, so a running VM keeps running, though its writes can be slow for that time. It also asks Proxmox VE to remove no older backup. Without that, Proxmox VE would delete some by the storage's own rules.

The job starts the backup and doesn't wait for its end, which can take hours. It succeeds as soon as Proxmox VE shows that the work goes on, and that says nothing about how the backup ends. `ocfp pve guests --backups` tells us that later.

While the backup runs, Proxmox VE has the VM locked. A start, a shutdown, a reboot, a move, and another backup then refuse with `PVE_GUEST_LOCKED`. ocfp has no command that restores a backup, and a restore over the present VM loses what was stored since.

## How a job ends

The steps are `check`, `request`, `wait`, and `verify`, and a backup ends after `wait`. The job sends the request once and never again. It follows the work that Proxmox VE does for it, and then it reads the VM itself, so a job that succeeds has seen the VM in its new state. A backup is the exception, as we said above. A VM that doesn't shut down within three minutes keeps running, and the job fails.

A cancel stops the job before the request. After the request, Proxmox VE does its work with or without us, so the job goes on following it for 45 seconds and then ends with `PVE_OUTCOME_UNKNOWN`.

| Code | What it means |
|------|---------------|
| `PVE_REQUEST_INVALID` | The request doesn't name a VM and what was seen of it, or the name, the node, or the storage is missing, malformed, or given to a job that takes none |
| `PVE_CERTIFICATE_UNVERIFIED` | The bloc's config doesn't have the certificate verified, or the file in `api_ca_file` can't be used |
| `PVE_GUEST_NOT_OWNED` | No VM with that VMID is proved to be the bloc's own, and it may not exist |
| `PVE_OWNERS_UNREAD` | The VM isn't proved, and one of the bloc's directors couldn't be asked |
| `PVE_GUEST_PROTECTED` | This kind of VM may not take this action, or the high availability manager looks after a VM that we want to move |
| `PVE_TARGET_REFUSED` | The VM can't leave its node, or it can't go to the node that the request names |
| `PVE_STORAGE_REFUSED` | The storage can't take a backup of this VM, or its backups aren't known to be encrypted |
| `PVE_BACKUP_INCOMPLETE` | A disk of the VM is set to be left out of backups |
| `PVE_BACKUP_LIMIT` | The VM has three backups that ocfp made, or they couldn't be counted |
| `PVE_GUEST_CHANGED` | The VM isn't as it was seen |
| `PVE_NAME_MISMATCH` | The VM has another name than the request gives |
| `PVE_GUEST_RUNNING`, `PVE_GUEST_STOPPED` | The VM is already as the action would leave it |
| `PVE_GUEST_LOCKED` | Proxmox VE has the VM locked or is at work on it |
| `PVE_DIRECTOR_BUSY` | The director is changing the VM's deployment, or the management director is at work while we want to move its VM |
| `PVE_DIRECTOR_UNREAD` | The director didn't say whether the VM is the present one, or whether it is at work |
| `PVE_VM_NOT_CURRENT` | The VM was replaced or orphaned |
| `PVE_STATE_MISSING` | The management director has no create-env state to prove its VM |
| `ENVIRONMENT_BUSY` | Another job or a Genesis command is changing the environment |
| `PVE_TASK_FAILED` | Proxmox VE turned the request down or couldn't do it, or the VM didn't change |
| `PVE_OUTCOME_UNKNOWN` | The change may have happened, so we look at the VM before we ask again |
| `PVE_CHECK_INCOMPLETE` | A check on the bastion itself failed, so nothing was sent |

The codes `PVE_CONFIG_MISSING`, `PVE_BLOC_UNREADABLE`, `PVE_ACCESS_REFUSED`, `PVE_PRIVILEGE_MISSING`, `PVE_UNREACHABLE`, `PVE_READ_FAILED`, and `PVE_ANSWER_UNREADABLE` mean what they mean for `ocfp pve guests`.

A job that dies after its request leaves a record under ocfp's state directory. The next job for the same VM and action, and for a move or a backup to the same place, finds the work in that record and follows it for as long as it goes on. When the work has ended, the next job goes by how the VM is then.
