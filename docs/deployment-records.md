# When ocfp doesn't know a deployment

The bastion keeps small records of what its jobs have built under ocfp's state directory, which is `~/.local/state/ocfp` unless the host sets another. A bastion that was rebuilt without its data disk has lost them, while the BOSH directors still run everything the jobs deployed. A create that went ahead then could write new secrets and deploy over something that works, so it stops with a refusal instead.

The safest step is to put the old state directory back from the bastion's data disk or a copy of it, and to run the same job again. When that directory is gone, we first record the bloc's migration again, as the next section says, and then let the update job of the OCF director, of Cloud Foundry, or of the platform services take the deployment over. The management vault has no such job, so ocfp has no complete way forward for it yet. We don't delete a deployment, and we don't make one of the records described below, just to get past a refusal.

## A deployment that the director leaves out

A director leaves a deployment out of its list when the login may not read it, and it doesn't say so. When `vault.mgmt.create`, `bosh.ocf.create`, or `cf.create` doesn't find its deployment in the list, it therefore asks the director for that deployment by name. It goes on only when the director says that it has no such deployment.

When the login isn't allowed to ask, the job refuses with `VAULT_STATE_UNKNOWN`, `OCF_STATE_MISSING`, or `CF_STATE_MISSING`. We then give that login the right to read every deployment on the director and run the job again. Any other answer refuses with `ENV_LOAD_FAILED`, or with `CF_PREFLIGHT_FAILED` for Cloud Foundry, and we run the job again once the director answers. A record on the bastion doesn't get past either refusal, and neither does a request that adopts a Cloud Foundry. The job has deployed nothing by then, and it has changed no record. The jobs of the platform services do the same, as described below.

## The vault-migrated marker

The bloc's `vault-migrated` marker says that its secrets live in the management vault. A bastion that lost its state has lost the marker too, and its jobs then look for an inception vault first. When the bloc's secrets had moved before, we record that again with one command on the bastion:

```bash
ocfp vault migrate --record-only --bloc <bloc>
```

When the bloc still has an inception vault as a safe target, the command compares every key of the two vaults and records nothing unless all of them match. Retiring an inception vault leaves its safe target behind, so a target on this bastion counts as missing once the vault's data is gone and nothing answers at its address. When the bloc has no such vault, a person has to confirm the management vault at a terminal, and no job can do it. The command shows the address of the vault and the fingerprint of its certificate. We compare that fingerprint with the certificate on one of the vault's nodes, because the safe target may check no certificate:

```bash
openssl x509 -noout -fingerprint -sha256 -in <certificate>
```

After a yes, the command checks that the vault holds the bloc's config, and then it writes the marker and nothing else. An empty vault or the vault of another bloc leaves no marker. If the inception vault's data is still on the bastion, the command refuses, and `ocfp vault start --bloc <bloc>` brings that vault back so that the two can be compared.

## The management vault

`vault.mgmt.create` refuses with `VAULT_STATE_UNKNOWN` when the management director lists the vault's deployment, no node reports an initialized vault, and at least one node can't be asked or none is listed. A node that is down can still hold every secret of the bloc on its disk. We bring the nodes back first and run the job again. When one of them reports an initialized vault, the job deploys nothing and only unseals it.

The other possibility is a first deploy that failed before anyone initialized the vault. The job remembers such a deploy and carries on by itself. It can't remember one that ran under an ocfp from before it kept this record, or on a bastion that has lost its state.

In that case only, we can give the job its record back. First we check on every node of the deployment that the vault was never initialized. A node that we can't reach doesn't count as checked, because it may be the one that holds the data. We also make sure that no other host ever used this vault. If any node was initialized, or if we can't tell, we stop here, because the deploy could cost us the bloc's secrets.

Once every node is checked, we write one line to `vault/<bloc>-mgmt/create-started` under the state directory:

```json
{"verb":"vault.mgmt.create","deployment":"<bloc>-mgmt-openbao"}
```

