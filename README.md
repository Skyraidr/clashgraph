# ClashGraph

**Catch semantic collisions between open Pull Requests *before* they break `main` — even when Git says "0 merge conflicts."**

Every engineering team has been burned by this scenario:
- **PR #1** changes `chargeCustomer(userId, amount)` → `chargeCustomer(userId, amount, currency)` (or deletes `UserAccount.legacyTier`, or retires `LEGACY_BILLING_TOKEN`).
- **PR #2** adds a brand-new call `chargeCustomer(userId, total)` in a completely different file.
- Both PRs pass CI separately. Git says **"0 merge conflicts — Ready to merge."** The moment both merge to `main`, **production or `main` breaks.**

**ClashGraph** is a zero-dependency **Go** CLI that inspects all open branches in a Git repository **without checking them out or running slow builds**, builds an **N×N Cross-PR Semantic Collision Matrix**, proves which clashes are invisible to Git via `git merge-tree`, and generates a **Safe Merge-Order Wave Plan** + interactive **HTML5 Collision Graph**.

---

## What ClashGraph Catches

Supports **Go** (100% AST-accurate via `go/parser`), **TypeScript / JavaScript**, and **Python** out of the box:

| Collision Kind | Severity | Example |
|---|---|---|
| **`SIGNATURE_CLASH`** | `CRITICAL` | PR A adds a required parameter to `chargeCustomer` while PR B adds a 2-arg call in a new file |
| **`REMOVED_SYMBOL`** | `CRITICAL` | PR A deletes `DeprecatedHelper` while PR B adds a call or import to it |
| **`CONTRACT_DRIFT`** | `CRITICAL` | PR A drops `UserAccount.legacyTier` while PR B newly reads `account.legacyTier` |
| **`TRANSITIVE_CLASH`** | `HIGH`/`MEDIUM` | 2-hop call-graph clash: PR A breaks `lowLevelCharge`, unchanged `processOrder` calls it, and PR B adds a new caller of `processOrder` |
| **`ENV_VAR_REMOVED`** | `HIGH` | PR A retires `LEGACY_BILLING_TOKEN` while PR B adds `process.env.LEGACY_BILLING_TOKEN` |
| **`BEHAVIORAL_HOTZONE`** | `MEDIUM` | PR A rewrites `calculateTax` logic while PR B adds new callers depending on it |
| **`TEXT_CONFLICT`** | `HIGH` | In-memory `git merge-tree --write-tree` (with legacy fallback) detects overlapping text hunks |

Symbol matching is **package-, import-, and receiver-type-scoped**, so modifying `User.Save` or removing `User.ID` will **not** false-positive against `Cache.Save` or `Cache.ID`. Every semantic finding is cross-checked with `git merge-tree` and tagged **`GIT SAYS CLEAN MERGE!`** whenever Git's text merger would have silently allowed both PRs to merge.

---

## Quick Start

Requires Go 1.24+ and `git`. Zero external dependencies.

```bash
# Run unit tests & real multi-branch Git integration tests with race detector
go test -race -v ./...

# Run the self-contained 5-branch demo (spins up a temp Git repo with 0 text conflicts!)
go run ./cmd/clashgraph demo --html clashgraph_demo.html

# Scan all open branches in ANY local Git repository against `main`
go run ./cmd/clashgraph scan --repo /path/to/repo --base main

# Scan live open Pull Requests directly via the GitHub API (no local clone needed!)
go run ./cmd/clashgraph scan --github owner/repo --format markdown --fail-on critical

# Export an interactive HTML5 Cross-PR Collision Graph
go run ./cmd/clashgraph scan --repo . --base main --format html --out clashgraph.html
```

---

## Sample Output (`clashgraph demo`)

```text
=== ClashGraph Cross-PR Semantic Analysis [4 COLLISION(S) DETECTED] ===
  Base Branch:        main
  Branches Scanned:   5 (chore/readme-badge, feat/loyalty-banner, feat/multi-currency-billing, feat/promo-checkout, feat/user-schema-v2)
  Collisions:         CRITICAL=2 | HIGH=1 | MEDIUM=1
  Hidden From Git:    4 semantic collision(s) where `git merge-tree` reports 0 text conflicts!

--- Detected Cross-PR Collisions ---

  [CLASH-001] CRITICAL | SIGNATURE_CLASH  (GIT SAYS CLEAN MERGE!)
    Branches: feat/multi-currency-billing  --->  feat/promo-checkout
    Symbol:   chargeCustomer
    Detail:   Signature changed from `function chargeCustomer(userId, amount)` to `function chargeCustomer(userId, amount, currency)` in src/billing.ts; new call at src/promo.ts:6 passes 2 argument(s).
    Action:   Merge `feat/multi-currency-billing` first, then rebase `feat/promo-checkout` and update src/promo.ts:6.

  [CLASH-002] CRITICAL | CONTRACT_DRIFT  (GIT SAYS CLEAN MERGE!)
    Branches: feat/user-schema-v2  --->  feat/loyalty-banner
    Symbol:   UserAccount.legacyTier
    Action:   Merge `feat/user-schema-v2` first, then rebase `feat/loyalty-banner` and update src/loyalty.ts:4.

  [CLASH-003] HIGH | ENV_VAR_REMOVED  (GIT SAYS CLEAN MERGE!)
    Branches: feat/multi-currency-billing  --->  feat/promo-checkout
    Symbol:   LEGACY_BILLING_TOKEN

  [CLASH-004] MEDIUM | BEHAVIORAL_HOTZONE  (GIT SAYS CLEAN MERGE!)
    Branches: feat/multi-currency-billing  --->  feat/promo-checkout
    Symbol:   calculateTax

--- Recommended Safe Merge Order ---
  Wave 1: [chore/readme-badge, feat/multi-currency-billing, feat/user-schema-v2]
          No upstream breaking dependencies — safe to merge first in parallel.
  Wave 2: [feat/loyalty-banner, feat/promo-checkout]
          Rebase onto updated base after [feat/multi-currency-billing, feat/user-schema-v2] merges, then fix flagged call sites/contracts.
```

---

## Project Layout

```text
clashgraph/
├── cmd/clashgraph/
│   └── main.go                  # CLI (`scan`, `demo`)
├── internal/
│   ├── model/types.go           # BranchDelta, Collision, MergeWave, AnalysisReport
│   ├── gitrepo/git.go           # Zero-checkout Git object & merge-tree inspector
│   ├── extract/
│   │   ├── extract.go           # Go AST, TypeScript/JS & Python fact extractors
│   │   └── extract_test.go      # Multi-language extractor unit tests
│   ├── analyzer/
│   │   ├── analyzer.go          # Per-branch delta & N×N semantic collision engine
│   │   ├── planner.go           # Topological safe merge-order wave planner
│   │   └── analyzer_test.go     # Real multi-branch Git integration tests
│   └── report/report.go         # Terminal matrix, PR Markdown, JSON & HTML5 SVG graph
└── docs/
    └── how-it-works.md          # Architecture & detection rules deep dive
```

## License

MIT — see [LICENSE](LICENSE).
