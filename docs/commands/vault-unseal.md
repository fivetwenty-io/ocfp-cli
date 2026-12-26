# `ocfp vault unseal`

This command opens every node of a bloc's sealed management vault. It runs on the bastion and asks for the unseal keys at the terminal. It needs neither Genesis nor a vault that answers, so it works after a power cut and after a node came back from a restart.

A bloc needs this once `ocfp vault migrate` has moved its secrets into the management vault. Genesis keeps its own secrets there too, so it stops before it can start the kits' `unseal` addon while that vault is sealed. The inception vault is a different one, and `ocfp vault start` opens it.

We have tried this command against a three-node OpenBao 2.7.4 cluster on one machine, and once on a lab bloc. There it opened one restarted node with three keys, given in three runs from one login, and we named the nodes with `--node`. We have not tried it on a lab with every node sealed, or without `--node` since it began to read the list of nodes from the vault.

[When the Management Vault Is Sealed](../runbooks/sealed-management-vault.md) is the runbook for the day we need it.

## Run it once while the vault is open

A key must reach the real vault and nothing else, so the command checks each node's certificate against the vault's own CA before it sends one. That CA certificate is kept in the vault itself, where nobody can read it once the vault is sealed. The bastion therefore keeps a copy at `vault/<bloc>-mgmt/ca.pem` under ocfp's state directory, which is `~/.local/state/ocfp` unless the host sets another. The certificate is public, and no key is kept with it.

The jobs that create and migrate the management vault leave the copy on their own when they read the certificate from the inception vault. Once the bloc has migrated, or when the inception vault's safe target is gone, the certificate comes from the management vault itself. A job that finds no copy then keeps none and tells us to run this command. The jobs run as the bastion's own login, the user that `ocfp init bastion` sets up and `ocfp ssh` logs in as, so every holder uses that login too. Under another user, or in a shell that sets `OCFP_HOME` or `XDG_STATE_HOME`, the command looks in another place, finds no copy, and asks us to compare a fingerprint.

For a bloc that is older than this command, we run it once in a terminal while every node is open:

```bash
ocfp vault unseal --bloc lab
```

It asks for no key then. It reads the CA certificate from the vault, shows its SHA-256 fingerprint, and keeps the copy only when we type `yes`. The link to the vault may check no certificate, and every later run trusts the kept copy, so we compare the fingerprint with one that we have from before. An earlier list from `ocfp vault certificates` shows it, and a list that we make now doesn't help, because it comes over the same link.

With any other answer, or without a terminal, the command keeps nothing and says so. It still exits 0, because every node is open.

## Open a sealed vault

Each holder logs in to the bastion with a terminal, which over SSH takes `ssh -t` when we name the command on the same line, and runs it:

```bash
ocfp vault unseal --bloc lab
```

```text
The management vault of lab has these nodes:
  10.0.0.5: sealed, with 0 of the 3 keys it needs
  10.0.1.5: sealed, with 0 of the 3 keys it needs
  10.0.2.5: sealed, with 0 of the 3 keys it needs
Unseal key, hidden as you type (up to 3 more needed, or Enter to stop):
```

The command gives each key to every sealed node. A node keeps the keys it has taken until it restarts, so nobody has to bring all of them. A holder gives their own key, presses Enter at the next question, and is done. Holders can run the command one after another or at the same time.

A wrong key shows only when a node has as many keys as it needs. The node then drops all of them, and we start again with the first one. A key that a node already has changes nothing.

A node that has yet to join the others says that it is opening, and the command waits for it for up to a minute.

## Where the keys go

A key goes from the terminal to the vault's nodes and nowhere else. The command never takes one from an argument, an environment variable, a file, or a pipe. It writes no log file, and nothing shows as we type or paste. When we paste more keys than the vault needs, it throws the others away so that they don't reach the shell. The terminal shows what we type again however the run ends, including when we interrupt it or lose the connection.

