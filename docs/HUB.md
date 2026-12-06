# NexusRun Hub

The Hub lists ready-made AI apps that run on your own computer. Each app is a
NexusRun unit source: its `nexus.yaml`, prompt, form, sample and acceptance
tests, a few kilobytes signed by NexusRun and the same files on every
computer. Apps never include model weights. An app pins its model by digest,
and NexusRun downloads it from Hugging Face into its own model store, or reads
it from [Ollama](https://ollama.com) when that is where the app's model comes
from. You need no account and no cloud API. Browse the apps at
[nexusrun.dev/hub](https://nexusrun.dev/hub).

## In Studio

`nexus studio` opens on **Home** the first time. From there:

1. **Hub** lists the apps, with search, categories and a "Runs on this
   computer" filter. An app's page shows what it is for, its limits, its
   model, download size, memory, permissions, the publisher's test results
   and a real run.
2. **Install** shows a plan before anything is downloaded: each download with
   its size and origin, the free space, where files go, what stays on this
   computer, and the acceptance tests that must pass. Nothing starts until
   you confirm.
3. The install downloads the app, checks it against the signed catalog,
   installs the inference engine if this computer has none, downloads and
   verifies the model, runs the acceptance tests here, and makes the app
   active only if they pass. You can stop it at any step.
4. **My Apps** opens the app as a form: paste text or choose a file, or try
   the sample. The answer shows how it ran (engine, model, speed) and checks
   every `line N:` it cites against your input. Copy the answer, or save it to
   your Downloads folder.

From **My Apps** you can also run an app's tests again, update it, go back to
the version it replaced, remove it, or install an app from a source archive
you copied to the computer. **Workflows** is the canvas editor described in
[STUDIO.md](STUDIO.md); anyone who already has workflows lands there.

## On the command line

```sh
nexus hub search log
nexus hub info nexusrun/log-inspector
nexus hub install nexusrun/log-inspector
nexus hub test nexusrun/log-inspector
nexus hub run nexusrun/log-inspector -- --input ./app.log
journalctl -n 200 | nexus hub run nexusrun/log-inspector -- --input -
```

| Command | What it does |
|---|---|
| `nexus hub search [text] [--category c]` | Lists apps, and whether each app's model is already on this computer |
| `nexus hub info <app>` | Shows the model, memory, permissions, license, test results, gate and releases |
| `nexus hub install <app>[@version] [--yes]` | Downloads, checks and unpacks the app's source; gets the inference engine and model if needed (after asking, or with `--yes`); runs the acceptance tests and activates the version only if its gate passes |
| `nexus hub test <app> [-- flags]` | Runs the app's acceptance tests on this computer (`nexus eval`) |
| `nexus hub run <app> [-- flags]` | Runs the installed app; flags after `--` go to `nexus run` |
| `nexus hub list` | Lists installed apps |
| `nexus hub update <app>` | Installs the newest published release, if newer |
| `nexus hub rollback <app>` | Makes the version the last install replaced active again |
| `nexus hub remove <app>` | Deletes the app's files |

`--catalog URL|FILE` reads a different catalog, and `--offline` uses only the
catalog already checked on this computer. `search`, `info` and `list`
accept `--json`.

## What is checked

Before anything is unpacked:

- the catalog's Ed25519 signature, against a key built into NexusRun;
- that the catalog is not older than one this computer has already seen;
- the source archive's exact size and SHA-256 against the catalog;
- that the unit's name, version and pinned model match the catalog entry,
  that it uses no tools, MCP servers or secrets, and that its form
  (`app-ui.yaml`) is valid;
- the model file's size and SHA-256. A Hugging Face model is also pinned to
  a repository commit; an Ollama model must be in Ollama's store with the
  pinned digest.

Archives may contain only regular files and folders.

## Tested here before it is active

Each app carries acceptance tests, and each release declares a gate: how
many cases must pass, and which cases must pass regardless. Studio and
`nexus hub install` run the tests on this computer, with the engine and model the app will use, before
making a new version active. If the gate is not met, the new version is not
activated, the cases that failed are listed, and the version you had stays
active. The result is kept with the installed version, and the app's page
shows it.

The publisher's own results, on the hardware named in the catalog, are shown
before you install. They describe that computer; the run on yours is what
decides.

## Versions, rollback and removal

Installed apps live in `~/.nexusrun/hub/apps/<publisher>/<app>/<version>/`.
An update installs and tests the new version beside the current one and
switches only when it passes. The version it replaced is kept, so
`nexus hub rollback` (or **Go back** in My Apps) restores it; older versions
are deleted. NexusRun records a digest of every installed file and checks it
whenever an app opens, so a changed file is reported instead of run;
installing the same version again repairs it.

`remove` deletes the app's own folders. Files you gave the app are never
touched, and its model stays in the model store, where other apps and
workflows can use it.

## Running without a network connection

Once an app is installed, nothing it runs needs a network connection: the
engine, model and app are on this computer, and Studio opens the app using
the catalog it last verified.

To install on a computer without internet access, copy the app's source
archive to it, with the model already in its NexusRun store (or Ollama). In
Studio, use **My Apps → Install from a file…**; it needs a catalog this
computer has verified before, and accepts only an archive whose digest that
catalog lists. On the command line, also copy `catalog.v3.json` and
`catalog.v3.json.sig` from [nexusrun.dev/hub](https://nexusrun.dev/hub) and
run:

```sh
nexus hub install nexusrun/log-inspector --from ./log-inspector.tar.gz --catalog ./catalog.v3.json
```

A revoked release does not run. A computer learns that a release was
withdrawn when it next reads a newer catalog.

## Feeding an app a log or file

`--input FILE` (or `-` for standard input) attaches a text file. NexusRun
numbers its lines, replaces obvious passwords, tokens and keys with
`[REDACTED]`, keeps the last 8 KiB when the file is larger
(`--input-max-bytes` changes this), and refuses empty and binary files.
After the answer it checks every `line N: quote` against the file and
reports any quote that is not on the line it names. Studio's form does the
same. See [REFERENCE.md](REFERENCE.md#nexus-run-refdir).

## Build it yourself

An installed app is an ordinary unit folder, so everything that works on
your own units works on it:

```sh
nexus eval ~/.nexusrun/hub/apps/nexusrun/log-inspector/0.2.0
nexus build ~/.nexusrun/hub/apps/nexusrun/log-inspector/0.2.0
```

Each release page on [nexusrun.dev/hub](https://nexusrun.dev/hub) also links
the source archive and its SHA-256, so you can download, check and unpack it
yourself, and change it into an app of your own. The form file is described
in [REFERENCE.md](REFERENCE.md#app-uiyaml).

## Troubleshooting

| Message | What to do |
|---|---|
| `the acceptance tests did not pass on this computer` | The listed cases failed with this computer's engine and model. The previous version, if any, is still active. |
| `required case … did not pass` | A case the release requires, usually about safety or honesty, failed, so the version was not activated. |
| `which is not on this computer; download it first with: ollama pull …` | The app's model comes from Ollama. Run the command shown, then install again. |
| `has weights sha256:…, but the unit was built and tested with sha256:…` | The model on this computer is a different file from the one the app was tested with. |
| `the model needs … and … is free` | Free some space where NexusRun keeps its files, or set `NEXUSRUN_HOME` to a larger disk. |
| `the catalog signature does not match its contents` or `is not signed by a key this build trusts` | The catalog was altered or did not come from NexusRun. Download it again from nexusrun.dev. |
| `older than the … already verified on this computer` | You were served an old catalog. Fetch the current one. |
| `has digest …, the signed catalog says …` | The archive is damaged or is not this release. Download it again. |
| `That file is not the source of any release in the verified catalog` | The file is not a Hub app source, is incomplete, or belongs to a release newer than this computer's catalog. Open the Hub once while online. |
| `has files that differ from the verified release` or `is missing files` | An installed file was changed or deleted. Install the same version again to repair it. |
| `is revoked` | The publisher withdrew this release. Update the app. |
| `another Hub install, update or removal is in progress` | Wait for the other one to finish. |
| `--input …: input is empty` or `looks like a binary file` | Pass a text file with content. |
