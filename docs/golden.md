# The golden set

- **Status**: Implemented (2026-12-12)
- **Scope**: ego (`serve`, `mcp`). Builds on `docs/online-evaluation.md` and `docs/rsi.md`.

Online evaluation judges live sessions with no reference, and the correction loop verifies a change by the live mean
before and after it. Both rest on the judges, and neither answers the question a change raises: the same input,
answered again, better or worse? The golden set is the reference that was missing. It is made of the sessions people
checked, with no file to write, and it has three readers:

- **the judges**: a case is an anchor. Re-scored, it shows how far a judge has moved from what a person said;
- **the agent**: it replays the inputs of the cases under a new version, before or after it ships a change;
- **the verification of a correction**: the replay at the correction's version against the one before it.

ego still never runs an agent. The agent replays; ego keeps the cases, scores the replays and compares.

## 1. A case

A case is one session kept whole: its conversation (the newest 20 turns, with the context documents of each), the
scores a person stands behind (`truth`), every online score it had (`scores`), and the `service.version`, model and
profile that produced it. It is stored in `golden_cases` and does not depend on the trace: session retention, the
memory limit and the 90 days of online rows do not remove it. The replay scores of a version go after those
90 days, all together, and only once two later versions were replayed.

- **A label makes a case.** `label_session` (or the thumbs on a session card) on an online-scored session creates its
  case, or folds into the one it already is: an agreement or a given score sets the metric's truth, a disagreement
  with no score removes it. A case left with no truth is removed, however it was made.
- **By hand.** `add_golden_case` (`POST /api/online/golden` `{sessionId, note?}`) takes the session's scores as they
  are: the person stands behind them, and the case's source reads `manual` from then on, whatever made it first. `remove_golden_case` (`DELETE /api/online/golden/{id}`) deletes a case and the
  scores of its replays; the session and its labels stay.
- **good.** A case is good when no score of the session is below `findings.minScore`, counting for each metric the
  person's score where there is one and the judge's otherwise, and at least one is a person's: its conversation is then
  an answer to match. One agreed metric does not make a session with another failing score a reference. A case that is not good is a known failure: an anchor for the judges and an input to replay, not
  a reference.
- **Who.** A member or an admin, for the tenants the role may see. A sender's ingest token is refused, as for a
  label: the agent under evaluation does not choose its own references.
- **A session that grew.** When a chat is scored again over more turns and then labelled, its case is built again
  from the trace (same id): the conversation, the scores and the truth are of the longer session.
- **How many.** A (tenant, kind) keeps the `golden.maxCases` (default 200) cases updated last. A session longer than
  1 MiB of conversation is not made a case.
- A purge of a session or a tenant removes its cases, also when retention removed the session's trace before; a merge
  of tenants moves them.

`GET /api/online/golden?tenant=&kind=&limit=` lists the cases without their conversations.

## 2. Replay

`get_golden_cases` (`kind?`, `tenant?`, `limit?` default 20, `offset?`, `with_context?`; REST `GET /api/online/golden?replay=1`)
hands the agent each case as inputs: the user's message of every turn and, with `with_context`, the documents the turn
was given. The recorded answer is never returned. For a good case `reference_tools` names the tools the reference
called, in order. One answer carries about 8 MB of cases at most, so it may hold fewer than `limit`: go on with
`offset` until none come back.

The agent runs the turns through itself in a new session and puts the span attribute **`ego.golden_case`** =
`case_id` on a span of it (the root span of the turn is the natural place), under the `service.version` it is testing.
When that session completes, ego:

- finds the case, which must be of the sender's own tenant (another tenant's reads as unknown: `golden_unknown_case`
  in `/api/online/status`);
- scores turn n of the replay with the profile of the case's kind, and, for a good case, against turn n of the case:
  `tool_trajectory_avg_score` in order when the reference called tools, and `final_response_match_v2` when the profile
  has a Gemini judge;
- writes the scores to `golden_scores` and to a run of its own, `golden · <tenant> · <kind> · <version>` (approach
  `golden`), and nothing to the live series: a replay is not sampled, takes nothing from the hourly rate or the daily
  cap of its kind, and is in no mean, alert or finding. It is held to the judge budget and the sender's share, and a
  tenant gets at most three replays a UTC day for each case it may keep (`golden_daily_cap` beyond).

A session the live series scored before a span named the case (a slow turn ends its root span late) is scored as a
replay all the same, and keeps the live scores it had (`golden_on_live_session`): the attribute never removes a score.

A replay is scored once; a session that names a case and is not a replay of it is scored against it all the same, so
the attribute is the agent's to set with care.

## 3. Results

`get_golden_results` (`kind`, `tenant?`, `version?`; REST `GET /api/online/golden/results`) answers the set's size, the
versions it was replayed at (oldest first, each with its mean and per-metric means) and a **comparison** of one version
(the newest unless named) with what came before it: the replay at the version before, or, for the first replay, the
scores the cases were recorded with. Those are the profile's own metrics; the comparisons with the reference have no
recorded value, so they are first compared between two replays. An agent that wants them to count for a change
replays its current version before the new one.

The pairs compared are the same (case, metric) scored on both sides. `verdict` is `regressed` when their mean fell by
`detector.minDrop / 2` or more, `improved` when it rose by as much, `ok` between, and `no_baseline` with fewer than
three shared pairs. `regressed` lists the pairs that fell by `minDrop`, the largest fall first.

## 4. Verification

A correction that names a `version` is checked against the golden set on every detector tick: when that version was
replayed and the comparison says `regressed`, the correction is `failed` with the reason `the golden set regressed`,
whatever the live mean did, and the comparison is kept in its `verification.golden`. See `docs/rsi.md`, section 3.

## 5. Anchors and drift

Every score in a case's truth is an anchor of its metric for as long as the case is kept; a label alone is one only
for the agreement window. The anchor pass (`docs/rsi.md`, section 4) re-scores a case from its stored conversation
when the trace is gone. It runs every `findings.recalibrateEvery`, and at once when the judges changed (an evaluator,
a rubric, a judge model or the scoring revision of a profile), so a new judge is measured against the anchors before
its scores drive anything.

Drift now acts, per tenant like the agreement gate: a metric whose drift over one tenant's anchors is above
`findings.maxDrift` (default 0.25) across at least 5 of them writes no findings for that tenant; another tenant's
anchors gate nothing there. The gate holds only for a drift measured on the judges in force and within the last three
pass intervals, so a measurement no pass can refresh ages out. `labels.perMetric[metric].driftGated` in
`/api/online/status` says a tenant is gated; `drift` there stays the figure over every anchor of the metric.

## 6. As an eval set

The good cases of each (tenant, kind) are also an eval set. Its id is `golden:` and the pair encoded (base64url of
tenant, a zero byte, kind), since a tenant key holds a slash and the id travels in a URL path; its name reads
`golden · <tenant> · <kind>`. At most the 500 cases updated last are in it, and no more than 32 MB of them. `GET /api/evalsets` lists them after the saved ones, `GET /api/evalsets/{id}` returns one, and `POST /api/evaluate` takes it as `eval_set_id`, so an
interactive run over stored sessions can use it. An id of that shape cannot be saved. With several cases a trace is
matched to the case whose first user message it shares (case and white space aside); a trace that matches none has no
reference and the comparison metrics say so, where an earlier build compared it with the first case.

## 7. Config

```json
"golden": {"enabled": true, "maxCases": 200},
"findings": {"maxDrift": 0.25}
```

`enabled: false` keeps no cases and scores no replays; labels work as before.
