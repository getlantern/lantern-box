# Selector recovery simulation

The simulator drives `MutableAutoSelect` through its public API on a fake
clock. It checks responses and the exit observed by a simulated service.
No cloud account or deployed proxy is needed. The [acceptance specification](acceptance.md)
describes the wider test plan and provisional budgets across backends.

## Run from the repository root

| Command | What runs |
| --- | --- |
| `go test ./test/recoverysim` | Judge, fixture and comparison tests. The simulation is opt-in. |
| `make recoverysim-compare BASE=main` | Compare the working tree, including uncommitted edits, with a local Git revision or another checkout. Defaults to seeds 1–10. |
| `make recoverysim` | Judge the working tree against the absolute budgets. Existing acceptance and landing failures give a nonzero exit. |
| `make recoverysim-full BASE=main` | Compare all scenarios on seeds 1–80 and landing scenarios on another 160 seeds, 81–240. This overrides seed, set and scenario filters. |

Use `BASE=origin/main` after fetching if the local branch is stale. The runner
resolves Git revisions locally and extracts the selected commit into a temporary
directory. A checkout path uses that directory's working files. Both sides
compile this checkout's simulator files with the target's own Go module,
including its replacement directives. No second clone or Go workspace is needed.
The target must expose the public APIs used by these tests. Use trusted
revisions and checkouts because the runner executes their code.

For example, compare one deadline and one transfer scenario, reproduce the
candidate with logs, or run the same scenario on another checkout.

```sh
RECOVERYSIM_SCENARIOS=F11,X03 RECOVERYSIM_SEEDS=7 make recoverysim-compare
RECOVERYSIM_SCENARIOS=X03 RECOVERYSIM_SEEDS=7 make recoverysim
RECOVERYSIM_SCENARIOS=X03 RECOVERYSIM_SEEDS=7 ./test/recoverysim/run.sh run ../lantern-box
```

For a direct Go invocation use `RECOVERYSIM_RUN=1 go test -count=1 -v -timeout=1h -run '^TestRecoverySim$' ./test/recoverysim`.
A relative output path for direct Go tests resolves from the test package.

## Comparison and CI

A comparison fails if a passing scenario and seed becomes a failure, including
an experimental trial, even if other trials improve. A harness or integrity
failure on either side, a failed build, or incomplete or mismatched trial
records also fails the comparison. Existing ordinary budget misses are
reported in the per-tree summaries. Standalone runs treat ordinary experimental
misses as advisory. The absolute budgets still apply to each verdict.

The runner prints the output directory. Each comparison has fresh `base/` and
`candidate/` results. Read `candidate/comparison.txt` for totals and the full
list of errors, regressions and gains. Full runs split these directories under
`all/` and `landing/`. Comparisons omit per-trial logs. Reproduce a failure by
copying its scenario ID and seed into the filters above.

- Recovery p50, p95 and maximum use measured recovery workloads. Unrecovered
  trials sort last. Control and churn-only windows stay out of the distribution.
- Exit totals count changes during measurement and including warmup. Peak is
  the largest rolling five-minute count. The report also counts matched trials
  whose exit changes or peak increased.
- Landing accuracy and sustained accuracy use workloads that landed. Mixed
  trials count once for pass/fail and include both workloads in route metrics.
- `different-paths` counts matched trials with a different incumbent or fault
  set. Check those rows before attributing a timing change to the selector.
  Timing and churn deltas alone do not fail comparisons.

The Recovery simulation workflow runs the ordinary tests on pull requests.
It compares five seeds when `./test/recoverysim/run.sh affected <baseline>`
lists any changed files. The list covers every package the simulator compiles,
other packages that name the selector or implement its hooks, the module
files, the Makefile and the workflow. If the selector gains a new hook that
outbounds implement, add its name to the pattern in `run.sh`.

The simulator uses fixture outbounds, so a clean comparison says nothing about
changes to real outbounds or to the selector's registration. Test those
separately.