The keys do pass through the bastion's memory, so a person who controls the bastion could take them. That person can already read the vault through the bastion's token while it is open.

## Where the addresses and the CA come from

The addresses come from the record of the vault's last deploy, which Genesis keeps in the vault itself under `secret/exodus/<bloc>-mgmt`. Nobody can read that record while the vault is sealed. The command then takes the addresses from a manifest in the kit's repository on the bastion, if there is one. Genesis writes that file only when the repository's `manifest_store` is `hybrid` or `repository`, and the default is `exodus`. Without the file, the command knows only the one node that the `<bloc>-mgmt` safe target names, and it says so.

Neither a manifest on the bastion nor the safe target shows that a list is whole. Once nodes are open, the command therefore reads the record from the vault. When the record names nodes that the command had missed, it goes on with those and asks for the keys again if they are sealed. It leaves out a node that the record no longer names, and says which one. When it can't read the record, it says which nodes it checked and that it can't tell whether there are others, and it exits 1.

The record is from the last deploy that succeeded. When a deploy added a node and then failed, the record doesn't have that node, so we name every node ourselves.

We do that with `--node`, once for each node. A vault with three nodes answers only once two of them are open, so after a full outage on a bloc with no manifest on the bastion we always need these flags:

```bash
ocfp vault unseal --bloc lab --node 10.0.0.5 --node 10.0.1.5 --node 10.0.2.5
```

The command settles how to trust the nodes in this order:

- The CA certificate in the file that `--ca` names decides alone. When it matches the nodes, it also replaces the copy on the bastion.

- The copy on the bastion decides next. When it doesn't match, the command refuses, and it doesn't take another CA from the vault in its place, because whoever stands in for the nodes could stand in for the vault too.

- Without a copy, the command reads the CA from the vault that holds the bloc's secrets, if that one is open. That is enough to show how the nodes are, but never to send a key or to keep a copy, because the link to that vault may check no certificate. For either one, we compare a fingerprint first.

- When a node needs a key and neither `--ca` nor a kept copy vouches for it, the command shows the SHA-256 fingerprint of the nodes' certificate and goes on only when we type `yes`. From then on it gives keys only to nodes that present that same certificate. The fingerprint has the same form as in `ocfp vault certificates`, so we can compare it with an earlier list.

After a vault's CA has been replaced, we run the command once with `--ca` and the new certificate.

## When a certificate has expired

Genesis can't renew the vault's certificate while the vault is sealed, so an expired certificate doesn't stop this command for good. The command says whether the node's certificate or the CA certificate that signed it has expired, and on what day. It then shows the SHA-256 fingerprint of the node's certificate and goes on only when we type `yes`. We compare that fingerprint with an earlier list from `ocfp vault certificates`, because somebody else may have come to hold an old certificate's key.

The answer counts for that one certificate and for that one run. When the nodes present different expired certificates and we have a CA from `--ca` or from the bastion's copy, the command asks about each one. With any other answer, or without a terminal, it asks for no key and exits 1.

A certificate that the vault's CA didn't sign is refused whether or not it has expired. So is one that isn't valid yet, which usually means that the bastion's clock is wrong. The command never keeps a copy of an expired CA certificate.

Once the vault is open, we renew the expired certificate and deploy the vault again. Until then, every run asks the same question.

## Exit status

The command exits 0 when every node is open, and its last line then says `Every node is open.` With `--node` the line says `Every node that you named is open.`, because the list is ours. The command still exits 1 when it can read the vault's record and that names a node we left out.

It also exits 0 when we gave a key and every sealed node only waits for more of them, unless it knows only the safe target's node. It exits 1 in every other case, such as a list that it can't confirm, a node that doesn't answer, a certificate that doesn't match, or a run where no key was given. To know whether the vault is open, we read the last lines or ask `ocfp vault seal-status`.

A vault that opens itself with a key from elsewhere is refused, because its key shares are recovery shares and don't open it.
