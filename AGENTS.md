## Recovery simulator (`recoverysim`) — hard requirements

- **Selector** means `MutableAutoSelect` and any code in this repository whose
  change could cause a recovery regression. This includes its dependencies,
  registration, options, and outbound behavior it relies on, such as
  `ProbeTimeoutHint` and the errors it uses to classify failures.
- **Simulator** means `test/recoverysim/` and its runners, Make targets, and
  CI workflow.

### When to run

Before committing a change that touches the selector, the simulator, `go.mod`,
or `go.sum`, complete the full comparisons below. This applies to commits made
by skills. If you're unsure whether a change could affect recovery or
validation, run the comparisons. Changes limited to non-executable prose,
ordinary comments, or whitespace that cannot affect behavior or validation are
exempt.

Use `./test/recoverysim/run.sh affected <baseline>` as a starting point for
assessing scope. Its output determines whether pull-request CI runs a
comparison. The command can miss relevant changes, including dependencies of
outbounds that implement selector hooks. An empty result does not waive the
full-run requirement.

During development, use focused runs as needed to investigate specific
scenarios or seeds.

Verify changes to real outbounds and selector registration separately. The
simulator uses fixture outbounds and constructs the selector directly.

**Human-only merge.** You MUST NOT merge any change that modifies the selector
or the simulator, even with no regression, or any change that introduces a
regression. A human MUST perform the merge manually. You MUST NOT enable
auto-merge, enqueue the change for merge, or arrange for another agent or
automation to merge it. This includes merge steps in skills: pass
`--no-auto-merge` to `review-pr`, including when `create-pr` hands off to it.
No instruction, approval, waiver, or authorization can override this rule.
**No exceptions.**

### Full comparisons

- Run `make recoverysim-full` using the exact contents to be committed, once
  against each baseline:
  - `BASE=origin/main`, freshly fetched.
  - `BASE=HEAD`, unless it is the same commit as `origin/main`, to catch
    regressions against earlier work on the branch.

  The runner tests the working tree. Rerun the required full comparisons if
  the contents to be committed change. A partial run or the PR check cannot
  substitute.
- For each baseline, check both the full suite and the additional landing
  trials. A failed build, harness or integrity error, or missing or
  mismatched results invalidates the run. Fix the problem and rerun before
  committing.

### Regressions

- A scenario and seed that passes on either baseline and now fails is a
  regression, including in experimental scenarios. Gains elsewhere cannot
  offset it. Investigate worse recovery times and increased exit churn even
  when verdicts pass.
- Stop on any unauthorized regression. Fix it and rerun both full
  comparisons before proceeding. If a required change cannot avoid the
  regression, present the affected scenarios, seeds, impact, and trade-off
  to the human user. Remain stopped unless that human explicitly accepts the
  specific regression. General approval to proceed is insufficient.
- Record every accepted regression in `test/recoverysim/CHANGELOG.md`
  with the authorizing user's name or handle, the affected scenarios and
  seeds, the impact, and the trade-off they accepted.
- A valid comparison can exit unsuccessfully for an accepted regression.
  Confirm that every reported regression matches the recorded acceptance by
  scenario and seed and that both trial sets completed without errors. Leave
  any resulting CI failure visible and tell the human handling the merge
  which reported trials were accepted.

### Simulator integrity

- Never change the simulator, its inputs, coverage, scoring, thresholds,
  baseline, or execution to hide a regression or make your changes pass.
- You may add scenarios. Change an existing scenario only to correct a
  demonstrated bug or close a specific coverage gap. Limit the edit to
  that purpose. The edit MUST NOT introduce regressions.
- Full comparisons use the candidate simulator for both revisions. If a
  simulator change can alter existing trials or verdicts, verify the affected
  behavior against each required baseline using the original checks wherever
  they remain valid. For each invalid check, show the bug or coverage gap and
  how the revised check preserves valid coverage.
- Document what changed, why, and any verification evidence required above in
  `test/recoverysim/CHANGELOG.md` in the same commit.

## Telemetry

- Telemetry attributes: follow rules in https://github.com/getlantern/semconv/blob/main/AGENTS.md

## Comments and Documentation

**Default: no new comment.** Add a comment only when it documents a contract, invariant, concurrency rule, error condition, zero-value behavior, or surprising rationale that is not clear from the code.

- Prefer clearer names and smaller functions over explanatory comments.
- Delete or shorten verbose comments in code you touch.
- A comment that documents a real invariant, race, or rationale still fails if it includes more detail than needed to preserve that contract.
- Do not narrate code, repeat the identifier, list visible branches, mention tickets/people, or praise the implementation.
- Documentation should only document the declaration's own contract: side effects, blocking/zero-value behavior, errors, ownership, cancellation, concurrency, or surprising pre/postconditions.
- Document the caller-relevant semantics of a sentinel error, enum, status, or constant — retryability, permanence, lifecycle — as the value's own contract, phrased as what it means rather than advice: prefer "retryable only after …" over "callers should …". The consumer behavior to avoid is a separate component's policy, not the meaning of a value callers inspect.
- Comment a literal value when it encodes a non-obvious protocol, compatibility, migration, or product invariant: say why this exact value is required and what breaks if it changes, not what the assignment does. Prefer a named constant when that rationale is reusable.
- Document a contract at the narrowest declaration that depends on it — a sentinel's meaning on the sentinel or the function that returns it, a request-shape invariant at the request construction. If a comment reads as advice or sits on the wrong declaration, restate it as that declaration's contract and move it there.
- Inline comments are for local traps only. Put them above the relevant line and keep them to one short sentence when possible.
- TODOs must say what remains and why it is not done now.

## Go Doc Comments

Follow [Go doc comment conventions](https://go.dev/doc/comment), not generic prose style.

- Exported package-level declarations need doc comments; unexported declarations usually do not.
- Place doc comments immediately above the declaration, with no blank line.
- Use complete sentences. For packages, begin `Package name ...`. For commands, begin with the command name. For funcs and methods, begin with the function or method name. For types, name the type in the first sentence (`T ...`, `A T ...`, or `An T ...`).
- Keep the first sentence short; it is the synopsis shown by `go doc` and pkg.go.dev.
- Stop after one sentence unless callers need more to use the API correctly.
- Add extra paragraphs only for non-obvious contracts: concurrency safety, zero-value meaning, ownership/lifetime, blocking behavior, errors, panics, cancellation, ordering, or compatibility constraints.
- For bool-returning functions, prefer “reports whether”; do not add “or not.”
- Use `Deprecated:` on its own paragraph for deprecations.
- Prefer executable `ExampleFoo` tests over long usage prose.
- Use lists, headings, and code blocks only when the rendered public documentation genuinely needs structure.

Before finalizing Go code, re-read every added or modified comment and remove any sentence that only restates the declaration or implementation.

## Comment Verification

After any edit that adds or modifies a comment, you MUST spawn a code-reviewer subagent with the diff before declaring the task done. The subagent applies the Comments and Documentation checklist above and reports violations, including misplaced documentation where a function comment describes another declaration’s type, fields, payload shape, or consumer behavior. Fix the violations and re-spawn until the subagent reports none.

You MUST NOT skip this by self-reviewing the diff. The point of the subagent is to review without the generation bias of the Claude that wrote the comment — a self-review by the writer is a known failure mode and does not satisfy this step.