Run the workflow manually with a baseline revision for full coverage. Download
the recovery-results artifact to inspect individual trials.

## Filters and output

- `RECOVERYSIM_SEEDS` accepts a single unsigned seed or an inclusive range of up to 10,000 seeds. The default is 1–10.
- `RECOVERYSIM_SET` selects `all` (default), `tuning` or `heldout`. Each comma-separated prefix in `RECOVERYSIM_SCENARIOS` must match a scenario in that set.
- `RECOVERYSIM_SPREAD=1` rotates TCP setups across eight service ports.
- `RECOVERYSIM_OUT` sets the output directory (runner default `build/recoverysim/`). A standalone run writes `summary.txt`, `trials.jsonl` and individual trial logs. Set `RECOVERYSIM_NO_LOGS=1` to skip the individual logs.

## ClientInfo profile

Run `RECOVERYSIM_SCENARIOS=CI- make recoverysim-compare BASE=origin/main`
to isolate the profile. Full runs include it alongside the original
scenarios. Compare matching scenario IDs and seeds with and without the
`CI-` prefix to see how injection affects recovery and exit changes.

The profile installs the real `clientcontext.Injector` on simulated member
outbounds. The server's `clientcontext.Manager` consumes the frame before
the simulated service reads the request. User connections carry synthetic
metadata and probes send `CLIENTINFO2 {}`. Direct fixture checks bypass
injection so they can verify path health independently.

- Completed TCP handshakes send the frame before the dial returns.
  Deferred handshakes combine it with the first write. `CI-kick` starts
  the deferred handshake with an empty write and checks that the caller
  sees zero bytes written.
- `CI-write.*` fails the first frame write on the affected path or blocks
  it until the 500 ms caller deadline. `TestClientInfoCancellation` checks
  that cancellation and deadline expiry both release the connection.
- `CI-R08*` covers UDP exchanges and sessions. `CI-udp.metadata-lost`
  drops the metadata datagram and verifies that the server preserves the
  first application datagram and its destination.
- `CI-X03*` and `CI-X04*` include warm and cold connections. In cold trials
  a transfer that freezes must do so at exactly 16 KiB or 25 downstream
  segments of 1 KiB each. The selector may avoid the frozen path, so
  `TestClientInfoFreeze` checks both limits without it. Metadata travels
  upstream and does not consume these limits.
  The simulator does not model TLS packetization or a bidirectional packet
  counter.
- Incorrect framing or attribution is an acceptance failure, since it comes
  from the real injector or decoder. A metadata fault that never happened,
  an inexact freeze or a missing probe is a harness failure.

## Idle reads and concurrent cancellations

K01–K04 poll a healthy service for 16 KiB replies. A copy loop keeps reading
after the reply until local close. K01 waits three seconds, K02 waits five
seconds and K03 closes immediately. K04 shortens the polling interval from
ten seconds to six while keeping the five-second idle period. Each requires
zero exit changes over ten minutes.

K10–K12 freeze a persistent transfer after 16 KiB. K10 runs alone. K11 and
K12 also cancel requests to another host after 50 ms, starting one every
second or every 200 ms respectively. Those cancellations must not displace
the foreground transfer's retry.

K20 waits 25 seconds for a plaintext long-poll reply. K30 uploads 4 KiB
every 250 ms for 30 seconds while waiting for a reply. Both give the
server one minute to answer and require zero exit changes over ten
minutes. A late first reply withdraws that stream's no-response failure.
A connection that closes without a reply gets no such exemption.

K21 sends plaintext HTTP POST requests to a responsive service. After
warmup, one reply takes an extra 14 seconds. The caller allows 20 seconds.
The request must complete without a retry or an exit change.

K40–K43 poll every 40 or 60 seconds, even after a five-second timeout.
The fastest two or three paths drop application traffic while their
probes keep passing. Each ten-minute run allows two missed polls per
blocked path and applies the churn limits. The caller waits longer than
the 15-second recovery budget between attempts, so these cases stay out
of the recovery-time distribution.

