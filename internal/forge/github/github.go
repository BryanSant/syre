// Package github implements forge.Client for GitHub and GitHub Enterprise Server
// using the GitHub REST API (and GraphQL only for enablePullRequestAutoMerge).
package github

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/apiclient"
	"github.com/BryanSant/syre/internal/forge"
)

const (
	apiVersionHeader = "2022-11-28"
	defaultTimeout   = 30 * time.Second
)

// Client is an authenticated GitHub forge.Client. Safe for concurrent use.
type Client struct {
	apiBase    string
	token      string
	httpClient *http.Client
	api        apiclient.Client
}

// New creates a GitHub Client for r using token. If httpClient is nil, a default client
// with a 30s timeout is used.
func New(r forge.Repo, token string, httpClient *http.Client) *Client {
	base := strings.TrimRight(strings.TrimSpace(r.APIBase), "/")
	if base == "" {
		base = forge.APIBaseFor("https", forge.GitHub, r.Host)
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: defaultTimeout}
	}
	return &Client{
		apiBase:    base,
		token:      token,
		httpClient: httpClient,
		api: apiclient.Client{
			HTTP: httpClient, Name: "github", Accept: "application/vnd.github+json",
			Header: http.Header{"X-Github-Api-Version": {apiVersionHeader}},
			Authorize: func(req *http.Request) {
				if token != "" {
					req.Header.Set("Authorization", "Bearer "+token)
				}
			},
		},
	}
}

// Factory adapts New to forge.ClientFactory.
func Factory(r forge.Repo, token string, httpClient *http.Client) forge.Client {
	return New(r, token, httpClient)
}

func (c *Client) Kind() forge.Kind { return forge.GitHub }

func (c *Client) graphqlURL() string {
	if strings.HasSuffix(c.apiBase, "/api/v3") {
		return strings.TrimSuffix(c.apiBase, "/api/v3") + "/api/graphql"
	}
	return c.apiBase + "/graphql"
}

func (c *Client) do(ctx context.Context, method, fullURL string, reqBody any) ([]byte, http.Header, int, error) {
	resp, err := c.api.Do(ctx, method, fullURL, reqBody)
	return resp.Body, resp.Header, resp.Status, err
}

func parseErrorMessage(body []byte) string {
	var e struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &e) == nil && e.Message != "" {
		return e.Message
	}
	return ""
}

func mapHTTPError(status int, body []byte, op string) error {
	msg := parseErrorMessage(body)
	detail := fmt.Sprintf("github %s: HTTP %d", op, status)
	if msg != "" {
		detail += ": " + msg
	}
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return fmt.Errorf("%w: %s", forge.ErrForbidden, detail)
	case http.StatusNotFound:
		return fmt.Errorf("%w: %s", forge.ErrNotFound, detail)
	default:
		return errors.New(detail)
	}
}

func repoPath(r forge.Repo) string {
	return "/repos/" + url.PathEscape(r.Owner) + "/" + url.PathEscape(r.Name)
}

