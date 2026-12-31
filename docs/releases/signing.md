# Release signing

Every ocfp release is signed, and `ocfp` checks that signature before it installs a release on a bastion. This page describes the keys behind the signature, what a release carries, how the release workflows use the key, and the steps we take to create, rotate, and withdraw a key.

## How the trust chain works

The chain has two kinds of key, and each one does a single job.

- Offline root

  An Ed25519 key that lives on an offline machine and never touches CI. Its public half is built into every `ocfp` binary through `sigchain/embedded/roots.pub`, which holds at most two root key lines. In the release chain, the root signs two kinds of statement and nothing else: the statement that approves a release signing key, and the revocation statement that withdraws one.

- Release signing key

  An Ed25519 key that CI holds as a secret of the `ocfp-release` environment. It signs each release's `SHA256SUMS` file. The root approves it for a window of about 90 days, and every verifier refuses a window longer than 92 days. Each key carries a serial number, which goes up by one with every new key.

A workstation trusts a release when the root signed the key's statement, the key signed the release's `SHA256SUMS` file, the key's window covers today (with one day of allowance for clock skew), and no revocation statement the root signed names the key's serial.

## What a release carries

Beside the archives and `ocfp_<version>_SHA256SUMS`, every release carries this signature set.

| File | What it holds | Signed by |
|------|---------------|-----------|
| `ocfp_<version>_SHA256SUMS.sig` | An SSHSIG over the `SHA256SUMS` file, in the namespace `ocfp-release-v1` | The release signing key |
| `ocfp-release-signing-key.json` | The release signing key's statement: its public key, serial, and window | |
| `ocfp-release-signing-key.json.sig` | An SSHSIG over the statement, in the namespace `ocfp-release-signing-key-v1` | The offline root |
| `signing-key-revocation.json` | The root's newest revocation statement: a sequence number and the withdrawn serials | |
| `signing-key-revocation.json.sig` | An SSHSIG over the revocation statement, in the namespace `signing-key-revocation-v1` | The offline root |

Releases published before release signing began carry none of these files, so `ocfp` refuses to install them from the release source.

## How ocfp installs a signed release

When a bastion install uses the release source, the workstation downloads the `SHA256SUMS` file and the signature set, then verifies the whole chain against its built-in roots and today's date. It then reads the expected SHA-256 digest of the Linux archive for each architecture from the verified file.

The bastion receives only those digests. It downloads the archive, moves it into a root-owned directory that `mktemp -d` creates, checks the archive against the digest it was given, and installs `/usr/local/bin/ocfp` from that directory. The bastion never downloads or trusts a `SHA256SUMS` file of its own.

When verification fails, `ocfp` stops with a code that names the reason:

| Code | Meaning |
|------|---------|
| `OCFP_RELEASE_ROOT_MISSING` | This `ocfp` binary has no release signing root built in. |
| `OCFP_RELEASE_SIGNATURE_SET_INCOMPLETE` | The release lacks part of the signature set, which is true of every release published before signing began. |
| `WORKER_SIGNATURE_INVALID` | A signature in the chain does not verify. |
| `WORKER_SIGNING_KEY_WINDOW_INVALID` | The key's statement gives it a window longer than 92 days. |
| `WORKER_SIGNING_KEY_REVOKED` | The root withdrew the key that signed the release. |
| `WORKER_SIGNATURE_EXPIRED` | The key's window has ended or has not begun. Re-signing the release with the current key fixes this. |
| `OCFP_RELEASE_ASSET_MISSING` | The verified `SHA256SUMS` file lists no Linux archive of the version. |

## How the workflows use the key

The release workflow (`.github/workflows/release.yml`) runs its release job in the `ocfp-release` environment. The workflow starts by itself when a `v*` tag is pushed, and once its tests pass, the release job reads the key without waiting for anyone's approval. The environment's tag rule is what keeps other code from the keys. The job runs on a GitHub-hosted runner and restores no cache. It installs Go and GoReleaser from archives whose checksums are pinned in `scripts/ci/install-release-tools.sh`, downloads its modules, and checks them with `go mod verify` before it builds anything. It then takes these steps.

