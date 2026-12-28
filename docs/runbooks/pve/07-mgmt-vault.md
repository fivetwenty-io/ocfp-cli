# 7. Management Vault: Where the Secrets Come Home

The inception vault has carried us well, but it was always a bootstrap expedient. One process, on one disposable VM, has been holding every secret the bloc owns. This chapter ends that arrangement. We use the new mgmt director to deploy a real, three-node Vault across our availability zones. Then we migrate every secret into it with checksums and retire inception. This is the second gate in the arc, and nothing beyond the management zone deploys until it closes.

A word on names, because they matter to the commands rather than only to the prose. The lab runs the **openbao** kit, which deploys OpenBao, the open-source Vault lineage. Genesis addresses a deployment by its type, and the type is the directory name under `~/ocfp/deployments/`, which `ocfp init bastion` creates as `openbao`. So the deployment we address below is `openbao`, and `@<env>:vault` resolves to nothing unless the bloc was built with `secrets_backend: vault`, which is the opt-in for staying on HashiCorp Vault.

Everything the deployment serves is still Vault as far as the rest of the arc is concerned. The `safe` CLI, the kits, and the API are unchanged, so when a later chapter says "the management Vault" it means this deployment.

## Deploy, initialize, unseal

The deployment itself is our first taste of the pattern that carries the rest of the arc, where we address a Genesis kit by env and type and deploy it through a director:

```bash
g @ocfp-lab-wayne-mgmt:openbao deploy -F -y
```

The kit places one node in each workload zone: `10.108.20.5`, `10.108.24.5`, `10.108.28.5` from our chapter 1 reservations, so a single zone's loss never costs us the secrets store. Behind the scenes this is also the PVE CPI's first director-driven outing. Watch the `g @ocfp-lab-wayne-mgmt:bosh b task` output or the PVE task log and we will see three VMs materialize in the 200+ VMID range.

A new Vault boots sealed and uninitialized, so we run the kit's init addon:

```bash
g @ocfp-lab-wayne-mgmt:openbao do i
```

This is one of the few interactive moments in the whole arc, and rightly so, because it produces the unseal keys and root token, and a human decides where those go. We treat them with the weight they deserve. Anyone holding a quorum of unseal keys owns every secret in the bloc, and losing them locks even us out after the next reboot.

Then we point `safe` at the new cluster, which is a separate step and an easy one to skip:

```bash
g @ocfp-lab-wayne-mgmt:openbao do t
```

The target addon finds a node that answers, runs `safe target` against it, and names the target after the environment, so we end up with a target called `ocfp-lab-wayne-mgmt`. That name is not decoration. The migration below looks its destination up as `<bloc>-mgmt` and validates that the target exists before it moves anything, so without this step the migration stops at its first check.

**Verify**:

```bash
g @ocfp-lab-wayne-mgmt:openbao info
safe targets
```

The deployment reports up, initialized, and unsealed on all three nodes, and `safe targets` lists both the inception target and the new `ocfp-lab-wayne-mgmt` one.

**Rollback**: before migration, this deployment is disposable (the secrets still live in inception), so a botched deploy is simply fixed and re-run (`deploy -F -y` again), or deleted via the director and redeployed.

## A map of the secret tree

Before we move 800-odd secrets, it pays to know what they are. Three namespaces cover everything, and telling them apart turns Vault-reference errors from mysteries into typos:

- `secret/config/<bloc>/<scope>/...` What the **ocfp CLI** writes, where `<scope>` is `mgmt` or `ocf`. It holds the network topology (`net/subnets/*` with reserved IPs and available bands), the CPI connection settings (`cpi/pve`), the RustFS endpoint and credentials, and the FQDNs. Kits read it via `meta.ocfp.vault.config`, which already carries the scope, so a kit reference looks like `/net/subnets/ocfp-0/reserved-ips:bosh_ip` with no scope in it.

  The scope segment is the one part of this path people leave out, and it is the part that changes the answer. Chapter 1 explains why. The mgmt and ocf scopes deliberately give different addresses for the same subnet, so `secret/config/<bloc>/mgmt/net/subnets/ocfp-0/reserved-ips:bosh_ip` reads `10.108.20.4` while the `ocf` path one segment over reads `10.108.20.64`. Reading the wrong one gives a plausible address rather than an error.

