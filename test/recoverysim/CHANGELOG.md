# Recovery simulator changelog

## Unreleased

- Added the recovery simulator, scenario fixtures, judges, comparison tests
  and acceptance guide to the repository so developers can reproduce selector
  regressions locally. Added Make targets and a CI workflow for comparing
  recovery times, exit changes and trial verdicts across revisions.
- Added 17 `CI-` scenarios using the ClientInfo injector and server decoder
  to cover the framing and timing of selectable Lantern outbounds. The
  original scenarios remain available as controls.
- Added support for completed and deferred handshakes, empty first writes,
  anonymous probes, failed and blocked metadata writes, and UDP metadata
  loss. Added tests for cancellation and the 500 ms caller deadline.
- Added cold transfer trials to verify the downstream freeze boundaries
  on fresh connections. The warm controls can cross those limits before
  fault activation.
- Documented how to run the profile and compare it with the controls.
