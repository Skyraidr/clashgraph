// ClashGraph CLI: scans open Git branches for cross-PR semantic collisions that Git's
// text merge misses, builds an N×N collision matrix, and plans safe merge-order waves.
package main

import (
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/Skyraidr/clashgraph/internal/analyzer"
	"github.com/Skyraidr/clashgraph/internal/githubpr"
	"github.com/Skyraidr/clashgraph/internal/gitrepo"
	"github.com/Skyraidr/clashgraph/internal/model"
	"github.com/Skyraidr/clashgraph/internal/report"
)

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(0)
	}

	var exitCode int
	var err error
	switch os.Args[1] {
	case "scan":
		exitCode, err = cmdScan(os.Args[2:])
	case "demo":
		exitCode, err = cmdDemo(os.Args[2:])
	case "-h", "--help", "help":
		printUsage()
		os.Exit(0)
	default:
		err = fmt.Errorf("unknown subcommand %q (run `clashgraph --help`)", os.Args[1])
		exitCode = 1
	}

	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
	os.Exit(exitCode)
}

func printUsage() {
	fmt.Print(`ClashGraph — Cross-PR Semantic Collision Detector & Safe Merge-Order Planner

USAGE:
  clashgraph <COMMAND> [OPTIONS]

COMMANDS:
  scan   Scan local Git branches OR live GitHub open PRs (--github owner/repo) for collisions
  demo   Spin up a temporary multi-branch Git repo with 5 realistic PRs (0 Git text conflicts!)
         and demonstrate ClashGraph catching every hidden semantic collision

EXAMPLES:
  clashgraph scan --repo . --base main
  clashgraph scan --github owner/repo --format markdown --fail-on critical
  clashgraph scan --repo . --base main --format html --out clashgraph.html
  clashgraph demo --html clashgraph_demo.html
`)
}

func cmdScan(args []string) (int, error) {
	fs := flag.NewFlagSet("scan", flag.ExitOnError)
	repoPath := fs.String("repo", ".", "path to local Git repository")
	ghRepo := fs.String("github", "", "scan live open GitHub PRs directly via API (format: owner/repo)")
	ghToken := fs.String("token", "", "GitHub token for --github mode (defaults to GITHUB_TOKEN env var)")
	maxPRs := fs.Int("max-prs", 25, "maximum number of open PRs to inspect in --github mode")
	base := fs.String("base", "", "base branch (auto-detects main/master if omitted)")
	branchesCSV := fs.String("branches", "", "comma-separated branch names to scan (local repo mode)")
	format := fs.String("format", "text", "output format: text | markdown | json | html")
	outPath := fs.String("out", "", "write report to file instead of stdout")
	failOn := fs.String("fail-on", "none", "CI gate exit code 2 threshold: none | critical | high | any")
	if err := fs.Parse(args); err != nil {
		return 1, err
	}

	var rep *model.AnalysisReport
	var err error
	if strings.TrimSpace(*ghRepo) != "" {
		token := *ghToken
		if token == "" {
			token = os.Getenv("GITHUB_TOKEN")
		}
		client := githubpr.NewClient(token)
		rep, err = client.AnalyzeOpenPRs(*ghRepo, *base, *maxPRs)
		if err != nil {
			return 1, err
		}
	} else {
		repo, err := gitrepo.Open(*repoPath)
		if err != nil {
			return 1, err
		}

		var branches []string
		if strings.TrimSpace(*branchesCSV) != "" {
			for _, b := range strings.Split(*branchesCSV, ",") {
				if t := strings.TrimSpace(b); t != "" {
					branches = append(branches, t)
				}
			}
		}

		rep, err = analyzer.AnalyzeRepo(repo, *base, branches)
		if err != nil {
			return 1, err
		}
	}

	if err := emitReport(rep, *format, *outPath); err != nil {
		return 1, err
	}

	switch strings.ToLower(*failOn) {
	case "critical":
		if rep.CriticalCount > 0 {
			return 2, nil
		}
	case "high":
		if rep.CriticalCount > 0 || rep.HighCount > 0 {
			return 2, nil
		}
	case "any":
		if len(rep.Collisions) > 0 {
			return 2, nil
		}
	case "none":
	default:
		return 1, fmt.Errorf("invalid --fail-on %q (expected none|critical|high|any)", *failOn)
	}
	return 0, nil
}

func cmdDemo(args []string) (int, error) {
	fs := flag.NewFlagSet("demo", flag.ExitOnError)
	format := fs.String("format", "text", "output format: text | markdown | json | html")
	htmlPath := fs.String("html", "", "optional path to also write an interactive HTML5 Collision Graph")
	if err := fs.Parse(args); err != nil {
		return 1, err
	}

	tmpDir, err := os.MkdirTemp("", "clashgraph-demo-*")
	if err != nil {
		return 1, err
	}
	defer os.RemoveAll(tmpDir)

	if err := buildDemoGitRepo(tmpDir); err != nil {
		return 1, fmt.Errorf("failed to build demo git repo: %w", err)
	}

	repo, err := gitrepo.Open(tmpDir)
	if err != nil {
		return 1, err
	}
	rep, err := analyzer.AnalyzeRepo(repo, "main", nil)
	if err != nil {
		return 1, err
	}

	if err := emitReport(rep, *format, ""); err != nil {
		return 1, err
	}

	if *htmlPath != "" {
		html, err := report.FormatHTML(rep)
		if err != nil {
			return 1, err
		}
		if err := os.WriteFile(*htmlPath, []byte(html), 0o644); err != nil {
			return 1, err
		}
		fmt.Printf("\nInteractive HTML5 Collision Graph written to: %s\n", *htmlPath)
	}
	return 0, nil
}

