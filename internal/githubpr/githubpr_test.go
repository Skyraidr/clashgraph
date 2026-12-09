package githubpr

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Skyraidr/clashgraph/internal/model"
)

func TestAnalyzeOpenPRsViaMockGitHubAPI(t *testing.T) {
	files := map[string]string{
		"src/billing.ts@base1": `export function chargeCustomer(userId: string, amount: number): boolean { return amount > 0; }`,
		"src/billing.ts@head1": `export function chargeCustomer(userId: string, amount: number, currency: string): boolean { return amount > 0 && currency.length > 0; }`,
		"src/promo.ts@head2":   `import { chargeCustomer } from './billing'; export function runPromo(id: string) { return chargeCustomer(id, 50); }`,
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/acme/shop/pulls":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"number": 101,
					"title":  "Multi-currency billing",
					"base":   map[string]string{"ref": "main", "sha": "base1"},
					"head":   map[string]string{"ref": "feat/currency", "sha": "head1"},
				},
				{
					"number": 102,
					"title":  "Promo checkout",
					"base":   map[string]string{"ref": "main", "sha": "base1"},
					"head":   map[string]string{"ref": "feat/promo", "sha": "head2"},
				},
			})
		case "/repos/acme/shop/pulls/101/files":
			_ = json.NewEncoder(w).Encode([]map[string]string{
				{"filename": "src/billing.ts", "status": "modified"},
			})
		case "/repos/acme/shop/pulls/102/files":
			_ = json.NewEncoder(w).Encode([]map[string]string{
				{"filename": "src/promo.ts", "status": "added"},
			})
		default:
			const prefix = "/repos/acme/shop/contents/"
			if len(r.URL.Path) > len(prefix) {
				filePath := r.URL.Path[len(prefix):]
				ref := r.URL.Query().Get("ref")
				if content, ok := files[filePath+"@"+ref]; ok {
					_ = json.NewEncoder(w).Encode(map[string]string{
						"encoding": "base64",
						"content":  base64.StdEncoding.EncodeToString([]byte(content)),
					})
					return
				}
			}
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := NewClient("test-token")
	client.APIBase = srv.URL

	rep, err := client.AnalyzeOpenPRs("acme/shop", "main", 10)
	if err != nil {
		t.Fatalf("AnalyzeOpenPRs failed: %v", err)
	}
	if rep.CriticalCount != 1 {
		t.Fatalf("expected 1 critical collision between PR#101 and PR#102, got %d (%+v)", rep.CriticalCount, rep.Collisions)
	}
	if rep.Collisions[0].Kind != model.KindSignatureClash || rep.Collisions[0].Symbol != "chargeCustomer" {
		t.Fatalf("unexpected collision: %+v", rep.Collisions[0])
	}
	if len(rep.MergePlan) != 2 {
		t.Fatalf("expected 2 merge waves, got %+v", rep.MergePlan)
	}
}
