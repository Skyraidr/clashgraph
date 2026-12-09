// Package analyzer computes per-branch semantic deltas and detects N×N cross-branch
// semantic collisions (package/receiver-scoped signature clashes, removed symbols,
// contract drift, env var removals, behavioral hot-zones, 2-hop transitive call-graph
// clashes, and Git text conflicts) across open feature branches or live GitHub PRs.
package analyzer

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/Skyraidr/clashgraph/internal/extract"
	"github.com/Skyraidr/clashgraph/internal/gitrepo"
	"github.com/Skyraidr/clashgraph/internal/model"
)

// AnalyzeRepo scans `branches` (or all non-base local branches if `branches` is empty)
// against `baseBranch` and returns a complete N×N semantic collision report + merge plan.
func AnalyzeRepo(repo *gitrepo.Repo, baseBranch string, branches []string) (*model.AnalysisReport, error) {
	if baseBranch == "" {
		baseBranch = repo.DefaultBaseBranch()
	}
	if len(branches) == 0 {
		var err error
		branches, err = repo.ListFeatureBranches(baseBranch)
		if err != nil {
			return nil, err
		}
	}
	sort.Strings(branches)

	deltas := make([]model.BranchDelta, 0, len(branches))
	for _, br := range branches {
		d, err := computeBranchDelta(repo, baseBranch, br)
		if err != nil {
			return nil, fmt.Errorf("analyze branch %q: %w", br, err)
		}
		deltas = append(deltas, d)
	}

	// Build base-branch function call graph for 2-hop transitive collision detection.
	baseFuncs := indexBaseFunctions(repo, baseBranch, 500)

	// Pre-compute Git clean-merge status for each unordered branch pair (in memory via git merge-tree).
	cleanMergeCache := make(map[string]bool)
	isCleanMerge := func(a, b string) bool {
		k := a + "\x00" + b
		if a > b {
			k = b + "\x00" + a
		}
		if v, ok := cleanMergeCache[k]; ok {
			return v
		}
		clean := repo.HasCleanMerge(a, b)
		cleanMergeCache[k] = clean
		return clean
	}

	return AnalyzeDeltas(repo.Path, baseBranch, deltas, baseFuncs, isCleanMerge), nil
}

// AnalyzeDeltas runs the complete N×N scoped semantic collision detector and wave planner
// on pre-extracted branch deltas (shared by both local Git inspection and live GitHub PR mode).
func AnalyzeDeltas(
	repoLabel string,
	baseBranch string,
	deltas []model.BranchDelta,
	baseFuncs []model.FuncSig,
	isCleanMerge func(a, b string) bool,
) *model.AnalysisReport {
	if isCleanMerge == nil {
		isCleanMerge = func(a, b string) bool { return true }
	}
	branches := make([]string, len(deltas))
	for i, d := range deltas {
		branches[i] = d.Branch
	}

	collisions := detectAllCollisions(deltas, baseFuncs, isCleanMerge)
	mergePlan := PlanMergeOrder(branches, collisions)

	report := &model.AnalysisReport{
		RepoPath:   repoLabel,
		BaseBranch: baseBranch,
		Branches:   deltas,
		Collisions: collisions,
		MergePlan:  mergePlan,
	}
	for _, c := range collisions {
		switch c.Severity {
		case model.SeverityCritical:
			report.CriticalCount++
		case model.SeverityHigh:
			report.HighCount++
		case model.SeverityMedium:
			report.MediumCount++
		}
		if c.GitCleanMerge && c.Kind != model.KindTextConflict {
			report.CleanGitHidden++
		}
	}
	return report
}

func indexBaseFunctions(repo *gitrepo.Repo, baseBranch string, maxFiles int) []model.FuncSig {
	files, err := repo.ListFiles(baseBranch)
	if err != nil {
		return nil
	}
	var funcs []model.FuncSig
	scanned := 0
	for _, f := range files {
		if extract.SupportedLanguage(f) == "" {
			continue
		}
		if scanned >= maxFiles {
			break
		}
		scanned++
		raw, ok, err := repo.ShowFile(baseBranch, f)
		if err != nil || !ok {
			continue
		}
		facts := extract.ExtractFile(f, raw)
		funcs = append(funcs, facts.Functions...)
	}
	return funcs
}

