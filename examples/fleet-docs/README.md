# Store procedures (Fleet documents example)

A documents unit for Fleet: it ships a store chain's procedures in its own
signed release and answers staff questions from them on every enrolled
computer, quoting the file and page or lines each answer comes from.

```yaml
capabilities: [documents]
documents:
  sources: [docs/]
```

Everything under `docs/` (PDF, Markdown and text) travels in the release.
Each host indexes the text when it tests the release, runs
`evals/suite.yaml` against those same documents, and activates the release
only if every case passes. `nexus fleet run` and `nexus fleet serve` then
answer from them. See [Answer from documents](../../docs/FLEET.md#answer-from-documents).

The documents and tests are synthetic. The suite travels inside the
published unit, so keep anything private out of it.

Try it on this computer first:

```sh
nexus install examples/fleet-docs   # gets the model and runs the suite
```
