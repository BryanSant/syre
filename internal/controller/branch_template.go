package controller

import (
	"context"
	"os/user"
	"regexp"
	"strings"

	"github.com/BryanSant/syre/internal/branchtpl"
	"github.com/BryanSant/syre/internal/store"
)

// branchTemplateSetting is the fleet's branch-name template (SYR-3XZER).
const branchTemplateSetting = "branch_template"

// branchTemplate is the template for a project's work: the project's own, else the
// fleet's ("" = none: Syre's defaults).
func (h *Hub) branchTemplate(ctx context.Context, projectID string) string {
	if projectID != "" {
		if p, err := h.store.GetProject(ctx, projectID); err == nil && strings.TrimSpace(p.BranchTemplate) != "" {
			return p.BranchTemplate
		}
	}
	tpl, _, err := h.store.GetSetting(ctx, branchTemplateSetting)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(tpl)
}

// issueBranch is the branch an issue's run works on when its repo binding names none:
// the project's or fleet's template, else syre/<sid>. It depends only on the issue and
// the templates, so it can be worked out again later (the date is the issue's).
func (h *Hub) issueBranch(ctx context.Context, tk store.Issue) string {
	if tpl := h.branchTemplate(ctx, tk.ProjectID); tpl != "" {
		v := branchtpl.Vars{
			Type: branchType(tk.Kind), Ref: issueBranchRef(tk), SID: tk.SID,
			Slug: tk.Slug, User: hubUser(), Date: tk.CreatedAt.UTC(),
		}
		if p, err := h.store.GetProject(ctx, tk.ProjectID); err == nil {
			v.Project = branchSlug(p.Name)
		}
		if b := branchtpl.Render(tpl, v); b != "" {
			return b
		}
	}
	return "syre/" + tk.SID
}

// issueBranchRef is an issue's {ref} in a branch name: its external ID as written
// (PLAT-1043), else its SID as stored (i7qk3m), not the uppercase display form
// (web: issueRef in issue-label.ts).
func issueBranchRef(tk store.Issue) string {
	if ext := store.IssueDisplayID(tk); !strings.EqualFold(ext, tk.SID) {
		return ext
	}
	return tk.SID
}

// branchType is the branch prefix for an issue kind (the web UI's branchType).
func branchType(kind store.IssueKind) string {
	switch kind {
	case store.IssueKindBug:
		return "bug"
	case store.IssueKindChore:
		return "chore"
	case store.IssueKindInitiative, store.IssueKindEpic, store.IssueKindFeature, store.IssueKindSpike:
		return "feat"
	}
	return "feat"
}

var nonSlug = regexp.MustCompile(`[^a-z0-9]+`)

// branchSlug is the web UI's slugify: lower-case words joined by "-", at most 4 words
// and 24 characters.
func branchSlug(text string) string {
	words := strings.Fields(nonSlug.ReplaceAllString(strings.ToLower(text), " "))
	out := ""
	for i, w := range words {
		if i == 4 {
			break
		}
		next := w
		if out != "" {
			next = out + "-" + w
		}
		if len(next) > 24 {
			if out == "" {
				out = w[:24]
			}
			break
		}
		out = next
	}
	return out
}

// hubUser is the OS user running the hub: Autopilot's runs are this user's work.
func hubUser() string {
	if u, err := user.Current(); err == nil {
		name := u.Username
		if i := strings.LastIndexAny(name, `\/`); i >= 0 { // DOMAIN\user on Windows
			name = name[i+1:]
		}
		return name
	}
	return ""
}
