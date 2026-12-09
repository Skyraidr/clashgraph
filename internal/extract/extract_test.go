package extract

import "testing"

func TestExtractGoAST(t *testing.T) {
	src := `package billing

import "os"

type Invoice struct {
	ID         string
	LegacyCode string
}

func Charge(userID string, amount int, currency string) bool {
	key := os.Getenv("STRIPE_SECRET")
	return key != "" && amount > 0
}

func Run(inv Invoice) {
	_ = inv.LegacyCode
	Charge("u1", 100, "USD")
}
`
	facts := ExtractFile("billing.go", src)
	if facts.Language != "go" {
		t.Fatalf("expected go language, got %q", facts.Language)
	}
	if len(facts.Functions) != 2 {
		t.Fatalf("expected 2 functions, got %d", len(facts.Functions))
	}
	if facts.Functions[0].Name != "Charge" || facts.Functions[0].MinArgs != 3 || facts.Functions[0].MaxArgs != 3 {
		t.Fatalf("unexpected Charge sig: %+v", facts.Functions[0])
	}
	if len(facts.Types) != 1 || len(facts.Types[0].Fields) != 2 {
		t.Fatalf("unexpected structs: %+v", facts.Types)
	}
	if len(facts.EnvVars) != 1 || facts.EnvVars[0].Name != "STRIPE_SECRET" {
		t.Fatalf("unexpected env vars: %+v", facts.EnvVars)
	}
	foundCall := false
	for _, c := range facts.Calls {
		if c.Name == "Charge" && c.ArgCount == 3 {
			foundCall = true
		}
	}
	if !foundCall {
		t.Fatalf("expected Charge(3 args) call site, got %+v", facts.Calls)
	}
}

func TestExtractTypeScript(t *testing.T) {
	src := `import { charge } from "./pay";

export interface User {
  id: string;
  legacyTier: string;
}

export function computeDiscount(price: number, rate: number = 0.1): number {
  const key = process.env.PROMO_KEY;
  return key ? charge(price, rate) : price;
}

export const readTier = (u: User) => u.legacyTier;
`
	facts := ExtractFile("promo.ts", src)
	if len(facts.Functions) != 2 {
		t.Fatalf("expected 2 TS functions, got %d: %+v", len(facts.Functions), facts.Functions)
	}
	if facts.Functions[0].MinArgs != 1 || facts.Functions[0].MaxArgs != 2 {
		t.Fatalf("expected computeDiscount(1..2 args), got %+v", facts.Functions[0])
	}
	if len(facts.Types) != 1 || facts.Types[0].Name != "User" || len(facts.Types[0].Fields) != 2 {
		t.Fatalf("unexpected TS types: %+v", facts.Types)
	}
	if len(facts.EnvVars) != 1 || facts.EnvVars[0].Name != "PROMO_KEY" {
		t.Fatalf("unexpected TS env vars: %+v", facts.EnvVars)
	}
}

func TestExtractPython(t *testing.T) {
	src := `import os
from billing import charge_user

class Account:
    id: str
    legacy_plan: str

def process_order(user_id: str, amount: int, currency: str = "USD") -> bool:
    token = os.getenv("BILLING_TOKEN")
    return bool(token) and charge_user(user_id, amount)
`
	facts := ExtractFile("orders.py", src)
	if len(facts.Functions) != 1 {
		t.Fatalf("expected 1 Python function, got %d", len(facts.Functions))
	}
	fn := facts.Functions[0]
	if fn.Name != "process_order" || fn.MinArgs != 2 || fn.MaxArgs != 3 {
		t.Fatalf("unexpected Python sig: %+v", fn)
	}
	if len(facts.Types) != 1 || len(facts.Types[0].Fields) != 2 {
		t.Fatalf("unexpected Python classes: %+v", facts.Types)
	}
	if len(facts.EnvVars) != 1 || facts.EnvVars[0].Name != "BILLING_TOKEN" {
		t.Fatalf("unexpected Python env vars: %+v", facts.EnvVars)
	}
}

func TestMultilineAndDestructuredParams(t *testing.T) {
	tsSrc := `export function renderWidget(
  { title, width = 100 }: WidgetOpts,
  onClick: (ev: Event) => void,
  theme: string = "dark",
): string {
  return title;
}
`
	tsFacts := ExtractFile("widget.ts", tsSrc)
	if len(tsFacts.Functions) != 1 {
		t.Fatalf("expected 1 multiline TS function, got %+v", tsFacts.Functions)
	}
	fn := tsFacts.Functions[0]
	if fn.Name != "renderWidget" || fn.MinArgs != 2 || fn.MaxArgs != 3 {
		t.Fatalf("expected renderWidget(2..3 args) with destructured first arg, got %+v", fn)
	}

	pySrc := `class Worker:
    def run_job(
        self,
        job_id: str,
        retries: int = 3,
    ) -> bool:
        return True
`
	pyFacts := ExtractFile("worker.py", pySrc)
	if len(pyFacts.Functions) != 1 {
		t.Fatalf("expected 1 multiline Python method, got %+v", pyFacts.Functions)
	}
	pfn := pyFacts.Functions[0]
	if pfn.Receiver != "Worker" || pfn.MinArgs != 1 || pfn.MaxArgs != 2 {
		t.Fatalf("expected Worker.run_job(1..2 args), got %+v", pfn)
	}
}

