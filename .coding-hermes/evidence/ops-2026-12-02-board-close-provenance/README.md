# ops tick 2026-12-02-22-21-20 — board close-provenance evidence

Tick: trouble-ops-2026-12-02-22-21-20 (fresh tick; slug absent from published events).
Actor: trouble-ops. Namespace: trouble. Project: trouble-agent/trouble.

Premise of this bundle: the project ships a documented, read-only operator check
(`trouble board integrity`, docs/operations.md §2) that grades every completed board row's cited
`commit_hash` against git history. This tick ran that check on the published board, measured its
coverage, and measured whether anything in CI runs it.

## Live state (all numbers re-measured this tick; commands in census.txt)

- Published tip `fd6e7fc363d5dbf7f1165aff047020fbf10c757e`; working tree clean; HEAD == origin/main.
- `./bin/trouble board integrity` (built from this tree, go1.26.5): **235 rows examined, 3 unresolved
  closes, rc=1**. Full transcript: `board-integrity-full-clone.txt`.
- The three unresolved closes (`unresolved-closes.txt`):
  - `QA-TROUBLE-17-R2-R2` cites `e0d0da9c…` — no such object in the published repository.
  - `TRBL-135` cites `1666aa37` — not a valid object name at all (8 chars, never an object here).
  - `TRBL-148` (P1) cites the literal string `PENDING_BOARD_SHA`, i.e. the placeholder a close was
    supposed to replace and never did.
- Coverage: the board carries **278** completed rows; **43** of them carry no `commit_hash` and are
  skipped by the check rather than failed (278 − 43 = 235). `complete-rows-without-commit-hash.tsv`
  lists them; most are deliberate non-code closes (releng NO-GO sweeps, SKIPPED install legs, review
  verdicts), but the class means a close with no provenance can never fail the gate.
- Gate existence: nothing in `.github/workflows/ci.yml` (or the Makefile/scripts) invokes the check;
  `grep -rln 'board integrity' .github Makefile scripts` returns nothing. The only gate on the board
  today is the warn-only board-lint pre-commit hook (duplicate ids / dangling depends_on).
- Depth trap: `actions/checkout@v4` in ci.yml has no `fetch-depth`, so CI clones depth 1, where the
  same binary reports **235/235 unresolved** (`board-integrity-shallow-clone.txt`). Any naive CI arm
  must set `fetch-depth: 0` first, or it grades the clone, not the board.

## What this bundle does and does not claim

It claims the three cited SHAs do not exist in the published object database after a full fetch, plus
the reflog, plus unmerged branches (the tool's own walk). It does NOT claim those rows are false
closes: for at least two of them a resolving commit exists and the close reads truthful —

- `90c0c926f204d8884a4cee309df9bd191a20f4c4` (2026-11-22) — "TRBL-148 trace-marker hygiene
  repaired (39->0 …)"; commit `c8b2322` states it bound TRBL-148 to this repair commit.
- `9eb42ac96c8ec0bf6b22c0ffe80676ff7cf7ae7d` (2026-10-25) — "fix: fence recurring performance budget
  gates. Addresses QA-TROUBLE-17-R2-R2."; `9ae3822` is the board close.
- `c8b2322bc3211aa231a55ee95ff9a11f3fa095e2` (2026-11-22) — "close TRBL-135 (gitreins tier-2 verdict
  0ea11ae8 …)", the board-side close for a cross-repo merge `aa8066d1` that this repository cannot
  resolve.

All four are ancestors of the published tip (`git merge-base --is-ancestor … rc=0`). The defect is
thus tracked provenance (wrong/placeholder hashes written at close time), not fabricated work — and it
is invisible today because no automated surface reads it.

## Reproduce

```
cd <checkout at the published tip>
go build -o bin/trouble ./cmd/trouble
./bin/trouble board integrity                                   # rc=1, 235 / 3
git cat-file -t e0d0da9cdc38d9ab3768fadb524ebe855876f8b9        # fatal: could not get object info
git show origin/main:.coding-hermes/board/tasks.jsonl \
  | jq -r 'select(.status=="complete") | select(.commit_hash==null or .commit_hash=="") | .id' | wc -l   # 43
grep -rln 'board integrity' .github Makefile scripts            # empty
```
