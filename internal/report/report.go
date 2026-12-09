// Package report formats ClashGraph analysis results as Terminal tables,
// GitHub PR Markdown comments, JSON, and an interactive HTML5 Cross-PR Collision Graph.
package report

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Skyraidr/clashgraph/internal/model"
)

// FormatText renders a readable terminal report including the N×N collision matrix,
// detailed findings, and the recommended safe merge-order waves.
func FormatText(r *model.AnalysisReport) string {
	var sb strings.Builder
	status := "ALL CLEAR"
	if len(r.Collisions) > 0 {
		status = fmt.Sprintf("%d COLLISION(S) DETECTED", len(r.Collisions))
	}
	fmt.Fprintf(&sb, "=== ClashGraph Cross-PR Semantic Analysis [%s] ===\n", status)
	fmt.Fprintf(&sb, "  Base Branch:        %s\n", r.BaseBranch)
	fmt.Fprintf(&sb, "  Branches Scanned:   %d (%s)\n", len(r.Branches), strings.Join(branchNames(r), ", "))
	fmt.Fprintf(&sb, "  Collisions:         CRITICAL=%d | HIGH=%d | MEDIUM=%d\n",
		r.CriticalCount, r.HighCount, r.MediumCount)
	fmt.Fprintf(&sb, "  Hidden From Git:    %d semantic collision(s) where `git merge-tree` reports 0 text conflicts!\n",
		r.CleanGitHidden)

	if len(r.Branches) >= 2 {
		sb.WriteString("\n--- N×N Collision Matrix ---\n")
		sb.WriteString(renderTextMatrix(r))
	}

	if len(r.Collisions) > 0 {
		sb.WriteString("\n--- Detected Cross-PR Collisions ---\n")
		for _, c := range r.Collisions {
			gitTag := "GIT CONFLICT"
			if c.GitCleanMerge {
				gitTag = "GIT SAYS CLEAN MERGE!"
			}
			fmt.Fprintf(&sb, "\n  [%s] %s | %s  (%s)\n", c.ID, c.Severity, c.Kind, gitTag)
			fmt.Fprintf(&sb, "    Branches: %s  --->  %s\n", c.ProviderBranch, c.ConsumerBranch)
			fmt.Fprintf(&sb, "    Symbol:   %s\n", c.Symbol)
			fmt.Fprintf(&sb, "    Summary:  %s\n", c.Summary)
			fmt.Fprintf(&sb, "    Detail:   %s\n", c.Detail)
			fmt.Fprintf(&sb, "    Action:   %s\n", c.Recommendation)
		}
	}

	if len(r.MergePlan) > 0 {
		sb.WriteString("\n--- Recommended Safe Merge Order ---\n")
		for _, w := range r.MergePlan {
			fmt.Fprintf(&sb, "  Wave %d: [%s]\n", w.Wave, strings.Join(w.Branches, ", "))
			fmt.Fprintf(&sb, "          %s\n", w.Note)
		}
	}

	return sb.String()
}

func renderTextMatrix(r *model.AnalysisReport) string {
	names := branchNames(r)
	pairMax := make(map[string]model.Severity)
	rank := map[model.Severity]int{model.SeverityCritical: 3, model.SeverityHigh: 2, model.SeverityMedium: 1}

	for _, c := range r.Collisions {
		k1 := c.ProviderBranch + "\x00" + c.ConsumerBranch
		k2 := c.ConsumerBranch + "\x00" + c.ProviderBranch
		if rank[c.Severity] > rank[pairMax[k1]] {
			pairMax[k1] = c.Severity
		}
		if rank[c.Severity] > rank[pairMax[k2]] {
			pairMax[k2] = c.Severity
		}
	}

	colW := 18
	for _, n := range names {
		if len(n)+2 > colW {
			colW = len(n) + 2
		}
	}
	if colW > 26 {
		colW = 26
	}
	trunc := func(s string) string {
		if len(s) <= colW-2 {
			return s
		}
		return s[:colW-3] + "…"
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "  %-*s", colW, "Branch")
	for _, n := range names {
		fmt.Fprintf(&sb, "%-*s", colW, trunc(n))
	}
	sb.WriteByte('\n')

	for _, row := range names {
		fmt.Fprintf(&sb, "  %-*s", colW, trunc(row))
		for _, col := range names {
			cell := "OK"
			if row == col {
				cell = "·"
			} else if sev, ok := pairMax[row+"\x00"+col]; ok {
				cell = string(sev)
			}
			fmt.Fprintf(&sb, "%-*s", colW, cell)
		}
		sb.WriteByte('\n')
	}
	return sb.String()
}