The job takes the record only when it names the deployment. It removes the record as soon as a run sees that the vault is initialized. One small gap is left. When a deploy initializes the vault and then fails, and every node is down before the next run, the record is still there and that run deploys again. After such a failure, we make sure that the vault's nodes are up before we run the job again.

## A management director with no state

The management director is built by `genesis <bloc>-mgmt deploy`, which keeps the create-env state that says which VM and disk belong to the director. When that state is gone, a new deploy doesn't know about the old director and builds a second one with an empty database. `bosh.mgmt.create` looks for the state in the deployments repository, Genesis's deploy records in vault, the deploy cache, and the copies it kept of earlier attempts. When it finds none and the director's address answers, it refuses with `MGMT_STATE_LOST`.

A director can also be silent because its VM is stopped or its node is down. The job then asks Proxmox VE for a VM that carries the tag `deployment--<bloc>-mgmt-bosh`, which the CPI puts on every director it builds. Proxmox VE keeps listing a VM while its node is down. If there is one, the job refuses with `MGMT_VM_EXISTS` and names the VM and its node. If Proxmox VE doesn't give a usable answer, the job refuses with `MGMT_VM_UNKNOWN`, and we run it again once the API answers. The job only reads here, and it uses the credentials it already has.

After `MGMT_VM_EXISTS` we bring the node or the VM back first. Then we recover the state file, `<bloc>-mgmt-state.json`, from a backup of the deployments repository or of ocfp's state directory, and put it back where it was. We don't delete the VM to get past the refusal, because its disk holds the director's database. When no copy of the state is left, ocfp has no way forward for this director yet.

The job goes ahead with a warning when its token can't see every VM, since a first director has to be buildable with such a token. Giving the token `VM.Audit` on `/vms`, with propagation, lets the job check. The warning covers the first of the cases that this check can miss or get wrong:

- The token can't see the old director's VM.

- The old VM lost its tag or never had one. The CPI then still refuses an address that another VM claims, but it can't read the VMs of a node that is down.

- The VM was created moments before its node went down, and the cluster's list doesn't show it yet.

- A state file is there, but it names no VM or the wrong one. The job trusts the state and doesn't ask Proxmox VE.

- The old VM is gone and only its disk is left. The job builds a new, empty director beside that disk.

- The old director runs on another Proxmox VE cluster.

- A first build failed and left its VM, and its state is lost too. The job refuses although that director never worked. Only when we're sure of that do we remove the VM by hand and run the job again.

## The OCF director

`bosh.ocf.create` refuses with `OCF_STATE_MISSING` when the management director lists the OCF director's deployment and the bastion holds no record of building it. The director not answering makes no difference, since it may only be down for a moment.

`bosh.ocf.update` gives the same refusal when the bloc's `vault-migrated` marker is missing too. That marker says that the bloc's secrets have moved into the management vault. Without it, a job reads the inception vault, whose copies may be old, and the update would hand them to a director that works.

For a director that was built before, we record the bloc's migration again as described above, and then `bosh.ocf.update` deploys it, checks it, and writes the records that were lost.

A create that failed remembers its own deployment and can run again. One that failed under an ocfp from before it kept this record is refused as well, and so is one from a bastion that has lost its state. If we know that this deployment never finished, we can write its record to `ocf/<bloc>-ocf/create-started` in the same way:

```json
{"verb":"bosh.ocf.create","deployment":"<bloc>-ocf-bosh"}
```

We don't do that for a director that has ever worked, or while we aren't sure which vault holds the bloc's secrets. The job removes the record when its last check passes.

## Cloud Foundry

`cf.create` refuses with `CF_STATE_MISSING` when the OCF director lists the bloc's Cloud Foundry and the bastion holds no record of building it. A job that adopts a Cloud Foundry built elsewhere says so in its request, and that one goes on. For one that was built before, `cf.update` takes it over.

`cf.update` works on a bastion that holds no record of Cloud Foundry, as long as the OCF director holds its manifest. The director saves a deployment's manifest only after a deploy has updated every instance group, and it drops the manifest together with the deployment. The manifest therefore shows that this Cloud Foundry finished a deploy. The update deploys it again, checks it, and writes the records that were lost.