## Short deadlines and persistent transfers

F11 and F12 give each request 500 ms. The service stops answering while
validation continues to work. In F12 validation also stops after two seconds.

X03 freezes after 16 KiB per connection. X04 freezes after 25 simulated
downstream segments of 1 KiB each. The fixture models stream delivery,
without observing TLS records or network packets. X05 and X06 slow to
4 KiB/s after 16 KiB. X05 keeps reading while bytes arrive. X06 reconnects
after six seconds of slow progress and resumes at the verified offset.
C06 checks continued service at 16 KiB/s. Warm connections may already
have crossed the threshold at activation.

X05, X06, C06 and C09 set the `throughput_recovery` option. A selector
without that option ignores it. X05 and X06 then fail, while C06 and C09
pass without testing throughput recovery.

C07 leaves the option unset and limits each path to 4 KiB/s after the
initial burst. The caller retries as in X06 and must stay on the same exit
for ten minutes.
C08 models a three-second gap between bursts when four downloads share
a cap. The caller gives up after 2.5 seconds and must keep the same exit.
C07 and C08 model delivery timing without running the datacap tracker.
C09 limits both paths to 4 KiB/s. It allows one round trip to another
exit and requires traffic to stay on the original exit after the first
30 seconds.

## Known recovery limitations

Three scenarios failed on all 80 seeds on both `main` and this branch.
The reasons below describe this branch.

- **X05** keeps reading at 4 KiB/s. Even with throughput recovery enabled,
  the selector leaves a progressing stream open. The caller never retries,
  so there is no opportunity to try another path.
- **D02** freezes several paths using the same protocol. Traffic recovers
  on the fastest working path, but takes two exit changes. The scenario
  allows only one.
- **Z28** starts without a history of successful UDP replies. The initial
  path and its fastest alternate drop UDP replies while TCP probes succeed.
  This experimental case misses the 15-second recovery budget.

The selector can [close a blocked TCP read](../../protocol/group/autoselect/retry.go)
before the caller's deadline. On a previously responsive destination, the
default first-reply timeout is ten seconds. After two more seconds, the
selector can close the stream if the read is still blocked, the selected
path has had no other TCP answer during the wait and a replacement passed
a recent probe. A successful probe on the selected path alone cannot rule
out blocked application traffic. This check requires five minutes without
another qualifying first-reply timeout.

After repeated failures on the previous exit, a fallback to the same
destination can also stall. The selector can close that read as early as
2.5 seconds after the first write if another validated path is available.
In either case, the caller chooses whether to retry. The selector never
replays the request. A retry can change the exit IP or duplicate work the
server already performed.

Both timers leave a stream open if it starts with GET, HEAD, POST, PUT,
DELETE, CONNECT, OPTIONS, TRACE or PATCH followed by a space. Detection
works across writes and checks only the method prefix. If the method is
recognized by the first-reply timeout, the stalled-read check skips
replacement probes and leaves the five-minute window available for other
traffic. Blocked plaintext HTTP may wait for the caller's own timeout.
Other protocols and unrecognized methods can still lose a slow first
reply. A separate path failure can close unanswered connections when
the selector switches.

An idle pooled connection can look like a frozen download. To limit exit
IP changes, [freeze detection](../../protocol/group/internal/dataplane/transfer.go)
requires multiple reads, at least 16 KiB received and a blocked read lasting
4–8 seconds at close. The caller must retry the same destination within
three seconds. In supplemental tests with a 250 ms retry delay, callers
that gave up after 5 or 7 seconds recovered. Those that waited 9, 10, 15
or 30 seconds kept retrying the frozen path. The selector treats longer
waits as idle to avoid sending healthy traffic through another exit when
a caller replaces an expired connection.

