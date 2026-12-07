# Hub catalog

This directory is the source of the NexusRun Hub catalog. Each application
has one metadata file:

```text
hub/apps/<publisher>/<slug>/metadata.json
```

The app's unit, sample input and acceptance suite live in
`examples/hub/<slug>/`. The catalog is curated: an app or release is added
by pull request and reviewed like code.

## What the client trusts

`nexus hub` and Studio read one JSON document, `catalog.v4.json`, and its
detached signature, `catalog.v4.json.sig`. It accepts the catalog only when:

- the signature is a valid Ed25519 signature by a key compiled into the
  binary (`officialKeys` in `internal/hub/sign.go`);
- the document passes the same validation as `hub-catalog build`;
- its `sequence` is not lower than a catalog already verified on that
  computer, so an old catalog cannot be replayed to hide a revocation.

An app release is a unit source archive: `nexus.yaml`, prompts, sample and
acceptance suite. It is checked against the signed catalog before it is
unpacked: exact size and SHA-256, then the unit's name and version, its one
pinned model, a chat entrypoint, its `app-ui.yaml` form if it has one, and
no tools, MCP servers or secrets. The model is either an `ollama:` source
or an `hf:` file pinned to a Hugging Face commit with its SHA-256 and size;
NexusRun downloads it from there and refuses any other bytes.

A release can carry the suite's acceptance gate (`gate` in
`evals/suite.yaml`). The install runs the suite on the user's computer and
activates the release only when the gate passes; otherwise the previous
version stays active.

Older clients keep reading frozen catalogs, which stay on the site
unchanged: `catalog.v1.json` (schema 1) for NexusRun v0.2.0,
`catalog.v2.json` (schema 2) for v0.2.1 and `catalog.v3.json` (schema 3)
for v0.3.0. Each rejects unknown fields and capabilities, so it cannot read
a newer schema. New releases go only into `catalog.v4.json`; schema 4 adds
apps that answer from documents (the `documents` capability).

## Release statuses

| Status | Published | Installable |
|---|---|---|
| `draft` | no — left out of the built catalog | no |
| `published` | yes | yes; the newest is what `install` and `update` pick |
| `deprecated` | yes | only when named exactly, `app@1.2.3` |
| `revoked` | yes | no, and an installed copy refuses to start |

Published versions are immutable. To withdraw one, mark it `revoked` with a
`revokedReason`; never delete it or change its source. `build -previous`
enforces this.

## Publishing a release

1. Hub apps never carry model weights. The unit names exactly one model:
   an `hf:` file pinned to a commit with `sha256` and `size_bytes`, or an
   `ollama:` source pinned with `sha256`. Run the acceptance suite on the
   backend installs use, and keep the saved record for the release's
   `evaluation`, including `host` (`os/arch` of the computer it ran on)
   and, when the suite has a gate, `minPassed`, `required` and the cases
   in `failed`:

   ```sh
   nexus install --yes examples/hub/log-inspector   # downloads the pinned model
   NEXUSRUN_LLAMA_SERVER=/nonexistent nexus eval --backend llama.cpp examples/hub/log-inspector
   ```

   Do not publish a release whose own suite does not pass its gate.

2. Pack the source. `pack` writes a reproducible archive (sorted entries,
   fixed times and owners, no dotfiles), checks it exactly as
   `nexus hub install` will, and prints `unitRef`, `source`, `model` and
   `gate` to copy into the release:

   ```sh
   go run ./scripts/hub-catalog pack \
     -url https://nexusrun.dev/hub/src/nexusrun/log-inspector-0.2.0.tar.gz \
     -o dist/log-inspector-0.2.0.tar.gz examples/hub/log-inspector
   ```

   Set `recommendedRamBytes` from the measured peak memory of a run, with
   headroom.

3. Upload the archive to the URL you packed it for, set `published` and
   `status: published`, then build, check against the live catalog, and
   sign:

   ```sh
   go run ./scripts/hub-catalog validate hub/apps
   go run ./scripts/hub-catalog build -apps hub/apps -o dist/hub/catalog.v4.json \
     -previous live/catalog.v4.json
   go run ./scripts/hub-catalog sign -key-env HUB_SIGNING_KEY dist/hub/catalog.v4.json
   ```

   For the first schema 4 catalog, pass `-previous live/catalog.v3.json`,
   so it keeps every published release and continues the sequence.

4. Copy `catalog.v4.json` and `catalog.v4.json.sig` into the website repo's
   `hub/` folder and run `python3 _build/build.py` there. It generates
   `/hub`, a page per app and a page per release from the same file, and
   adds the Hub links to the navigation, home and downloads pages. With no
   catalog in `hub/`, none of these exist. `deploy.sh` uploads each
   signature before its catalog, then the pages.

## Signing keys

```sh
go run ./scripts/hub-catalog keygen -o /secure/location/hub-signing.key
```

The command prints the public key to add to `officialKeys`. The private key
never enters this repository. To rotate, add the new public key in one
release, sign with the new key once that release is out, and remove the old
key in a later release. Removing a key from `officialKeys` is also how a
compromised key is revoked.

Organizations can run a private catalog for their own machines: sign it
with their own key and point `NEXUSRUN_HUB_TRUSTED_KEYS` at a file listing
that public key, and `NEXUSRUN_HUB_CATALOG` or `--catalog` at the catalog.