func (c *Client) RepoInfo(ctx context.Context, r forge.Repo) (forge.RepoInfo, error) {
	data, _, status, err := c.do(ctx, http.MethodGet, c.apiBase+repoPath(r), nil)
	if err != nil {
		return forge.RepoInfo{}, err
	}
	if status != http.StatusOK {
		return forge.RepoInfo{}, mapHTTPError(status, data, "repo info")
	}

	var raw struct {
		DefaultBranch    string `json:"default_branch"`
		AllowSquashMerge bool   `json:"allow_squash_merge"`
		AllowMergeCommit bool   `json:"allow_merge_commit"`
		AllowRebaseMerge bool   `json:"allow_rebase_merge"`
		Permissions      struct {
			Push bool `json:"push"`
		} `json:"permissions"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return forge.RepoInfo{}, fmt.Errorf("github: decode repo info: %w", err)
	}

	var methods []forge.MergeMethod
	if raw.AllowSquashMerge {
		methods = append(methods, forge.Squash)
	}
	if raw.AllowMergeCommit {
		methods = append(methods, forge.Merge)
	}
	if raw.AllowRebaseMerge {
		methods = append(methods, forge.Rebase)
	}

	info := forge.RepoInfo{
		DefaultBranch:  raw.DefaultBranch,
		AllowedMethods: methods,
		CanPush:        raw.Permissions.Push,
	}

	// Check for the authenticated user's fork when they don't own the repo.
	if fork := c.findUserFork(ctx, r); fork != nil {
		info.Fork = fork
	}
	return info, nil
}

func (c *Client) findUserFork(ctx context.Context, r forge.Repo) *forge.Repo {
	userData, _, status, err := c.do(ctx, http.MethodGet, c.apiBase+"/user", nil)
	if err != nil || status != http.StatusOK {
		return nil
	}
	var user struct {
		Login string `json:"login"`
	}
	if json.Unmarshal(userData, &user) != nil || user.Login == "" {
		return nil
	}
	if strings.EqualFold(user.Login, r.Owner) {
		return nil
	}
	forkURL := c.apiBase + "/repos/" + url.PathEscape(user.Login) + "/" + url.PathEscape(r.Name)
	forkData, _, fStatus, fErr := c.do(ctx, http.MethodGet, forkURL, nil)
	if fErr != nil || fStatus != http.StatusOK {
		return nil
	}
	var forkRepo struct {
		Fork   bool   `json:"fork"`
		Name   string `json:"name"`
		Parent *struct {
			FullName string `json:"full_name"`
		} `json:"parent"`
	}
	if json.Unmarshal(forkData, &forkRepo) != nil || !forkRepo.Fork || forkRepo.Parent == nil {
		return nil
	}
	if !strings.EqualFold(forkRepo.Parent.FullName, r.FullName()) {
		return nil
	}
	name := forkRepo.Name
	if name == "" {
		name = r.Name
	}
	return &forge.Repo{
		Kind:    forge.GitHub,
		Host:    r.Host,
		Owner:   user.Login,
		Name:    name,
		APIBase: c.apiBase,
	}
}

type ghPR struct {
	Number    int        `json:"number"`
	NodeID    string     `json:"node_id"`
	HTMLURL   string     `json:"html_url"`
	State     string     `json:"state"`
	Draft     bool       `json:"draft"`
	Merged    bool       `json:"merged"`
	MergedAt  *time.Time `json:"merged_at"`
	MergeSHA  string     `json:"merge_commit_sha"`
	AutoMerge any        `json:"auto_merge"`
	Head      struct {
		Ref string `json:"ref"`
		SHA string `json:"sha"`
	} `json:"head"`
	Base struct {
		Ref string `json:"ref"`
	} `json:"base"`
}

func (p ghPR) toForgePR(checks forge.ChecksState) forge.PR {
	state := forge.PRClosed
	switch {
	case p.Merged || p.MergedAt != nil:
		state = forge.PRMerged
	case strings.EqualFold(p.State, "open"):
		state = forge.PROpen
	}
	return forge.PR{
		Number:    p.Number,
		URL:       p.HTMLURL,
		State:     state,
		Draft:     p.Draft,
		Head:      p.Head.Ref,
		Base:      p.Base.Ref,
		Checks:    checks,
		AutoMerge: p.AutoMerge != nil,
		MergedAt:  p.MergedAt,
		MergeSHA:  mergedSHA(state, p.MergeSHA),
	}
}

// mergedSHA is a merged PR's merge commit (GitHub fills merge_commit_sha with a test
// merge while the PR is open).
func mergedSHA(state forge.PRState, sha string) string {
	if state != forge.PRMerged {
		return ""
	}
	return sha
}

func (c *Client) OpenPR(ctx context.Context, r forge.Repo, req forge.OpenPRRequest) (forge.PR, error) {
	head := req.Head
	if req.HeadOwner != "" && !strings.EqualFold(req.HeadOwner, r.Owner) && !strings.Contains(head, ":") {
		head = req.HeadOwner + ":" + head
	}
	payload := map[string]any{
		"title": req.Title,
		"body":  req.Body,
		"head":  head,
		"base":  req.Base,
		"draft": req.Draft,
	}
	data, _, status, err := c.do(ctx, http.MethodPost, c.apiBase+repoPath(r)+"/pulls", payload)
	if err != nil {
		return forge.PR{}, err
	}
	if status != http.StatusCreated && status != http.StatusOK {
		return forge.PR{}, mapHTTPError(status, data, "open PR")
	}
	var raw ghPR
	if err := json.Unmarshal(data, &raw); err != nil {
		return forge.PR{}, fmt.Errorf("github: decode PR: %w", err)
	}
	return raw.toForgePR(forge.ChecksNone), nil
}

func (c *Client) FindPR(ctx context.Context, r forge.Repo, head, base string) (forge.PR, error) {
	headFilter := head
	if !strings.Contains(headFilter, ":") {
		headFilter = r.Owner + ":" + headFilter
	}
	q := url.Values{}
	q.Set("state", "open")
	q.Set("head", headFilter)
	if base != "" {
		q.Set("base", base)
	}
	data, _, status, err := c.do(ctx, http.MethodGet, c.apiBase+repoPath(r)+"/pulls?"+q.Encode(), nil)
	if err != nil {
		return forge.PR{}, err
	}
	if status != http.StatusOK {
		return forge.PR{}, mapHTTPError(status, data, "find PR")
	}
	var list []ghPR
	if err := json.Unmarshal(data, &list); err != nil {
		return forge.PR{}, fmt.Errorf("github: decode PR list: %w", err)
	}
	if len(list) == 0 {
		return forge.PR{}, fmt.Errorf("%w: no open PR for %s -> %s", forge.ErrNotFound, head, base)
	}
	checks, _ := c.checksForSHA(ctx, r, list[0].Head.SHA) // informational: none when unread
	return list[0].toForgePR(checks), nil
}

func (c *Client) getPRRaw(ctx context.Context, r forge.Repo, number int) (ghPR, error) {
	endpoint := fmt.Sprintf("%s%s/pulls/%d", c.apiBase, repoPath(r), number)
	data, _, status, err := c.do(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return ghPR{}, err
	}
	if status != http.StatusOK {
		return ghPR{}, mapHTTPError(status, data, "get PR")
	}
	var raw ghPR
	if err := json.Unmarshal(data, &raw); err != nil {
		return ghPR{}, fmt.Errorf("github: decode PR: %w", err)
	}
	return raw, nil
}

func (c *Client) GetPR(ctx context.Context, r forge.Repo, number int) (forge.PR, error) {
	raw, err := c.getPRRaw(ctx, r, number)
	if err != nil {
		return forge.PR{}, err
	}
	checks, _ := c.checksForSHA(ctx, r, raw.Head.SHA) // informational: none when unread
	return raw.toForgePR(checks), nil
}

// checksForSHA is the combined state of a PR head's checks (none, with the error, when
// they cannot be read).
func (c *Client) checksForSHA(ctx context.Context, r forge.Repo, sha string) (forge.ChecksState, error) {
	if sha == "" {
		return forge.ChecksNone, nil
	}
	st, err := c.commitStatus(ctx, r, sha, false)
	if err != nil {
		return forge.ChecksNone, err
	}
	return st.State, nil
}

// statusState is a commit status's state.
type statusState string

const (
	statusSuccess statusState = "success"
	statusPending statusState = "pending"
	statusFailure statusState = "failure"
	statusError   statusState = "error"
)

func (s statusState) checks() forge.ChecksState {
	switch s {
	case statusSuccess:
		return forge.ChecksPassed
	case statusFailure, statusError:
		return forge.ChecksFailed
	case statusPending:
		return forge.ChecksPending
	}
	return forge.ChecksPending
}

// runStatus is a check run's status; runConclusion how a completed one ended.
type (
	runStatus     string
	runConclusion string
)

const (
	runQueued     runStatus = "queued"
	runInProgress runStatus = "in_progress"
	runCompleted  runStatus = "completed"
	runWaiting    runStatus = "waiting"
	runRequested  runStatus = "requested"
	runPending    runStatus = "pending"

	conclusionSuccess        runConclusion = "success"
	conclusionFailure        runConclusion = "failure"
	conclusionNeutral        runConclusion = "neutral"
	conclusionCancelled      runConclusion = "cancelled"
	conclusionSkipped        runConclusion = "skipped"
	conclusionTimedOut       runConclusion = "timed_out"
	conclusionActionRequired runConclusion = "action_required"
	conclusionStale          runConclusion = "stale"
	conclusionStartupFailure runConclusion = "startup_failure"
)

func checkRunState(status runStatus, conclusion runConclusion) forge.ChecksState {
	switch status {
	case runCompleted:
	case runQueued, runInProgress, runWaiting, runRequested, runPending:
		return forge.ChecksPending
	default:
		return forge.ChecksPending
	}
	switch conclusion {
	case conclusionFailure, conclusionTimedOut, conclusionCancelled, conclusionActionRequired, conclusionStartupFailure:
		return forge.ChecksFailed
	case conclusionSuccess, conclusionNeutral, conclusionSkipped, conclusionStale:
		return forge.ChecksPassed
	}
	return forge.ChecksPassed
}

type ghCheckRun struct {
	ID         int64         `json:"id"`
	Name       string        `json:"name"`
	Status     runStatus     `json:"status"`
	Conclusion runConclusion `json:"conclusion"`
	HTMLURL    string        `json:"html_url"`
	App        struct {
		Slug string `json:"slug"`
	} `json:"app"`
}

// CommitChecks is the combined state of commit sha's check runs and commit statuses,
// with the first failed GitHub Actions job's log tail as a digest.
func (c *Client) CommitChecks(ctx context.Context, r forge.Repo, sha string) (forge.CommitStatus, error) {
	return c.commitStatus(ctx, r, sha, true)
}

func (c *Client) commitStatus(ctx context.Context, r forge.Repo, sha string, withLog bool) (forge.CommitStatus, error) {
	out := forge.CommitStatus{SHA: sha}

	statusURL := fmt.Sprintf("%s%s/commits/%s/status?per_page=100", c.apiBase, repoPath(r), url.PathEscape(sha))
	data, _, code, err := c.do(ctx, http.MethodGet, statusURL, nil)
	if err != nil {
		return out, err
	}
	if code != http.StatusOK {
		return out, mapHTTPError(code, data, "commit status")
	}
	var cs struct {
		Statuses []struct {
			Context   string      `json:"context"`
			State     statusState `json:"state"`
			TargetURL string      `json:"target_url"`
		} `json:"statuses"`
	}
	if err := json.Unmarshal(data, &cs); err != nil {
		return out, fmt.Errorf("github: decode commit status: %w", err)
	}
	for _, s := range cs.Statuses {
		out.Checks = append(out.Checks, forge.Check{Name: s.Context, State: s.State.checks(), URL: s.TargetURL})
	}

	var failedJob *ghCheckRun
	nextURL := fmt.Sprintf("%s%s/commits/%s/check-runs?per_page=100", c.apiBase, repoPath(r), url.PathEscape(sha))
	for nextURL != "" {
		data, hdr, code, err := c.do(ctx, http.MethodGet, nextURL, nil)
		if err != nil {
			return out, err
		}
		if code != http.StatusOK {
			return out, mapHTTPError(code, data, "check runs")
		}
		var cr struct {
			CheckRuns []ghCheckRun `json:"check_runs"`
		}
		if err := json.Unmarshal(data, &cr); err != nil {
			return out, fmt.Errorf("github: decode check runs: %w", err)
		}
		for _, run := range cr.CheckRuns {
			st := checkRunState(run.Status, run.Conclusion)
			out.Checks = append(out.Checks, forge.Check{Name: run.Name, State: st, URL: run.HTMLURL})
			if st == forge.ChecksFailed && failedJob == nil && run.App.Slug == "github-actions" {
				failedJob = &run
			}
		}
		nextURL = apiclient.NextLink(hdr)
	}
	out.State = forge.Combine(out.Checks)
	if withLog && failedJob != nil {
		out.Failure = c.jobFailure(ctx, r, sha, *failedJob)
	}
	return out, nil
}

// jobFailure reads a failed Actions job's log (GitHub redirects to its storage) and
// makes its digest; nil when the log cannot be read (expired, no permission).
func (c *Client) jobFailure(ctx context.Context, r forge.Repo, sha string, run ghCheckRun) *forge.CheckFailure {
	endpoint := fmt.Sprintf("%s%s/actions/jobs/%d/logs", c.apiBase, repoPath(r), run.ID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", apiVersionHeader)
	req.Header.Set("User-Agent", "syre")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	// The log is behind a redirect to a signed storage URL, which takes no token.
	hc := *c.httpClient
	hc.CheckRedirect = func(r *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return http.ErrUseLastResponse
		}
		r.Header.Del("Authorization")
		return nil
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	log, err := forge.ReadTail(resp.Body, forge.LogTailBytes, 0)
	if err != nil {
		return nil
	}
	return &forge.CheckFailure{Job: run.Name, URL: run.HTMLURL, Digest: forge.FailureDigest("GitHub Actions", run.Name, sha, log)}
}

func (c *Client) MergePR(ctx context.Context, r forge.Repo, number int, req forge.MergeRequest) (forge.MergeResult, error) {
	method := req.Method
	if method == "" {
		method = forge.Squash
	}

	if req.WhenChecksPass {
		raw, err := c.getPRRaw(ctx, r, number)
		if err != nil {
			return forge.MergeResult{}, err
		}
		checks, err := c.checksForSHA(ctx, r, raw.Head.SHA)
		if err != nil {
			// Unread checks may be running: merging now would skip them.
			return forge.MergeResult{}, fmt.Errorf("github: read the PR's checks before merging: %w", err)
		}
		if checks == forge.ChecksPending {
			if err := c.enableAutoMerge(ctx, raw.NodeID, method, req.CommitTitle, req.CommitMessage); err != nil {
				return forge.MergeResult{}, err
			}
			return forge.MergeResult{
				AutoMergeSet: true,
				Method:       method,
				Message:      "auto-merge enabled; will merge when checks pass",
			}, nil
		}
	}

	payload := map[string]any{
		"merge_method": string(method),
	}
	if req.CommitTitle != "" {
		payload["commit_title"] = req.CommitTitle
	}
	if req.CommitMessage != "" {
		payload["commit_message"] = req.CommitMessage
	}

	endpoint := fmt.Sprintf("%s%s/pulls/%d/merge", c.apiBase, repoPath(r), number)
	data, _, status, err := c.do(ctx, http.MethodPut, endpoint, payload)
	if err != nil {
		return forge.MergeResult{}, err
	}
	if status == http.StatusOK {
		var resp struct {
			SHA     string `json:"sha"`
			Merged  bool   `json:"merged"`
			Message string `json:"message"`
		}
		if err := json.Unmarshal(data, &resp); err != nil {
			return forge.MergeResult{}, fmt.Errorf("github: decode merge result: %w", err)
		}
		return forge.MergeResult{
			Merged:  resp.Merged,
			Method:  method,
			SHA:     resp.SHA,
			Message: resp.Message,
		}, nil
	}

	msg := strings.ToLower(parseErrorMessage(data))
	switch status {
	case http.StatusMethodNotAllowed:
		if strings.Contains(msg, "not allowed") || strings.Contains(msg, "merge method") {
			return forge.MergeResult{}, fmt.Errorf("%w: %s", forge.ErrMethodNotAllowed, parseErrorMessage(data))
		}
		return forge.MergeResult{}, fmt.Errorf("%w: %s", forge.ErrNotMergeable, parseErrorMessage(data))
	case http.StatusConflict:
		return forge.MergeResult{}, fmt.Errorf("%w: %s", forge.ErrNotMergeable, parseErrorMessage(data))
	case http.StatusUnprocessableEntity:
		if strings.Contains(msg, "method") || strings.Contains(msg, "not allowed") {
			return forge.MergeResult{}, fmt.Errorf("%w: %s", forge.ErrMethodNotAllowed, parseErrorMessage(data))
		}
		return forge.MergeResult{}, fmt.Errorf("%w: %s", forge.ErrNotMergeable, parseErrorMessage(data))
	default:
		return forge.MergeResult{}, mapHTTPError(status, data, "merge PR")
	}
}

func (c *Client) enableAutoMerge(ctx context.Context, nodeID string, method forge.MergeMethod, title, body string) error {
	if nodeID == "" {
		return errors.New("github: PR node_id is missing; cannot enable auto-merge")
	}
	gqlMethod := "SQUASH" // also for an unset method
	switch method {
	case forge.Merge:
		gqlMethod = "MERGE"
	case forge.Rebase:
		gqlMethod = "REBASE"
	case forge.Squash:
	}
	vars := map[string]any{
		"id":     nodeID,
		"method": gqlMethod,
	}
	if title != "" {
		vars["headline"] = title
	}
	if body != "" {
		vars["body"] = body
	}
	gqlReq := map[string]any{
		"query": `mutation EnableAutoMerge($id: ID!, $method: PullRequestMergeMethod, $headline: String, $body: String) {
			enablePullRequestAutoMerge(input: {pullRequestId: $id, mergeMethod: $method, commitHeadline: $headline, commitBody: $body}) {
				pullRequest { id }
			}
		}`,
		"variables": vars,
	}
	data, _, status, err := c.do(ctx, http.MethodPost, c.graphqlURL(), gqlReq)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return mapHTTPError(status, data, "enable auto-merge")
	}
	var resp struct {
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return fmt.Errorf("github: decode graphql response: %w", err)
	}
	if len(resp.Errors) > 0 {
		msg := resp.Errors[0].Message
		lower := strings.ToLower(msg)
		if strings.Contains(lower, "not allowed") || strings.Contains(lower, "merge method") {
			return fmt.Errorf("%w: %s", forge.ErrMethodNotAllowed, msg)
		}
		if strings.Contains(lower, "not mergeable") || strings.Contains(lower, "protected branch") || strings.Contains(lower, "clean status") {
			return fmt.Errorf("%w: %s", forge.ErrNotMergeable, msg)
		}
		return fmt.Errorf("github: enable auto-merge: %s", msg)
	}
	return nil
}

func (c *Client) ReviewComments(ctx context.Context, r forge.Repo, number int, since time.Time) ([]forge.ReviewComment, error) {
	changesRequestedReviews := make(map[int64]bool)

	// 1. Reviews (paginated)
	out, err := c.reviewBodies(ctx, fmt.Sprintf("%s%s/pulls/%d/reviews?per_page=100", c.apiBase, repoPath(r), number), since, changesRequestedReviews)
	if err != nil {
		return nil, err
	}

	// 2. Inline pull review comments (paginated)
	q := url.Values{"per_page": {"100"}}
	if !since.IsZero() {
		q.Set("since", since.UTC().Format(time.RFC3339))
	}
	inline, err := c.inlineReviewComments(ctx, fmt.Sprintf("%s%s/pulls/%d/comments?%s", c.apiBase, repoPath(r), number, q.Encode()), since, changesRequestedReviews)
	if err != nil {
		return nil, err
	}
	out = append(out, inline...)

	// 3. Issue comments on the PR (paginated)
	issue, err := c.prIssueComments(ctx, fmt.Sprintf("%s%s/issues/%d/comments?%s", c.apiBase, repoPath(r), number, q.Encode()), since)
	if err != nil {
		return nil, err
	}
	out = append(out, issue...)

	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out, nil
}

// reviewBodies pages through a PR's reviews from nextURL, answering those
// submitted after since with a body or requesting changes, and marks every
// changes-requested review's id in changesRequestedReviews.
func (c *Client) reviewBodies(ctx context.Context, nextURL string, since time.Time, changesRequestedReviews map[int64]bool) ([]forge.ReviewComment, error) {
	var out []forge.ReviewComment
	for nextURL != "" {
		data, hdr, status, err := c.do(ctx, http.MethodGet, nextURL, nil)
		if err != nil {
			return nil, err
		}
		if status != http.StatusOK {
			return nil, mapHTTPError(status, data, "list reviews")
		}
		var reviews []struct {
			ID          int64     `json:"id"`
			State       string    `json:"state"`
			Body        string    `json:"body"`
			SubmittedAt time.Time `json:"submitted_at"`
			User        struct {
				Login string `json:"login"`
			} `json:"user"`
		}
		if err := json.Unmarshal(data, &reviews); err != nil {
			return nil, fmt.Errorf("github: decode reviews: %w", err)
		}
		for _, rev := range reviews {
			isChangesReq := strings.EqualFold(rev.State, "CHANGES_REQUESTED")
			if isChangesReq {
				changesRequestedReviews[rev.ID] = true
			}
			if !rev.SubmittedAt.After(since) {
				continue
			}
			if strings.TrimSpace(rev.Body) == "" && !isChangesReq {
				continue
			}
			out = append(out, forge.ReviewComment{
				ID:               "review:" + strconv.FormatInt(rev.ID, 10),
				Author:           rev.User.Login,
				Body:             rev.Body,
				ChangesRequested: isChangesReq,
				CreatedAt:        rev.SubmittedAt,
			})
		}
		nextURL = apiclient.NextLink(hdr)
	}
	return out, nil
}

// inlineReviewComments pages through a PR's inline review comments from
// nextURL, answering those created after since; a comment requests changes
// when its review did.
func (c *Client) inlineReviewComments(ctx context.Context, nextURL string, since time.Time, changesRequestedReviews map[int64]bool) ([]forge.ReviewComment, error) {
	var out []forge.ReviewComment
	for nextURL != "" {
		data, hdr, status, err := c.do(ctx, http.MethodGet, nextURL, nil)
		if err != nil {
			return nil, err
		}
		if status != http.StatusOK {
			return nil, mapHTTPError(status, data, "list review comments")
		}
		var comments []struct {
			ID                  int64     `json:"id"`
			PullRequestReviewID int64     `json:"pull_request_review_id"`
			Body                string    `json:"body"`
			Path                string    `json:"path"`
			Line                int       `json:"line"`
			OriginalLine        int       `json:"original_line"`
			CreatedAt           time.Time `json:"created_at"`
			User                struct {
				Login string `json:"login"`
			} `json:"user"`
		}
		if err := json.Unmarshal(data, &comments); err != nil {
			return nil, fmt.Errorf("github: decode review comments: %w", err)
		}
		for _, cm := range comments {
			if !cm.CreatedAt.After(since) {
				continue
			}
			line := cm.Line
			if line == 0 {
				line = cm.OriginalLine
			}
			out = append(out, forge.ReviewComment{
				ID:               "comment:" + strconv.FormatInt(cm.ID, 10),
				Author:           cm.User.Login,
				Body:             cm.Body,
				Path:             cm.Path,
				Line:             line,
				ChangesRequested: changesRequestedReviews[cm.PullRequestReviewID],
				CreatedAt:        cm.CreatedAt,
			})
		}
		nextURL = apiclient.NextLink(hdr)
	}
	return out, nil
}

// prIssueComments pages through a PR's issue comments from nextURL, answering
// those created after since.
func (c *Client) prIssueComments(ctx context.Context, nextURL string, since time.Time) ([]forge.ReviewComment, error) {
	var out []forge.ReviewComment
	for nextURL != "" {
		data, hdr, status, err := c.do(ctx, http.MethodGet, nextURL, nil)
		if err != nil {
			return nil, err
		}
		if status != http.StatusOK {
			return nil, mapHTTPError(status, data, "list issue comments")
		}
		var comments []struct {
			ID        int64     `json:"id"`
			Body      string    `json:"body"`
			CreatedAt time.Time `json:"created_at"`
			User      struct {
				Login string `json:"login"`
			} `json:"user"`
		}
		if err := json.Unmarshal(data, &comments); err != nil {
			return nil, fmt.Errorf("github: decode issue comments: %w", err)
		}
		for _, cm := range comments {
			if !cm.CreatedAt.After(since) {
				continue
			}
			out = append(out, forge.ReviewComment{
				ID:        "issue:" + strconv.FormatInt(cm.ID, 10),
				Author:    cm.User.Login,
				Body:      cm.Body,
				CreatedAt: cm.CreatedAt,
			})
		}
		nextURL = apiclient.NextLink(hdr)
	}
	return out, nil
}

// UpdatePRBase changes the PR's base branch.
func (c *Client) UpdatePRBase(ctx context.Context, r forge.Repo, number int, base string) error {
	endpoint := fmt.Sprintf("%s%s/pulls/%d", c.apiBase, repoPath(r), number)
	data, _, status, err := c.do(ctx, http.MethodPatch, endpoint, map[string]string{"base": base})
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return mapHTTPError(status, data, "update PR base")
	}
	return nil
}