A [trial connection](../../protocol/group/autoselect/retry.go) can expose
a different exit IP even when the selected outbound stays the same.
For example, someone downloading a file without a VPN might switch from
Wi-Fi to cellular data if the download stalls. When they retry, the
service may see a new IP. We accept a similar temporary change during
recovery and limit repeated trials to reduce disruption during healthy
browsing.

The alternate has 30 seconds from the freeze report to qualify as the
default. It must deliver at least 4 KiB more than the stalled connection
received. A resumed download can finish successfully with too few bytes
left to meet that threshold.

Frozen transfers can take more than one retry to recover. A retry skips
alternates whose probes are still running, so with two or three alternates
a prompt retry can return to the frozen path. If a trial connects but
receives no data, the next retry also returns to the frozen path.
Freeze detection stops on a stream whose first reply took over ten seconds.
We accept these limits for now. In experiments, trying an alternate before
its probe finished shortened recovery if the alternate worked and lengthened
it if the alternate was silent.

When a freeze trial changes the default, other requests on the old path
that have waited at least 1.5 seconds for a first reply are closed,
including HTTP POSTs. A caller that retries may submit such a request twice.

Freeze trials share a budget across destinations. After two trials, the
selector waits five minutes from the last trial before trying again.
Healthy traffic can consume that budget and delay recovery elsewhere.
In one ten-minute test, a healthy client read 16 KiB, waited 4.5 seconds
in a read, closed and reconnected two seconds later. Four connections
used an alternate without changing the default.

With throughput recovery enabled, the selector connects a slow transfer
through another path at most once every five minutes on the same network,
even after the default changes. This limits exit IP changes, but a new
default that turns slow can stay selected until that time passes. Path
failures can still move it sooner.

If a destination goes silent or closes connections without replying on two
consecutive TCP selections while connectivity probes pass, the selector
keeps its five-minute cooldown.
During that cooldown, a caller retrying the same destination can try
another path even after a gap longer than 30 seconds. Once every other
path has failed there, one request every 30 seconds goes to the path that
failed or was retried least recently. The default changes only if that request gets a reply.
If the destination then recovers on a single path, finding it can take
30 seconds for each alternate.
This protection has three limits:

- Both selections need a probe URL, or the default can keep switching.
- Connection resets count as path failures, so a destination that resets
  connections on every path keeps the default switching.
- Callers must give up within ten seconds. A longer wait counts as a path
  failure, so the default can switch again sooner if the selected path has
  answered no TCP connection since the last switch.

Supplemental ten-minute simulations before the HTTP safeguard illustrate
three limits. Selection changes count switches of the default outbound.
The other column counts
individual connections made through a different outbound at dial time.
Neither count directly measures the IP changes a service observes.

| Workload | Selection changes | Connections through a non-default outbound |
| --- | ---: | ---: |
| One unreachable host polled every 10 seconds | 2 | 8 |
| Two unreachable hosts, each polled every 10 seconds | 59 | 5 |
| Plaintext long-poll renewed after 20 seconds without a reply | 22 | 7 |

With healthy traffic to another host alongside the single unreachable
host, the default stayed unchanged. When multiple hosts go silent, the
selector treats that as stronger evidence of a path failure and can
bypass the cooldown. A long-poll closed before the first reply leaves
no answer to distinguish an idle service from a blocked path.

## Protocol diversity

D01–D10 label paths by outbound type. The fixture models correlated
failures and timing without implementing the wire protocols. D01 and
D08 block one protocol for TCP and UDP. D02 freezes that protocol after
16 KiB and D09 drops application traffic while validation still works.
D03–D06 cover a single failed server, slow or unavailable alternatives,
and failures spanning multiple protocols. These recovery cases require
one change to a fastest working path. D07 requires a stable healthy exit.
D10 combines a failed probe with freezes on other members of the same
protocol and uses the ordinary recovery and stability budgets.

V01–V07 count each outbound as a separate exit, including outbounds with
the same protocol. V01 and V02 isolate a single frozen or silent server.
V03 and V07 also disrupt the nearest different protocol while probes pass.
V04 and V05 put a working protocol farther away. V06 drops UDP replies
on one protocol while TCP validation succeeds. All except V04 and V05
require one exit change and sustained service on a fastest working path.

