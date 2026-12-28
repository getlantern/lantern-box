# Black-box recovery acceptance

This specification describes the target recovery coverage. Numerical budgets
are provisional UX targets. See the [simulator guide](README.md) for the
implemented workloads and differences from the network backends.

## 1. Purpose

Determine whether a user's workload recovers after its outbound path is
disrupted, without asserting how detection or selection accomplishes recovery.

The same acceptance scenarios run against:

1. A local selector integration harness with real local TCP/UDP traffic and
   fault-controllable outbound paths.
2. A lantern-box client and real proxy implementations deployed
   through getlantern/lab, with packet-level faults on independently controllable
   paths.

Each backend exercises the imported lantern-box `MutableAutoSelect`. The
harness supplies candidates through lantern-box's public interfaces.

Share workload, fault intent, result schema, and assertions across backends;
setup and fault execution may differ. Do not build another general censorship
simulator.

Detector correctness does not establish recovery; another algorithm can pass
without following the current detector/selection rules.

## 2. Acceptance boundary

### What tests may control

- Candidate configurations and availability through normal public interfaces.
- Client workload, deadlines, retry pacing, and concurrency.
- Faults on A's path, B's path, or both.
- A controlled remote service with known application-level answers.
- External validation-service reachability independently of workload reachability.
- Config-service responses for replenishment scenarios.

The harness may know the application and proxy protocols to construct valid
traffic and place faults. Neither detector nor decision engine receives those
labels, addresses, content, or hidden fault state.

### What tests may assert

- Successful, integrity-checked workload responses.
- Externally observed use of A, B, or a newly supplied path.
- Caller-visible errors, deadlines, and completion times.
- Existing connection survival and uninterrupted control traffic.
- Measured recovery delay, repeated failed attempts, and route changes.
- Externally observed config fetches and resource/traffic bounds where relevant.

Do not use demotion levels, incident signals, state enums, gate values, private
timers, scores, probe scheduling, or internal "selected server" fields as pass/fail
oracles. Internal logs and traces may explain failures afterward.

Readiness is external too; never wait for an internal Usable or standby flag.

### Connection recovery is not migration

An existing arbitrary TCP stream cannot move to B transparently. The test client
detects an error or reaches its deadline, opens a new connection through the same
public selector entry point, and resumes the workload explicitly.

UDP retry scenarios open new handles according to the declared workload. They
do not assume a long-lived packet handle can be silently remapped. Fault
injection must not reconnect or replay on behalf of the system under test.

## 3. Topology, attribution, and fault control

Use one client, independent outbound paths A and B, and a controlled destination:

```text
                    A ----+
client -> selector        +---- controlled service
                    B ----+
```

A path-specific fault must leave B and the destination reachable. In lab, do not
implement A-only failure by dropping the shared client link. Filter the intended
path in the harness/network topology, or give paths separate fault domains.
The engines need not know how that isolation is implemented.

Observe successful path identity using separate egress listeners/namespaces or
captures at known egress boundaries. Correlate endpoint deliveries with the
workload ledger defined below. These IDs and payload integrity checks are
test-oracle data, never detector inputs.

For losses before an operation reaches the service, record path attribution at
the path ingress as well. A failed operation can traverse both A and B due to
internal setup fallback; preserve that attempt sequence rather than inventing a
single route. Multiplexed carrier activity alone may not identify a logical
operation. Failed-path attribution is diagnostic: mark it unknown if unavailable,
without invalidating an otherwise observable recovery result. Successful egress
identity is required for an outbound-switch assertion; an internal selection
field or an unattributed success cannot substitute for it.

Use an out-of-band control channel for fault activation, logging, and service
health checks. A controller acknowledgement must identify when the fault became
effective. Record controller/host clock uncertainty; never hide it inside an
implementation-dependent timing tolerance.

