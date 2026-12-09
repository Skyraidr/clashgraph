package analyzer

import (
	"fmt"
	"sort"
	"strings"

	"github.com/Skyraidr/clashgraph/internal/model"
)

// PlanMergeOrder computes a conflict-minimizing wave schedule for merging open branches.
//
// Rules:
//   - Branches with ZERO incoming dependencies (i.e. they are never the consumer of a
//     provider's breaking change) can safely merge in Wave 1 in parallel.
//   - Consumer branches whose upstream provider branch makes a breaking signature,
//     symbol, contract, or env-var change are scheduled in a later wave with an explicit
//     rebase instruction so breaking API changes land once and consumers adapt cleanly.
//   - Cycles (mutual collisions) are broken deterministically by picking the branch with
//     fewer incoming critical edges first.
func PlanMergeOrder(branches []string, collisions []model.Collision) []model.MergeWave {
	if len(branches) == 0 {
		return nil
	}

	// Build directed dependency graph: provider -> consumer (meaning provider should merge before consumer).
	deps := make(map[string]map[string]bool, len(branches))
	for _, b := range branches {
		deps[b] = make(map[string]bool)
	}
	for _, c := range collisions {
		if c.ProviderBranch == c.ConsumerBranch {
			continue
		}
		if _, ok := deps[c.ConsumerBranch]; ok {
			deps[c.ConsumerBranch][c.ProviderBranch] = true
		}
	}

	remaining := make(map[string]bool, len(branches))
	for _, b := range branches {
		remaining[b] = true
	}

	var waves []model.MergeWave
	waveNum := 1

	for len(remaining) > 0 {
		var ready []string
		for b := range remaining {
			hasUnmergedDep := false
			for dep := range deps[b] {
				if remaining[dep] {
					hasUnmergedDep = true
					break
				}
			}
			if !hasUnmergedDep {
				ready = append(ready, b)
			}
		}

		// Break any cycle deterministically by picking the node with fewest unmerged dependencies.
		if len(ready) == 0 {
			bestBranch := ""
			bestDeps := 1 << 30
			for b := range remaining {
				cnt := 0
				for dep := range deps[b] {
					if remaining[dep] {
						cnt++
					}
				}
				if cnt < bestDeps || (cnt == bestDeps && (bestBranch == "" || b < bestBranch)) {
					bestDeps = cnt
					bestBranch = b
				}
			}
			ready = []string{bestBranch}
		}

		sort.Strings(ready)

		var note string
		if waveNum == 1 {
			if len(collisions) == 0 {
				note = "All branches are semantically independent — safe to merge in parallel."
			} else {
				note = "No upstream breaking dependencies — safe to merge first in parallel."
			}
		} else {
			var upstream []string
			seenUp := make(map[string]bool)
			for _, b := range ready {
				for dep := range deps[b] {
					if !seenUp[dep] {
						seenUp[dep] = true
						upstream = append(upstream, dep)
					}
				}
			}
			sort.Strings(upstream)
			note = fmt.Sprintf("Rebase onto updated base after [%s] merges, then fix flagged call sites/contracts.", strings.Join(upstream, ", "))
		}

		waves = append(waves, model.MergeWave{
			Wave:     waveNum,
			Branches: ready,
			Note:     note,
		})
		for _, b := range ready {
			delete(remaining, b)
		}
		waveNum++
	}

	return waves
}