1. It runs `scripts/release-sign check`, which proves that the key matches its statement, that the statement verifies against the roots built into the checkout, and that the key's window has more than 7 days left.

2. It runs goreleaser, whose `signs` section runs `scripts/release-sign sign`. That command signs `SHA256SUMS`, writes the rest of the set, and verifies the set the way a workstation will before goreleaser publishes anything.

3. It downloads the published set and verifies it again.

Both `check` and `sign` refuse a key whose window ends within 7 days, and they put a warning on the run's summary from 21 days before the end. A local snapshot has no key, so it runs `goreleaser release --snapshot --clean --skip=sign`.

The re-sign workflow (`.github/workflows/resign.yml`) runs by hand in the same environment. We start it on the newest release tag, because the environment refuses a run on any branch, including the default one. It gives every published release at or above the `OCFP_RELEASE_SUPPORTED_FROM` repository variable a fresh signature set from the current key. Before it signs a release, it proves that the release's `SHA256SUMS` file is one a root-approved key signed, so a changed file never gets a fresh signature. It uploads the new set beside the old one under a `.next` suffix and then swaps each file in, so a run that stops part way finishes on the next run. Its dry run is the default, and it lists the releases a real run would re-sign without changing anything.

```sh
tag=v0.9.0
gh workflow run resign.yml --ref "$tag"
gh workflow run resign.yml --ref "$tag" -f dry_run=false
```

The first command is the dry run, and the second one re-signs. A run uses the workflow and the `scripts/release-sign` of the tag it starts on, so a fix to either one takes effect with the next release.

## The ocfp-release environment

The environment holds five secrets. Only the key is secret; the other four are public, and they live beside it so the workflows read the whole set from one place. Each statement and signature is stored as the base64 of the file's exact bytes, so that no secret store can change a byte of what the root signed.

| Secret | Value |
|--------|-------|
| `OCFP_RELEASE_SIGNING_KEY` | The release signing key as an unencrypted OpenSSH private key |
| `OCFP_RELEASE_SIGNING_KEY_STATEMENT` | `base64 < ocfp-release-signing-key.json` |
| `OCFP_RELEASE_SIGNING_KEY_STATEMENT_SIG` | `base64 < ocfp-release-signing-key.json.sig` |
| `OCFP_SIGNING_KEY_REVOCATION` | `base64 < signing-key-revocation.json` |
| `OCFP_SIGNING_KEY_REVOCATION_SIG` | `base64 < signing-key-revocation.json.sig` |

The environment also needs a deployment rule that limits it to `v*` tags. That rule is what keeps other code from the keys. No branch may use the environment, so nobody can sign with code that isn't in a release tag. The environment has no required reviewer, so whoever may push a `v*` tag can start a release. The repository variable `OCFP_RELEASE_SUPPORTED_FROM` names the oldest release version a bastion may be pinned to.

## First-time setup

We set up the chain once. The root steps run on the offline machine, and the root's private key never leaves it.

1. Create the offline root on the offline machine.

   ```sh
   ssh-keygen -t ed25519 -C "ocfp release root" -f ocfp-release-root
   ```

   Keep `ocfp-release-root` and a backup of it offline. Add the line in `ocfp-release-root.pub` to `sigchain/embedded/roots.pub`.

2. Write and sign the first revocation statement, which withdraws nothing. Commit both files as `sigchain/embedded/signing-key-revocation.json` and its `.sig`, so every binary knows the newest revocation.

   ```sh
   go run ./scripts/release-sign revocation --sequence 1 \
     --signed-at 2026-12-01T00:00:00Z --out signing-key-revocation.json
   ssh-keygen -Y sign -f ocfp-release-root -n signing-key-revocation-v1 signing-key-revocation.json
   ```