func computeBranchDelta(repo *gitrepo.Repo, baseBranch, branch string) (model.BranchDelta, error) {
	mb, err := repo.MergeBase(baseBranch, branch)
	if err != nil {
		return model.BranchDelta{}, err
	}
	changes, err := repo.DiffFiles(mb, branch)
	if err != nil {
		return model.BranchDelta{}, err
	}

	delta := model.BranchDelta{
		Branch:    branch,
		MergeBase: mb,
	}

	for _, ch := range changes {
		delta.ChangedFiles = append(delta.ChangedFiles, ch.Path)
		if extract.SupportedLanguage(ch.Path) == "" {
			continue
		}

		var beforeFacts, afterFacts model.FileFacts
		if ch.Status != "A" {
			if raw, ok, err := repo.ShowFile(mb, ch.Path); err == nil && ok {
				beforeFacts = extract.ExtractFile(ch.Path, raw)
			}
		}
		if ch.Status != "D" {
			if raw, ok, err := repo.ShowFile(branch, ch.Path); err == nil && ok {
				afterFacts = extract.ExtractFile(ch.Path, raw)
			}
		}

		DiffFileFacts(beforeFacts, afterFacts, &delta)
	}
	return delta, nil
}

func funcKey(f model.FuncSig) string {
	if f.Receiver != "" {
		return f.Receiver + "." + f.Name
	}
	return f.Name
}

func displayFuncSymbol(f model.FuncSig) string {
	if f.Receiver != "" {
		return f.Receiver + "." + f.Name
	}
	return f.Name
}

// DiffFileFacts computes semantic deltas between `before` and `after` snapshots of a single file
// and appends them into `out`.
func DiffFileFacts(before, after model.FileFacts, out *model.BranchDelta) {
	// 1. Functions: removed, signature/arity changed, or implementation body modified.
	beforeFuncs := make(map[string]model.FuncSig, len(before.Functions))
	for _, f := range before.Functions {
		beforeFuncs[funcKey(f)] = f
	}
	afterFuncs := make(map[string]model.FuncSig, len(after.Functions))
	for _, f := range after.Functions {
		afterFuncs[funcKey(f)] = f
	}

	for key, bf := range beforeFuncs {
		af, exists := afterFuncs[key]
		if !exists {
			out.RemovedFuncs = append(out.RemovedFuncs, bf)
			continue
		}
		if bf.MinArgs != af.MinArgs || bf.MaxArgs != af.MaxArgs {
			out.ChangedSigs = append(out.ChangedSigs, model.SigChange{
				Name:     af.Name,
				File:     af.File,
				Language: af.Language,
				Package:  af.Package,
				Receiver: af.Receiver,
				Before:   bf,
				After:    af,
			})
		} else if bf.BodyHash != "" && af.BodyHash != "" && bf.BodyHash != af.BodyHash {
			out.ModifiedFuncs = append(out.ModifiedFuncs, af)
		}
	}

	// 2. Types / Structs / Interfaces: removed fields.
	beforeTypes := make(map[string]model.TypeDef, len(before.Types))
	for _, t := range before.Types {
		beforeTypes[t.Name] = t
	}
	afterTypes := make(map[string]model.TypeDef, len(after.Types))
	for _, t := range after.Types {
		afterTypes[t.Name] = t
	}
	for tName, bt := range beforeTypes {
		at, exists := afterTypes[tName]
		afterFieldSet := make(map[string]bool)
		if exists {
			for _, f := range at.Fields {
				afterFieldSet[f] = true
			}
		}
		for _, f := range bt.Fields {
			if !afterFieldSet[f] {
				out.RemovedFields = append(out.RemovedFields, model.FieldRemoval{
					TypeName: tName,
					Field:    f,
					File:     bt.File,
					Language: bt.Language,
					Package:  bt.Package,
				})
			}
		}
	}

	// 3. Added call sites (compare multiset counts of (qualifier, receiverType, name, argCount)).
	beforeCallCounts := make(map[string]int)
	for _, c := range before.Calls {
		key := fmt.Sprintf("%s|%s|%s#%d", c.Qualifier, c.ReceiverType, c.Name, c.ArgCount)
		beforeCallCounts[key]++
	}
	for _, c := range after.Calls {
		key := fmt.Sprintf("%s|%s|%s#%d", c.Qualifier, c.ReceiverType, c.Name, c.ArgCount)
		if beforeCallCounts[key] > 0 {
			beforeCallCounts[key]--
			continue
		}
		out.AddedCalls = append(out.AddedCalls, c)
	}

	// 4. Added field accesses.
	beforeFieldCounts := make(map[string]int)
	for _, fr := range before.FieldReads {
		key := fmt.Sprintf("%s|%s|%s", fr.Receiver, fr.ReceiverType, fr.Field)
		beforeFieldCounts[key]++
	}
	for _, fr := range after.FieldReads {
		key := fmt.Sprintf("%s|%s|%s", fr.Receiver, fr.ReceiverType, fr.Field)
		if beforeFieldCounts[key] > 0 {
			beforeFieldCounts[key]--
			continue
		}
		out.AddedFields = append(out.AddedFields, fr)
	}

	// 5. Env vars added & removed.
	beforeEnv := make(map[string]model.EnvRef)
	for _, e := range before.EnvVars {
		beforeEnv[e.Name] = e
	}
	afterEnv := make(map[string]model.EnvRef)
	for _, e := range after.EnvVars {
		afterEnv[e.Name] = e
	}
	for name, e := range beforeEnv {
		if _, ok := afterEnv[name]; !ok {
			out.RemovedEnv = append(out.RemovedEnv, e)
		}
	}
	for name, e := range afterEnv {
		if _, ok := beforeEnv[name]; !ok {
			out.AddedEnv = append(out.AddedEnv, e)
		}
	}

	// 6. Added imports.
	beforeImp := make(map[string]bool)
	for _, imp := range before.Imports {
		beforeImp[imp] = true
	}
	for _, imp := range after.Imports {
		if !beforeImp[imp] {
			out.AddedImports = append(out.AddedImports, imp)
		}
	}
}

