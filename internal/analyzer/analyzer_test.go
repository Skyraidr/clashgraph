package analyzer

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/Skyraidr/clashgraph/internal/gitrepo"
	"github.com/Skyraidr/clashgraph/internal/model"
)

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
}

func writeFile(t *testing.T, dir, rel, content string) {
	t.Helper()
	full := filepath.Join(dir, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestCrossPRSemanticCollisionsAcrossLanguages(t *testing.T) {
	dir := t.TempDir()
	runGit(t, dir, "init", "-b", "main")
	runGit(t, dir, "config", "user.name", "Test")
	runGit(t, dir, "config", "user.email", "test@example.com")

	// Base commit on `main` with Go + Python files
	writeFile(t, dir, "pkg/pay.go", `package pkg

import "os"

type Customer struct {
	ID         string
	LegacyTier string
}

func Charge(id string, amount int) bool {
	return os.Getenv("OLD_KEY") != "" && amount > 0
}

func DeprecatedHelper() string {
	return "old"
}
`)
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "base commit")

	// Branch A: refactors Charge to 3 args, deletes DeprecatedHelper, removes LegacyTier, removes OLD_KEY.
	runGit(t, dir, "checkout", "-b", "feat/refactor-pay", "main")
	writeFile(t, dir, "pkg/pay.go", `package pkg

import "os"

type Customer struct {
	ID string
}

func Charge(id string, amount int, currency string) bool {
	return os.Getenv("NEW_KEY") != "" && amount > 0 && currency != ""
}
`)
	runGit(t, dir, "commit", "-am", "refactor pay API")

	// Branch B: adds brand-new file pkg/checkout.go calling old Charge(2 args), DeprecatedHelper(),
	// reading c.LegacyTier, and reading OLD_KEY -> ZERO Git merge conflicts!
	runGit(t, dir, "checkout", "-b", "feat/new-checkout", "main")
	writeFile(t, dir, "pkg/checkout.go", `package pkg

import "os"

func Checkout(c Customer, total int) bool {
	_ = c.LegacyTier
	_ = DeprecatedHelper()
	_ = os.Getenv("OLD_KEY")
	return Charge(c.ID, total)
}
`)
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "add checkout flow")

	// Branch C: completely independent docs branch
	runGit(t, dir, "checkout", "-b", "docs/update", "main")
	writeFile(t, dir, "README.md", "# Docs\n")
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "add docs")
	runGit(t, dir, "checkout", "main")

	repo, err := gitrepo.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := AnalyzeRepo(repo, "main", nil)
	if err != nil {
		t.Fatal(err)
	}

	kinds := make(map[model.CollisionKind]bool)
	for _, c := range rep.Collisions {
		kinds[c.Kind] = true
		if !c.GitCleanMerge {
			t.Errorf("expected GitCleanMerge=true for semantic collision %+v", c)
		}
	}

	for _, want := range []model.CollisionKind{
		model.KindSignatureClash,
		model.KindRemovedSymbol,
		model.KindContractDrift,
		model.KindEnvVarRemoved,
	} {
		if !kinds[want] {
			t.Fatalf("missing expected collision kind %s; got %+v", want, rep.Collisions)
		}
	}

	if rep.CleanGitHidden < 4 {
		t.Fatalf("expected >= 4 hidden collisions where Git says clean merge, got %d", rep.CleanGitHidden)
	}

	// Merge plan must put feat/refactor-pay and docs/update in Wave 1, and feat/new-checkout in Wave 2!
	if len(rep.MergePlan) != 2 {
		t.Fatalf("expected 2 merge waves, got %+v", rep.MergePlan)
	}
	if len(rep.MergePlan[1].Branches) != 1 || rep.MergePlan[1].Branches[0] != "feat/new-checkout" {
		t.Fatalf("expected feat/new-checkout in Wave 2, got %+v", rep.MergePlan)
	}
}

