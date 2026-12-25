# `ocfp bosh mgmt-env`

`ocfp bosh mgmt-env [bloc]` renders the env file of the bloc's management BOSH director and writes it to `<bloc>-mgmt.yml` in the `bosh` deployment repository. It uses the same renderer as the `bosh.mgmt.create` job, so we use it on a bastion that cannot run that job yet, such as the first bloc's. We run it on the bastion, after `ocfp vault populate` has written the bloc's CPI settings. It deploys nothing.

```bash
ocfp bosh mgmt-env --bloc lab
```

When the repository is a git checkout, the command commits the file there and pushes nothing. The output names the file, and says so when its stemcell pool is not the one Vault names. It prints no secret value.

The command picks a stemcell pool only when the one Vault names cannot take the CPI's uploads, and the output then says which pool it picked and why. On a single node it picks a local pool before a shared one, because a share may refuse writes without saying so. On a cluster it picks a shared pool first, and a local one only when no shared pool fits.

The pool that an existing env file names is kept, even with `--overwrite`. To move it, we set `deployments.bosh.mgmt.stemcell_storage` in the bloc config and render again with `--overwrite`. When the kept pool can no longer take a stemcell, the command stops and names that setting.

A file that already holds other content is left alone unless we pass `--overwrite`. A file that was edited by hand is left alone even then. We move the change into the bloc config's `deployments.bosh.mgmt` map, delete the file, and run the command again.