// ============================================================================
// Scoped Symbol Resolution (eliminates bare-name false positives across packages/types)
// ============================================================================

func funcMatchesCall(fn model.FuncSig, call model.CallSite) bool {
	if call.Name != fn.Name {
		return false
	}
	// Never match across different languages (e.g. Go vs Python)
	if fn.Language != "" && call.Language != "" && fn.Language != call.Language {
		return false
	}

	// Method vs free-function receiver scoping:
	if fn.Receiver != "" {
		// Provider is a method on `fn.Receiver` (e.g. `User.Save`).
		// An unqualified call `Save()` cannot invoke a receiver method.
		if call.Qualifier == "" && call.ReceiverType == "" {
			return false
		}
		// If consumer's receiver type is resolved, it MUST match `fn.Receiver`!
		// (Eliminates `User.Save` vs `Cache.Save` false positives!)
		if call.ReceiverType != "" && !strings.EqualFold(call.ReceiverType, fn.Receiver) {
			return false
		}
		// If receiver type isn't statically known, check if receiver variable name contradicts
		// or check package/import compatibility.
		return scopeAllowsReference(fn.Language, fn.File, fn.Package, fn.Name, call.File, call.Package, call.ModuleImports, call.ImportedSymbols)
	}

	// Provider is a top-level/package function (`fn.Receiver == ""`).
	if fn.Language == "go" {
		if call.ReceiverType != "" {
			// Consumer is calling a method on a typed receiver, NOT a package function!
			return false
		}
		if call.Package == fn.Package && filepath.Dir(call.File) == filepath.Dir(fn.File) {
			// Same package: call must be unqualified (`Charge(...)`), not `other.Charge(...)`.
			return call.Qualifier == ""
		}
		// Different package: must be exported, consumer must import provider's package,
		// and qualifier must match the provider package name.
		if !fn.Exported {
			return false
		}
		if call.Qualifier != "" && call.Qualifier != fn.Package {
			return false
		}
		return importsMatchProvider(fn.Language, fn.File, fn.Package, fn.Name, call.ModuleImports, call.ImportedSymbols)
	}

	// TS/JS & Python free functions:
	if call.ReceiverType != "" {
		// Consumer is calling a method on a known class/type, not this free function.
		return false
	}
	if call.Qualifier != "" {
		// `obj.foo()` only matches top-level `foo` if `obj` matches the provider's module stem (e.g. `billing.chargeCustomer()`).
		if !strings.EqualFold(call.Qualifier, extract.ModuleStem(fn.File)) {
			return false
		}
	}
	return scopeAllowsReference(fn.Language, fn.File, fn.Package, fn.Name, call.File, call.Package, call.ModuleImports, call.ImportedSymbols)
}

