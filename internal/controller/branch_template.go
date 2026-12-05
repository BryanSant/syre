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
	kv, err := h.store.GetAllSettings(ctx)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(kv[branchTemplateSetting])
}

// ticketBranch is the branch a ticket's run works on when its repo binding names none:
// the project's or fleet's template, else syre/<sid>. It depends only on the ticket and
// the templates, so it can be worked out again later (the date is the ticket's).
func (h *Hub) ticketBranch(ctx context.Context, tk store.Ticket) string {
	if tpl := h.branchTemplate(ctx, tk.ProjectID); tpl != "" {
		v := branchtpl.Vars{
			Type: branchType(tk.Kind), Ref: ticketBranchRef(tk), SID: tk.SID,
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

// ticketBranchRef is a ticket's {ref} in a branch name: its external ID as written
// (PLAT-1043), else its SID as stored (i7qk3m), not the uppercase display form
// (web: ticketRef in ticket-label.ts).
func ticketBranchRef(tk store.Ticket) string {
	if ext := store.TicketDisplayID(tk); !strings.EqualFold(ext, tk.SID) {
		return ext
	}
	return tk.SID
}

// branchType is the branch prefix for a ticket kind (the web UI's branchType).
func branchType(kind string) string {
	switch kind {
	case store.TicketKindBug:
		return "bug"
	case store.TicketKindChore:
		return "chore"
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
