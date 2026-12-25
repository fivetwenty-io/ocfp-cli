# `ocfp bosh mgmt-env`

`ocfp bosh mgmt-env [bloc]` renders the env file of the bloc's management BOSH director and writes it to `<bloc>-mgmt.yml` in the `bosh` deployment repository. It uses the same renderer as the `bosh.mgmt.create` job, so we use it on a bastion that cannot run that job yet, such as the first bloc's. We run it on the bastion, after `ocfp vault populate` has written the bloc's CPI settings. It deploys nothing.

```bash
ocfp bosh mgmt-env --bloc lab
```

When the repository is a git checkout, the command commits the file there and pushes nothing. The output names the file, and says so when the render picked a stemcell pool other than the one Vault names. It prints no secret value.

A file that already holds other content is left alone unless we pass `--overwrite`. A file that was edited by hand is left alone even then. We move the change into the bloc config's `deployments.bosh.mgmt` map, delete the file, and run the command again.