var genericFieldNames = map[string]bool{
	"ID": true, "id": true, "Name": true, "name": true, "Type": true, "type": true,
	"Key": true, "key": true, "Value": true, "value": true, "Data": true, "data": true,
	"Status": true, "status": true, "Code": true, "code": true, "State": true, "state": true,
}

func fieldRemovalMatchesAccess(rf model.FieldRemoval, fa model.FieldAccess) bool {
	if fa.Field != rf.Field {
		return false
	}
	if rf.Language != "" && fa.Language != "" && rf.Language != fa.Language {
		return false
	}
	// If consumer resolved the receiver type (e.g. `u *User` vs `o *Order`), require exact match!
	if fa.ReceiverType != "" && !strings.EqualFold(fa.ReceiverType, rf.TypeName) {
		return false
	}
	// If the field name is generic (e.g. `.ID`, `.Name`, `.Status`) and receiver type is unknown,
	// require either same package/directory OR explicit import of the provider's module/type.
	if genericFieldNames[rf.Field] && fa.ReceiverType == "" {
		sameDir := filepath.Dir(rf.File) == filepath.Dir(fa.File)
		if !sameDir && !importsMatchProvider(rf.Language, rf.File, rf.Package, rf.TypeName, fa.ModuleImports, fa.ImportedSymbols) {
			return false
		}
	}
	return scopeAllowsReference(rf.Language, rf.File, rf.Package, rf.TypeName, fa.File, fa.Package, fa.ModuleImports, fa.ImportedSymbols)
}

func scopeAllowsReference(
	provLang, provFile, provPkg, provSym string,
	consFile, consPkg string,
	consModImports, consSymImports []string,
) bool {
	if provFile == consFile {
		return true
	}
	if provLang == "go" {
		if provPkg != "" && consPkg != "" && provPkg == consPkg && filepath.Dir(provFile) == filepath.Dir(consFile) {
			return true
		}
		return importsMatchProvider(provLang, provFile, provPkg, provSym, consModImports, consSymImports)
	}
	// For TS/JS & Python: if consumer explicitly imports modules/symbols, verify at least one
	// points to the provider's module or symbol; if consumer has NO imports at all, allow same-dir.
	if len(consModImports) > 0 || len(consSymImports) > 0 {
		return importsMatchProvider(provLang, provFile, provPkg, provSym, consModImports, consSymImports)
	}
	return filepath.Dir(provFile) == filepath.Dir(consFile)
}

func importsMatchProvider(provLang, provFile, provPkg, provSym string, modImports, symImports []string) bool {
	stem := extract.ModuleStem(provFile)
	provDir := filepath.ToSlash(filepath.Dir(provFile))
	for _, sym := range symImports {
		if sym == provSym || (provPkg != "" && (sym == provPkg || strings.HasSuffix(sym, "/"+provPkg))) {
			return true
		}
	}
	for _, imp := range modImports {
		norm := strings.TrimSuffix(strings.TrimSuffix(strings.TrimSuffix(imp, ".ts"), ".js"), ".py")
		if provLang == "go" {
			if provPkg != "" && (norm == provPkg || strings.HasSuffix(norm, "/"+provPkg)) {
				return true
			}
			if provDir != "." && strings.HasSuffix(norm, "/"+provDir) {
				return true
			}
		} else {
			// Match `./billing`, `../src/billing`, `pkg.billing`, `billing`
			lastSlash := norm
			if idx := strings.LastIndex(norm, "/"); idx >= 0 {
				lastSlash = norm[idx+1:]
			}
			if idx := strings.LastIndex(lastSlash, "."); idx >= 0 {
				lastSlash = lastSlash[idx+1:]
			}
			if strings.EqualFold(lastSlash, stem) {
				return true
			}
		}
	}
	return false
}

// ============================================================================
// N×N Direct + 2-Hop Transitive Collision Detection
// ============================================================================

