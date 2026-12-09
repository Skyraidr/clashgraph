# How ClashGraph Works

## 1. Zero-Checkout Git Inspection (`internal/gitrepo/git.go`)
ClashGraph never modifies your working tree, never creates temporary commits, and never runs `git checkout`. For each open branch $B$:
- Computes the exact branch point via `git merge-base <base> <B>`.
- Lists changed files via `git diff --name-status`.
- Reads before/after file snapshots directly from Git's object store via `git show <ref>:<path>`.
- Checks whether Git itself would report a clean merge between any pair $(A, B)$ in memory via `git merge-tree --write-tree A B`.

## 2. Multi-Language Semantic Fact Extraction (`internal/extract/extract.go`)
For every changed file in a supported language, ClashGraph extracts:
- **Go (`.go`)**: Full AST extraction via Go's standard library `go/parser` + `go/ast`.
- **TypeScript / JavaScript (`.ts`, `.tsx`, `.js`, `.jsx`, `.mjs`)**: Comment-stripped signature, arrow-function, interface/class field, balanced-paren call-site arity, property-read, import, and `process.env` extraction.
- **Python (`.py`)**: Indentation-aware `def` arity (excluding `self`/`cls`), class/dataclass fields, balanced-paren call sites, attribute reads, `from ... import`, and `os.getenv` / `os.environ` extraction.

Each branch is distilled into a **Semantic Delta** (`BranchDelta`):
- **Provider changes**: functions removed, function signatures/arities changed, struct/interface/class fields removed, env vars retired, function bodies modified (via whitespace-normalized SHA-256 hashes).
- **Consumer additions**: newly added call sites (with exact argument count), newly added field accesses, newly added env var reads, newly added imports.

## 3. N×N Collision Graph & Safe Merge-Order Planner (`internal/analyzer/`)
For every ordered pair `(Provider A, Consumer B)`, ClashGraph checks six collision classes:
1. **`SIGNATURE_CLASH` (`CRITICAL`)**: Provider changed a function's `(min_args, max_args)` arity and Consumer added a call with an incompatible argument count.
2. **`REMOVED_SYMBOL` (`CRITICAL`)**: Provider deleted a function while Consumer added a call or import referencing it.
3. **`CONTRACT_DRIFT` (`CRITICAL`)**: Provider removed a field from a struct/interface/class while Consumer newly reads `.field`.
4. **`ENV_VAR_REMOVED` (`HIGH`)**: Provider retired an env var while Consumer newly reads it.
5. **`BEHAVIORAL_HOTZONE` (`MEDIUM`)**: Provider rewrote a function's body (keeping signature identical) while Consumer added new call sites to it.
6. **`TEXT_CONFLICT` (`HIGH`)**: `git merge-tree` reports conflicting text hunks.

Finally, `PlanMergeOrder` runs topological wave scheduling over the directed `Provider → Consumer` collision graph so independent branches land in **Wave 1** in parallel while dependent consumer branches rebase cleanly in **Wave 2+**.