## Interpreting results

**Acceptance** covers ordinary scenarios. **L** trials also require exactly
one change to a fastest working path and uninterrupted best-path service on
subsequent successful responses. **Z** trials report experimental outcomes.
Fixture errors and integrity failures fail the run even in experiments.
The simulator gives each foreground attempt a wire ID and detects repeated
deliveries within each transport. This fixture does not inject network duplicates.
These checks cannot establish replay attribution on real networks.

Compare JSON lines by scenario and seed. Check the incumbent and faulted paths
before comparing recovery times. Ordinary scenarios fault the incumbent, so
the same seed can disrupt different physical paths. Repeat timing outliers
because operations due on the same clock tick may run in different orders.

Each row reports the verdict, verification status, fault set, recovery timing,
attempt failures, release reason and route metrics. A null `recovery_ms` means
there was no measured restoration, including controls. `landed_best` uses the
path conditions at first restoration. `best` and `settled_best` refer to the end
of the observation. Equal delays count as ties. `sustained_best` checks each
successful response from landing onward. In F05 the top-level verdict covers
both workloads, with TCP metrics at the top level and UDP under `udp`.

- `member_changes` counts changes of serving path. `exit_changes` counts changes of simulated exit identity, also shown as churn in the summary. `all_exit_changes` includes warmup and earlier phases.
- `healthy_departures` counts exit changes from paths still considered available by the fixture. This is a proxy for avoidable switches. `return_switches` counts A → B → A transitions.
- `distinct_exits`, `min_residence_ms` and `peak_changes_5m` include the last successful exit before the measurement window as the initial exit. Residence is clipped to that window.
- `time_on_best_ms` and `weighted_regret_us` use the last verified path until the next successful response, accounting for scheduled changes in latency and availability. `observed_ms` excludes time without a known available route. Regret is the time-weighted mean excess one-way latency. The summary shows final regret.

## Additional scenarios

| IDs | Workload and judgment |
| --- | --- |
| F01–F02 | Fail a predetermined primary or alternate. If another path is serving, require five minutes of uninterrupted service on the same exit. |
| F03 | Two members share an exit. Fail the incumbent and require recovery without an exit change. |
| F04, F10 | Use a 500 ms deadline from the start or after the first failed exchange. |
| F05 | Concurrent TCP and UDP must both recover and remain stable. |
| F06–F08 | Trigger a network update, a 300 ms pause and wake, or removal and re-addition during an alternate probe. |
| F09 | Restore the fastest path after stability and allow at most one further switch over five minutes. |
| F13–F14 | One service closes every connection without replying on all three paths while validation works. Five seconds later the original default (F13) or the slowest path (F14) recovers alone. Require at least 200 responses and at most two changes in the next five minutes. |
| N05, N08–N10 | Require zero exit changes during healthy jitter, alternating small advantages, equal delays and a two-hour healthy run. |
| N07 | Require adaptation to a sustained latency reversal within 15 minutes. |
| N06, N11 | Drop 5% of setups on all paths or only on the fastest incumbent. |

Noise scenarios allow at most two changes over ten minutes. Set
`RECOVERYSIM_MAX_CHANGES_5M` to tighten the rolling five-minute limit
(default two). A value of zero prohibits changes. The full-window limit
still applies.

## Add a scenario

1. Add a unique ID to `scenarios` in `recoverysim_test.go`. Choose a workload,
   path pool, fault activation and any special judging rules. Keep the seed
   independent of the selector implementation.
2. Ensure the fault actually occurs and the judge can distinguish a fixture
   problem from failed recovery. Exercise new judge logic in `judge_test.go`
   and new traffic profiles in `coverage_test.go`.
3. Run the new ID alone, then compare the same seeds against the baseline.
   Document any new workload assumptions or limits here.
