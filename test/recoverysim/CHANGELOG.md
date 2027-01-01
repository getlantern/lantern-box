# Recovery simulator changelog

## Unreleased

- Added F13 and F14. All three paths close connections to one service
  without replying while probes pass, then a single path recovers after five
  seconds: the original default in F13 and the slowest path in F14. Nothing
  covered a destination that fails everywhere and recovers on one path. In
  seeds 1-80, the selector at 56eacb1 got stuck in F14 and the one at ad5a3c2
  got stuck in F13. The new retry passes both. The fixture gained a
  service-only close and a single-path restore, which no other scenario uses.
- Documented the accepted limits of frozen-transfer recovery and the
  five-minute spacing of throughput trials. Noted that a freeze promotion
  closes other waiting requests on the old path. Clarified that the
  single-destination cooldown covers connections closed without a reply but
  not resets, and that it needs probe URLs and callers that give up within
  ten seconds.
- Added K21 to cover a single slow HTTP POST after quick replies. K20's
  repeated long polls keep refreshing the timeout history. Before the fix,
  K21 seeds 1–3 passed on main but lost the request and changed exits on
  the selector branch. With the fix, those seeds passed both K21 and the
  existing R06 patient-caller recovery check.
  Isolated the HTTP framing in fixture helpers to keep the shared exchange
  logic readable. The wire format, delay and scoring are unchanged.
- Restored the selector's recovery limitations and trial exit-IP example
  in the guide so the documented behavior matches the rebased selector.
  Documented why X05, D02 and Z28 still fail and when slow HTTP requests
  leave the stalled-read recovery window available.

- The reply pattern now covers all eight bytes of the attempt ID. Previously,
  changing a late UDP reply's ID to the current ID could satisfy the current
  exchange, and the reverse could hide corruption as a late reply. Both
  cases reproduced against the original judge. Regression tests cover both
  directions and single-bit changes across the entire ID.
  The original and revised judges agreed on verdicts and exit counts for
  all 17,120 trials on the selector shared by 64311be and 130d536.

- Added the recovery simulator, scenario fixtures, judges, comparison tests
  and acceptance guide to the repository so developers can reproduce selector
  regressions locally. Added Make targets and a CI workflow for comparing
  recovery times, exit changes and trial verdicts across revisions.
- UDP session trials skip late replies to earlier exchanges. A reply with an
  ID that was never sent, a corrupt payload or another source address is an
  integrity failure, as in one-shot UDP trials, so misdelivery isn't mistaken
  for an ordinary timeout.
- Added 17 `CI-` scenarios using the ClientInfo injector and server decoder
  to cover the framing and timing of selectable Lantern outbounds. The
  original scenarios remain available as controls.
- Added support for completed and deferred handshakes, empty first writes,
  anonymous probes, failed and blocked metadata writes, and UDP metadata
  loss. Added tests for cancellation and the 500 ms caller deadline.
  Incorrect framing or attribution on any service request fails the trial,
  since one good request says nothing of the rest. It is an acceptance
  failure, so a comparison can credit a fix. Only an unrealized fault, an
  inexact freeze or a missing probe is a harness failure.
- Added cold transfer trials to verify the downstream freeze boundaries
  on fresh connections. The warm controls can cross those limits before
  fault activation. A trial accepts a selector that avoids the frozen path,
  since that isn't a fixture failure, but a freeze that occurs must land on
  the exact boundary. `TestClientInfoFreeze` checks both boundaries without
  the selector.
- Documented how to run the profile and compare it with the controls.