// FormatMarkdown renders a ready-to-post GitHub PR comment summarizing collisions and merge waves.
func FormatMarkdown(r *model.AnalysisReport) string {
	var sb strings.Builder
	sb.WriteString("## ClashGraph Cross-PR Semantic Collision Report\n\n")
	if len(r.Collisions) == 0 {
		fmt.Fprintf(&sb, "✅ **No cross-PR semantic collisions detected** across %d branch(es) against `%s`.\n",
			len(r.Branches), r.BaseBranch)
		return sb.String()
	}

	fmt.Fprintf(&sb, "**Summary:** 🔴 **%d** CRITICAL | 🟠 **%d** HIGH | 🔵 **%d** MEDIUM — **%d** hidden from Git (`0 text conflicts`)\n\n",
		r.CriticalCount, r.HighCount, r.MediumCount, r.CleanGitHidden)

	sb.WriteString("| ID | Severity | Kind | Provider → Consumer | Symbol | Git Status | Recommendation |\n")
	sb.WriteString("|---|---|---|---|---|---|---|\n")
	for _, c := range r.Collisions {
		icon := map[model.Severity]string{
			model.SeverityCritical: "🔴",
			model.SeverityHigh:     "🟠",
			model.SeverityMedium:   "🔵",
		}[c.Severity]
		gitSt := "Text conflict"
		if c.GitCleanMerge {
			gitSt = "⚠️ Clean merge (hidden!)"
		}
		fmt.Fprintf(&sb, "| `%s` | %s **%s** | `%s` | `%s` → `%s` | `%s` | %s | %s |\n",
			c.ID, icon, c.Severity, c.Kind, c.ProviderBranch, c.ConsumerBranch, c.Symbol, gitSt, c.Recommendation)
	}

	sb.WriteString("\n### Recommended Safe Merge Order\n\n")
	for _, w := range r.MergePlan {
		fmt.Fprintf(&sb, "%d. **Wave %d:** `%s` — %s\n", w.Wave, w.Wave, strings.Join(w.Branches, "`, `"), w.Note)
	}
	return sb.String()
}

// FormatJSON returns pretty-printed JSON of the full AnalysisReport.
func FormatJSON(r *model.AnalysisReport) (string, error) {
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return "", err
	}
	return string(b) + "\n", nil
}