Without a manifest, no deploy ever finished, and `cf.update` refuses with `CF_MISSING`.

`cf.create` also refuses a Cloud Foundry whose create failed under an ocfp from before it kept this record. If we know that this Cloud Foundry never finished its first deploy, we can write its record to `cf/<bloc>-ocf/create-started`:

```json
{"verb":"cf.create","deployment":"<bloc>-ocf-cf"}
```

The job removes the record when its last check passes, and a teardown of Cloud Foundry removes it too.

## The platform services

The management tier holds SHIELD, Prometheus, Doomsday, Concourse, and the jumpbox. The OCF tier holds Blacksmith, the autoscaler, and the scheduler. The bastion keeps one record for each service, and it writes the record right before it deploys that service.

Every one of these jobs starts by asking the tier's director what it runs. The director leaves a deployment out of its list when the login may not read it, so a service that is missing from the list may still be there. The job therefore asks for each missing service by name, and it goes on only when the director says that it has no such deployment. When the login isn't allowed to ask, the job refuses with `SERVICES_STATE_MISSING` and names the service. We then give that login the right to read every deployment on the director and run the job again. Any other answer refuses with `SERVICES_PREFLIGHT_FAILED`. Neither refusal has changed a record or an env file. Genesis asks through the director's own env file, `<bloc>-mgmt.yml` or `<bloc>-ocf.yml` in the `bosh` repository, so that file has to be on the bastion.

`services.mgmt.create` and `services.ocf.create` refuse with `SERVICES_STATE_MISSING` when the tier's director lists one of these services and the bastion holds no record of deploying it. The refusal names those deployments. A job that adopts services built elsewhere says so in its request. It goes on, and it records every service that the director lists once its first checks have passed.

For a tier that was built before, `services.mgmt.update` and `services.ocf.update` take it over on a bastion that has lost its records. The director has to list every service of the tier and hold a manifest for each one, which shows that a deploy of it finished. The update records the whole tier, deploys every service again, and checks it. An update can't tell who built the tier, so we make sure that it belongs to this bloc before we start one. On a rebuilt bastion the OCF tier also needs the record of Cloud Foundry, so we run `cf.update` first.

An update refuses with `SERVICES_MISSING` when the director doesn't list every service, when one of them has no manifest, or when the tier's create hasn't finished yet. In the last case the create goes on with the tier.

A bastion that had an older ocfp keeps working after the upgrade, because a service that passed its check there gets its record by itself. Two cases are left where a create refuses a service of its own:

- A service's deploy failed under the older ocfp after the director had listed it.

- The bastion lost its state, or got it back from an older copy, while the tier was only half built.

If we know that this bastion's own create deployed the service, and that it never held anything we need, we can write its record. The file is `services/<bloc>-mgmt/<service>.started` or `services/<bloc>-ocf/<service>.started` under the state directory, and it holds one line that names the tier's create and the deployment. This is the one for SHIELD:

```json
{"verb":"services.mgmt.create","deployment":"<bloc>-mgmt-shield"}
```

We don't do that for a service that has ever worked, because a create that goes over it could write new secrets.

The job drops a service's record when the director says that it no longer has the service, and a teardown removes it too. One gap is left. When somebody deletes a service and builds it again under the same name between two runs on this bastion, the director lists it both times, so the old record still counts and the next job deploys over the new service. We therefore don't rebuild a service by hand while this bastion manages the tier.

A teardown removes a record only when the director's list no longer holds the service and that list is known to be complete. A director leaves out what the login may not read, and it doesn't say so. It lets only a login with `bosh.admin` list its orphaned disks, and such a login sees every deployment. Each teardown verb, and `teardown.plan`, therefore lists the orphaned disks each time it asks a director for its deployments. When that list fails at the start, the verb refuses before it changes anything. When it fails after a delete, the verb stops there, and the records and configs stay.
