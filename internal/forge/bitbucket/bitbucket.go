// Package bitbucket implements forge.Client for Bitbucket Cloud (bitbucket.org) over its
// REST API 2.0. A token is an access token (repository, project or workspace; sent as
// Bearer) or "user:secret" (an app password or an API token, sent as HTTP Basic).
// Bitbucket Data Center has another API and is not supported.
package bitbucket

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/forge"
)

const (
	defaultTimeout   = 30 * time.Second
	maxResponseBytes = 4 << 20
	// APIBase is Bitbucket Cloud's API root.
	APIBase = "https://api.bitbucket.org/2.0"
)

// Client is an authenticated Bitbucket Cloud forge.Client. Safe for concurrent use.
type Client struct {
	apiBase    string
	auth       string // the Authorization header
	httpClient *http.Client
}

// New creates a Client for r using token.
func New(r forge.Repo, token string, httpClient *http.Client) *Client {
	base := strings.TrimRight(strings.TrimSpace(r.APIBase), "/")
	if base == "" {
		base = APIBase
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: defaultTimeout}
	}
	auth := ""
	if token = strings.TrimSpace(token); token != "" {
		auth = "Bearer " + token
		if strings.Contains(token, ":") {
			auth = "Basic " + base64.StdEncoding.EncodeToString([]byte(token))
		}
	}
	return &Client{apiBase: base, auth: auth, httpClient: httpClient}
}

// Factory adapts New to forge.ClientFactory.
func Factory(r forge.Repo, token string, httpClient *http.Client) forge.Client {
	return New(r, token, httpClient)
}

func (c *Client) Kind() forge.Kind { return forge.Bitbucket }

