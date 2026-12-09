// Package analyzer computes per-branch semantic deltas and detects N×N cross-branch
// semantic collisions (signature clashes, removed symbols, contract drift, env var removals,
// behavioral hot-zones, and Git text conflicts) across open feature branches.
package analyzer

import (
	"fmt"
	"sort"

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

	collisions := detectAllCollisions(deltas, isCleanMerge)
	mergePlan := PlanMergeOrder(branches, collisions)

	report := &model.AnalysisReport{
		RepoPath:   repo.Path,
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
	return report, nil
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

		diffFileFacts(beforeFacts, afterFacts, &delta)
	}
	return delta, nil
}

func diffFileFacts(before, after model.FileFacts, out *model.BranchDelta) {
	// 1. Functions: removed, signature/arity changed, or implementation body modified.
	beforeFuncs := make(map[string]model.FuncSig, len(before.Functions))
	for _, f := range before.Functions {
		beforeFuncs[f.Name] = f
	}
	afterFuncs := make(map[string]model.FuncSig, len(after.Functions))
	for _, f := range after.Functions {
		afterFuncs[f.Name] = f
	}

	for name, bf := range beforeFuncs {
		af, exists := afterFuncs[name]
		if !exists {
			out.RemovedFuncs = append(out.RemovedFuncs, bf)
			continue
		}
		if bf.MinArgs != af.MinArgs || bf.MaxArgs != af.MaxArgs {
			out.ChangedSigs = append(out.ChangedSigs, model.SigChange{
				Name:   name,
				File:   af.File,
				Before: bf,
				After:  af,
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
				})
			}
		}
	}

	// 3. Added call sites (compare multiset counts of (name, argCount)).
	beforeCallCounts := make(map[string]int)
	for _, c := range before.Calls {
		key := fmt.Sprintf("%s#%d", c.Name, c.ArgCount)
		beforeCallCounts[key]++
	}
	for _, c := range after.Calls {
		key := fmt.Sprintf("%s#%d", c.Name, c.ArgCount)
		if beforeCallCounts[key] > 0 {
			beforeCallCounts[key]--
			continue
		}
		out.AddedCalls = append(out.AddedCalls, c)
	}

	// 4. Added field accesses.
	beforeFieldCounts := make(map[string]int)
	for _, fr := range before.FieldReads {
		beforeFieldCounts[fr.Field]++
	}
	for _, fr := range after.FieldReads {
		if beforeFieldCounts[fr.Field] > 0 {
			beforeFieldCounts[fr.Field]--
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

func detectAllCollisions(deltas []model.BranchDelta, isCleanMerge func(a, b string) bool) []model.Collision {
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

	// Check every ordered pair (Provider A -> Consumer B)
	for i := 0; i < len(deltas); i++ {
		for j := 0; j < len(deltas); j++ {
			if i == j {
				continue
			}
			prov := deltas[i]
			cons := deltas[j]
			clean := isCleanMerge(prov.Branch, cons.Branch)

			// 1. SIGNATURE_CLASH: Provider changed fn signature/arity, Consumer added incompatible call.
			for _, sc := range prov.ChangedSigs {
				for _, call := range cons.AddedCalls {
					if call.Name != sc.Name {
						continue
					}
					if !arityCompatible(call.ArgCount, sc.After.MinArgs, sc.After.MaxArgs) {
						addCollision(model.Collision{
							Severity:       model.SeverityCritical,
							Kind:           model.KindSignatureClash,
							ProviderBranch: prov.Branch,
							ConsumerBranch: cons.Branch,
							Symbol:         sc.Name,
							ProviderFile:   sc.File,
							ConsumerFile:   call.File,
							ConsumerLine:   call.Line,
							Summary: fmt.Sprintf(
								"%s changed %s(%d..%s args), but %s calls %s with %d arg(s)",
								prov.Branch, sc.Name, sc.After.MinArgs, formatMaxArgs(sc.After.MaxArgs),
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
			}

			// 2. REMOVED_SYMBOL: Provider removed function, Consumer added call or import of it.
			for _, rf := range prov.RemovedFuncs {
				for _, call := range cons.AddedCalls {
					if call.Name != rf.Name {
						continue
					}
					addCollision(model.Collision{
						Severity:       model.SeverityCritical,
						Kind:           model.KindRemovedSymbol,
						ProviderBranch: prov.Branch,
						ConsumerBranch: cons.Branch,
						Symbol:         rf.Name,
						ProviderFile:   rf.File,
						ConsumerFile:   call.File,
						ConsumerLine:   call.Line,
						Summary: fmt.Sprintf(
							"%s removed `%s`, but %s adds a new call to it in %s:%d",
							prov.Branch, rf.Name, cons.Branch, call.File, call.Line,
						),
						Detail: fmt.Sprintf(
							"`%s` was deleted from %s in `%s`, while `%s` introduces a new dependency at %s:%d.",
							rf.SignatureRe, rf.File, prov.Branch, cons.Branch, call.File, call.Line,
						),
						Recommendation: fmt.Sprintf(
							"Merge `%s` first, then rebase `%s` and migrate %s:%d off removed `%s`.",
							prov.Branch, cons.Branch, call.File, call.Line, rf.Name,
						),
						GitCleanMerge: clean,
					})
				}
				for _, imp := range cons.AddedImports {
					if imp != rf.Name {
						continue
					}
					addCollision(model.Collision{
						Severity:       model.SeverityCritical,
						Kind:           model.KindRemovedSymbol,
						ProviderBranch: prov.Branch,
						ConsumerBranch: cons.Branch,
						Symbol:         rf.Name,
						ProviderFile:   rf.File,
						ConsumerFile:   "(import)",
						Summary: fmt.Sprintf(
							"%s removed `%s`, but %s newly imports it",
							prov.Branch, rf.Name, cons.Branch,
						),
						Detail: fmt.Sprintf(
							"Symbol `%s` removed from %s will break new import in `%s`.",
							rf.Name, rf.File, cons.Branch,
						),
						Recommendation: fmt.Sprintf(
							"Merge `%s` first, then update imports in `%s`.",
							prov.Branch, cons.Branch,
						),
						GitCleanMerge: clean,
					})
				}
			}

			// 3. CONTRACT_DRIFT: Provider removed struct/interface/class field, Consumer newly reads `.Field`.
			for _, rf := range prov.RemovedFields {
				for _, fa := range cons.AddedFields {
					if fa.Field != rf.Field {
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
				for _, call := range cons.AddedCalls {
					if call.Name != mf.Name {
						continue
					}
					addCollision(model.Collision{
						Severity:       model.SeverityMedium,
						Kind:           model.KindBehavioralHotzone,
						ProviderBranch: prov.Branch,
						ConsumerBranch: cons.Branch,
						Symbol:         mf.Name,
						ProviderFile:   mf.File,
						ConsumerFile:   call.File,
						ConsumerLine:   call.Line,
						Summary: fmt.Sprintf(
							"%s rewrote `%s` implementation while %s adds new caller at %s:%d",
							prov.Branch, mf.Name, cons.Branch, call.File, call.Line,
						),
						Detail: fmt.Sprintf(
							"Signature of `%s` stayed compatible, but its body changed in `%s` (%s) while `%s` added a new call site at %s:%d.",
							mf.Name, prov.Branch, mf.File, cons.Branch, call.File, call.Line,
						),
						Recommendation: fmt.Sprintf(
							"Re-run integration tests after merging `%s` and `%s` to verify behavioral assumptions.",
							prov.Branch, cons.Branch,
						),
						GitCleanMerge: clean,
					})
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
	// Re-number sequentially after sorting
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