Declare each scenario's fault boundary and filter before running: client-to-proxy
(CP), proxy-to-service (PS), or validation/config-service boundary. Direct local
paths use the corresponding ingress/egress boundary. An A-only CP fault must
select A's carrier, not the shared selector listener. The matrix declares primary
placements and separate variants; never silently substitute one for another.
Validate the effect with an out-of-band harness connection through the same
fault domain, independent of SUT forwarding, plus captures/service logs. Check B
and the destination independently too. A SUT that cannot forward must not prevent
the harness from verifying the fault.

Keep independent health checks running throughout warmup, the recovery budget,
and stability observation: one short operation per second through each required
healthy fixture path and destination. These operations bypass the selector and
use a separate connection/pacing allocation so they neither seed its history nor
consume the foreground rate allowance. Record check start/end times and failures.
For slow fixtures, the short probes verify configured 750 ms service delay
within +/-100 ms, not throughput. Use a separate continuously backlogged,
independent transfer probe on each active slow fixture, with its own pacing
allocation, to verify 16 KiB/s pacing within +/-10% over complete five-second
windows. Exclude the first-byte delay and initial permitted burst: begin rate
windows after the first full post-first-byte five-second interval. Start these
probes at calibration/activation, retain service-side pacing timestamps during
the excluded startup interval, and never treat a short burst response as a rate
measurement. These tolerances describe fixture accuracy, not extra recovery-budget
allowance.

If fixture health is lost or coverage is missing during the interval supporting
a recovery verdict, classify that assertion as `harness_failure` and preserve
all SUT observations. Preserve an earlier acceptance failure only when independent
checks and fixture logs establish health through that failure's evaluation window.
A later failed check alone cannot establish that an earlier miss was SUT-caused.

### Required fault primitives

- Reject or fail new establishments on A.
- Abort an existing A flow and make subsequent A attempts unavailable.
- Silently drop forwarding traffic in both directions on A.
- Silently drop A-to-client traffic while client writes may still succeed.
- Preserve existing A flows while rejecting new A establishments.
- Disable external validation traffic while preserving application traffic, and
  the reverse.
- Restore a path without restarting the client.

The local backend need only implement these effects. Lab supplies packet-level
realizations and real transport behavior; verify each realization independently.
An ordinary close that produces EOF is not automatically a TCP reset. Record
which effect actually reached the caller, without requiring either for recovery.
Blackholes discard traffic rather than queue it for release on restoration.
Ordinary transport buffers and retransmissions may still exist; log their effect.

## 4. Workloads and client behavior

Use application-level success checks in the harness so garbage, empty premature
EOF, and a returned connection handle cannot count as restored service.

| Workload | Behavior |
|---|---|
| Short TCP exchanges | Fresh stream; 256-byte request payload, exact framed 1 KiB response payload, normal close |
| Persistent TCP transfer | Download 64 MiB logical objects in 4 KiB payload chunks, explicitly reconnecting and resuming from the last client-verified contiguous offset |
| Short UDP exchanges | Fresh handle; one request and matching reply, each at most 256 bytes including framing; retries use a new handle |
| Persistent control flow | Separate healthy TCP flow exchanging one numbered, integrity-checked 1 KiB payload per second, each due within 5 s |

Every request/frame carries a unique run ID, logical operation ID, client attempt
ID, client connection/handle ID, sequence number or object byte offset, payload
length, and digest (SHA-256 for payload integrity). The service logs each exact
application delivery with these fields, receive time, observed egress, and its
own accepted-connection/session ID. Client logs record each issued request,
close, retry, and verified response. IDs never repeat across independent runs.
The harness may interpret these semantics; the engines must not.

A retry keeps the operation ID but gets a new attempt and connection/handle ID;
the client sends at most one short request per attempt. Persistent resume is an
explicit new request containing object ID and the last verified contiguous
offset. The immutable object and idempotent short operations make this safe:
unacknowledged bytes may be requested again by that client retry, but never
silently appended twice. A control-flow frame is not automatically retried.
The service reports repeated deliveries rather than silently hiding them through
deduplication.

