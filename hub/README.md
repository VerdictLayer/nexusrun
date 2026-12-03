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

`nexus hub` reads one JSON document, `catalog.v1.json`, and its detached
signature, `catalog.v1.json.sig`. It accepts the catalog only when:

- the signature is a valid Ed25519 signature by a key compiled into the
  binary (`officialKeys` in `internal/hub/sign.go`);
- the document passes the same validation as `hub-catalog build`;
- its `sequence` is not lower than a catalog already verified on that
  computer, so an old catalog cannot be replayed to hide a revocation.

Every bundle is then checked against the signed catalog before it is
unpacked: exact size, SHA-256, and the unit digest, runtime and target
recorded in its `bundle.json`. The bundle's runtime files are verified
against their own hashes before the app is made active.

## Release statuses

| Status | Published | Installable |
|---|---|---|
| `draft` | no — left out of the built catalog | no |
| `published` | yes | yes; the newest is what `install` and `update` pick |
| `deprecated` | yes | only when named exactly, `app@1.2.3` |
| `revoked` | yes | no, and an installed copy refuses to start |

Published versions are immutable. To withdraw one, mark it `revoked` with a
`revokedReason`; never delete it or change its bundle. `build -previous`
enforces this.

## Publishing a release

1. Hub apps never carry model weights. The unit names its model as an
   `ollama:` source pinned with `sha256`, and is built without `--seal`;
   `nexus hub install` refuses a bundle that includes weights and asks the
   user to `ollama pull` the model when it is missing. Build the unit and
   the bundle with the release `nexus` binary and the reviewed runtime
   package:

   ```sh
   ollama pull granite3.1-dense:2b
   nexus build examples/hub/log-inspector
   nexus runtime import llama-b5688-linux-amd64.runtime.tar.gz
   nexus bundle log-inspector:0.1.0 --target linux/amd64 \
     --runtime 'llama.cpp/b5688/linux/amd64/<payload digest>' \
     --nexus dist/nexus-linux-amd64 -o log-inspector-0.1.0-linux-amd64.tar.gz
   ```

2. Run the acceptance suite on the release target and keep the saved
   record:

   ```sh
   nexus eval examples/hub/log-inspector --backend llama.cpp/server --device cpu
   ```

3. Measure the bundle and copy the result into the release's `model` and
   target:

   ```sh
   go run ./scripts/hub-catalog measure log-inspector-0.1.0-linux-amd64.tar.gz
   ```

   After a real first run on the target, compare `requiredDiskBytes` with
   `du -sb` of the installed app directory, and set `recommendedRamBytes`
   from the measured peak memory with headroom.

4. Upload the bundle as a release asset, set `bundleUrl`, `published` and
   `status: published`, then build, check against the live catalog, and
   sign:

   ```sh
   go run ./scripts/hub-catalog validate hub/apps
   go run ./scripts/hub-catalog build -apps hub/apps -o dist/hub/catalog.v1.json \
     -previous live/catalog.v1.json
   go run ./scripts/hub-catalog sign -key-env HUB_SIGNING_KEY dist/hub/catalog.v1.json
   ```

5. Copy `catalog.v1.json` and `catalog.v1.json.sig` into the website repo's
   `hub/` folder and run `python3 _build/build.py` there. It generates
   `/hub`, a page per app and a page per release from the same file, and
   adds the Hub links to the navigation, home and downloads pages. With no
   catalog in `hub/`, none of these exist. `deploy.sh` uploads the
   signature before the catalog, then the pages.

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
