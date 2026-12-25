# When ocfp doesn't know a deployment

The bastion keeps small records of what its jobs have built under ocfp's state directory, which is `~/.local/state/ocfp` unless the host sets another. A bastion that was rebuilt without its data disk has lost them, while the BOSH directors still run everything the jobs deployed. A create that went ahead then could write new secrets and deploy over something that works, so it stops with a refusal instead.

ocfp has no complete way forward from such a refusal yet. The safest step is to put the old state directory back from the bastion's data disk or a copy of it, and to run the same job again. Until then we don't delete the deployment, and we don't make the record described below just to get past the refusal.

## The management vault

`vault.mgmt.create` refuses with `VAULT_STATE_UNKNOWN` when the management director lists the vault's deployment, no node reports an initialized vault, and at least one node can't be asked or none is listed. A node that is down can still hold every secret of the bloc on its disk. We bring the nodes back first and run the job again. When one of them reports an initialized vault, the job deploys nothing and only unseals it.

The other possibility is a first deploy that failed before anyone initialized the vault. The job remembers such a deploy and carries on by itself. It can't remember one that ran under an ocfp from before it kept this record, or on a bastion that has lost its state.

In that case only, we can give the job its record back. First we check on every node of the deployment that the vault was never initialized. A node that we can't reach doesn't count as checked, because it may be the one that holds the data. We also make sure that no other host ever used this vault. If any node was initialized, or if we can't tell, we stop here, because the deploy could cost us the bloc's secrets.

Once every node is checked, we write one line to `vault/<bloc>-mgmt/create-started` under the state directory:

```json
{"verb":"vault.mgmt.create","deployment":"<bloc>-mgmt-openbao"}
```

The job takes the record only when it names the deployment. It removes the record as soon as the vault is initialized.

## The OCF director

`bosh.ocf.create` refuses with `OCF_STATE_MISSING` when the management director lists the OCF director's deployment and the bastion holds no record of building it. The director not answering makes no difference, since it may only be down for a moment.

`bosh.ocf.update` gives the same refusal when the bloc's `vault-migrated` marker is missing too. That marker says that the bloc's secrets have moved into the management vault. Without it, a job reads the inception vault, whose copies may be old, and the update would hand them to a director that works.

A create that failed remembers its own deployment and can run again. One that failed under an ocfp from before it kept this record is refused as well, and so is one from a bastion that has lost its state. If we know that this deployment never finished, we can write its record to `ocf/<bloc>-ocf/create-started` in the same way:

```json
{"verb":"bosh.ocf.create","deployment":"<bloc>-ocf-bosh"}
```

We don't do that for a director that has ever worked, or while we aren't sure which vault holds the bloc's secrets. The job removes the record when its last check passes.