Reconcile endpoint delivery records against the client-issued ledger. In
particular, an issued TCP request delivered over different accepted connections
or egress paths without a client-authorized retry is evidence of replay once
fixture duplication is excluded. Record internal setup attempts separately where
observable; setup fallback before application delivery is not payload replay.
TCP packet retransmissions below the application are invisible to this oracle
and are not replay. UDP networks can duplicate datagrams: repeated deliveries
with identical IDs alone do not prove selector replay. Require correlated
client/path captures or equivalent endpoint evidence distinguishing extra
selector-originated sends from network duplicates and client-issued retries.
Report ambiguous UDP duplicates without claiming either proven replay or a
proven absence of replay. Integrity/recovery and replay-evidence results remain
separate.

Default caller profile:

- TCP setup deadline: 5 seconds.
- Each short TCP exchange: 5-second total deadline including setup.
- Persistent TCP transfer: 5-second no-progress deadline, refreshed only by
  complete verified chunk progress in the client. Useful throughput is at least
  8 KiB/s in every complete 5-second interval beginning at the first restored
  chunk, throughout stability (at least 40 KiB per interval).
- UDP exchange deadline: 2 seconds.
- Retry delay: 250 milliseconds after a failed attempt.
- One foreground operation in flight, unless a scenario explicitly adds parallel
  traffic. Successful short operations are paced at one per second.
- No private direct-to-B retry path: every retry goes through the public selector.

Persistent traffic runs for the entire declared warmup and finite trial duration,
starting another 64 MiB object when one finishes; it cannot end early because an
object completed. Cap generated payload at 1 MiB/s, so total bytes are bounded
by that rate times the declared duration. Partial final objects are checked chunk
by chunk; report their verified byte count, not whole-object completion.

The slow-working fixture delays the first response byte by **750 ms after the
complete request is received at the service**, once per short exchange or
persistent start/resume, not per chunk and not per direction. Thereafter it
paces payload at 16 KiB/s with at most one 4 KiB chunk of burst. Thus a full
persistent chunk arrives about 1 second after the request and subsequent chunks
every 250 ms, within the 5-second progress deadline and above the useful floor.
UDP uses the same one-time delay without fragmentation or an artificial stream
rate requirement.

Run a separate abandonment profile that uses no socket deadline but locally
closes an incomplete exchange after 20 seconds. The client, not the detector,
knows this timer. Keep its results separate from the default profile.

During an individual run, retries do not adapt to internal selector state.
Continue attempts until the scenario deadline, recording the first recovery
even if later attempts regress.

### Baseline and readiness

Each independent repetition starts a fresh SUT process and fresh selector,
candidate, and client state, with unique run IDs and new workload connections.
Do not reuse learned history from an earlier trial. Restore and verify owned
fault rules and close prior connections before the next repetition.

First verify endpoints, service, and each declared delay/rate through independent
harness paths. Those checks do not populate selector history or count as workload
success. Use the same chunk sizes, deadlines, and useful floor. Calibration
failure on this independent path is a fixture failure; never recalibrate budgets
or classify SUT-only slowness as calibration failure. Apply the continuous fixture
health and failure-attribution rules in section 3.

For a warm two-path run, offer only A and require five consecutive successful
foreground operations (or 5 seconds of useful transfer) within 60 seconds. Offer
B through the normal candidate interface, then allow exactly 120 seconds of
warmup traffic, irrespective of internal state. The last 30 seconds must have
zero failed foreground operations, useful transfer where applicable, and zero
successful-egress changes. Designate that externally observed incumbent as A
and the alternate as B, recording any physical-label swap before fault placement.
Do not assume an added B is validated. Warmup uses normal-speed paths; apply
scenario-specific slow profiles only after this external designation. Never
require the SUT to voluntarily choose a slower candidate while a faster one
works. An avoided optional routing precondition is not itself an acceptance
failure; scenarios below establish slow-path conditions by fixture changes.