func (c *Client) do(ctx context.Context, method, fullURL string, reqBody any) ([]byte, int, error) {
	var body io.Reader
	if reqBody != nil {
		b, err := json.Marshal(reqBody)
		if err != nil {
			return nil, 0, fmt.Errorf("bitbucket: marshal request: %w", err)
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, fullURL, body)
	if err != nil {
		return nil, 0, fmt.Errorf("bitbucket: build request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "syre")
	if c.auth != "" {
		req.Header.Set("Authorization", c.auth)
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("bitbucket: request failed: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, resp.StatusCode, fmt.Errorf("bitbucket: read response: %w", err)
	}
	return data, resp.StatusCode, nil
}

func parseErrorMessage(body []byte) string {
	var e struct {
		Error struct {
			Message string `json:"message"`
			Detail  string `json:"detail"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &e) != nil {
		return ""
	}
	return strings.TrimSpace(strings.Join([]string{e.Error.Message, e.Error.Detail}, " "))
}

func mapHTTPError(status int, body []byte, op string) error {
	detail := fmt.Sprintf("bitbucket %s: HTTP %d", op, status)
	if msg := parseErrorMessage(body); msg != "" {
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
	return "/repositories/" + url.PathEscape(r.Owner) + "/" + url.PathEscape(r.Name)
}

// get reads one JSON object.
func (c *Client) get(ctx context.Context, fullURL, op string, v any) error {
	data, status, err := c.do(ctx, http.MethodGet, fullURL, nil)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return mapHTTPError(status, data, op)
	}
	if err := json.Unmarshal(data, v); err != nil {
		return fmt.Errorf("bitbucket: decode %s: %w", op, err)
	}
	return nil
}

// page is one page of a paginated list; Next is the next page's URL.
type page[T any] struct {
	Values []T    `json:"values"`
	Next   string `json:"next"`
}

// all follows a list's pages (at most 20).
func all[T any](ctx context.Context, c *Client, first, op string) ([]T, error) {
	var out []T
	next := first
	for i := 0; next != "" && i < 20; i++ {
		var p page[T]
		if err := c.get(ctx, next, op, &p); err != nil {
			return nil, err
		}
		out = append(out, p.Values...)
		next = p.Next
	}
	return out, nil
}

type bbRepo struct {
	Slug       string `json:"slug"`
	FullName   string `json:"full_name"`
	MainBranch *struct {
		Name string `json:"name"`
	} `json:"mainbranch"`
	Workspace struct {
		Slug string `json:"slug"`
	} `json:"workspace"`
}

// permission is the authenticated user's permission on a repository.
type permission string

const (
	permRead  permission = "read"
	permWrite permission = "write"
	permAdmin permission = "admin"
)

func (c *Client) RepoInfo(ctx context.Context, r forge.Repo) (forge.RepoInfo, error) {
	var raw bbRepo
	if err := c.get(ctx, c.apiBase+repoPath(r), "repo info", &raw); err != nil {
		return forge.RepoInfo{}, err
	}
	info := forge.RepoInfo{CanPush: true}
	if raw.MainBranch != nil {
		info.DefaultBranch = raw.MainBranch.Name
	}
	// What the user may do. An access token has no user and cannot ask: it was made for
	// the repository, so it may push.
	q := url.Values{"q": {fmt.Sprintf("repository.full_name=%q", r.FullName())}}
	var perms page[struct {
		Permission permission `json:"permission"`
	}]
	if err := c.get(ctx, c.apiBase+"/user/permissions/repositories?"+q.Encode(), "repository permission", &perms); err == nil && len(perms.Values) > 0 {
		switch perms.Values[0].Permission {
		case permWrite, permAdmin:
			info.CanPush = true
		case permRead:
			info.CanPush = false
		}
	}
	if !info.CanPush {
		info.Fork = c.userFork(ctx, r)
	}
	return info, nil
}

// userFork is the authenticated user's fork of r, when there is one.
func (c *Client) userFork(ctx context.Context, r forge.Repo) *forge.Repo {
	var user struct {
		UUID string `json:"uuid"`
	}
	if c.get(ctx, c.apiBase+"/user", "user", &user) != nil || user.UUID == "" {
		return nil
	}
	q := url.Values{"q": {fmt.Sprintf("owner.uuid=%q", user.UUID)}}
	var forks page[bbRepo]
	if c.get(ctx, c.apiBase+repoPath(r)+"/forks?"+q.Encode(), "forks", &forks) != nil || len(forks.Values) == 0 {
		return nil
	}
	f := forks.Values[0]
	return &forge.Repo{Kind: forge.Bitbucket, Host: r.Host, Owner: f.Workspace.Slug, Name: f.Slug, APIBase: c.apiBase}
}

// prState is a pull request's state.
type prState string

const (
	prOpen       prState = "OPEN"
	prMerged     prState = "MERGED"
	prDeclined   prState = "DECLINED"
	prSuperseded prState = "SUPERSEDED"
)

type bbBranchRef struct {
	Branch struct {
		Name string `json:"name"`
	} `json:"branch"`
	Commit *struct {
		Hash string `json:"hash"`
	} `json:"commit,omitempty"`
	Repository *struct {
		FullName string `json:"full_name"`
	} `json:"repository,omitempty"`
}

type bbParticipant struct {
	User struct {
		DisplayName string `json:"display_name"`
		AccountID   string `json:"account_id"`
	} `json:"user"`
	State          participantState `json:"state"`
	ParticipatedOn *time.Time       `json:"participated_on"`
}

// participantState is a reviewer's verdict.
type participantState string

const (
	participantNone             participantState = ""
	participantApproved         participantState = "approved"
	participantChangesRequested participantState = "changes_requested"
)

type bbPR struct {
	ID          int         `json:"id"`
	Title       string      `json:"title"`
	State       prState     `json:"state"`
	Draft       bool        `json:"draft"`
	Source      bbBranchRef `json:"source"`
	Destination bbBranchRef `json:"destination"`
	MergeCommit *struct {
		Hash string `json:"hash"`
	} `json:"merge_commit"`
	UpdatedOn    time.Time       `json:"updated_on"`
	Participants []bbParticipant `json:"participants"`
	Links        struct {
		HTML struct {
			Href string `json:"href"`
		} `json:"html"`
	} `json:"links"`
}

func (p bbPR) toForgePR(checks forge.ChecksState) forge.PR {
	out := forge.PR{Number: p.ID, URL: p.Links.HTML.Href, Draft: p.Draft, Head: p.Source.Branch.Name,
		Base: p.Destination.Branch.Name, Checks: checks}
	switch p.State {
	case prOpen:
		out.State = forge.PROpen
	case prMerged:
		out.State = forge.PRMerged
		at := p.UpdatedOn
		out.MergedAt = &at
		if p.MergeCommit != nil {
			out.MergeSHA = p.MergeCommit.Hash
		}
	case prDeclined, prSuperseded:
		out.State = forge.PRClosed
	default:
		out.State = forge.PRClosed
	}
	return out
}

func (c *Client) OpenPR(ctx context.Context, r forge.Repo, req forge.OpenPRRequest) (forge.PR, error) {
	src := map[string]any{"branch": map[string]string{"name": req.Head}}
	if req.HeadOwner != "" && !strings.EqualFold(req.HeadOwner, r.Owner) {
		src["repository"] = map[string]string{"full_name": req.HeadOwner + "/" + r.Name}
	}
	payload := map[string]any{
		"title":       req.Title,
		"description": req.Body,
		"source":      src,
		"destination": map[string]any{"branch": map[string]string{"name": req.Base}},
		"draft":       req.Draft,
	}
	data, status, err := c.do(ctx, http.MethodPost, c.apiBase+repoPath(r)+"/pullrequests", payload)
	if err != nil {
		return forge.PR{}, err
	}
	if status != http.StatusCreated && status != http.StatusOK {
		return forge.PR{}, mapHTTPError(status, data, "open PR")
	}
	var pr bbPR
	if err := json.Unmarshal(data, &pr); err != nil {
		return forge.PR{}, fmt.Errorf("bitbucket: decode PR: %w", err)
	}
	return pr.toForgePR(forge.ChecksNone), nil
}

func (c *Client) FindPR(ctx context.Context, r forge.Repo, head, base string) (forge.PR, error) {
	if _, branch, ok := strings.Cut(head, ":"); ok {
		head = branch
	}
	cond := []string{fmt.Sprintf("source.branch.name=%q", head), `state="OPEN"`}
	if base != "" {
		cond = append(cond, fmt.Sprintf("destination.branch.name=%q", base))
	}
	q := url.Values{"q": {strings.Join(cond, " AND ")}}
	var list page[bbPR]
	if err := c.get(ctx, c.apiBase+repoPath(r)+"/pullrequests?"+q.Encode(), "find PR", &list); err != nil {
		return forge.PR{}, err
	}
	if len(list.Values) == 0 {
		return forge.PR{}, fmt.Errorf("%w: no open PR for %s -> %s", forge.ErrNotFound, head, base)
	}
	pr := list.Values[0]
	checks, _ := c.prChecks(ctx, r, pr.ID) // informational: none when unread
	return pr.toForgePR(checks), nil
}

func (c *Client) getPR(ctx context.Context, r forge.Repo, number int) (bbPR, error) {
	var pr bbPR
	err := c.get(ctx, fmt.Sprintf("%s%s/pullrequests/%d", c.apiBase, repoPath(r), number), "get PR", &pr)
	return pr, err
}

func (c *Client) GetPR(ctx context.Context, r forge.Repo, number int) (forge.PR, error) {
	pr, err := c.getPR(ctx, r, number)
	if err != nil {
		return forge.PR{}, err
	}
	checks, _ := c.prChecks(ctx, r, number) // informational: none when unread
	return pr.toForgePR(checks), nil
}

// prChecks is the combined state of a PR's statuses (none, with the error, when they
// cannot be read).
func (c *Client) prChecks(ctx context.Context, r forge.Repo, number int) (forge.ChecksState, error) {
	statuses, err := all[bbStatus](ctx, c, fmt.Sprintf("%s%s/pullrequests/%d/statuses?pagelen=100", c.apiBase, repoPath(r), number), "PR statuses")
	if err != nil {
		return forge.ChecksNone, err
	}
	return forge.Combine(checksOf(statuses)), nil
}

// strategy is Bitbucket's name for a merge method.
func strategy(m forge.MergeMethod) string {
	switch m {
	case forge.Merge:
		return "merge_commit"
	case forge.Rebase:
		return "rebase_fast_forward"
	case forge.Squash:
		return "squash"
	}
	return "squash"
}

// MergePR merges a PR. Bitbucket Cloud cannot be asked through its API to merge once
// checks pass, so with WhenChecksPass and checks still running it refuses
// (forge.ErrNotMergeable) and says to approve again once they pass.
func (c *Client) MergePR(ctx context.Context, r forge.Repo, number int, req forge.MergeRequest) (forge.MergeResult, error) {
	method := req.Method
	if method == "" {
		method = forge.Squash
	}
	if req.WhenChecksPass {
		checks, err := c.prChecks(ctx, r, number)
		if err != nil {
			// Unread checks may be running: merging now would skip them.
			return forge.MergeResult{}, fmt.Errorf("bitbucket: read the PR's checks before merging: %w", err)
		}
		if checks == forge.ChecksPending {
			return forge.MergeResult{}, fmt.Errorf("%w: checks are still running and Bitbucket cannot merge when they pass; approve again once they passed", forge.ErrNotMergeable)
		}
	}
	payload := map[string]any{"merge_strategy": strategy(method), "close_source_branch": false}
	if msg := strings.TrimSpace(strings.Join([]string{req.CommitTitle, req.CommitMessage}, "\n\n")); msg != "" {
		payload["message"] = msg
	}
	data, status, err := c.do(ctx, http.MethodPost, fmt.Sprintf("%s%s/pullrequests/%d/merge", c.apiBase, repoPath(r), number), payload)
	if err != nil {
		return forge.MergeResult{}, err
	}
	if status == http.StatusOK {
		var pr bbPR
		if err := json.Unmarshal(data, &pr); err != nil {
			return forge.MergeResult{}, fmt.Errorf("bitbucket: decode merge result: %w", err)
		}
		res := forge.MergeResult{Merged: pr.State == prMerged, Method: method}
		if pr.MergeCommit != nil {
			res.SHA = pr.MergeCommit.Hash
		}
		return res, nil
	}
	msg := parseErrorMessage(data)
	lower := strings.ToLower(msg)
	switch {
	case status == http.StatusBadRequest && strings.Contains(lower, "strateg"):
		return forge.MergeResult{}, fmt.Errorf("%w: %s", forge.ErrMethodNotAllowed, msg)
	case status == http.StatusConflict, status == http.StatusBadRequest && (strings.Contains(lower, "conflict") || strings.Contains(lower, "check")):
		return forge.MergeResult{}, fmt.Errorf("%w: %s", forge.ErrNotMergeable, msg)
	default:
		return forge.MergeResult{}, mapHTTPError(status, data, "merge PR")
	}
}

// UpdatePRBase changes the PR's destination branch.
func (c *Client) UpdatePRBase(ctx context.Context, r forge.Repo, number int, base string) error {
	pr, err := c.getPR(ctx, r, number)
	if err != nil {
		return err
	}
	payload := map[string]any{"title": pr.Title, "destination": map[string]any{"branch": map[string]string{"name": base}}}
	data, status, err := c.do(ctx, http.MethodPut, fmt.Sprintf("%s%s/pullrequests/%d", c.apiBase, repoPath(r), number), payload)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return mapHTTPError(status, data, "update PR base")
	}
	return nil
}

type bbComment struct {
	ID      int64 `json:"id"`
	Content struct {
		Raw string `json:"raw"`
	} `json:"content"`
	User struct {
		DisplayName string `json:"display_name"`
	} `json:"user"`
	Inline *struct {
		Path string `json:"path"`
		To   *int   `json:"to"`
		From *int   `json:"from"`
	} `json:"inline"`
	Deleted   bool      `json:"deleted"`
	CreatedOn time.Time `json:"created_on"`
}

// ReviewComments returns the PR's comments newer than since, and each reviewer's
// request for changes made since as one more entry.
func (c *Client) ReviewComments(ctx context.Context, r forge.Repo, number int, since time.Time) ([]forge.ReviewComment, error) {
	pr, err := c.getPR(ctx, r, number)
	if err != nil {
		return nil, err
	}
	var out []forge.ReviewComment
	for _, p := range pr.Participants {
		switch p.State {
		case participantChangesRequested:
			if p.ParticipatedOn != nil && p.ParticipatedOn.After(since) {
				out = append(out, forge.ReviewComment{ID: "changes:" + p.User.AccountID + ":" + p.ParticipatedOn.UTC().Format(time.RFC3339),
					Author: p.User.DisplayName, Body: "Changes requested.", ChangesRequested: true, CreatedAt: *p.ParticipatedOn})
			}
		case participantApproved, participantNone:
		}
	}
	comments, err := all[bbComment](ctx, c, fmt.Sprintf("%s%s/pullrequests/%d/comments?pagelen=100", c.apiBase, repoPath(r), number), "PR comments")
	if err != nil {
		return nil, err
	}
	for _, cm := range comments {
		if cm.Deleted || !cm.CreatedOn.After(since) || strings.TrimSpace(cm.Content.Raw) == "" {
			continue
		}
		rc := forge.ReviewComment{ID: fmt.Sprintf("comment:%d", cm.ID), Author: cm.User.DisplayName, Body: cm.Content.Raw, CreatedAt: cm.CreatedOn}
		if cm.Inline != nil {
			rc.Path = cm.Inline.Path
			if cm.Inline.To != nil {
				rc.Line = *cm.Inline.To
			} else if cm.Inline.From != nil {
				rc.Line = *cm.Inline.From
			}
		}
		out = append(out, rc)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out, nil
}

// buildState is a build status's state.
type buildState string

const (
	buildSuccessful buildState = "SUCCESSFUL"
	buildFailed     buildState = "FAILED"
	buildInProgress buildState = "INPROGRESS"
	buildStopped    buildState = "STOPPED"
)

func (s buildState) checks() forge.ChecksState {
	switch s {
	case buildSuccessful:
		return forge.ChecksPassed
	case buildFailed, buildStopped:
		return forge.ChecksFailed
	case buildInProgress:
		return forge.ChecksPending
	}
	return forge.ChecksPending
}

type bbStatus struct {
	Key   string     `json:"key"`
	Name  string     `json:"name"`
	State buildState `json:"state"`
	URL   string     `json:"url"`
}

func checksOf(statuses []bbStatus) []forge.Check {
	out := make([]forge.Check, 0, len(statuses))
	for _, s := range statuses {
		name := s.Name
		if name == "" {
			name = s.Key
		}
		out = append(out, forge.Check{Name: name, State: s.State.checks(), URL: s.URL})
	}
	return out
}

// CommitChecks is the combined state of commit sha's build statuses (Bitbucket
// Pipelines and external CI both report them). Bitbucket serves no build log through
// this API, so a failure has no digest.
func (c *Client) CommitChecks(ctx context.Context, r forge.Repo, sha string) (forge.CommitStatus, error) {
	statuses, err := all[bbStatus](ctx, c, fmt.Sprintf("%s%s/commit/%s/statuses?pagelen=100", c.apiBase, repoPath(r), url.PathEscape(sha)), "commit statuses")
	if err != nil {
		return forge.CommitStatus{SHA: sha}, err
	}
	checks := checksOf(statuses)
	return forge.CommitStatus{SHA: sha, State: forge.Combine(checks), Checks: checks}, nil
}