- `secret/ocfp/<parts-of-env-name>/...` What **Genesis generates per environment** (certificates, passwords, SSH keys) at a base derived from the env name (`ocfp-lab-wayne-ocf` becomes `secret/ocfp/lab/wayne/ocf/...`). Kits read it via `meta.vault`.

- `secret/exodus/<env>/...` What **deployments publish about themselves** for others to consume. The mgmt director's URL and admin credentials land here, and chapter 8's env file points at exactly this path to let the mgmt director deploy the ocf one.

The recurring gotcha is reaching into `config` data with a `meta.vault` (env-derived) base or vice versa; when a `(( vault ... ))` reference fails, the first question is always "which of the three trees does this key actually live in?"

## The migration

One command moves the whole tree:

```bash
ocfp vault migrate
```

It walks every secret out of inception into the mgmt Vault, verifying each with checksums. Then it re-targets `safe` and re-points the deployment repos' secrets provider at the new address. Our validated run moved 814 of 814 secrets and re-pointed the repos at `https://10.108.20.5`.

That address is the first node in the cluster's list rather than a load balancer, and the kit takes it from `static_ips[0]`. All three nodes serve the same raft cluster, so any of them would answer, but the one `safe` ends up targeting is the `z1` node.

One path stays behind on purpose. The kit keeps the management vault's own unseal shares in plain text at `vault/seal/keys`, under that vault's own secrets, and a vault shouldn't hold the shares that open it. The command names the path on every run and doesn't copy it. Versions before this one did copy it, and we leave such a copy where it is.

This command also seals no unseal share to its holder, and it says so before it starts. The `vault.mgmt.migrate` job does seal them, so that job is the way we migrate a bloc from here on. A bloc that we migrated with the command alone has no record of its shares in the management vault, and a later `vault.mgmt.create` job refuses with `VAULT_SHARES_MISSING` even though the vault works. While inception is still there, we fix that by running `vault.mgmt.migrate`. Once inception is gone, the copies that the holders keep are the only ones, and the job goes on refusing.

A first run never overwrites anything. Before it copies a key, it compares the two vaults, and if the management vault already holds another value for any key it stops, writes nothing, and lists those keys. We then decide which value each one should have, set it in both vaults, and run the command again.

Once every key is copied, the command asks two questions, and both deserve our full attention rather than a reflexive yes. The first asks whether enough shares to unseal the management vault are kept outside both vaults, and whether that copy has been checked. Only a yes leads to the second, which confirms the removal of inception. The removal doesn't archive or disable anything. It lists every path under `secret/<bloc>-inception`, deletes each one, deletes the root, and then removes the local vault's files. Everything inception held is gone the moment we confirm it.

The unseal keys go with it. This command gives nobody a copy of them, and the first question only takes our word. So before we answer yes, enough holders to meet the threshold must have their keys outside both vaults, as the next section describes.

So answer the first question no the first time through. Any answer but yes, to either question, leaves inception running and intact, and the migration still finishes and re-points the repos. That is exactly what we want while we run the three verifications below, because they are what tell us the copy actually landed. The `--force` flag skips both questions, and on its own it keeps inception too. We never add `--unseal-shares-saved` to it here, because the two together remove inception without asking.

One file stays behind after every run. Before the copy starts, the command writes a snapshot of everything under `secret/` to a file named for the time, in the bloc's `vault/snapshots/inception` directory on the bastion. It's plain JSON at mode 0600, so anyone who can read the file can read every secret in it, and the plain unseal shares are there too if inception held them.