Cold-alternate R11 warms A for the same 120 seconds with B absent; only B has no
warmup. R07 declares its validation-availability variant below. If independent
fixture paths work but public SUT operations cannot establish readiness in these
bounds, the result is `acceptance_failure`, not a generic setup exception.
Missing harness isolation/attribution is `unsupported_backend`; a malfunctioning
fixture is `harness_failure`. Record warm and cold variants separately.

## 5. Measurements and provisional budgets

Let `t_fault` be effective fault activation. An affected operation is one attempted
after activation or in flight on the disrupted path at activation.

- **First restoration:** first completed, verified affected-workload operation
  on the alternate after the fault. For a persistent transfer, use the first
  verified post-reconnect chunk.
- **Recovery delay:** first restoration time minus `t_fault`. Include client
  detection, deadlines, and retries; do not start the clock at a detector signal.
- **Stable recovery:** following first restoration, at least 30 seconds of
  successful paced traffic or useful verified transfer progress in the
  immediately following window, with **zero failed foreground operations**.
  A client attempt that errors or times out counts as a failure even if a later
  retry of that logical operation succeeds. Do not restart the window to hide a
  regression. Internal setup fallback is not a foreground-operation failure.
- **Route churn:** changes of egress path between consecutive successful foreground
  operations or connection sessions. Count failed-path attempts separately;
  success-only churn must not hide repeated attempts on A.
- **Control disruption:** errors, missing/duplicate application chunks, deadline
  misses, or reconnects on designated unaffected TCP flows.

If the fault activates between paced operations, report time to the next attempt
separately, but retain it in the user-visible recovery delay.

| Profile | Initial restoration target | Additional target |
|---|---|---|
| Warm alternate, actual abort/reject | 15 seconds | Immediate stable-recovery window passes |
| Warm alternate, silent blackhole | 15 seconds | Same stability target |
| Warm alternate, short UDP failure | 15 seconds | Verified response through B; small healthy replies never cause false recovery |
| Cold or unvalidated alternate | 15 seconds | Stable recovery; no requirement to choose the fastest route |
| Config replenishment needed | 15 seconds | Fetch and admission latency included, controlled fetch responds within 1 second; stable recovery passes |
| Fault-free control | Five-minute run | No failed operations; no existing control-flow reconnects; at most one foreground route change |

Budgets are independent of internal evidence bins/cooldowns. A miss is an
acceptance failure even if internal contracts pass, including sparse UDP or
unavailable-validation cases. Only product review of measured UX tradeoffs may
revise provisional budgets; tests must not relax them to fit implementation.

Internal attempts on still-broken A are diagnostics, not a zero-attempt stability
requirement. Record their count/attribution when available, but judge stability
by foreground outcomes and verified useful traffic.

Run bounded trials until recovery target + 30 seconds after `t_fault`, unless
the matrix specifies a longer interval. A predeclared clock-uncertainty guard
may extend observation only enough to prove the full stability duration; it
never extends the restoration budget. An initial deadline miss still fails even
if eventual recovery occurs.
Use at least ten repetitions per backend/profile for development reporting;
retain every failure and distribution. This sample size is not a statistical
reliability claim. Release evaluation needs a separately agreed repetition count
and confidence target.

Use monotonic elapsed times and publish clock uncertainty. If restoration and
fault timestamps each have absolute uncertainty bounds `u_restore` and `u_fault`,
the recovery-delay upper bound is `measured_delay + u_restore + u_fault`.
Pass a timing assertion only when this upper bound is within budget; overlapping
the boundary is not a pass. If even the lower bound exceeds budget, record
`acceptance_failure`; if timing uncertainty alone prevents a verdict, record
`harness_failure` and retain all observed workload failures. Apply the same rule
to B-restoration timing in R17 and require a conservative lower bound of at least
30 seconds for the observed stability window.

Use a recorded seed to phase the first foreground request relative to activation
within its 1-second pacing interval, and for persistent traffic vary activation
within a chunk interval. Keep the declared activation time and budget fixed;
fault-phase jitter must not extend a deadline or change a scenario's primitive.

