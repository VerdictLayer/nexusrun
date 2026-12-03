# Offline chat smoke-test fixture

A minimal chat agent for testing deployment bundles. It uses Qwen 2.5 1.5B
from Ollama, pinned by digest. Pull it first:

```sh
ollama pull qwen2.5:1.5b
```

Then follow `docs/RUNTIME_PACKAGES.md`. NexusRun refuses to run it
if the model is missing or its weights differ from the pinned digest.

The fixture's targets are declared in `nexus.yaml`. Publish a bundle for a
target after the documented clean-host test passes on that OS and hardware.