Until the holders have their shares, a snapshot may be the only copy outside the two vaults. So a person first copies each share out for its holder, encrypted to that holder's key, and checks that the copy opens and matches. Once enough holders to meet the threshold have theirs and the checks below have passed, we remove every snapshot in that directory.

When the checks have passed and the holders have their shares, we come back and remove inception:

```bash
ocfp vault migrate --unseal-shares-saved
```

The flag answers the first question, and the command still asks us to confirm the removal. This run copies only the keys that the management vault lacks. Where the two vaults hold different values it keeps the management vault's and lists the keys, so a secret that we rotated after the migration is safe. It also writes one more snapshot, which we remove with the others.

**Verify**, in three ascending degrees of confidence:

```bash
# 1. The active target flipped, no longer -inception on loopback.
safe targets

# 2. Real secrets read back from the new Vault.
safe get secret/config/ocfp-lab-wayne/rustfs
safe tree secret/exodus/

# 3. Genesis resolves through it end to end.
g @ocfp-lab-wayne-mgmt:openbao info
```

**Rollback**: there is one, and only up to a point. The copy really is a copy, so until we confirm the removal, inception still holds everything, and re-running `ocfp vault migrate` after a partial failure is safe, because it never overwrites a value in the management vault. Once we confirm the removal, the rollback is gone, and what we have left is the snapshots, for as long as we keep them, and whatever backup we took beforehand.

When the checks are green and the holders have their keys, we let inception go. Once we have deleted the snapshots too, the bastion is rebuildable at will with no copy of the inception secrets aboard, which was the design all along.

One env-file subtlety graduates with us, and it is worth recording because it bit the validated run. Exodus references in env files should be **relative**, as in `bosh_env: ocfp-lab-wayne-mgmt@/secret/exodus/`, so that they follow the current secrets provider. An absolute reference frozen to the inception address fails exactly here, after migration, when inception no longer answers.

## Take copies of the unseal shares

A sealed vault answers nothing, so an unseal share that is kept only inside the management vault is no use on the day we need it. Every holder therefore needs a copy somewhere else, and we take the copies while the vault is open and before inception goes. We haven't run the commands in this section on a lab yet.

Where a holder's share comes from depends on how we migrated.

- When we ran `ocfp vault migrate` ourselves, the shares are the unseal keys that the init addon printed, and nothing was encrypted for anyone. Each holder checks that they still have theirs.

- When the bastion's worker ran the `vault.mgmt.migrate` verb, its last step encrypted each share to one holder's OpenPGP public key. The verb checks the holders before it copies anything. It stops with `VAULT_MIGRATE_HOLDERS_NOT_SET` when none are recorded, and with `VAULT_MIGRATE_HOLDERS_UNUSABLE` when a key file can't be used, when two holders have the same key, or when the number of holders or the threshold doesn't match the vault's key. It stored the results in the management vault, under the environment's own secrets at `vault/seal/handoff`, and it gave nobody a copy.

For the second case, we ask on the bastion which holder has which number:

```bash
ocfp vault sealed-shares ocfp-lab-wayne | jq -r '.shares[] | "\(.number) \(.holder)"'
```

Then we write that holder's encrypted share to a file and send it to them, and we repeat this for each number:

```bash
ocfp vault sealed-shares ocfp-lab-wayne | jq -r '.shares[] | select(.number == 1) | .share' > share1.b64
```

The command prints a share only after it has checked that the share is encrypted. [Its own page](../../commands/vault-inspect.md) says what it answers when there is nothing to give.

The file is encrypted, so only the holder's private key opens it. If an older version of `ocfp` migrated this bloc, the plain shares sit beside it at `vault/seal/keys`, because that version copied them too. We never read or send those.

Each holder then checks their copy on their own machine. The command throws the share away and only says whether it opened:

```bash
base64 -d < share1.b64 | gpg --decrypt > /dev/null && echo "share 1 opens"
```