## 6. Scenario matrix

Unless overridden, B remains healthy, A stays faulted through stability
observation, and the default client profile and warm-alternate budget apply.
Recovery scenarios require externally identified alternate egress, not merely
a changed selection field. Fault-free, restored-path, and destination-outage
controls instead use their explicitly stated oracles.

| ID | Scenario and fault placement | External acceptance oracle |
|---|---|---|
| R01 | Abort A midstream; reject subsequent setups. CP primary, PS variant | Persistent client reconnects through B within 15 s and resumes verified chunks; replay ledger reconciles |
| R02 | Bidirectional A blackhole after useful progress. CP primary, PS variant | Short TCP and persistent TCP variants recover through B within 15 s; client deadlines remain effective |
| R03 | Downstream-only A blackhole. CP primary, PS variant | Accepted writes do not count as recovery; verified inbound traffic through B within 15 s |
| R04 | Reject new A setups but preserve established A flows. PS primary; CP variant only with independently targetable setups | New short exchanges recover through B within 15 s; original A TCP control flow has no reconnect, error, or missed 5 s progress deadline |
| R05 | A's public setup returns a handle, then first I/O fails. PS rejection primary, targeted CP close-after-setup variant | Short TCP workload recovers through B within 15 s; exercise real deferred setup without telling engines its proxy type; independently verify the realization |
| R06 | A application traffic blackholed at PS; validation endpoint reachable | Application traffic must restore through B within 15 s despite successful validation |
| R07 | Validation endpoint unavailable on both paths; A application blackhole at PS | Start-unavailable and fault-time-unavailable variants below; restore through B within 15 s |
| R08 | A UDP replies dropped at PS; CP return-drop variant. Local setup/writes still succeed | New-handle retries receive matching replies through B within 15 s; no forced handle remap; duplicate/replay evidence classified as in §4 |
| R09 | R08 placements, with no relevant UDP validation capability | Same user-visible oracle; lack of a validator does not excuse failed recovery |
| R10 | After normal warmup/designation, atomically blackhole A at CP (PS variant) and enable B's independently calibrated slow-working service profile | TCP short/persistent and UDP variants restore through B within 15 s; persistent useful floor and stability pass |
| R11 | Blackhole A at CP; PS variant. Cold B offered at activation | TCP and UDP variants restore through B within 15 s; admission preserves designated unaffected flows only where the precondition below is feasible |
| R12 | Blackhole all initial paths at CP; PS variant. Config endpoint independently reachable, offers C | Restore through C within 15 s using public replenishment/admission; controlled fetch returns a distinct batch within 1 s |
| R13 | Run R02, then restore A at first restoration + 30 s | Keep B reachable. Over the next five minutes, zero foreground failures and at most one route change |
| R14 | Bidirectional A blackhole at CP; PS variant. Five cycles of 60 s dropped / 20 s restored | First restoration must be through B within 15 s, before A's first restoration; immediate 30 s stability passes. From first restoration through all 400 s, zero foreground failures and at most one additional successful route change |
| R15 | No fault; healthy short UDP replies, close-handle and post-success idle-expiry variants | Five minutes, zero failed operations and at most one route change; exactly one client handle per issued operation, no extra client retries; external session-creation bound below |
| R16 | Only validation endpoint unavailable, fault-time and start-unavailable variants | Five minutes of verified short TCP responses; zero failures, designated control-flow disruption, or more than one route change |
| R17 | Both paths blackholed at CP; PS variant. Only B restored exactly 20 s after activation | TCP and UDP restore through B within 15 s of effective B restoration. Nominal total outage target is 35 s; report actual total separately. A remains dropped; immediate 30 s stability passes |
| R18 | At PS, drop one destination on every path, leaving a separate destination reachable | For 120 s, unavailable destination never succeeds falsely; healthy destination has zero failed operations and designated control flow survives; numeric retry/fetch limits below |
| R19 | After normal warmup/designation, atomically enable slow-working A and blackhole B at CP (PS variant) | Five minutes of short TCP, persistent TCP, and UDP variants: zero foreground failures, useful persistent floor, no designated control reconnects, at most one successful route change; no forced switch to broken B |

