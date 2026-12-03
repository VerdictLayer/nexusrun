# NexusRun Hub

The Hub lists ready-to-run AI applications. Each one is a small bundle with
an agent, a pinned llama.cpp inference engine and a launcher. Bundles never
include model weights: you pull the app's model with
[Ollama](https://ollama.com), and NexusRun runs it from Ollama's store
without copying it. You need no account and no cloud API. Browse the apps
at [nexusrun.dev/hub](https://nexusrun.dev/hub).

Bundles are built for Linux x86-64 on CPU.

## First, pull the model

Every app page names its model and the command to get it, for example:

```sh
ollama pull granite3.1-dense:2b
```

The app is pinned to the exact weights it was tested with. If the model is
missing, or Ollama holds different weights under the same name, NexusRun
refuses to install or run the app and says why. Ollama does not need to be
running; NexusRun reads the model from its store.

## Run an app without installing NexusRun

Every app page lists its bundle and SHA-256. Pull the model, then download
the bundle, check it, unpack it and run its launcher:

```sh
ollama pull granite3.1-dense:2b
curl -LO https://github.com/verdictlayer/nexusrun/releases/download/<release>/<bundle>.tar.gz
echo "<sha256>  <bundle>.tar.gz" | sha256sum -c
mkdir log-inspector
tar -xzf <bundle>.tar.gz -C log-inspector
./log-inspector/run --input /var/log/syslog
```

The launcher needs no root access and does not change PATH or system files.
It keeps what it stores, including run history, in `state/` inside that
folder.
It accepts the flags of `nexus run`.

## Install with the NexusRun CLI

```sh
ollama pull granite3.1-dense:2b
nexus hub search log
nexus hub info nexusrun/log-inspector
nexus hub install nexusrun/log-inspector
nexus hub run nexusrun/log-inspector -- --input ./app.log
journalctl -n 200 | nexus hub run nexusrun/log-inspector -- --input -
```

| Command | What it does |
|---|---|
| `nexus hub search [text] [--category c]` | Lists apps, and whether a bundle exists for this computer |
| `nexus hub info <app>` | Shows requirements, permissions, model, license and releases |
| `nexus hub install <app>[@version]` | Downloads, checks and activates a bundle |
| `nexus hub run <app> [-- flags]` | Starts the installed app; flags after `--` go to its `nexus run` |
| `nexus hub list` | Lists installed apps |
| `nexus hub update <app>` | Installs the newest published release, if newer |
| `nexus hub remove <app>` | Deletes the app's files and its run history |

`--catalog URL|FILE` reads a different catalog, and `--offline` uses only the
catalog already checked on this computer. `search`, `info` and `list`
accept `--json`.

Before anything is unpacked, `install` checks:

- that Ollama on this computer holds the app's model with the pinned digest;
- the catalog's Ed25519 signature, against a key built into NexusRun;
- that the catalog is not older than one this computer has already seen;
- the bundle's exact size and SHA-256 against the catalog;
- that the bundle's agent, model, runtime and platform match the catalog
  entry, and that it carries no model weights;
- the hash of every runtime file.

Archives may contain only regular files and folders inside the bundle. The
app becomes active only after all of this passes; a failed or interrupted
install leaves the version you had. Installing the same version again does
nothing, and a version whose bundle has changed since you installed it is
refused.

`install` also shows the app's download size, disk and memory needs, its
model, and permissions. An app that asks for network access, storage access or secrets
installs only with `--yes`.

Installed apps live in `~/.nexusrun/hub/apps/<publisher>/<app>/<version>/`.
`update` switches to the new version only after it is installed and checked,
then deletes the old one. `remove` deletes only the app's own folder; the
files you passed to it and the model in Ollama are never touched.

## Running without a network connection

Once the model is pulled and the app installed, nothing the app runs needs a
network connection: the engine is reached on loopback inside the computer.
`nexus hub install --from ./<bundle>.tar.gz --catalog ./catalog.v1.json`
installs a bundle you already downloaded, with `catalog.v1.json` and
`catalog.v1.json.sig` from [nexusrun.dev/hub](https://nexusrun.dev/hub)
beside it.

`nexus hub run` refuses to start a release that the catalog on the computer
marks as revoked. A computer learns that a release was withdrawn when it
next reads a newer catalog.

## Feeding an app a log or file

`--input FILE` (or `-` for standard input) attaches a text file. NexusRun
numbers its lines, replaces obvious passwords, tokens and keys with
`[REDACTED]`, keeps the last 8 KiB when the file is larger
(`--input-max-bytes` changes this), and refuses empty and binary files.
After the answer it checks every `line N: quote` against the file and
reports any quote that is not on the line it names. See
[REFERENCE.md](REFERENCE.md#nexus-run-refdir).

## Troubleshooting

| Message | What to do |
|---|---|
| `which is not on this computer; download it first with: ollama pull …` | Run the `ollama pull` command shown, then install again. |
| `has weights sha256:…, but the unit was built and tested with sha256:…` | Ollama holds a different version of the model under the same name. The app runs only with the weights it was tested with. |
| `has no bundle for linux/arm64/cpu` (or another platform) | Bundles exist only for the platforms listed on the app page. |
| `this CPU lacks …` | The bundle's engine needs CPU features this computer does not have. |
| `not enough disk space` | Free the space shown, or set `NEXUSRUN_HOME` to a disk with room. |
| `the catalog signature does not match its contents` or `is not signed by a key this build trusts` | The catalog was altered or did not come from NexusRun. Download it again from nexusrun.dev. |
| `older than the … already verified on this computer` | You were served an old catalog. Fetch the current one. |
| `has digest …, the signed catalog says …` | The bundle is damaged or is not this release. Download it again. |
| `is revoked` | The publisher withdrew this release. Run `nexus hub update <app>`. |
| `another Hub install, update or removal is in progress` | Wait for the other command to finish. |
| `Illegal instruction` or `GLIBC… not found` when running | The computer does not meet the bundle's CPU or system library baseline. |
| `--input …: input is empty` or `looks like a binary file` | Pass a text file with content. |