We retire inception only once at least as many holders as the threshold have reported that their share opens. Each of them also keeps a note of the three node addresses, in case the bastion has to be rebuilt.

The next section relies on a copy of the vault's CA certificate on the bastion, and on a list of the vault's nodes beside it. The jobs that create and migrate the vault leave both there. After a migration by hand, we run `ocfp vault unseal` once in a terminal while the vault is open. It asks for no key. If the bastion has no copy yet, it shows the CA's fingerprint, and we compare that with one from before and type `yes` to keep the copy. It writes the list by itself:

```bash
ocfp vault unseal --bloc ocfp-lab-wayne
```

## Open a sealed management vault

A vault node comes back sealed after every restart, and BOSH counts it as healthy. Genesis can't open it, because its own secrets are inside. On a lab bloc we have opened one restarted node this way, and we haven't yet opened a vault whose nodes were all sealed.

Each holder decrypts their share on their own machine, logs in to the bastion, and types it there:

```bash
ocfp vault unseal --bloc ocfp-lab-wayne
```

The nodes keep each key they get, so the holders can take turns. [`ocfp vault unseal`](../../commands/vault-unseal.md) describes what it shows and what to do when a key or a certificate is refused. On the day that it happens, we follow [When the Management Vault Is Sealed](../sealed-management-vault.md), which also says how we notice it and what we never do.

**Verify**: the last line reads `Every node is open.`, or `Every node that you named is open.` when we named the nodes with `--node`.

## Open it from the retired inception vault instead

A lab proved that this works on 2026-12-25. We had retired the inception vault and sealed all three nodes, and the shares that the restarted vault still held opened every node about 20 seconds after the last unseal command. The lab ran ocfp v0.8.2-22-g3b7c67af, and we have since checked these steps against the source at 970fe140 without running them again. We use it only when too few holders can bring their shares.

It works only while the inception vault's data is still on the bastion. The `vault.inception.decommission` verb keeps that data, and it disables the unit that would start the vault at boot. The command below starts the vault by hand and leaves that unit disabled. `ocfp vault migrate` deletes the data when we confirm the removal of inception, and after that this section can't help. It also can't help if somebody has made new unseal keys for the management vault since the migration, for example with `safe rekey`. The shares in inception no longer open the vault then, and only the holders' new shares do.

First we start the inception vault again from its kept data, and check that `safe` reaches both vaults:

```bash
ocfp vault start --bloc ocfp-lab-wayne
safe targets
safe -T ocfp-lab-wayne-mgmt status
```

Inception still holds the plain shares, so we pass them straight to `safe unseal`. It reads one share per line when its input isn't a terminal, and this way no share reaches the screen or a file. The loop reads three shares, which is the usual threshold:

```bash
K=secret/ocfp/lab/wayne/mgmt/openbao/vault/seal/keys
for n in 1 2 3; do
  safe -T ocfp-lab-wayne-inception get "$K:key$n"
done | safe -T ocfp-lab-wayne-mgmt unseal
```

`safe` should find the other nodes through the target it's given. The lab didn't test that part, because it opened each node through a target of its own. If only one node opens, we point a target at each of the other two and run the loop again for each.

**Verify**: `safe -T ocfp-lab-wayne-mgmt status` shows all three nodes unsealed, and `safe -T ocfp-lab-wayne-mgmt tree secret/exodus/` lists the deployments.

Afterward, inception is running again with an old copy of every secret. We don't write to it, and we retire it again with `vault.inception.decommission` once the holders have working copies.

**The gate is closed.** Secrets live in a replicated, zone-spread Vault that BOSH manages and (from chapter 11) SHIELD backs up. If Vault-reference errors ever appear downstream, the reflex is `safe targets` first, because a target quietly reverted to inception is the classic cause.

Now the ocf zone gets a director of its own in [8. Environment BOSH](08-env-bosh.md).