For R01-R12 and R19, run five-minute companion controls per applicable workload:
(a) both paths normally healthy with no injected fault; (b) after normal warmup
and designation, enable the incumbent's 750 ms / 16 KiB/s slow-working profile
at the observation start while the alternate remains healthy; (c) warm only A,
then enable its slow profile with B absent. Apply the fault-free oracle, the persistent
useful floor, and replay ledger to all three. These controls distinguish benign
latency, lack of a faster alternate, and the slow-A/broken-B behavior in R19.
R06-R07 and R16 isolate validation reachability at the harness boundary without
giving engines traffic labels.

For R10/R19 the two fixture changes must share one acknowledged effective boundary.
Use preconfigured inactive rate/delay profiles and atomic activation where
supported; otherwise report `unsupported_backend` for this timing-sensitive
variant rather than leave an unmeasured interval in which selection can change.
The slow profile is calibrated independently before warmup. Healthy probes/logs
verify it continuously after activation; calibration does not require the SUT to
route workload over the slow path before the fault.

R07 start-unavailable disables validation before the fresh process starts and
keeps it unavailable through readiness and recovery. Its fault-time variant
allows validation during warmup and disables it at the same activation as A's
application blackhole. Do not substitute the easier variant for the other.
SUT readiness failure with independently healthy workload paths is an
`acceptance_failure`, including when validation has never been available.

In R11, invoke the public add-candidate operation at `t_fault`; the controller
must issue it within 100 ms of activation and record call and completion times.
The 15 s budget starts at activation, not add completion; SUT admission delay
consumes it. A controller scheduling miss is a fixture error. If the backend has
no public dynamic-add capability, report this variant as `unsupported_backend`;
do not use private insertion or restart the selector to simulate it.

Designate an unaffected control flow only after establishing and observing it
through the public entry point. R04 preserves the existing A flow with an
establishment-only fault. R11 may preserve a separately isolated pre-existing
flow only if its traffic does not share the failed carrier/domain. R18 uses the
reachable destination. Never privately pin a retry to B or assert survival for a
flow actually traversing the fault. If the topology cannot realize an optional
control, report that assertion as unsupported, keeping the foreground recovery
verdict separate; if a required scenario primitive cannot be isolated, report
that variant as `unsupported_backend`.

R17's controller restores B at `t_fault + 20 s`, with at most 100 ms actuation
error; record the actual effective time and its uncertainty. Use effective
restoration for the recovery budget, with the upper-bound rule in §5; actuation
outside tolerance is a harness failure, not extra SUT recovery time. Observe to
effective B restoration + 45 s. A drop persists to end.

For R15, predeclare the healthy handle idle-expiry interval (at most 5 seconds)
where a public setting supports it; otherwise report the expiry variant as
unsupported rather than forcing a private timeout. Bound externally observed
path-session establishments to `2 * issued_operations + 4` during the five-minute
window. If a proxy requires multiple externally visible carrier legs per session,
declare their accounting and a numeric bound before running, independent of SUT
results. Do not infer individual logical sessions from ambiguous multiplexed
carrier activity; report that bound's observability separately.

R18 uses one foreground operation per destination (two total), default deadlines,
250 ms failure retry delay, and 1 Hz successful pacing. In its 120 s observation,
allow at most 481 attempts at the unavailable destination, at most four externally
observed config fetches, and at most one fetch in flight. Configure scheduled
background refresh outside this window via public settings where possible;
otherwise count it within the same four-fetch allowance. Report declared public
resource caps and require no exceedance. These provisional limits, like the UX
budgets, are not implementation timers and must not be raised merely to fit
current retry or replenishment policy.