3. Create the first release signing key, write its statement with serial 1, and sign the statement with the root. Give the key a passphrase-free file only on the machine that loads it into the environment.

   ```sh
   ssh-keygen -t ed25519 -N "" -C "ocfp release signing key 1" -f ocfp-release-signing-key-1
   go run ./scripts/release-sign statement --key ocfp-release-signing-key-1.pub --serial 1 \
     --not-before 2026-12-01T00:00:00Z --not-after 2027-03-01T00:00:00Z \
     --out ocfp-release-signing-key.json
   ssh-keygen -Y sign -f ocfp-release-root -n ocfp-release-signing-key-v1 ocfp-release-signing-key.json
   ```

4. Create the `ocfp-release` environment with its deployment rule for `v*` tags, and store the five secrets. Delete the private key file once it is stored.

5. Set the `OCFP_RELEASE_SUPPORTED_FROM` repository variable to the first signed release's version.

6. Tag a release. The release job's check step proves the setup before it builds anything.

## Rotating the release signing key

A key lasts about 90 days. From 21 days before its end, each release run warns, and within 7 days each run refuses to sign. We rotate well before then.

1. Create the next key, and write its statement with the next serial and a window that starts on or before today. Sign the statement with the root on the offline machine.

2. Replace `OCFP_RELEASE_SIGNING_KEY`, `OCFP_RELEASE_SIGNING_KEY_STATEMENT`, and `OCFP_RELEASE_SIGNING_KEY_STATEMENT_SIG` in the environment.

3. Run the re-sign workflow on the newest release tag with its dry run, and read the list of releases it would re-sign. Then run it again with the dry run off.

Old signatures stop verifying once their key's window ends, so a supported release that we don't re-sign becomes uninstallable from the release source on that date.

## Withdrawing a key

When a release signing key leaks, or we stop trusting it, the root withdraws it with a new revocation statement.

1. Write a revocation statement whose sequence is one more than the current one, and list every withdrawn serial, including the ones earlier statements listed. Sign it with the root.

   ```sh
   go run ./scripts/release-sign revocation --sequence 2 \
     --signed-at 2027-01-15T00:00:00Z --serials 1 --out signing-key-revocation.json
   ssh-keygen -Y sign -f ocfp-release-root -n signing-key-revocation-v1 signing-key-revocation.json
   ```

2. Commit the new statement and its signature to `sigchain/embedded/`, so the next release builds it in.

3. Rotate to a new release signing key as above, and replace the two revocation secrets.

4. Run the re-sign workflow on the newest release tag, so every supported release carries the new revocation statement and a signature from the new key.

Each check uses the newer of the revocation statement built into the binary and the one the release carries. Once the new statement is built in or shipped beside a release, a check that sees it refuses every release the withdrawn key signed.

## Checking a release by hand

The quickest check verifies a published release exactly as a workstation does.

```sh
go run ./scripts/release-sign verify --version v0.7.0
```

To check one with `ssh-keygen` alone, download the release's `SHA256SUMS` file and its signature set into an empty directory, and use the root's public key line from `sigchain/embedded/roots.pub`.

```sh
version=0.7.0
printf 'root namespaces="ocfp-release-signing-key-v1" %s\n' "$(grep -v '^#' roots.pub | head -n 1)" > root_signers
ssh-keygen -Y verify -f root_signers -I root -n ocfp-release-signing-key-v1 \
  -s ocfp-release-signing-key.json.sig < ocfp-release-signing-key.json

printf 'release namespaces="ocfp-release-v1" %s\n' "$(jq -r .key ocfp-release-signing-key.json)" > release_signers
ssh-keygen -Y verify -f release_signers -I release -n ocfp-release-v1 \
  -s "ocfp_${version}_SHA256SUMS.sig" < "ocfp_${version}_SHA256SUMS"

jq -r '.notBefore + " to " + .notAfter' ocfp-release-signing-key.json
sha256sum -c --ignore-missing "ocfp_${version}_SHA256SUMS"
```

This check proves both signatures, but you must read the key's window yourself and compare it with today's date. It also skips the revocation statement, so `release-sign verify` remains the full check.