func emitReport(rep *model.AnalysisReport, format, outPath string) error {
	var text string
	var err error
	switch strings.ToLower(format) {
	case "text":
		text = report.FormatText(rep)
	case "markdown", "md":
		text = report.FormatMarkdown(rep)
	case "json":
		text, err = report.FormatJSON(rep)
	case "html":
		text, err = report.FormatHTML(rep)
	default:
		return fmt.Errorf("unsupported --format %q (expected text|markdown|json|html)", format)
	}
	if err != nil {
		return err
	}
	if outPath != "" {
		if err := os.WriteFile(outPath, []byte(text), 0o644); err != nil {
			return err
		}
		fmt.Printf("Report written to %s\n", outPath)
		return nil
	}
	fmt.Print(text)
	return nil
}

// buildDemoGitRepo creates a realistic multi-language Git repository with `main` and 4 open PR branches:
//   - feat/multi-currency-billing: changes `chargeCustomer(userId, amount)` -> `(userId, amount, currency)`
//     AND retires `LEGACY_BILLING_TOKEN` env var (in billing.ts)
//   - feat/promo-checkout: adds a brand-new call `chargeCustomer(user.id, finalAmount)` (2 args!)
//     in a completely separate file `promo.ts` + reads `LEGACY_BILLING_TOKEN` -> 0 Git text conflicts!
//   - feat/user-schema-v2: removes `legacyTier` from `UserAccount` interface in `models.ts`
//   - feat/loyalty-banner: adds new file `loyalty.ts` reading `account.legacyTier` -> 0 Git text conflicts!
//   - feat/docs-typo: completely independent branch -> Wave 1 safe parallel merge!
func buildDemoGitRepo(dir string) error {
	git := func(args ...string) error {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("git %v: %v (%s)", args, err, strings.TrimSpace(string(out)))
		}
		return nil
	}
	write := func(rel, content string) error {
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return err
		}
		return os.WriteFile(full, []byte(content), 0o644)
	}

	if err := git("init", "-b", "main"); err != nil {
		return err
	}
	_ = git("config", "user.name", "ClashGraph Demo")
	_ = git("config", "user.email", "demo@clashgraph.dev")

	// Base `main` commit
	_ = write("src/billing.ts", `export function chargeCustomer(userId: string, amount: number): boolean {
  const token = process.env.LEGACY_BILLING_TOKEN;
  return Boolean(token) && amount > 0 && userId.length > 0;
}

export function calculateTax(amount: number): number {
  return amount * 0.08;
}
`)
	_ = write("src/models.ts", `export interface UserAccount {
  id: string;
  email: string;
  legacyTier: string;
  plan: string;
}
`)
	_ = write("README.md", "# Demo Shop\n")
	if err := git("add", "."); err != nil {
		return err
	}
	if err := git("commit", "-m", "init main"); err != nil {
		return err
	}

	// PR 1: feat/multi-currency-billing
	_ = git("checkout", "-b", "feat/multi-currency-billing", "main")
	_ = write("src/billing.ts", `export function chargeCustomer(userId: string, amount: number, currency: string): boolean {
  const token = process.env.STRIPE_V2_SECRET;
  return Boolean(token) && amount > 0 && userId.length > 0 && currency.length === 3;
}

export function calculateTax(amount: number): number {
  // Now includes regional VAT rounding
  return Math.round(amount * 0.12 * 100) / 100;
}
`)
	_ = git("commit", "-am", "feat: add required currency param and migrate to STRIPE_V2_SECRET")

	// PR 2: feat/promo-checkout (touches completely different file -> 0 Git merge conflicts!)
	_ = git("checkout", "-b", "feat/promo-checkout", "main")
	_ = write("src/promo.ts", `import { chargeCustomer, calculateTax } from "./billing";

export function checkoutWithPromo(userId: string, subtotal: number): boolean {
  const apiKey = process.env.LEGACY_BILLING_TOKEN;
  const total = subtotal + calculateTax(subtotal);
  return Boolean(apiKey) && chargeCustomer(userId, total);
}
`)
	_ = git("add", ".")
	_ = git("commit", "-m", "feat: add promo checkout flow")

	// PR 3: feat/user-schema-v2 (removes legacyTier from UserAccount)
	_ = git("checkout", "-b", "feat/user-schema-v2", "main")
	_ = write("src/models.ts", `export interface UserAccount {
  id: string;
  email: string;
  plan: string;
}
`)
	_ = git("commit", "-am", "refactor: drop deprecated legacyTier field from UserAccount")

	// PR 4: feat/loyalty-banner (adds new file reading account.legacyTier -> 0 Git merge conflicts!)
	_ = git("checkout", "-b", "feat/loyalty-banner", "main")
	_ = write("src/loyalty.ts", `import { UserAccount } from "./models";

export function bannerText(account: UserAccount): string {
  return account.legacyTier === "gold" ? "VIP Member" : "Welcome";
}
`)
	_ = git("add", ".")
	_ = git("commit", "-m", "feat: display VIP banner for gold legacyTier accounts")

	// PR 5: chore/readme-badge (independent branch -> safe Wave 1 parallel merge!)
	_ = git("checkout", "-b", "chore/readme-badge", "main")
	_ = write("README.md", "# Demo Shop\n\nCI: passing\n")
	_ = git("commit", "-am", "docs: add CI badge")

	return git("checkout", "main")
}