R12 uses a pool with safe admission capacity. At a saturated pool of live flows,
the preservation-first retention policy can make admission impossible; test that
separately rather than assuming the 60-second success assertion is attainable.

### Explicit limitation and adversarial profiles

These profiles retain user-visible measurements but do not falsely promise
automatic recovery of an inherently unrepairable handle or unverifiable content:

| ID | Profile | Required report / invariant |
|---|---|---|
| L01 | Reused blackholed UDP handle with no reopen during observation | No replay/migration; report continuing failure; test new-handle recovery in a separate repetition |
| L02 | Established TCP stalls and client never retries or closes | Report unavailable recovery; do not claim changing the default outbound repaired that stream |
| L03 | Tiny plausible replies or premature EOF prevent useful workload completion | Harness rejects incomplete results; report whether recovery happens, without requiring engines to interpret content |
| L04 | Persistent trickle below required useful throughput | Measure completion/progress deficit; bytes alone cannot make the harness declare success |
| L05 | Externally established occupied pool of `N` distinct egress resources, at its declared public retention cap | No observable cap violation or forced flow closure solely for discovery; report admission-blocked outage and lack of recovery |
| L06 | Unknown-cause client abandonment after 20 s | Report restoration delay and experimental policy setting separately; do not compare with default-profile budgets without declaring that change |

L03-L04 expose genuine UX misses even when detector behavior is correct.
Keeping them distinct from mandatory recovery cases must not erase them from the
release report.

Observe L01-L05 for 120 seconds after their declared disruption; L06 for
75 seconds. These are bounded experiments, not infinite waits. Record the
placement explicitly: L01-L02 use the R02 CP/PS variants; L03-L04 alter controlled
service responses at PS; L05 preserves live connections as described below;
L06 uses R02's blackhole with the abandonment client profile.

For L05, declare numeric `N` before running. `N` is the externally configured
retention/resource cap, not path B and not a batch-size symbol. If configuration
defines it from a batch size, call that size `batch_size` and record the numeric
mapping (for example, `N = 2 * batch_size`). Establish at least one open,
verified flow through each of **N distinct egress resources** using public
candidate/selection interfaces and external service observations. Several flows
on one multiplexed egress do not establish this precondition. Record all N
identities, live client/server connections, and the external resource-accounting
method; do not read private pool/retirement state.

Then stop useful progress on those flows with path-scoped drops, retaining open
client/server handles with no harness deadlines or closes for the 120 s window.
Offer an independently healthy new egress through the public interface or config
fetch. Observe existing handle closure and externally countable resource
creation/teardown against N; include draining resources where observable. If the
backend cannot expose an external resource bound or cannot steer the initial
N-distinct-egress occupancy using supported public setup, mark **that L05 setup**
`unsupported_backend`, not a blanket exception for ordinary SUT readiness or
recovery failures. If a supported setup fails despite a verified fixture, record
`acceptance_failure`. Do not infer cap compliance from candidate-list length or
claim saturation merely because N client sockets are open. Absent the occupied
precondition, L05's admission-blocked exception does not apply to R12.

## 7. Backend implementation

### Local harness

Use real local service traffic through the production selector entry points.
Implement small path-scoped fault controls rather than mocked detector events.
Keep setup failure, reset, silent forwarding loss, and directional loss distinct.
Successful writes into buffering must remain possible in blackhole variants.
Endpoint delivery ledgers, explicit resume, slow-working pacing, and independent
fault calibration are small fixture extensions, not a new censor simulator.

Client/retry/workload clocks use real elapsed time for acceptance. Fake-clock
tests belong in the deterministic contract suite. Local acceptance tests can run
in ordinary CI with bounded ports, processes, and cleanup.

### getlantern/lab

Lab stands in for field testing. Reuse CensorLab, proxy
egress, capture, and telemetry deployment infrastructure, with a lantern-box
client in place of radiance. Plan extensions for independently identifiable A/B (and C or N
where required) egress paths, CP/PS fault isolation, an out-of-band fixture path,
and a workload runner with endpoint ledgers, explicit resume, persistent traffic,
retries, UDP, pacing, and timed fault activation. This document does not claim
these capabilities already exist in lab.

