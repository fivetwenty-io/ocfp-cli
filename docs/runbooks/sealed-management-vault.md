# When the Management Vault Is Sealed

A node of the management vault comes back sealed every time it restarts, and it gives nobody a secret until enough people have typed their unseal keys. This page says how we notice that, how we open the nodes, and what we never do meanwhile. It is for a bloc whose secrets have moved into its management vault, as [chapter 7](pve/07-mgmt-vault.md) describes, and `ocfp-lab-wayne` is the example.

**We haven't run this page on a lab yet.** It describes what the code does today, and the last section lists what is still unproven.

## How we notice

Nothing in `ocfp` raises an alarm, and BOSH counts a sealed node as healthy. So we look ourselves after anything that restarts a node, such as a power cut, a host reboot, or a recreated VM.

With three nodes, the vault keeps answering while one of them is sealed, and nobody may notice. Once two are sealed it stops answering. Genesis commands then stop, and so do the `ocfp` commands that read a secret, some of them with the code `VAULT_SEALED`.

On the bastion, we ask first whether the vault is sealed:

```bash
ocfp vault seal-status ocfp-lab-wayne
```

We go on with this page when the answer has `"sealed":true` and `"vault":"management"`. An `inception` vault is a different one, and `ocfp vault start` opens it. The answer covers only the one node that the bloc's vault address reaches, so `"sealed":false` doesn't clear the other two, and `VAULT_UNREACHABLE` may mean that only this one is down.

To see every node, we run the unseal command itself in a terminal. It lists them before it asks for a key, and pressing Enter at that question stops it without giving one:

```bash
ocfp vault unseal --bloc ocfp-lab-wayne
```

```text
The management vault of ocfp-lab-wayne has these nodes:
  10.108.20.5: open
  10.108.24.5: sealed, with 0 of the 3 keys it needs
  10.108.28.5: sealed, with 0 of the 3 keys it needs
Unseal key, hidden as you type (up to 3 more needed, or Enter to stop):
```

When every node is open, it asks for no key.

## What the operator does

1. We leave the nodes alone, because a node that restarts forgets the keys it has taken.

2. We check that the list shows every node of the vault. The bastion keeps one for this, which the jobs that create and migrate the vault write. On a bastion that has none, or one that can't be read, the command may know only one node. We then take the addresses from our own notes, or from the director's list of the deployment's VMs if we can still reach it, and every holder names all of them, as the next section shows.

3. We call as many holders as the threshold, which is the 3 in `0 of the 3 keys`. We tell them the bloc's name and how to reach the bastion, and we never ask for their keys.

4. If the command shows a fingerprint and asks for a `yes`, we find an earlier copy of that fingerprint, such as one in an old list from `ocfp vault certificates`, and give it to the holders. Every holder may get the question.

## What each holder does

1. On our own machine, we decrypt our share. This shows the unseal key on our screen, and we don't save it to a file:

   ```bash
   base64 -d < share1.b64 | gpg --decrypt
   ```

   A share that was downloaded from the web UI is a binary `.gpg` file, so its holder runs `gpg --decrypt <file>` with no base64 step. That download is off by default.

   A holder whose bloc moved with `ocfp vault migrate` has the plain key that the init addon printed, and skips this step.

2. We log in to the bastion as the user that `ocfp ssh` uses, because the copy of the vault's CA certificate belongs to that login.

3. We run the command there, and type or paste our key when it asks. Nothing shows as we type:

   ```bash
   ocfp vault unseal --bloc ocfp-lab-wayne
   ```

4. We read what it says of each node, press Enter at the next question, and log out. Our part is done when each sealed node counts one more key, even though the last line says `The vault is not open yet.` The lines above it name the nodes that still wait.

One key goes to every sealed node in the same run, so nobody repeats this for each node. The holders can go in any order or at the same time. The nodes keep the keys until they restart.

When the command knows only some of the nodes, each holder names all of them:

```bash
ocfp vault unseal --bloc ocfp-lab-wayne --node 10.108.20.5 --node 10.108.24.5 --node 10.108.28.5
```

With `--node`, the command looks at the named nodes and no others. Its last line, `Every node that you named is open.`, speaks only for those, so we never leave one out.

## When something is refused

| What the command says | What we do |
|-----------------------|------------|
| The keys it was given do not open it together | At least one key was wrong, and the node dropped them all, so every holder gives theirs again |
| It already had that key | Nothing is wrong, and a different holder goes next |
| This run took an address off this host's list | We ask the director whether the deployment has a VM there, because a deploy that failed may have added it. If it does, we get that node running and run the command again with `--node` for every node |
| It does not answer | We open the others first, then get that node running and have the holders run the command again for it |
| Not initialized, so it has yet to join the vault | We open the others first and run the command again, and we never initialize that node |
| The CA certificate that is known for this vault did not sign the one that its nodes present | We stop, and find out why before anyone types a key. Only when we know that the CA was replaced do we name the new certificate with `--ca` |
| A certificate expired | We compare the fingerprint, and type `yes` only when it matches the earlier one |

[`ocfp vault unseal`](../commands/vault-unseal.md) explains each of these in full. When too few holders can bring a key, the only other way is [through the retired inception vault](pve/07-mgmt-vault.md#open-it-from-the-retired-inception-vault-instead), and nobody has tried it.

**Verify**: the last line reads `Every node is open.`, or `Every node that you named is open.` when we used `--node`, and the list has every node of the vault. Then we check that the vault gives out what it holds, which this command does without showing a secret:

```bash
ocfp vault certificates ocfp-lab-wayne
```

## What we never do

- We never put a key in an argument, a file, a chat, a ticket, or a web page. The hidden question of `ocfp vault unseal` is the only place for it.

- We never collect other people's keys to type them ourselves. Each holder types their own.

- We never type `yes` to a fingerprint that we haven't compared with an earlier one. Whoever holds that certificate's key gets every key that we type.

- We never delete the bastion's copy of the CA certificate to get past a refusal.

- We never restart, recreate, or redeploy a node while another one is sealed. If two of the three nodes are sealed, the vault is down.

- We never run the init addon to fix a sealed vault. It is for a new vault, and a sealed one still has all of its data.

- We never delete the inception vault's data or its snapshots until enough holders to meet the threshold have checked that their copies open.

## What a lab hasn't proved yet

We have run `ocfp vault unseal` only against three OpenBao 2.7.4 nodes on one machine. A lab still has to show each of these:

- The command opens a node that BOSH restarted, and it opens all three after a power cut.

- It finds the nodes' addresses on a real bastion without `--node`, from the list that a job left there, and the copy of the CA certificate that a job left there under the holders' login.

- Holders can open the vault with shares that they decrypted themselves, each from their own SSH session.

- The hidden question works in a terminal on the bastion. Our terminal tests ran on macOS only.

When a lab has shown one of these, we take it off this list.
