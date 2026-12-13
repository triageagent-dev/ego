# Online evaluation

- **Status**: Phases 1 and 2 implemented (2026-10-04); phase 3 belongs to the consumer, phase 4 open
- **Scope**: ego (`serve`). Consumers of the webhook live in their own repos.

A one-off run scores traces only when someone uploads them. Online evaluation adds a continuous loop over the
traces ego already ingests:
**sample → score → detect → notify**. It stays producer-agnostic: call kinds
come from `gen_ai.agent.name` (else the trace root span name), the tenant from
`--usage-tenant-attr`, and nothing in the code names a producer.

## 1. Sampling

The unit is a completed session (`SessionStore.completeSession`, 30 s of quiet). For a sender that declares a thread
(`ego.thread`, an always-on agent) it is instead a closed segment: a run of whole traces of that thread, closed for good
when the thread's next trace arrives after `--segment-idle` of quiet, past `--segment-max-spans` or
`--segment-max-age`, or from the sweep once the thread has stopped (`SessionStore.closeSegmentLocked`). The 30 s
quiet state is then only what the UI shows, and scoring follows the end of the thread's activity by up to `--segment-idle`. For a segment n >= 2 the
judge prompts start with the last user prompt and final answer of segment n-1, fenced as an earlier part of the same
thread. A hook hands each one to the sampler, which reads its features from the spans:

- **kind**: the call kind with the most tokens in the session (same rule as
  the usage ledger), **tenant**, **service**, `service.version`, **model**;
- error spans, total tokens, span-window latency;
- a **fingerprint**: hash of kind, the start of the first call's user message
  (normalised, not the system prompt) and the tool-call name sequence.

A session is scored only when a profile matches its kind (section 2). Then:

1. **Interest reasons** put it in the boost lane:
   - `error`: it has error spans;
   - `outlier`: tokens or latency above the kind's rolling mean + 3σ (log scale);
   - `change`: a `service.version` or model not seen for this kind in the last
     24h starts a burst. The next `afterChangeSessions` sessions of the kind are
     boosted, because quality shifts happen at changes.
2. **Not worth judging**: a session with no tool calls whose first user message
   (leading `[...]` note lines such as a timestamp or screen context are
   ignored) is at most `sampling.trivial.maxUserChars` (40) and whose last reply
   is at most `maxReplyChars` (100) is skipped, counted as `trivial` in
   `/api/online/status`. A greeting or goodbye costs judge tokens and teaches
   nothing, and it is skipped before the rate buckets, so it neither uses a
   kind's allowance nor moves its baselines. A session whose text cannot be read
   is never skipped this way, and neither is one with error spans. `"trivial": {"disabled": true}` turns it off.
3. **Dedup**: a fingerprint already scored for the same tenant inside
   `dedupWindow`, in a session without an interest reason, is skipped. Novelty is not a boost reason: a producer whose
   prompts carry event text makes almost every session novel.
4. **Rate**: two token buckets per (tenant, kind). The base lane takes
   `perKindPerHour`, the boost lane `boostPerKindPerHour`. Rare kinds are not
   crowded out by frequent ones. A rate below one an hour works: 0.25 scores a
   session every four hours.
