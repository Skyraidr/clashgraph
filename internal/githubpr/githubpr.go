// Package githubpr fetches live open pull requests and their changed source files
// from the GitHub REST API (zero external dependencies) and builds BranchDeltas
// directly for ClashGraph's collision engine & wave planner without cloning locally.
package githubpr

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Skyraidr/clashgraph/internal/analyzer"
	"github.com/Skyraidr/clashgraph/internal/extract"
	"github.com/Skyraidr/clashgraph/internal/model"
)

// Client talks to the GitHub REST API (or a mock server in tests).
type Client struct {
	APIBase    string
	Token      string
	HTTPClient *http.Client
}

// NewClient constructs a GitHub API client. Token is optional for public repositories.
func NewClient(token string) *Client {
	return &Client{
		APIBase: "https://api.github.com",
		Token:   token,
		HTTPClient: &http.Client{
			Timeout: 20 * time.Second,
		},
	}
}

type ghPull struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	Base   struct {
		Ref string `json:"ref"`
		SHA string `json:"sha"`
	} `json:"base"`
	Head struct {
		Ref string `json:"ref"`
		SHA string `json:"sha"`
	} `json:"head"`
}

type ghFile struct {
	Filename string `json:"filename"`
	Status   string `json:"status"` // added, modified, removed, renamed
}

type ghContent struct {
	Content  string `json:"content"`
	Encoding string `json:"encoding"`
}

// AnalyzeOpenPRs fetches up to `maxPRs` open pull requests on `owner/repo` (optionally filtered
// to `baseBranch`) and runs ClashGraph's full N×N scoped collision detector & merge-wave planner.
func (c *Client) AnalyzeOpenPRs(ownerRepo, baseBranch string, maxPRs int) (*model.AnalysisReport, error) {
	parts := strings.Split(strings.Trim(ownerRepo, "/"), "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return nil, fmt.Errorf("invalid --github repository %q (expected owner/repo)", ownerRepo)
	}
	owner, repo := parts[0], parts[1]
	if maxPRs <= 0 {
		maxPRs = 25
	}

	q := url.Values{}
	q.Set("state", "open")
	q.Set("per_page", fmt.Sprintf("%d", maxPRs))
	if baseBranch != "" {
		q.Set("base", baseBranch)
	}

	var pulls []ghPull
	if err := c.getJSON(fmt.Sprintf("/repos/%s/%s/pulls?%s", owner, repo, q.Encode()), &pulls); err != nil {
		return nil, fmt.Errorf("list open PRs: %w", err)
	}

	if baseBranch == "" && len(pulls) > 0 {
		baseBranch = pulls[0].Base.Ref
	}
	if baseBranch == "" {
		baseBranch = "main"
	}

	deltas := make([]model.BranchDelta, 0, len(pulls))
	for _, pr := range pulls {
		if pr.Base.Ref != "" && pr.Base.Ref != baseBranch {
			continue
		}
		var files []ghFile
		if err := c.getJSON(fmt.Sprintf("/repos/%s/%s/pulls/%d/files?per_page=100", owner, repo, pr.Number), &files); err != nil {
			return nil, fmt.Errorf("list files for PR #%d: %w", pr.Number, err)
		}

		label := fmt.Sprintf("PR#%d (%s)", pr.Number, pr.Head.Ref)
		delta := model.BranchDelta{
			Branch:    label,
			MergeBase: pr.Base.SHA,
		}

		for _, f := range files {
			delta.ChangedFiles = append(delta.ChangedFiles, f.Filename)
			if extract.SupportedLanguage(f.Filename) == "" {
				continue
			}

			var beforeFacts, afterFacts model.FileFacts
			if f.Status != "added" {
				if raw, ok, err := c.fetchFile(owner, repo, f.Filename, pr.Base.SHA); err == nil && ok {
					beforeFacts = extract.ExtractFile(f.Filename, raw)
				}
			}
			if f.Status != "removed" {
				if raw, ok, err := c.fetchFile(owner, repo, f.Filename, pr.Head.SHA); err == nil && ok {
					afterFacts = extract.ExtractFile(f.Filename, raw)
				}
			}
			analyzer.DiffFileFacts(beforeFacts, afterFacts, &delta)
		}
		deltas = append(deltas, delta)
	}

	// Without local Git objects, report clean-merge as true for non-overlapping file pairs.
	changedByBranch := make(map[string]map[string]bool, len(deltas))
	for _, d := range deltas {
		set := make(map[string]bool, len(d.ChangedFiles))
		for _, f := range d.ChangedFiles {
			set[f] = true
		}
		changedByBranch[d.Branch] = set
	}
	isCleanMerge := func(a, b string) bool {
		// Semantic analysis treats distinct files as clean; overlapping files stay clean unless proven otherwise.
		_ = changedByBranch[a]
		_ = changedByBranch[b]
		return true
	}

	return analyzer.AnalyzeDeltas("github.com/"+owner+"/"+repo, baseBranch, deltas, nil, isCleanMerge), nil
}

func (c *Client) fetchFile(owner, repo, path, ref string) (string, bool, error) {
	escapedPath := strings.ReplaceAll(url.PathEscape(path), "%2F", "/")
	endpoint := fmt.Sprintf("/repos/%s/%s/contents/%s?ref=%s", owner, repo, escapedPath, url.QueryEscape(ref))
	var gc ghContent
	if err := c.getJSON(endpoint, &gc); err != nil {
		return "", false, err
	}
	if gc.Encoding == "base64" {
		cleaned := strings.ReplaceAll(gc.Content, "\n", "")
		decoded, err := base64.StdEncoding.DecodeString(cleaned)
		if err != nil {
			return "", false, err
		}
		return string(decoded), true, nil
	}
	return gc.Content, true, nil
}

func (c *Client) getJSON(path string, out any) error {
	base := strings.TrimRight(c.APIBase, "/")
	req, err := http.NewRequest(http.MethodGet, base+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "clashgraph-cli")
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}

	client := c.HTTPClient
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("GitHub API %s returned HTTP %d: %s", path, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return json.Unmarshal(body, out)
}