func detectAllCollisions(
	deltas []model.BranchDelta,
	baseFuncs []model.FuncSig,
	isCleanMerge func(a, b string) bool,
) []model.Collision {
	var collisions []model.Collision
	seen := make(map[string]bool)
	nextID := 1

	addCollision := func(c model.Collision) {
		dedupKey := fmt.Sprintf("%s|%s|%s|%s|%s", c.Kind, c.ProviderBranch, c.ConsumerBranch, c.Symbol, c.ConsumerFile)
		if seen[dedupKey] {
			return
		}
		seen[dedupKey] = true
		c.ID = fmt.Sprintf("CLASH-%03d", nextID)
		nextID++
		collisions = append(collisions, c)
	}

	// Build reverse call index on base branch: calleeName -> []callerFuncSig
	baseCallersOf := make(map[string][]model.FuncSig)
	for _, bf := range baseFuncs {
		for _, callee := range bf.Calls {
			if callee != bf.Name {
				baseCallersOf[callee] = append(baseCallersOf[callee], bf)
			}
		}
	}

	// Check every ordered pair (Provider A -> Consumer B)
	for i := 0; i < len(deltas); i++ {
		for j := 0; j < len(deltas); j++ {
			if i == j {
				continue
			}
			prov := deltas[i]
			cons := deltas[j]
			clean := isCleanMerge(prov.Branch, cons.Branch)

			provChangedFiles := make(map[string]bool, len(prov.ChangedFiles))
			for _, f := range prov.ChangedFiles {
				provChangedFiles[f] = true
			}

			// 1. SIGNATURE_CLASH: Provider changed fn signature/arity, Consumer added incompatible call.
			for _, sc := range prov.ChangedSigs {
				sym := displayFuncSymbol(sc.After)
				for _, call := range cons.AddedCalls {
					if !funcMatchesCall(sc.After, call) {
						continue
					}
					if !arityCompatible(call.ArgCount, sc.After.MinArgs, sc.After.MaxArgs) {
						addCollision(model.Collision{
							Severity:       model.SeverityCritical,
							Kind:           model.KindSignatureClash,
							ProviderBranch: prov.Branch,
							ConsumerBranch: cons.Branch,
							Symbol:         sym,
							ProviderFile:   sc.File,
							ConsumerFile:   call.File,
							ConsumerLine:   call.Line,
							Summary: fmt.Sprintf(
								"%s changed %s(%d..%s args), but %s calls %s with %d arg(s)",
								prov.Branch, sym, sc.After.MinArgs, formatMaxArgs(sc.After.MaxArgs),
								cons.Branch, call.Name, call.ArgCount,
							),
							Detail: fmt.Sprintf(
								"Signature changed from `%s` to `%s` in %s; new call at %s:%d passes %d argument(s).",
								sc.Before.SignatureRe, sc.After.SignatureRe, sc.File, call.File, call.Line, call.ArgCount,
							),
							Recommendation: fmt.Sprintf(
								"Merge `%s` first, then rebase `%s` and update %s:%d to match `%s`.",
								prov.Branch, cons.Branch, call.File, call.Line, sc.After.SignatureRe,
							),
							GitCleanMerge: clean,
						})
					}
				}

				// 1b. 2-Hop TRANSITIVE_CLASH: unchanged mid() in base calls broken fn, Consumer adds call to mid().
				for _, mid := range baseCallersOf[sc.Name] {
					if mid.Language != sc.Language || provChangedFiles[mid.File] {
						continue
					}
					for _, call := range cons.AddedCalls {
						if !funcMatchesCall(mid, call) {
							continue
						}
						chainSym := fmt.Sprintf("%s -> %s", displayFuncSymbol(mid), sym)
						addCollision(model.Collision{
							Severity:       model.SeverityHigh,
							Kind:           model.KindTransitiveClash,
							ProviderBranch: prov.Branch,
							ConsumerBranch: cons.Branch,
							Symbol:         chainSym,
							ProviderFile:   sc.File,
							ConsumerFile:   call.File,
							ConsumerLine:   call.Line,
							Summary: fmt.Sprintf(
								"2-hop clash: %s calls `%s`, which calls `%s` whose signature changed in %s",
								cons.Branch, displayFuncSymbol(mid), sym, prov.Branch,
							),
							Detail: fmt.Sprintf(
								"`%s` (%s) on base calls `%s` without being updated by `%s`, while `%s` adds a new caller at %s:%d.",
								displayFuncSymbol(mid), mid.File, sym, prov.Branch, cons.Branch, call.File, call.Line,
							),
							Recommendation: fmt.Sprintf(
								"Update `%s` (%s) in `%s`, then rebase `%s` and re-test.",
								displayFuncSymbol(mid), mid.File, prov.Branch, cons.Branch,
							),
							GitCleanMerge: clean,
						})
					}
				}
			}

			// 2. REMOVED_SYMBOL: Provider removed function, Consumer added call or import of it.
			for _, rf := range prov.RemovedFuncs {
				sym := displayFuncSymbol(rf)
				for _, call := range cons.AddedCalls {
					if !funcMatchesCall(rf, call) {
						continue
					}
					addCollision(model.Collision{
						Severity:       model.SeverityCritical,
						Kind:           model.KindRemovedSymbol,
						ProviderBranch: prov.Branch,
						ConsumerBranch: cons.Branch,
						Symbol:         sym,
						ProviderFile:   rf.File,
						ConsumerFile:   call.File,
						ConsumerLine:   call.Line,
						Summary: fmt.Sprintf(
							"%s removed `%s`, but %s adds a new call to it in %s:%d",
							prov.Branch, sym, cons.Branch, call.File, call.Line,
						),
						Detail: fmt.Sprintf(
							"`%s` was deleted from %s in `%s`, while `%s` introduces a new dependency at %s:%d.",
							rf.SignatureRe, rf.File, prov.Branch, cons.Branch, call.File, call.Line,
						),
						Recommendation: fmt.Sprintf(
							"Merge `%s` first, then rebase `%s` and migrate %s:%d off removed `%s`.",
							prov.Branch, cons.Branch, call.File, call.Line, sym,
						),
						GitCleanMerge: clean,
					})
				}
				for _, imp := range cons.AddedImports {
					if imp != rf.Name || rf.Receiver != "" {
						continue
					}
					addCollision(model.Collision{
						Severity:       model.SeverityCritical,
						Kind:           model.KindRemovedSymbol,
						ProviderBranch: prov.Branch,
						ConsumerBranch: cons.Branch,
						Symbol:         sym,
						ProviderFile:   rf.File,
						ConsumerFile:   "(import)",
						Summary: fmt.Sprintf(
							"%s removed `%s`, but %s newly imports it",
							prov.Branch, sym, cons.Branch,
						),
						Detail: fmt.Sprintf(
							"Symbol `%s` removed from %s will break new import in `%s`.",
							sym, rf.File, cons.Branch,
						),
						Recommendation: fmt.Sprintf(
							"Merge `%s` first, then update imports in `%s`.",
							prov.Branch, cons.Branch,
						),
						GitCleanMerge: clean,
					})
				}

				// 2b. 2-Hop TRANSITIVE_CLASH via removed function
				for _, mid := range baseCallersOf[rf.Name] {
					if mid.Language != rf.Language || provChangedFiles[mid.File] {
						continue
					}
					for _, call := range cons.AddedCalls {
						if !funcMatchesCall(mid, call) {
							continue
						}
						chainSym := fmt.Sprintf("%s -> %s", displayFuncSymbol(mid), sym)
						addCollision(model.Collision{
							Severity:       model.SeverityHigh,
							Kind:           model.KindTransitiveClash,
							ProviderBranch: prov.Branch,
							ConsumerBranch: cons.Branch,
							Symbol:         chainSym,
							ProviderFile:   rf.File,
							ConsumerFile:   call.File,
							ConsumerLine:   call.Line,
							Summary: fmt.Sprintf(
								"2-hop clash: %s calls `%s`, which depends on `%s` removed by %s",
								cons.Branch, displayFuncSymbol(mid), sym, prov.Branch,
							),
							Detail: fmt.Sprintf(
								"`%s` (%s) on base calls removed `%s`, while `%s` adds a new caller at %s:%d.",
								displayFuncSymbol(mid), mid.File, sym, cons.Branch, call.File, call.Line,
							),
							Recommendation: fmt.Sprintf(
								"Update `%s` (%s) before merging `%s` and `%s`.",
								displayFuncSymbol(mid), mid.File, prov.Branch, cons.Branch,
							),
							GitCleanMerge: clean,
						})
					}
				}
			}

			// 3. CONTRACT_DRIFT: Provider removed struct/interface/class field, Consumer newly reads `.Field`.
			for _, rf := range prov.RemovedFields {
				for _, fa := range cons.AddedFields {
					if !fieldRemovalMatchesAccess(rf, fa) {
						continue
					}
					addCollision(model.Collision{
						Severity:       model.SeverityCritical,
						Kind:           model.KindContractDrift,
						ProviderBranch: prov.Branch,
						ConsumerBranch: cons.Branch,
						Symbol:         fmt.Sprintf("%s.%s", rf.TypeName, rf.Field),
						ProviderFile:   rf.File,
						ConsumerFile:   fa.File,
						ConsumerLine:   fa.Line,
						Summary: fmt.Sprintf(
							"%s removed field `%s.%s`, but %s newly reads `.%s` at %s:%d",
							prov.Branch, rf.TypeName, rf.Field, cons.Branch, fa.Field, fa.File, fa.Line,
						),
						Detail: fmt.Sprintf(
							"Data contract field `%s` was removed from `%s` (%s), while `%s` reads `.%s` at %s:%d.",
							rf.Field, rf.TypeName, rf.File, cons.Branch, fa.Field, fa.File, fa.Line,
						),
						Recommendation: fmt.Sprintf(
							"Merge `%s` first, then rebase `%s` and update %s:%d to use the replacement field.",
							prov.Branch, cons.Branch, fa.File, fa.Line,
						),
						GitCleanMerge: clean,
					})
				}
			}

			// 4. ENV_VAR_REMOVED: Provider removed env var, Consumer newly reads it.
			for _, re := range prov.RemovedEnv {
				for _, ae := range cons.AddedEnv {
					if ae.Name != re.Name {
						continue
					}
					addCollision(model.Collision{
						Severity:       model.SeverityHigh,
						Kind:           model.KindEnvVarRemoved,
						ProviderBranch: prov.Branch,
						ConsumerBranch: cons.Branch,
						Symbol:         re.Name,
						ProviderFile:   re.File,
						ConsumerFile:   ae.File,
						ConsumerLine:   ae.Line,
						Summary: fmt.Sprintf(
							"%s retired env var `%s`, but %s adds a new read at %s:%d",
							prov.Branch, re.Name, cons.Branch, ae.File, ae.Line,
						),
						Detail: fmt.Sprintf(
							"Environment variable `%s` was removed in %s while `%s` newly depends on it at %s:%d.",
							re.Name, re.File, cons.Branch, ae.File, ae.Line,
						),
						Recommendation: fmt.Sprintf(
							"Align `%s` with the new config key introduced in `%s` before merging.",
							cons.Branch, prov.Branch,
						),
						GitCleanMerge: clean,
					})
				}
			}

			// 5. BEHAVIORAL_HOTZONE: Provider changed function implementation body, Consumer added new callers.
			for _, mf := range prov.ModifiedFuncs {
				sym := displayFuncSymbol(mf)
				for _, call := range cons.AddedCalls {
					if !funcMatchesCall(mf, call) {
						continue
					}
					addCollision(model.Collision{
						Severity:       model.SeverityMedium,
						Kind:           model.KindBehavioralHotzone,
						ProviderBranch: prov.Branch,
						ConsumerBranch: cons.Branch,
						Symbol:         sym,
						ProviderFile:   mf.File,
						ConsumerFile:   call.File,
						ConsumerLine:   call.Line,
						Summary: fmt.Sprintf(
							"%s rewrote `%s` implementation while %s adds new caller at %s:%d",
							prov.Branch, sym, cons.Branch, call.File, call.Line,
						),
						Detail: fmt.Sprintf(
							"Signature of `%s` stayed compatible, but its body changed in `%s` (%s) while `%s` added a new call site at %s:%d.",
							sym, prov.Branch, mf.File, cons.Branch, call.File, call.Line,
						),
						Recommendation: fmt.Sprintf(
							"Re-run integration tests after merging `%s` and `%s` to verify behavioral assumptions.",
							prov.Branch, cons.Branch,
						),
						GitCleanMerge: clean,
					})
				}

				// 5b. 2-Hop behavioral transitive hotzone
				for _, mid := range baseCallersOf[mf.Name] {
					if mid.Language != mf.Language || provChangedFiles[mid.File] {
						continue
					}
					for _, call := range cons.AddedCalls {
						if !funcMatchesCall(mid, call) {
							continue
						}
						chainSym := fmt.Sprintf("%s -> %s", displayFuncSymbol(mid), sym)
						addCollision(model.Collision{
							Severity:       model.SeverityMedium,
							Kind:           model.KindTransitiveClash,
							ProviderBranch: prov.Branch,
							ConsumerBranch: cons.Branch,
							Symbol:         chainSym,
							ProviderFile:   mf.File,
							ConsumerFile:   call.File,
							ConsumerLine:   call.Line,
							Summary: fmt.Sprintf(
								"2-hop behavioral hotzone: %s calls `%s` -> `%s` rewritten by %s",
								cons.Branch, displayFuncSymbol(mid), sym, prov.Branch,
							),
							Detail: fmt.Sprintf(
								"`%s` (%s) invokes `%s`, whose body changed in `%s`, while `%s` adds a caller at %s:%d.",
								displayFuncSymbol(mid), mid.File, sym, prov.Branch, cons.Branch, call.File, call.Line,
							),
							Recommendation: fmt.Sprintf(
								"Run end-to-end tests covering `%s` after merging `%s` and `%s`.",
								displayFuncSymbol(mid), prov.Branch, cons.Branch,
							),
							GitCleanMerge: clean,
						})
					}
				}
			}
		}
	}

	// 6. Unordered check for actual Git text merge conflicts (via git merge-tree).
	for i := 0; i < len(deltas); i++ {
		for j := i + 1; j < len(deltas); j++ {
			a, b := deltas[i], deltas[j]
			if !isCleanMerge(a.Branch, b.Branch) {
				shared := intersectingFiles(a.ChangedFiles, b.ChangedFiles)
				fileLabel := "(multiple files)"
				if len(shared) > 0 {
					fileLabel = shared[0]
				}
				addCollision(model.Collision{
					Severity:       model.SeverityHigh,
					Kind:           model.KindTextConflict,
					ProviderBranch: a.Branch,
					ConsumerBranch: b.Branch,
					Symbol:         fileLabel,
					ProviderFile:   fileLabel,
					ConsumerFile:   fileLabel,
					Summary: fmt.Sprintf(
						"Git text merge conflict between `%s` and `%s` in %s",
						a.Branch, b.Branch, fileLabel,
					),
					Detail: fmt.Sprintf(
						"`git merge-tree` detected conflicting hunks across %d shared file(s).",
						len(shared),
					),
					Recommendation: fmt.Sprintf(
						"Merge `%s` first, then rebase `%s` onto `%s`.",
						a.Branch, b.Branch, "base",
					),
					GitCleanMerge: false,
				})
			}
		}
	}

	sevRank := map[model.Severity]int{
		model.SeverityCritical: 0,
		model.SeverityHigh:     1,
		model.SeverityMedium:   2,
	}
	sort.Slice(collisions, func(i, j int) bool {
		if sevRank[collisions[i].Severity] != sevRank[collisions[j].Severity] {
			return sevRank[collisions[i].Severity] < sevRank[collisions[j].Severity]
		}
		if collisions[i].ProviderBranch != collisions[j].ProviderBranch {
			return collisions[i].ProviderBranch < collisions[j].ProviderBranch
		}
		return collisions[i].ConsumerBranch < collisions[j].ConsumerBranch
	})
	for idx := range collisions {
		collisions[idx].ID = fmt.Sprintf("CLASH-%03d", idx+1)
	}

	return collisions
}

func arityCompatible(argCount, minArgs, maxArgs int) bool {
	if argCount < minArgs {
		return false
	}
	if maxArgs >= 0 && argCount > maxArgs {
		return false
	}
	return true
}

func formatMaxArgs(maxArgs int) string {
	if maxArgs < 0 {
		return "∞"
	}
	return fmt.Sprintf("%d", maxArgs)
}

func intersectingFiles(a, b []string) []string {
	set := make(map[string]bool, len(a))
	for _, f := range a {
		set[f] = true
	}
	var out []string
	for _, f := range b {
		if set[f] {
			out = append(out, f)
		}
	}
	sort.Strings(out)
	return out
}