5. **Budget**: a daily cap on judge tokens (Gemini, metered from the response's
   usage metadata) and on Jev calls (one per scored invocation). The scheduler
   reserves an estimate before scoring (an EWMA of the profile's actual cost)
   and books the actual cost after: for the decision model, every request sent,
   retries included, whatever became of the metrics. When the cap is reached, scoring stops until
   00:00 UTC and the skip reason is `budget`. A profile that uses a judge family
   whose cap is 0 is a config error. Vertex managed-eval metrics are refused,
   because the budget cannot meter them, and so are metrics that need a golden
   eval set. One sender's sessions use at most `senderShare` of each cap (0 to 1):
   by default all of it while only one sender has sent in the last week, and half
   once several have, so no sender can use up the day for the others. `1` turns the
   share off. Today's spend per sender is restored after a restart. A sender keeps
   at most `sampling.maxPairsPerSender` (default 1024) (tenant, kind) pairs in the sampler, each with its own hourly
   allowance; a new pair past that is skipped as `too_many_pairs`, and a pair idle
   for two days is forgotten. A reservation is at least the size of what is judged
   (the scored turns' user text, answer and context documents, about 4 bytes a
   token) for each judge call, so one large session cannot pass the cap on the
   mean of small ones.

Every decision is counted by reason and shown at `GET /api/online/status`.

## 2. Scoring

Profiles map a kind to evaluators. They live in a JSON file (`--online-config`,
a ConfigMap rendered from Helm values):

```json
{
  "budget": {"judgeTokensPerDay": 2000000, "jevCallsPerDay": 1000},
  "sampling": {"perKindPerHour": 6, "boostPerKindPerHour": 6,
               "afterChangeSessions": 20, "dedupWindow": "6h",
               "trivial": {"maxUserChars": 40, "maxReplyChars": 100}},
  "profiles": [
    {"kind": "rca", "maxInvocations": 3,
     "evaluators": [{"name": "jev_grounded"}, {"name": "hallucinations_v1", "numSamples": 1}]}
  ],
  "detector": {"window": "6h", "baseline": "168h", "minSamples": 12, "minDrop": 0.1},
  "sinks": [{"type": "discord", "urlFile": "/var/run/secrets/ego/discord/DISCORD_WEBHOOK_URL"},
            {"type": "webhook", "url": "http://…", "bearerTokenFile": "/var/run/…/token"}]
}
```

- Evaluators use the `POST /api/evaluate` evaluator shape. Live traffic has no golden set, so the ones that run
  are the Gemini judges `hallucinations_v1`, `rubric_based_final_response_quality_v1` and
  `rubric_based_tool_use_quality_v1` (both need `rubrics`), and Jev: the `jev_*` questions and `jev_custom` (needs
  `questions`). A name that is none of these, a metric that needs a reference, and a Vertex-managed metric, which
  the budget cannot meter, are refused when the profile is loaded or saved. `numSamples` is new and defaults to 1
  here, since one judge sample per invocation is the cost lever (the upload path keeps 5). For `hallucinations_v1`, `maxToolOutputChars` (default 6000) and `maxToolOutputsTotal`
  (default 24000) set how many bytes of one tool result, and of all a turn's results, the judge is shown; raise them for
  agents that read files, or the later results are marked omitted and claims resting on them read as unsupported.
- `maxInvocations` scores only the last N invocations of a long session.
- A profile may also match `service` or `tenant`; the most specific match wins. Its `kind` may be a glob
  (`*-spot` covers every spot, whatever it is called); a profile that names the kind exactly beats a glob.
- `perHour` gives a profile its own base rate per (tenant, kind); 0 takes `sampling.perKindPerHour`.
- **Jobs in the settings page.** The profiles and `sampling.perKindPerHour` can be edited at runtime: settings (account
  menu), "scoring jobs". An admin adds, changes and removes jobs there, picks a saved rubric set for a rubric metric
  and sees the kinds that sent sessions with no job to score them. Saving checks the jobs like a config file and
  applies them from the next session, with no restart; they are kept in the archive and win over the file's profiles
  until "Use the server's configuration" drops them. `GET /api/online/jobs` reads, `PUT` replaces (admin only),
  `DELETE` goes back to the file. Budgets, the detector, findings and sinks stay in the file.
- Production traffic has no golden answers, so profiles use reference-free
  metrics.

**Redaction.** Trace text goes to a judge model, the decision service (`jev_*`) and Vertex's managed evaluation, and it
holds whatever the agent's users typed and its tools returned. Before it leaves, credentials (GitHub, ego and common
provider keys, JWTs, `Authorization` values, PEM private keys, `password=` style values) and email addresses are
replaced with `[REDACTED]`. It is on unless the config says `"redact": {"enabled": false}`; `"emails": false` keeps
addresses, and `"patterns": ["ACME-[0-9]{6}"]` adds expressions of your own (Go syntax). The stored traces are not
changed, only what is sent out.

Each score is a row of `online_scores` (session, trace, time, tenant, kind,
service, version, model, metric, score, status, evaluator kind, judge model,
sample reason). The results also go into Run History: one run per (kind, UTC
hour), named `online · <kind> · <hour>`, so the existing run views and
drill-down work unchanged. The run finishes when its hour closes.

**A cut input is not judged.** `hallucinations_v1`, `rubric_based_final_response_quality_v1` and `jev_grounded`
check an answer against what the model was given. Over a part of that input they read every fact from the missing
part as made up, so a turn whose input the trace does not hold in full is `SKIPPED` for them, with the reason, and
counts as neither a pass nor a failure. A turn is cut when a span of it carries `ego.input.truncated` = true, or,
for a turn with no tool calls, when the model reports more input tokens than the trace holds bytes of input (calls
of 2,000 tokens or fewer are not guessed; the turns of a voice conversation built from single-sided spans are not
checked, since audio counts as input and the trace holds its transcript). A sender that clips what it records
should set the attribute. The other metrics still rate the turn. When every metric of a profile needs the whole
input and no turn it would score has it, the session is not sampled at all (skip reason `cut_input`), so it takes
nothing from the rate or the daily cap.

