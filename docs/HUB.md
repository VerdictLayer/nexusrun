# NexusRun Hub

The Hub lists ready-made AI apps. Each app is a NexusRun unit source: its
`nexus.yaml`, prompt, sample and acceptance tests, a few kilobytes signed
by NexusRun and the same files on every computer. Apps never include model
weights: you pull the app's model with [Ollama](https://ollama.com), and
NexusRun runs it from Ollama's store without copying it. You need no
account and no cloud API. Browse the apps at
[nexusrun.dev/hub](https://nexusrun.dev/hub).

## First, pull the model

Every app page names its model and the command to get it, for example:

```sh
ollama pull granite3.1-dense:2b
```

The app is pinned to the exact weights it was tested with. If the model is
missing, or Ollama holds different weights under the same name, NexusRun
refuses to install or run the app and says why. Ollama does not need to be
running; NexusRun reads the model from its store.

## Install, test and run

```sh
ollama pull granite3.1-dense:2b
nexus hub search log
nexus hub info nexusrun/log-inspector
nexus hub install nexusrun/log-inspector
nexus hub test nexusrun/log-inspector
nexus hub run nexusrun/log-inspector -- --input ./app.log
journalctl -n 200 | nexus hub run nexusrun/log-inspector -- --input -
```

| Command | What it does |
|---|---|
| `nexus hub search [text] [--category c]` | Lists apps, and whether each app's model is already in Ollama |
| `nexus hub info <app>` | Shows the model, memory, permissions, license, test results and releases |
| `nexus hub install <app>[@version]` | Downloads, checks and unpacks the app's source |
| `nexus hub test <app> [-- flags]` | Runs the app's acceptance tests on this computer (`nexus eval`) |
| `nexus hub run <app> [-- flags]` | Runs the installed app; flags after `--` go to `nexus run` |
| `nexus hub list` | Lists installed apps |
| `nexus hub update <app>` | Installs the newest published release, if newer |
| `nexus hub remove <app>` | Deletes the app's files |

`--catalog URL|FILE` reads a different catalog, and `--offline` uses only the
catalog already checked on this computer. `search`, `info` and `list`
accept `--json`.

Before anything is unpacked, `install` checks:

- that Ollama on this computer holds the app's model with the pinned digest;
- the catalog's Ed25519 signature, against a key built into NexusRun;
- that the catalog is not older than one this computer has already seen;
- the source archive's exact size and SHA-256 against the catalog;
- that the unit's name, version and pinned model match the catalog entry,
  and that it uses no tools, MCP servers or secrets.

Archives may contain only regular files and folders. The app becomes active
only after all of this passes; a failed or interrupted install leaves the
version you had. Installing the same version again does nothing, and a
version whose source has changed since you installed it is refused.

`install` also shows the app's model and size, recommended memory, and
permissions, and warns when the computer has less memory than recommended.

Installed apps live in `~/.nexusrun/hub/apps/<publisher>/<app>/<version>/`.
`update` switches to the new version only after it is installed and checked,
then deletes the old one. `remove` deletes only the app's own folder; the
files you passed to it and the model in Ollama are never touched.

## Build it yourself

An installed app is an ordinary unit folder, so everything that works on
your own units works on it:

```sh
nexus build ~/.nexusrun/hub/apps/nexusrun/log-inspector/0.1.0
nexus eval ~/.nexusrun/hub/apps/nexusrun/log-inspector/0.1.0
```

Each release page on [nexusrun.dev/hub](https://nexusrun.dev/hub) also links
the source archive and its SHA-256, so you can download, check and unpack it
yourself, copy it, and change it into an app of your own.

## Running without a network connection

Once the model is pulled and the app installed, nothing the app runs needs a
network connection.
`nexus hub install nexusrun/log-inspector --from ./<app>.tar.gz --catalog ./catalog.v2.json`
installs a source archive you already downloaded, with `catalog.v2.json` and
`catalog.v2.json.sig` from [nexusrun.dev/hub](https://nexusrun.dev/hub)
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
| `the catalog signature does not match its contents` or `is not signed by a key this build trusts` | The catalog was altered or did not come from NexusRun. Download it again from nexusrun.dev. |
| `older than the … already verified on this computer` | You were served an old catalog. Fetch the current one. |
| `has digest …, the signed catalog says …` | The archive is damaged or is not this release. Download it again. |
| `is revoked` | The publisher withdrew this release. Run `nexus hub update <app>`. |
| `was installed by an older NexusRun; install it again` | Run the `nexus hub install` command shown. |
| `another Hub install, update or removal is in progress` | Wait for the other command to finish. |
| `--input …: input is empty` or `looks like a binary file` | Pass a text file with content. |