func TestDetectsTextMergeConflictAndBehavioralHotzone(t *testing.T) {
	dir := t.TempDir()
	runGit(t, dir, "init", "-b", "main")
	runGit(t, dir, "config", "user.name", "Test")
	runGit(t, dir, "config", "user.email", "test@example.com")

	writeFile(t, dir, "calc.py", `def calc_tax(x: int) -> float:
    return x * 0.05
`)
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "init")

	// Branch 1 rewrites calc_tax body (same arity!)
	runGit(t, dir, "checkout", "-b", "feat/tax-v2", "main")
	writeFile(t, dir, "calc.py", `def calc_tax(x: int) -> float:
    return round(x * 0.15, 2)
`)
	runGit(t, dir, "commit", "-am", "update tax formula")

	// Branch 2 adds new caller of calc_tax in a separate file -> behavioral hotzone!
	runGit(t, dir, "checkout", "-b", "feat/invoice", "main")
	writeFile(t, dir, "invoice.py", `from calc import calc_tax

def total(sub: int) -> float:
    return sub + calc_tax(sub)
`)
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "add invoice")

	// Branch 3 edits the exact same line in calc.py -> real Git text conflict with feat/tax-v2!
	runGit(t, dir, "checkout", "-b", "feat/tax-alt", "main")
	writeFile(t, dir, "calc.py", `def calc_tax(x: int) -> float:
    return x * 0.20
`)
	runGit(t, dir, "commit", "-am", "alt tax formula")
	runGit(t, dir, "checkout", "main")

	repo, err := gitrepo.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := AnalyzeRepo(repo, "main", nil)
	if err != nil {
		t.Fatal(err)
	}

	hasHotzone := false
	hasTextConflict := false
	for _, c := range rep.Collisions {
		if c.Kind == model.KindBehavioralHotzone && c.Symbol == "calc_tax" {
			hasHotzone = true
		}
		if c.Kind == model.KindTextConflict {
			hasTextConflict = true
		}
	}
	if !hasHotzone {
		t.Fatalf("expected BEHAVIORAL_HOTZONE on calc_tax, got %+v", rep.Collisions)
	}
	if !hasTextConflict {
		t.Fatalf("expected TEXT_CONFLICT between feat/tax-v2 and feat/tax-alt, got %+v", rep.Collisions)
	}
}

func TestScopedResolutionEliminatesFalsePositives(t *testing.T) {
	dir := t.TempDir()
	runGit(t, dir, "init", "-b", "main")
	runGit(t, dir, "config", "user.name", "Test")
	runGit(t, dir, "config", "user.email", "test@example.com")

	writeFile(t, dir, "users/user.go", `package users

type User struct {
	ID   string
	Name string
}

func (u *User) Save() error { return nil }
`)
	writeFile(t, dir, "cache/cache.go", `package cache

type Cache struct {
	ID string
}

func (c *Cache) Save(k string, v string) error { return nil }
`)
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "base")

	// Branch A modifies User.Save(ctx) and removes User.ID in package `users`.
	runGit(t, dir, "checkout", "-b", "feat/user-refactor", "main")
	writeFile(t, dir, "users/user.go", `package users

type User struct {
	Name string
}

func (u *User) Save(ctx string) error { return nil }
`)
	runGit(t, dir, "commit", "-am", "refactor user")

	// Branch B calls Cache.Save(k, v) and reads c.ID in package `cache` — completely unrelated type & package!
	runGit(t, dir, "checkout", "-b", "feat/cache-consumer", "main")
	writeFile(t, dir, "cache/worker.go", `package cache

func Warm(c *Cache) error {
	_ = c.ID
	return c.Save("k", "v")
}
`)
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "warm cache")
	runGit(t, dir, "checkout", "main")

	repo, err := gitrepo.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := AnalyzeRepo(repo, "main", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Collisions) != 0 {
		t.Fatalf("expected 0 false-positive collisions between User.Save/User.ID and Cache.Save/Cache.ID, got %+v", rep.Collisions)
	}
}

func TestTwoHopTransitiveClashDetection(t *testing.T) {
	dir := t.TempDir()
	runGit(t, dir, "init", "-b", "main")
	runGit(t, dir, "config", "user.name", "Test")
	runGit(t, dir, "config", "user.email", "test@example.com")

	writeFile(t, dir, "pay/low.go", `package pay

func LowLevelCharge(id string, cents int) bool { return cents > 0 }
`)
	writeFile(t, dir, "pay/order.go", `package pay

func ProcessOrder(id string, cents int) bool {
	return LowLevelCharge(id, cents)
}
`)
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "base")

	// Branch A changes LowLevelCharge to 3 args without updating pay/order.go
	runGit(t, dir, "checkout", "-b", "feat/low-v2", "main")
	writeFile(t, dir, "pay/low.go", `package pay

func LowLevelCharge(id string, cents int, currency string) bool { return cents > 0 && currency != "" }
`)
	runGit(t, dir, "commit", "-am", "add currency arg to LowLevelCharge")

	// Branch B adds a brand-new caller of ProcessOrder (2-hop consumer of LowLevelCharge!)
	runGit(t, dir, "checkout", "-b", "feat/subscription", "main")
	writeFile(t, dir, "pay/sub.go", `package pay

func Renew(id string) bool {
	return ProcessOrder(id, 999)
}
`)
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "add renewal calling ProcessOrder")
	runGit(t, dir, "checkout", "main")

	repo, err := gitrepo.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := AnalyzeRepo(repo, "main", nil)
	if err != nil {
		t.Fatal(err)
	}

	foundTransitive := false
	for _, c := range rep.Collisions {
		if c.Kind == model.KindTransitiveClash && c.Symbol == "ProcessOrder -> LowLevelCharge" {
			foundTransitive = true
		}
	}
	if !foundTransitive {
		t.Fatalf("expected 2-hop TRANSITIVE_CLASH `ProcessOrder -> LowLevelCharge`, got %+v", rep.Collisions)
	}
}

