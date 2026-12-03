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

`nexus hub` reads one JSON document, `catalog.v2.json`, and its detached
signature, `catalog.v2.json.sig`. It accepts the catalog only when:

- the signature is a valid Ed25519 signature by a key compiled into the
  binary (`officialKeys` in `internal/hub/sign.go`);
- the document passes the same validation as `hub-catalog build`;
- its `sequence` is not lower than a catalog already verified on that
  computer, so an old catalog cannot be replayed to hide a revocation.

An app release is a unit source archive: `nexus.yaml`, prompts, sample and
acceptance suite. It is checked against the signed catalog before it is
unpacked: exact size and SHA-256, then the unit's name and version, its one
pinned `ollama:` model, a chat entrypoint, and no tools, MCP servers or
secrets.

`catalog.v1.json` is the frozen schema-1 catalog that NexusRun v0.2.0 reads
(it rejects unknown fields, so it cannot read schema 2). It stays on the
site unchanged; new releases go only into `catalog.v2.json`.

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

1. Hub apps never carry model weights. The unit names exactly one model as
   an `ollama:` source pinned with `sha256`. Run the acceptance suite and
   keep the saved record for the release's `evaluation`, including `host`
   (`os/arch` of the computer it ran on):

   ```sh
   ollama pull granite3.1-dense:2b
   nexus eval examples/hub/log-inspector
   ```

2. Pack the source. `pack` writes a reproducible archive (sorted entries,
   fixed times and owners, no dotfiles), checks it exactly as
   `nexus hub install` will, and prints `unitRef`, `source` and `model`
   (with the model's size from Ollama) to copy into the release:

   ```sh
   go run ./scripts/hub-catalog pack \
     -url https://nexusrun.dev/hub/src/nexusrun/log-inspector-0.1.0.tar.gz \
     -o dist/log-inspector-0.1.0.tar.gz examples/hub/log-inspector
   ```

   Set `recommendedRamBytes` from the measured peak memory of a run, with
   headroom.

3. Upload the archive to the URL you packed it for, set `published` and
   `status: published`, then build, check against the live catalog, and
   sign:

   ```sh
   go run ./scripts/hub-catalog validate hub/apps
   go run ./scripts/hub-catalog build -apps hub/apps -o dist/hub/catalog.v2.json \
     -previous live/catalog.v2.json
   go run ./scripts/hub-catalog sign -key-env HUB_SIGNING_KEY dist/hub/catalog.v2.json
   ```

4. Copy `catalog.v2.json` and `catalog.v2.json.sig` into the website repo's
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
