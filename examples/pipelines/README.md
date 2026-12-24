# Pipeline examples

Definitions for `spawn pipeline validate | graph | launch`:

| file | shows |
|---|---|
| `ml-training.json` | S3 handoff into and out of a 4-instance EFA stage |
| `fanout-fanin.json` | one stage fanned out to three, then gathered by one |
| `streaming-demo.json` | TCP streaming between stages (see `../streaming/README.md`) |
| `video-streaming.json` | a streaming chain ending in an S3 output |

## Where S3 data goes

A stage's `data_output` (`"mode": "s3"`) uploads the files its `paths` match
after the command succeeds. A downstream stage's `data_input` downloads them
into its `dest_path` before its command starts.

**A file keeps its path relative to the directory part of the pattern that
matched it.** The directory part is everything before the first path segment
containing `*`, `?` or `[`. For a pattern with none (a single file), it is the
file's directory. Absolute and relative patterns behave the same way.

| `data_output` path | file on the source instance | arrives as |
|---|---|---|
| `/data/processed/*` | `/data/processed/a.csv` | `<dest_path>/a.csv` |
| `/data/*/part.csv` | `/data/2026/part.csv` | `<dest_path>/2026/part.csv` |
| `/logs/training.log` | `/logs/training.log` | `<dest_path>/training.log` |
| `out/*.csv` (relative to the stage's working directory) | `out/a.csv` | `<dest_path>/a.csv` |

So in `ml-training.json`, `preprocess` writes `/data/processed/a.csv` and `train`
receives it as `/data/input/a.csv`. Before #944, an absolute pattern kept the
whole path, and the file arrived as `/data/input/data/processed/a.csv`.

**A stage with `instance_count` > 1 namespaces its outputs by instance index.**
Every instance runs the same command and uploads the same paths. Each one's
files are kept under its index, starting at 0, and arrive downstream under it:

| source stage | arrives as |
|---|---|
| `instance_count: 1` | `<dest_path>/<file>` |
| `instance_count: 4` | `<dest_path>/0/<file>` … `<dest_path>/3/<file>` |

So `evaluate` in `ml-training.json` reads `train`'s first model as
`/models/0/best.h5`. Before #944, the four instances overwrote each other's
`best.h5` and the last upload won. A stage's own index is in
`$SPAWN_INSTANCE_INDEX`.

**`data_input.pattern`** selects files from the source stage. It is matched
against the same relative path, for a multi-instance source the part after
`<index>/`, so `"chunk-1-*"` or `"*.csv"`. It is never absolute: `validate`
rejects an absolute pattern, which could never match.

**Collisions fail the stage instead of overwriting.** This covers two paths of
one stage that map to the same name, and two `source_stages` that both deliver
a file to the same local path. Give such outputs distinct names, as the three
`process-chunk-N` stages in `fanout-fanin.json` do.

### S3 layout

Under the pipeline's `s3_bucket`, each run (#943) has its own prefix:

```
<s3_prefix>/runs/<run-id>/
  config/<pipeline_id>.json                      the definition the stages read
  stages/<stage>/output/<file>                   instance_count: 1
  stages/<stage>/output/<instance-index>/<file>  instance_count > 1
  stages/<stage>/<instance-index>/COMPLETE       written after the outputs upload
  stages/<stage>/<instance-index>/FAILED
```

## Collecting results

`spawn pipeline collect <pipeline-id>` downloads the latest run's stage
outputs, every `stages/<stage>/output/` above, into `--output-dir` (default
`./results`):

| in S3 | downloaded as |
|---|---|
| `stages/<stage>/output/<file>` | `<output-dir>/<stage>/<file>` |
| `stages/<stage>/output/<instance-index>/<file>` | `<output-dir>/<stage>/<instance-index>/<file>` |

The `COMPLETE` and `FAILED` markers and the stage config are not downloaded.
`--stage <stage>` collects one stage. `--run <run-id>` collects an earlier run
of the same `pipeline_id`; the run id is printed at launch and by `spawn
pipeline status`, which also lists the pipeline's other runs, and when a run
has no outputs, `collect` lists the runs it can find. An object whose key would
land outside `--output-dir` (a key containing `..`) is refused, and then
nothing is downloaded.

**`result_s3_bucket` and `result_s3_prefix` are deprecated and ignored.**
Nothing ever wrote to them, and the stage instances are not allowed to: their
instance profile is granted `s3_bucket/<s3_prefix>/*` only. `collect` used to
read them, so on every example that set them it reported "No results found"
(#989). To keep a pipeline's results in a particular bucket, make that its
`s3_bucket`. `validate` and `launch` warn when a definition still sets them.

## Notifications

Set `notification_email` to one address, as `ml-training.json` does, and the
orchestrator emails it when the run ends:

| the run ends | subject |
|---|---|
| every stage completed | `Spawn Pipeline: COMPLETED` |
| a stage failed (with `on_failure: continue`, once the others finish) | `Spawn Pipeline: FAILED` |
| it passed its deadline (every stage's timeout plus allowances) | `Spawn Pipeline: FAILED (deadline exceeded)` |
| setting up its security or placement groups failed | `Spawn Pipeline: FAILED (setup)` |
| its estimated cost passed `max_cost_usd` | `Spawn Pipeline: Budget Exceeded` |

A `spawn pipeline cancel` or `launch --replace` you ask for sends nothing.

The mail comes through Amazon SNS, from the pipeline's
`spawn-pipeline-<pipeline_id>` topic in the orchestrator's region. When a run
starts, the orchestrator subscribes the address to it, and AWS emails the
address a subscription confirmation. **SNS delivers nothing until the link in
that email is followed**, so a run that ends first is not reported to it. A
confirmed address stays subscribed for later runs of the same `pipeline_id`,
while the topic exists. `validate` refuses a value that is not one bare address (`Name <a@b.c>`, a
list), which SNS would refuse.