A single GET against an already-active fault is insufficient: demonstrate initial
useful traffic, activate the fault, then observe restoration and stability.

Verify actual fault effect with independent harness traffic, captures, and
controlled service observations, even when SUT forwarding is completely broken.
Packet details can validate injection in the harness, but cannot feed selection.
Run several real proxy implementations because buffering and multiplexing change
the visible trace. Do not require identical recovery timings across different
physical traces; apply the same externally defined budgets.

Use the same operation framing, retry profile, fault identifiers, and result
schema as the local backend. Do not require identical orchestration code.
Bring up R02 early as a lab smoke scenario, not only after local development ends.

## 8. Result record and verdicts

Each result includes:

- Scenario, backend, workload profile, seed, candidate count and resource
  limit, numeric retry/fetch limits, validation availability variant, and public
  feature configuration.
- Initial route, externally recorded attempt/operation path sequence, and any
  attribution uncertainty.
- Readiness/calibration results and independent fixture evidence.
- Fault primitive and CP/PS/service placement, phase jitter, effective activation
  and restoration times, acknowledgement/verification, clock uncertainty bounds.
- Run/operation/attempt/connection IDs, endpoint deliveries and their egress,
  sequence/offset/digest, outcomes, verified bytes/chunks and interval throughput,
  deadlines, client retry/resume requests, and explicit client reconnections.
- Duplicate classification, client-authorized repeats, proven unauthorized replay,
  and any attribution limits; do not collapse packet duplication into replay.
- First restoration, stable-recovery outcome, budget pass/fail, repeated failed-
  path attempts if observable, route churn, control disruption, fetch count and
  concurrency, externally measured resource peaks.
- Recovery verdict, separate fixture/cleanup outcomes and ownership, diagnostic
  artifact references, and any unsupported individual assertions.

Verdicts are `pass`, `acceptance_failure`, `harness_failure`, or
`unsupported_backend`. Unsupported attribution, isolation, or UDP workload support
is not a pass for an assertion requiring that capability. Unavailable failed-path
attribution alone does not prevent a recovery pass. A verified fault that the
implementation cannot recover from is an acceptance failure, not a harness
error. Readiness/public setup failure while the independent fixture works also
counts as `acceptance_failure`. Missing public add-candidate capability is
`unsupported_backend` for scenarios requiring it, not permission for private
insertion. Limitation profiles explicitly report their invariant results and
unrecovered UX outcome.

Proven unauthorized application-payload replay is an `acceptance_failure` in
every scenario, independently of successful recovery. Apply section 4's evidence
requirements: ordinary TCP retransmission and ambiguous UDP duplicate delivery
are not proof. Preserve `unproven` when attribution cannot distinguish network
duplication from unauthorized replay.

Store operation-level records, not just aggregate success rates. Retain slow and
failed runs; do not discard outliers because a retry eventually passed. In lab,
collect captures/logs for diagnosis without making their internal classifications
part of the acceptance oracle.

All runners must clean up only their own resolved processes, sockets, namespaces,
and fault rules. Restoration of the fixture must not be counted as system
recovery unless the scenario explicitly tests path restoration.

Allow 10 seconds for SUT public shutdown/owned-resource release and 10 seconds
for harness-owned fixture cleanup, measured separately. Failure of SUT-owned
shutdown/resource release is `acceptance_failure`; failure of harness rule,
namespace, or fixture removal is `harness_failure`. Record ambiguous ownership
explicitly rather than assigning it to the SUT. Keep the measured recovery
outcome even if cleanup fails: a cleanup error cannot erase an earlier acceptance
failure or turn unsuccessful recovery into a pass. If both occur, retain
`acceptance_failure` plus the fixture failure record. Do not begin a new repetition
until independent checks confirm old connections and owned faults are removed;
stop the affected backend series if safe isolation cannot be restored.