**Context documents.** A sender whose prompts are too long for the model span puts them on a retrieval span under
the call: `ego.evidence.documents`, a JSON array of `{"id","content"}` in one attribute (an SDK limits how many
attributes a span may have, often 128), or OpenInference's `retrieval.documents.N.document.{id,content}` on a
`RETRIEVER` span. The three grounding judges are given the documents as evidence, all of them in one call; a turn
with more than 400,000 bytes of them counts as cut. With a session archive the documents are taken off the span as
it arrives and kept beside the session, each text once (gzip, keyed by its hash), at most 8 MB a session; they are
not part of the live view or of the stored spans. A session that online evaluation decides not to score loses them,
and a turn whose documents are gone counts as cut.

**A daily cap.** A profile's `perDay` caps how many sessions of each (tenant, kind) it scores in a UTC day, both
lanes counted (skip reason `daily_cap`); 0 sets no cap.

## 3. Detection

Every 10 minutes, for each (tenant, kind, metric):

- **baseline** = scores in `[now − baseline, now − window)`;
  **current** = scores in `[now − window, now]`;
- a series with fewer than `minSamples` scores in the window is tested on its newest `minSamples` scores instead, no
  older than `detector.maxWindow` (default half the baseline), with everything before them as its baseline;
- a regression needs both sides to have at least `minSamples`, a drop of the
  mean of at least `minDrop`, and `drop > 2.5 × SE` (Welch standard error).
  One bad score never alerts;
- **attribution**: a `service.version` or model that has at least half of the
  current samples and under 10% of the baseline is named as the suspected change.

Alerts have a lifecycle in `online_alerts`: **open → updated → resolved**.
They update when the drop grows by another `minDrop` and resolve after two
checks in a row with the drop under `minDrop / 2`. Hysteresis keeps them from
flapping.

## 4. Notifications

- **Discord** (general): open, update and resolve. Each message has the metric,
  kind and tenant, baseline → current with n, the suspected change, and links
  to the three worst sessions.
- **Webhook** (generic JSON, optional bearer token read from a file on every
  send, so a projected Kubernetes token rotates): same events as
  `{"type": "ego.quality.v1", "status": "open|updated|resolved", …}`.
  An agent can consume it as input to its own self-tuning loop. ego
  knows nothing about the consumer.
- **Event** (generic event-ingest body, same bearer token handling):
  `{"type": "EvalQualityDegraded|EvalQualityRecovered", "severity":
  "warning|info", "source": "<kind>/<metric>", "tenant", "message", "raw":
  <webhook body>}`. Point it at a receiver that already takes this shape;
  degraded and recovered on the same source open and close one record there.
- **Daily digest** to Discord at 08:00 UTC: per kind, mean score with a 24h
  delta, sessions scored, judge spend against the cap, and open alerts.

## 5. API and UI

- `GET /api/online/status`: config summary, queue, budget used today, and
  decisions by reason. A role limited to some tenants gets it narrowed: its
  tenants' spend and open alerts, no queue and no decision counts.
- `GET /api/online/series?hours=N`: hourly (tenant, kind, metric) mean and n.
- `GET /api/online/alerts?state=open|all`.
- `GET /api/online/quality?kind=&hours=N` (default 24), `GET /api/online/alerts/{id}/explain` and
  `GET /api/online/sessions/{id}/explain`: the data behind the MCP tools `get_quality`,
  `explain_regression` and `explain_session` (`docs/rsi.md`).
- A **Quality** view in the sidebar shows the trend per kind and metric, the
  alerts, and the budget gauge, then the findings, the corrections and the judge agreement of `docs/rsi.md`.
- **Labels.** A person can agree or disagree with a judge's score (`POST /api/online/labels`, the buttons on an
  expanded session card, the `label_session` MCP tool). Agreement per metric over seven days is in
  `/api/online/status` and the daily digest; a metric whose judge people mostly disagree with writes no findings,
  and labelled sessions are re-scored every `findings.recalibrateEvery` to report judge drift. See
  `docs/rsi.md`, section 4.

- **Golden set.** A labelled session is kept as a case; an agent replays the cases under a new version with the span
  attribute `ego.golden_case`, and ego scores each replay against its case, outside the live series. `GET
  /api/online/golden`, `/api/online/golden/results`; tools `get_golden_cases`, `get_golden_results`,
  `add_golden_case`, `remove_golden_case`. See `docs/golden.md`.

These need `--session-db`. Without it, they return 503 and the loop does not
start.

## Phases

1. Hook, features, sampler, budget, worker, `online_scores`, hourly runs,
   status and series endpoints, Helm values.
2. Detector, `online_alerts`, Discord and webhook sinks, digest, alerts
   endpoint, Quality view.
3. Consumer side: an agent reads quality alerts as input to its self-tuning
   loop. The diagnosis, correction and verification half lives in this repo now:
   see `docs/rsi.md` (findings, corrections, labels and the skill are implemented).
4. Judge cascade (1 sample, then 5 when the score is borderline). The calibration
   anchor set (labelled sessions re-scored for judge drift) and label agreement
   as a measure of the judge moved to `docs/rsi.md`, section 4.