// FormatHTML renders a zero-dependency interactive HTML5 Cross-PR Collision Graph & Merge Planner.
func FormatHTML(r *model.AnalysisReport) (string, error) {
	raw, err := json.Marshal(r)
	if err != nil {
		return "", err
	}
	safeJSON := strings.ReplaceAll(string(raw), "</", `<\/`)

	return fmt.Sprintf(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8" />
<meta name="viewport" content="width=device-width, initial-scale=1" />
<title>ClashGraph — Cross-PR Semantic Collision Graph</title>
<style>
  :root {
    --bg: #080c14;
    --panel: #111827;
    --panel2: #0c1322;
    --border: #23304a;
    --text: #e6eefb;
    --muted: #8b9bb5;
    --crit: #ef4444;
    --high: #f59e0b;
    --med: #38bdf8;
    --ok: #22c55e;
  }
  * { box-sizing: border-box; }
  body {
    margin: 0;
    padding: 22px 28px 52px;
    background: var(--bg);
    color: var(--text);
    font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, Inter, sans-serif;
    line-height: 1.45;
  }
  header { display: flex; justify-content: space-between; align-items: center; flex-wrap: wrap; gap: 12px; margin-bottom: 18px; }
  h1 { margin: 0; font-size: 22px; }
  .sub { color: var(--muted); font-size: 13px; font-family: ui-monospace, monospace; }
  .grid { display: grid; grid-template-columns: repeat(auto-fit, minmax(160px, 1fr)); gap: 10px; margin-bottom: 18px; }
  .card { background: var(--panel); border: 1px solid var(--border); border-radius: 10px; padding: 12px 14px; }
  .card .k { font-size: 11px; color: var(--muted); text-transform: uppercase; letter-spacing: 0.05em; }
  .card .v { font-size: 22px; font-weight: 700; margin-top: 3px; font-family: ui-monospace, monospace; }
  .cols { display: grid; grid-template-columns: 1.15fr 1fr; gap: 16px; margin-bottom: 16px; }
  @media (max-width: 960px) { .cols { grid-template-columns: 1fr; } }
  .panel { background: var(--panel); border: 1px solid var(--border); border-radius: 12px; padding: 15px 17px; margin-bottom: 16px; }
  .panel h2 { margin: 0 0 10px; font-size: 15px; }
  svg { width: 100%%; height: auto; background: #070b12; border: 1px solid var(--border); border-radius: 9px; display: block; }
  .badge { display: inline-block; padding: 2px 8px; border-radius: 999px; font-size: 11px; font-weight: 700; font-family: ui-monospace, monospace; }
  .b-CRITICAL { background: rgba(239,68,68,.18); color: #f87171; border: 1px solid rgba(239,68,68,.45); }
  .b-HIGH { background: rgba(245,158,11,.18); color: #fbbf24; border: 1px solid rgba(245,158,11,.45); }
  .b-MEDIUM { background: rgba(56,189,248,.16); color: #38bdf8; border: 1px solid rgba(56,189,248,.4); }
  .b-CLEAN { background: rgba(239,68,68,.12); color: #fda4af; border: 1px solid rgba(244,63,94,.4); }
  .clash { background: var(--panel2); border: 1px solid var(--border); border-radius: 9px; padding: 11px 13px; margin-bottom: 10px; font-size: 12.5px; }
  .clash-head { display: flex; justify-content: space-between; flex-wrap: wrap; gap: 6px; margin-bottom: 6px; font-family: ui-monospace, monospace; }
  .wave { background: var(--panel2); border-left: 3px solid var(--ok); border-radius: 6px; padding: 9px 12px; margin-bottom: 8px; font-size: 12.5px; }
  code { font-family: ui-monospace, monospace; color: #93c5fd; }
</style>
</head>
<body>
<header>
  <div>
    <h1>ClashGraph — Cross-PR Semantic Collision Graph</h1>
    <div class="sub" id="sub"></div>
  </div>
</header>

<div class="grid" id="kpis"></div>

<div class="cols">
  <div class="panel">
    <h2>Interactive Cross-PR Collision Graph</h2>
    <svg id="graph" viewBox="0 0 640 400"></svg>
  </div>
  <div class="panel">
    <h2>Recommended Safe Merge-Order Waves</h2>
    <div id="waves"></div>
  </div>
</div>

<div class="panel">
  <h2>Detected Semantic Collisions</h2>
  <div id="clashes"></div>
</div>

<script>
const REPORT = %s;
document.getElementById("sub").textContent =
  "base=" + REPORT.base_branch + " • branches=" + REPORT.branches.length + " • collisions=" + REPORT.collisions.length;

const kpis = [
  ["Branches Scanned", REPORT.branches.length, "#e6eefb"],
  ["Critical Clashes", REPORT.critical_count, REPORT.critical_count ? "#f87171" : "#4ade80"],
  ["High / Medium", REPORT.high_count + " / " + REPORT.medium_count, "#fbbf24"],
  ["Hidden From Git", REPORT.clean_git_hidden, REPORT.clean_git_hidden ? "#f87171" : "#4ade80"],
  ["Merge Waves", REPORT.merge_plan.length, "#38bdf8"]
];
document.getElementById("kpis").innerHTML = kpis
  .map(([k, v, c]) => '<div class="card"><div class="k">' + k + '</div><div class="v" style="color:' + c + '">' + v + '</div></div>')
  .join("");

// Render Merge Waves
document.getElementById("waves").innerHTML = (REPORT.merge_plan || []).map(w =>
  '<div class="wave"><strong>Wave ' + w.wave + ':</strong> <code>' + w.branches.join('</code>, <code>') +
  '</code><div class="sub" style="margin-top:4px">' + w.note + '</div></div>'
).join("");

// Render Collision Cards
document.getElementById("clashes").innerHTML = (REPORT.collisions || []).length
  ? REPORT.collisions.map(c =>
      '<div class="clash">' +
        '<div class="clash-head">' +
          '<div><span class="badge b-' + c.severity + '">' + c.severity + '</span> <strong>' + c.kind + '</strong> <code>' + c.symbol + '</code></div>' +
          '<div>' + (c.git_clean_merge ? '<span class="badge b-CLEAN">GIT: 0 TEXT CONFLICTS</span>' : '') + '</div>' +
        '</div>' +
        '<div><code>' + c.provider_branch + '</code> &rarr; <code>' + c.consumer_branch + '</code></div>' +
        '<div style="margin-top:4px">' + c.detail + '</div>' +
        '<div class="sub" style="margin-top:5px;color:#4ade80">Fix: ' + c.recommendation + '</div>' +
      '</div>'
    ).join("")
  : '<div class="sub">Zero semantic collisions detected!</div>';

// Render Circular SVG Collision Graph
(function renderGraph() {
  const svg = document.getElementById("graph");
  const ns = "http://www.w3.org/2000/svg";
  const mk = (tag, attrs, parent = svg) => {
    const el = document.createElementNS(ns, tag);
    for (const [k, v] of Object.entries(attrs)) el.setAttribute(k, v);
    parent.appendChild(el);
    return el;
  };

  const defs = mk("defs", {});
  const colors = { CRITICAL: "#ef4444", HIGH: "#f59e0b", MEDIUM: "#38bdf8" };
  for (const [sev, col] of Object.entries(colors)) {
    const m = mk("marker", { id: "arrow-" + sev, viewBox: "0 0 10 10", refX: 9, refY: 5, markerWidth: 7, markerHeight: 7, orient: "auto-start-reverse" }, defs);
    mk("path", { d: "M 0 0 L 10 5 L 0 10 z", fill: col }, m);
  }

  const branches = REPORT.branches.map(b => b.branch);
  const cx = 320, cy = 200, rad = Math.min(145, 70 + branches.length * 18);
  const pos = {};
  branches.forEach((b, i) => {
    const angle = (2 * Math.PI * i) / Math.max(branches.length, 1) - Math.PI / 2;
    pos[b] = { x: cx + rad * Math.cos(angle), y: cy + rad * Math.sin(angle) };
  });

  // Edges
  (REPORT.collisions || []).forEach((c, idx) => {
    const a = pos[c.provider_branch], b = pos[c.consumer_branch];
    if (!a || !b) return;
    const dx = b.x - a.x, dy = b.y - a.y;
    const dist = Math.hypot(dx, dy) || 1;
    const ux = dx / dist, uy = dy / dist;
    const x1 = a.x + ux * 58, y1 = a.y + uy * 24;
    const x2 = b.x - ux * 58, y2 = b.y - uy * 24;
    const bend = (idx %% 2 === 0 ? 1 : -1) * 24;
    const mx = (x1 + x2) / 2 - uy * bend;
    const my = (y1 + y2) / 2 + ux * bend;
    const col = colors[c.severity] || "#94a3b8";
    mk("path", {
      d: "M" + x1 + "," + y1 + " Q" + mx + "," + my + " " + x2 + "," + y2,
      fill: "none", stroke: col, "stroke-width": 2.4, "marker-end": "url(#arrow-" + c.severity + ")"
    });
    const lbl = mk("text", { x: mx, y: my - 4, fill: col, "font-size": 10, "font-family": "monospace", "text-anchor": "middle" });
    lbl.textContent = c.symbol;
  });

  // Branch Nodes
  branches.forEach(b => {
    const p = pos[b];
    const hasClash = (REPORT.collisions || []).some(c => c.provider_branch === b || c.consumer_branch === b);
    mk("rect", {
      x: p.x - 74, y: p.y - 20, width: 148, height: 40, rx: 9,
      fill: "#0f172a", stroke: hasClash ? "#f59e0b" : "#22c55e", "stroke-width": 2
    });
    const t = mk("text", { x: p.x, y: p.y + 4, fill: "#f8fafc", "font-size": 11, "font-family": "monospace", "text-anchor": "middle" });
    t.textContent = b.length > 20 ? b.slice(0, 19) + "…" : b;
  });
})();
</script>
</body>
</html>
`, safeJSON), nil
}

func branchNames(r *model.AnalysisReport) []string {
	out := make([]string, len(r.Branches))
	for i, b := range r.Branches {
		out[i] = b.Branch
	}
	return out
}
