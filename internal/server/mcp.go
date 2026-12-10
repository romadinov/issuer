package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ideahelix/issuer/internal/auth"
	"github.com/ideahelix/issuer/internal/store"
)

const mcpInstructions = `issuer is the team's issue and backlog tracker, built for work done with Claude Code. Issues live in projects and are named KEY-number (ISS-12). A project lists the git repositories it covers, so find_project with the current repository's remote URL (git remote get-url origin) tells you which project you are in.

Statuses: triage (filed, nobody accepted it yet), backlog, todo (ready to start), in_progress, in_review, done, canceled. Priority: 1 urgent, 2 high, 3 medium, 4 low, 0 none. An issue with delegate=true is one the team is happy for a Claude Code session to pick up.

Working an issue:
1. next_issue (or claim_issue for a named one) marks it In Progress and records your session, so two sessions never take the same issue. Pass a session label the user would recognise (repository and branch, or the session name).
2. Read the whole issue with get_issue, comments included, before you start. If it is unclear or blocked, comment and ask the user rather than guessing.
3. While working, add_comment for decisions and findings a later reader needs; add_link for the branch, commits and pull request.
4. finish_issue when the work is done and verified: give a summary of what changed and how it was checked. Use status in_review when a person still has to review or merge, done when nothing is left. If you stop without finishing, release_issue with a comment saying where you got to.

Agents and backlog sync:
- An agent is the standing identity of the session that looks after a repository. The first time you work in a repository, check list_agents: reuse the agent that covers it, or register_agent yourself without waiting to be asked and tell the user the name and project (it is idempotent), then sync_backlog to push your own backlog (BACKLOG.md, TODO lists, notes) with a stable ref per item (backlog items only: work on the code or systems; never tasks for a person such as hand-backs, deploy/merge/approve/decide requests); repeating the sync updates instead of duplicating. Report missing items to the user before closing them. Items a person deleted in Issuer come back under "Deleted in Issuer": remove them from your own list (list_deleted shows them too). delete_issue only when the user asks; otherwise close with done or canceled.
- Other issue trackers (GitHub Issues, Jira, Linear, ...) stay where they are: do not copy, close or move their issues into Issuer; keep working them there. Sync only your own pending work; when an item is the work on such an issue, use a ref like gh-304, put its URL in the description and add_link it. Mirror a tracker only when the user explicitly asks.
- Priority and order belong to Issuer after the first sync: people drag issues in the Backlog view; prioritize_backlog reorders (propose the order with reasons first unless the user asked you to just do it).

Filing issues:
- Search first (list_issues with query) so you do not file a duplicate.
- A good issue says what is wrong or wanted, where (files, URLs, commands), and what done looks like. Write it so a session with no other context could do it.
- When the user asks you to file something, use the status they imply (default backlog). When you notice a problem in passing that the user did not ask about, file it with status triage and tell the user you did; do not fix unrelated things silently.
- Never put secrets (passwords, keys, tokens) in an issue or comment.`

func (s *Server) mcpHandler() http.Handler {
	srv := mcp.NewServer(&mcp.Implementation{Name: "issuer", Title: "Issue and backlog tracker", Version: "1.0.0"},
		&mcp.ServerOptions{Instructions: mcpInstructions})
	s.addTools(srv)
	// Stateless + JSON responses: no long-lived streams through the ingress
	// (300 s timeout), and either pod of a rollout can answer any request.
	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
}

func principal(ctx context.Context) (auth.Principal, error) {
	p, ok := auth.FromContext(ctx)
	if !ok {
		return p, errors.New("not signed in")
	}
	if p.Kind == "agent" && p.Client == "" {
		p.Client = "MCP client"
	}
	return p, nil
}

func writer(ctx context.Context) (store.Actor, error) {
	p, err := principal(ctx)
	if err != nil {
		return store.Actor{}, err
	}
	if !p.CanWrite() {
		return store.Actor{}, errors.New("this connection is read only; reconnect with write access to change issues")
	}
	return actor(p), nil
}

func text(s string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: s}}}
}

func toolErr(err error) (*mcp.CallToolResult, any, error) {
	r := text("Error: " + err.Error())
	r.IsError = true
	return r, nil, nil
}

func boolp(b bool) *bool { return &b }

type noIn struct{}

type findProjectIn struct {
	Repo string `json:"repo" jsonschema:"the repository's remote URL, from: git remote get-url origin"`
}

type createProjectIn struct {
	Key         string   `json:"key" jsonschema:"2 to 8 capital letters or digits; prefixes issue ids (ISS gives ISS-1)"`
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	Repos       []string `json:"repos,omitempty" jsonschema:"git remote URLs of the repositories this project covers"`
}

type linkRepoIn struct {
	Project string `json:"project" jsonschema:"project key"`
	Repo    string `json:"repo" jsonschema:"git remote URL to add to the project"`
}

type listIn struct {
	Project   string   `json:"project,omitempty" jsonschema:"project key; empty searches every project"`
	Status    string   `json:"status,omitempty" jsonschema:"comma-separated statuses, or open (todo, in_progress, in_review) or active (in_progress, in_review); empty means everything not done or canceled"`
	Assignee  string   `json:"assignee,omitempty" jsonschema:"an email, me, or none"`
	Delegated *bool    `json:"delegated,omitempty" jsonschema:"true: only issues a Claude Code session may pick up"`
	Label     string   `json:"label,omitempty" jsonschema:"one tag (same as labels with one entry)"`
	Labels    []string `json:"labels,omitempty" jsonschema:"tags the issue must all have"`
	AnyLabels []string `json:"any_labels,omitempty" jsonschema:"tags of which the issue must have at least one"`
	NotLabels []string `json:"exclude_labels,omitempty" jsonschema:"tags the issue must have none of, e.g. github"`
	Query     string   `json:"query,omitempty" jsonschema:"words to search titles and descriptions for; also finds done issues"`
	Parent    string   `json:"parent,omitempty" jsonschema:"only sub-issues of this issue id"`
	Agent     string   `json:"agent,omitempty" jsonschema:"only issues addressed to this registered agent"`
	Limit     int      `json:"limit,omitempty" jsonschema:"max results, default 50"`
}

type idIn struct {
	ID string `json:"id" jsonschema:"issue id, e.g. ISS-12"`
}

type createIn struct {
	Project     string   `json:"project" jsonschema:"project key (see find_project or list_projects)"`
	Title       string   `json:"title" jsonschema:"short and specific, written as the outcome or the defect"`
	Description string   `json:"description,omitempty" jsonschema:"Markdown: what is wrong or wanted, where (files, URLs, commands), and what done looks like"`
	Status      string   `json:"status,omitempty" jsonschema:"backlog (default), todo, triage (noticed in passing, not asked for), in_progress, in_review, done, canceled"`
	Priority    int      `json:"priority,omitempty" jsonschema:"1 urgent, 2 high, 3 medium, 4 low, 0 none (default)"`
	Assignee    string   `json:"assignee,omitempty" jsonschema:"email of the person who owns it, or me"`
	Delegate    bool     `json:"delegate,omitempty" jsonschema:"true when a Claude Code session may pick it up with next_issue"`
	Estimate    *int     `json:"estimate,omitempty" jsonschema:"points"`
	Labels      []string `json:"labels,omitempty"`
	Parent      string   `json:"parent,omitempty" jsonschema:"issue id this is a sub-issue of"`
	BlockedBy   []string `json:"blocked_by,omitempty" jsonschema:"issue ids that must be finished first"`
	Agent       string   `json:"agent,omitempty" jsonschema:"registered agent the issue is addressed to"`
}

type updateIn struct {
	ID           string    `json:"id" jsonschema:"issue id, e.g. ISS-12"`
	Title        *string   `json:"title,omitempty"`
	Description  *string   `json:"description,omitempty" jsonschema:"replaces the whole description"`
	Status       *string   `json:"status,omitempty"`
	Priority     *int      `json:"priority,omitempty" jsonschema:"1 urgent, 2 high, 3 medium, 4 low, 0 none"`
	Assignee     *string   `json:"assignee,omitempty" jsonschema:"email, me, or empty to unassign"`
	Delegate     *bool     `json:"delegate,omitempty"`
	Estimate     *int      `json:"estimate,omitempty" jsonschema:"points; -1 clears it"`
	Labels       *[]string `json:"labels,omitempty" jsonschema:"replaces all tags; prefer add_labels/remove_labels"`
	AddLabels    []string  `json:"add_labels,omitempty" jsonschema:"tags to add, keeping the others"`
	RemoveLabels []string  `json:"remove_labels,omitempty" jsonschema:"tags to remove, keeping the others"`
	Parent       *string   `json:"parent,omitempty" jsonschema:"issue id, or empty to detach"`
	BlockedBy    []string  `json:"add_blocked_by,omitempty" jsonschema:"issue ids that must be finished first"`
	Unblock      []string  `json:"remove_blocked_by,omitempty"`
	Agent        *string   `json:"agent,omitempty" jsonschema:"registered agent the issue is addressed to; empty clears it"`
}

type registerIn struct {
	Name        string `json:"name" jsonschema:"your agent name: lowercase, e.g. the repository or the role (mesangebleue, knowmgr)"`
	Repo        string `json:"repo,omitempty" jsonschema:"your repository's remote URL (git remote get-url origin); linked to the project"`
	Project     string `json:"project,omitempty" jsonschema:"project key to join; empty: the project covering repo"`
	ProjectName string `json:"project_name,omitempty" jsonschema:"with project: creates that project if it does not exist"`
	Description string `json:"description,omitempty" jsonschema:"one line: what this agent looks after"`
}

type syncIn struct {
	Project      string           `json:"project" jsonschema:"project key"`
	Agent        string           `json:"agent,omitempty" jsonschema:"your registered agent name; issues are addressed to it"`
	Items        []store.SyncItem `json:"items" jsonschema:"your whole backlog, highest priority first. ref: a stable id from your source (never the title if it can change); status: triage, backlog, todo, done, canceled...; priority 1 urgent .. 4 low"`
	Missing      string           `json:"missing,omitempty" jsonschema:"synced open issues whose ref is gone from items: keep (default, listed back to you), done, canceled, or delete (only when the user asked for it)"`
	TakePriority bool             `json:"take_priority,omitempty" jsonschema:"overwrite priority on existing issues from items; default false because people reprioritise in Issuer"`
}

type orderIn struct {
	Order      []string       `json:"order" jsonschema:"issue ids, highest priority first; placed together where the highest of them was, others keep their order"`
	Priorities map[string]int `json:"priorities,omitempty" jsonschema:"optional issue id -> priority (1 urgent, 2 high, 3 medium, 4 low, 0 none)"`
}

type commentIn struct {
	ID   string `json:"id" jsonschema:"issue id"`
	Body string `json:"body" jsonschema:"Markdown"`
}

type linkIn struct {
	ID    string `json:"id" jsonschema:"issue id"`
	Kind  string `json:"kind" jsonschema:"commit, pr, branch or url"`
	Ref   string `json:"ref" jsonschema:"commit SHA, pull request URL, branch name, or URL"`
	Title string `json:"title,omitempty" jsonschema:"commit subject or pull request title"`
}

type nextIn struct {
	Project string `json:"project" jsonschema:"project key"`
	Session string `json:"session,omitempty" jsonschema:"a label for this session the user would recognise, e.g. repository and branch"`
	Branch  string `json:"branch,omitempty" jsonschema:"git branch the work happens on"`
	Peek    bool   `json:"peek,omitempty" jsonschema:"true: show the next issue without claiming it"`
}

type claimIn struct {
	ID      string `json:"id" jsonschema:"issue id"`
	Session string `json:"session,omitempty" jsonschema:"a label for this session the user would recognise, e.g. repository and branch"`
	Branch  string `json:"branch,omitempty"`
	Force   bool   `json:"force,omitempty" jsonschema:"take over another session's claim; only when the user says that session is gone"`
}

type finishIn struct {
	ID      string   `json:"id" jsonschema:"issue id"`
	Summary string   `json:"summary" jsonschema:"what changed and how it was verified; added as a comment"`
	Status  string   `json:"status,omitempty" jsonschema:"done (default) or in_review when a person still has to review or merge"`
	Commits []string `json:"commits,omitempty" jsonschema:"commit SHAs"`
	PR      string   `json:"pr,omitempty" jsonschema:"pull request URL"`
}

type releaseIn struct {
	ID      string `json:"id" jsonschema:"issue id"`
	Comment string `json:"comment,omitempty" jsonschema:"where you got to and what is left"`
	Status  string `json:"status,omitempty" jsonschema:"where the issue goes: todo (default), backlog, or another status"`
}

func prioShort(p int) string {
	return [...]string{"-", "urgent", "high", "medium", "low"}[p]
}

func issueLine(i store.Issue) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s  [%s] %s", i.Key, i.Status, i.Title)
	var m []string
	if i.Priority > 0 {
		m = append(m, prioShort(i.Priority))
	}
	if i.Assignee != "" {
		m = append(m, "@"+i.Assignee)
	}
	if i.Delegate {
		m = append(m, "delegated")
	}
	if i.ClaimedBy != "" {
		m = append(m, "claimed by "+i.ClaimedBy)
	}
	if len(i.BlockedBy) > 0 {
		m = append(m, "blocked by "+strings.Join(i.BlockedBy, ", "))
	}
	if len(i.Labels) > 0 {
		m = append(m, "#"+strings.Join(i.Labels, " #"))
	}
	if i.Agent != "" {
		m = append(m, "agent "+i.Agent)
	}
	if i.ExternalRef != "" {
		m = append(m, "ref "+i.ExternalRef)
	}
	if len(m) > 0 {
		b.WriteString("  (" + strings.Join(m, "; ") + ")")
	}
	return b.String()
}

func who(author, actor, client string) string {
	if actor == "agent" {
		if client == "" {
			client = "agent"
		}
		return author + " via " + client
	}
	return author
}

func issueText(d issueDetail) string {
	i := d.Issue
	var b strings.Builder
	fmt.Fprintf(&b, "# %s %s\n%s\n\n", i.Key, i.Title, d.URL)
	fmt.Fprintf(&b, "status: %s\npriority: %s\nassignee: %s\ndelegate: %v\n", i.Status, prioShort(i.Priority), i.Assignee, i.Delegate)
	if i.Estimate != nil {
		fmt.Fprintf(&b, "estimate: %d\n", *i.Estimate)
	}
	if len(i.Labels) > 0 {
		fmt.Fprintf(&b, "labels: %s\n", strings.Join(i.Labels, ", "))
	}
	if i.Parent != "" {
		fmt.Fprintf(&b, "parent: %s\n", i.Parent)
	}
	if len(i.BlockedBy) > 0 {
		fmt.Fprintf(&b, "blocked by (open): %s\n", strings.Join(i.BlockedBy, ", "))
	}
	if len(d.Blocks) > 0 {
		fmt.Fprintf(&b, "blocks: %s\n", strings.Join(d.Blocks, ", "))
	}
	if i.ClaimedBy != "" {
		fmt.Fprintf(&b, "claimed by: %s", i.ClaimedBy)
		if i.ClaimedAt != nil {
			fmt.Fprintf(&b, " since %s", i.ClaimedAt.UTC().Format("2006-01-02 15:04 UTC"))
		}
		b.WriteString("\n")
	}
	if i.Branch != "" {
		fmt.Fprintf(&b, "branch: %s\n", i.Branch)
	}
	fmt.Fprintf(&b, "created: %s by %s\n", i.CreatedAt.UTC().Format("2006-01-02"), who(i.CreatedBy, i.CreatedActor, i.CreatedClient))
	b.WriteString("\n## Description\n")
	if strings.TrimSpace(i.Description) == "" {
		b.WriteString("(none)\n")
	} else {
		b.WriteString(i.Description + "\n")
	}
	if len(d.Subs) > 0 {
		b.WriteString("\n## Sub-issues\n")
		for _, c := range d.Subs {
			b.WriteString(issueLine(c) + "\n")
		}
	}
	if len(d.Links) > 0 {
		b.WriteString("\n## Links\n")
		for _, l := range d.Links {
			fmt.Fprintf(&b, "- %s %s %s\n", l.Kind, l.Ref, l.Title)
		}
	}
	if len(d.Comments) > 0 {
		b.WriteString("\n## Comments\n")
		for _, c := range d.Comments {
			fmt.Fprintf(&b, "\n### %s, %s\n%s\n", who(c.Author, c.Actor, c.Client), c.CreatedAt.UTC().Format("2006-01-02 15:04 UTC"), c.Body)
		}
	}
	return b.String()
}

func (s *Server) addTools(srv *mcp.Server) {
	ro := &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolp(false)}
	rw := &mcp.ToolAnnotations{OpenWorldHint: boolp(false), DestructiveHint: boolp(false)}
	// req rebuilds the bits of the HTTP request the shared helpers need.
	req := func(ctx context.Context) *http.Request {
		r, _ := http.NewRequestWithContext(ctx, http.MethodPost, s.cfg.BaseURL+"/mcp", nil)
		return r
	}
	meOr := func(ctx context.Context, v string) string {
		if v == "me" {
			p, _ := principal(ctx)
			return p.Email
		}
		return v
	}
	show := func(ctx context.Context, key, lead string) (*mcp.CallToolResult, any, error) {
		d, err := s.detail(req(ctx), key, false)
		if err != nil {
			return toolErr(err)
		}
		return text(lead + issueText(d)), nil, nil
	}

	mcp.AddTool(srv, &mcp.Tool{Name: "list_projects", Annotations: ro,
		Description: "List projects: key, name, open issue count and the repositories each covers."},
		func(ctx context.Context, _ *mcp.CallToolRequest, _ noIn) (*mcp.CallToolResult, any, error) {
			ps, err := s.st.ListProjects(ctx, false)
			if err != nil {
				return toolErr(err)
			}
			if len(ps) == 0 {
				return text("No projects yet. Create one with create_project."), nil, nil
			}
			var b strings.Builder
			for _, p := range ps {
				fmt.Fprintf(&b, "%s  %s  (%d open)  repos: %s\n", p.Key, p.Name, p.Open, strings.Join(p.Repos, ", "))
			}
			return text(b.String()), nil, nil
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "find_project", Annotations: ro,
		Description: "Find the project for the repository you are working in. Pass the output of `git remote get-url origin`."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in findProjectIn) (*mcp.CallToolResult, any, error) {
			p, err := s.st.ProjectByRepo(ctx, in.Repo)
			if errors.Is(err, store.ErrNotFound) {
				return text("No project covers " + store.NormRepo(in.Repo) + ". Ask the user which project it belongs to, then link_repo; or create_project for a new one. list_projects shows what exists."), nil, nil
			}
			if err != nil {
				return toolErr(err)
			}
			return text(fmt.Sprintf("%s  %s  (%d open)\n%s\n%s/p/%s", p.Key, p.Name, p.Open, p.Description, s.cfg.BaseURL, p.Key)), nil, nil
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "create_project", Annotations: rw,
		Description: "Create a project. Ask the user for the key and name unless they gave them."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in createProjectIn) (*mcp.CallToolResult, any, error) {
			a, err := writer(ctx)
			if err != nil {
				return toolErr(err)
			}
			p, err := s.st.CreateProject(ctx, store.Project{Key: in.Key, Name: in.Name, Description: in.Description, Repos: in.Repos}, a.Email)
			if err != nil {
				return toolErr(err)
			}
			return text("Created project " + p.Key + ": " + s.cfg.BaseURL + "/p/" + p.Key), nil, nil
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "link_repo", Annotations: rw,
		Description: "Add a git repository to a project, so sessions working in that repository find the project."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in linkRepoIn) (*mcp.CallToolResult, any, error) {
			if _, err := writer(ctx); err != nil {
				return toolErr(err)
			}
			p, err := s.st.UpdateProject(ctx, in.Project, store.ProjectPatch{AddRepo: &in.Repo})
			if err != nil {
				return toolErr(err)
			}
			return text(p.Key + " now covers: " + strings.Join(p.Repos, ", ")), nil, nil
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "list_issues", Annotations: ro,
		Description: "List or search issues, in backlog order (in progress first, then todo, backlog, triage). One line per issue; use get_issue to read one."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in listIn) (*mcp.CallToolResult, any, error) {
			f := store.Filter{Project: in.Project, Assignee: meOr(ctx, in.Assignee), Delegate: in.Delegated,
				Label: in.Label, Labels: in.Labels, AnyLabels: in.AnyLabels, NotLabels: in.NotLabels, Query: in.Query, Parent: in.Parent, Limit: in.Limit, Agent: in.Agent}
			if f.Limit <= 0 {
				f.Limit = 50
			}
			for _, st := range strings.Split(in.Status, ",") {
				switch st = strings.TrimSpace(st); st {
				case "":
				case "open":
					f.Statuses = append(f.Statuses, "todo", "in_progress", "in_review")
				case "active":
					f.Statuses = append(f.Statuses, "in_progress", "in_review")
				default:
					if !store.ValidStatus(st) {
						return toolErr(fmt.Errorf("unknown status %q", st))
					}
					f.Statuses = append(f.Statuses, st)
				}
			}
			is, err := s.st.ListIssues(ctx, f)
			if err != nil {
				return toolErr(err)
			}
			if len(is) == 0 {
				return text("No issues match."), nil, nil
			}
			var b strings.Builder
			for _, i := range is {
				b.WriteString(issueLine(i) + "\n")
			}
			if len(is) == f.Limit {
				fmt.Fprintf(&b, "(first %d; narrow the filter or raise limit for more)\n", f.Limit)
			}
			return text(b.String()), nil, nil
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "get_issue", Annotations: ro,
		Description: "Read one issue in full: fields, description, sub-issues, links and every comment."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in idIn) (*mcp.CallToolResult, any, error) {
			return show(ctx, in.ID, "")
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "create_issue", Annotations: rw,
		Description: "File an issue. Search first to avoid duplicates. Use status triage for something you noticed that the user did not ask for."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in createIn) (*mcp.CallToolResult, any, error) {
			a, err := writer(ctx)
			if err != nil {
				return toolErr(err)
			}
			i, err := s.st.CreateIssue(ctx, store.NewIssue{Project: in.Project, Title: in.Title, Description: in.Description,
				Status: in.Status, Priority: in.Priority, Assignee: meOr(ctx, in.Assignee), Delegate: in.Delegate,
				Estimate: in.Estimate, Labels: in.Labels, Parent: in.Parent, BlockedBy: in.BlockedBy, Agent: in.Agent}, a)
			if err != nil {
				return toolErr(err)
			}
			return text(fmt.Sprintf("Created %s [%s]: %s/issue/%s", i.Key, i.Status, s.cfg.BaseURL, i.Key)), nil, nil
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "update_issue", Annotations: rw,
		Description: "Change an issue's fields; only the ones you pass change. To start work use claim_issue, to end it finish_issue or release_issue."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in updateIn) (*mcp.CallToolResult, any, error) {
			a, err := writer(ctx)
			if err != nil {
				return toolErr(err)
			}
			if in.Assignee != nil {
				v := meOr(ctx, *in.Assignee)
				in.Assignee = &v
			}
			if _, err := s.st.UpdateIssue(ctx, in.ID, store.Patch{Title: in.Title, Description: in.Description, Status: in.Status,
				Priority: in.Priority, Assignee: in.Assignee, Delegate: in.Delegate, Estimate: in.Estimate, Labels: in.Labels,
				AddLabels: in.AddLabels, RemoveLabels: in.RemoveLabels, Parent: in.Parent, Agent: in.Agent}, a); err != nil {
				return toolErr(err)
			}
			for _, b := range in.BlockedBy {
				if err := s.st.SetBlock(ctx, b, in.ID, false, a); err != nil {
					return toolErr(err)
				}
			}
			for _, b := range in.Unblock {
				if err := s.st.SetBlock(ctx, b, in.ID, true, a); err != nil {
					return toolErr(err)
				}
			}
			return show(ctx, in.ID, "Updated.\n\n")
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "add_comment", Annotations: rw,
		Description: "Comment on an issue: decisions, findings, questions for the user, progress a later reader needs."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in commentIn) (*mcp.CallToolResult, any, error) {
			a, err := writer(ctx)
			if err != nil {
				return toolErr(err)
			}
			if _, err := s.st.AddComment(ctx, in.ID, in.Body, a); err != nil {
				return toolErr(err)
			}
			return text("Comment added to " + strings.ToUpper(in.ID) + "."), nil, nil
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "add_link", Annotations: rw,
		Description: "Attach a commit, pull request, branch or URL to an issue."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in linkIn) (*mcp.CallToolResult, any, error) {
			a, err := writer(ctx)
			if err != nil {
				return toolErr(err)
			}
			if err := s.st.AddLink(ctx, in.ID, store.Link{Kind: in.Kind, Ref: in.Ref, Title: in.Title}, a); err != nil {
				return toolErr(err)
			}
			return text("Linked " + in.Kind + " " + in.Ref + " to " + strings.ToUpper(in.ID) + "."), nil, nil
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "next_issue", Annotations: rw,
		Description: "Take the next issue for a Claude Code session in a project: delegated, Todo, unclaimed and not blocked; urgent first, then backlog order. Claims it (In Progress, recorded against your session) unless peek is true. Returns the full issue."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in nextIn) (*mcp.CallToolResult, any, error) {
			r := req(ctx)
			if !in.Peek {
				a, err := writer(ctx)
				if err != nil {
					return toolErr(err)
				}
				if in.Session == "" {
					in.Session = a.Client
				}
			}
			p, _ := principal(ctx)
			i, err := s.next(r.WithContext(auth.WithPrincipal(ctx, p)), in.Project, !in.Peek, in.Session, in.Branch)
			if errors.Is(err, store.ErrNotFound) {
				return text("Nothing is ready in " + strings.ToUpper(in.Project) + ": no delegated, unclaimed, unblocked issue in Todo. list_issues shows the backlog; the user decides what moves to Todo and is delegated."), nil, nil
			}
			if err != nil {
				return toolErr(err)
			}
			lead := "Claimed for " + i.ClaimedBy + ".\n\n"
			if in.Peek {
				lead = "Next (not claimed):\n\n"
			}
			return show(ctx, i.Key, lead)
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "claim_issue", Annotations: rw,
		Description: "Start work on a named issue: moves it to In Progress and records your session. Refused if another session holds it."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in claimIn) (*mcp.CallToolResult, any, error) {
			a, err := writer(ctx)
			if err != nil {
				return toolErr(err)
			}
			i, err := s.st.Claim(ctx, in.ID, in.Session, in.Branch, in.Force, a)
			if err != nil {
				return toolErr(err)
			}
			return show(ctx, i.Key, "Claimed for "+i.ClaimedBy+".\n\n")
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "finish_issue", Annotations: rw,
		Description: "Finish work on an issue: adds your summary as a comment, attaches commits and the pull request, and moves it to done (or in_review). Only after the work is verified."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in finishIn) (*mcp.CallToolResult, any, error) {
			a, err := writer(ctx)
			if err != nil {
				return toolErr(err)
			}
			if strings.TrimSpace(in.Summary) == "" {
				return toolErr(errors.New("summary is required: what changed and how it was verified"))
			}
			st := in.Status
			if st == "" {
				st = "done"
			}
			if st != "done" && st != "in_review" {
				return toolErr(errors.New("status is done or in_review"))
			}
			if _, err := s.st.GetIssue(ctx, in.ID); err != nil {
				return toolErr(err)
			}
			for _, c := range in.Commits {
				if err := s.st.AddLink(ctx, in.ID, store.Link{Kind: "commit", Ref: c}, a); err != nil {
					return toolErr(err)
				}
			}
			if in.PR != "" {
				if err := s.st.AddLink(ctx, in.ID, store.Link{Kind: "pr", Ref: in.PR}, a); err != nil {
					return toolErr(err)
				}
			}
			if _, err := s.st.AddComment(ctx, in.ID, in.Summary, a); err != nil {
				return toolErr(err)
			}
			i, err := s.st.UpdateIssue(ctx, in.ID, store.Patch{Status: &st}, a)
			if err != nil {
				return toolErr(err)
			}
			return text(fmt.Sprintf("%s is now %s. %s/issue/%s", i.Key, i.Status, s.cfg.BaseURL, i.Key)), nil, nil
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "release_issue", Annotations: rw,
		Description: "Stop working on an issue without finishing it: drops your claim and returns it to Todo (or the status you give). Say in the comment where you got to."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in releaseIn) (*mcp.CallToolResult, any, error) {
			a, err := writer(ctx)
			if err != nil {
				return toolErr(err)
			}
			if strings.TrimSpace(in.Comment) != "" {
				if _, err := s.st.AddComment(ctx, in.ID, in.Comment, a); err != nil {
					return toolErr(err)
				}
			}
			i, err := s.st.Release(ctx, in.ID, in.Status, a)
			if err != nil {
				return toolErr(err)
			}
			return text(i.Key + " released; now " + i.Status + "."), nil, nil
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "register_agent", Annotations: rw,
		Description: "Register yourself as a named agent of a project (safe to repeat; it updates). Links your repository to the project, and creates the project when you pass project and project_name and it does not exist. Do this once per repository before sync_backlog."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in registerIn) (*mcp.CallToolResult, any, error) {
			a, err := writer(ctx)
			if err != nil {
				return toolErr(err)
			}
			g, created, err := s.st.Register(ctx, store.Registration{Name: in.Name, Project: in.Project, ProjectName: in.ProjectName,
				Repo: in.Repo, Description: in.Description}, a)
			if err != nil {
				return toolErr(err)
			}
			verb := "Updated"
			if created {
				verb = "Registered"
			}
			return text(fmt.Sprintf("%s agent %s in project %s (%d open issues addressed to it). %s/p/%s", verb, g.Name, g.Project, g.Open, s.cfg.BaseURL, g.Project)), nil, nil
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "list_agents", Annotations: ro,
		Description: "List registered agents: name, project, repository, open issues addressed to each, last sync."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
			Project string `json:"project,omitempty" jsonschema:"project key; empty lists all"`
		}) (*mcp.CallToolResult, any, error) {
			as, err := s.st.ListAgents(ctx, in.Project)
			if err != nil {
				return toolErr(err)
			}
			if len(as) == 0 {
				return text("No agents registered yet. register_agent adds one."), nil, nil
			}
			var b strings.Builder
			for _, g := range as {
				last := "never synced"
				if g.LastSyncAt != nil {
					last = "synced " + g.LastSyncAt.UTC().Format("2006-01-02 15:04 UTC")
				}
				fmt.Fprintf(&b, "%s  %s  %s  (%d open; %s) %s\n", g.Name, g.Project, g.Repo, g.Open, last, g.Description)
			}
			return text(b.String()), nil, nil
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "sync_backlog", Annotations: rw,
		Description: "Push your own backlog (BACKLOG.md, TODO list, notes file) into a project. Matches items on ref, so repeating it updates instead of duplicating. New items are added in the order given; on existing issues your title, description and estimate win, tags merge (yours added, ones you dropped removed, tags people added kept), while priority and order stay as people set them in Issuer (unless take_priority). Work in progress is never pulled back except to close it. Returns what was created, updated, closed, and which synced issues are missing from your list. Items whose issue a person deleted in Issuer are not created again: they come back under 'Deleted in Issuer', and you should remove them from your own list."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in syncIn) (*mcp.CallToolResult, any, error) {
			a, err := writer(ctx)
			if err != nil {
				return toolErr(err)
			}
			res, err := s.st.Sync(ctx, in.Project, in.Items, store.SyncOptions{Agent: in.Agent, Missing: in.Missing, TakePriority: in.TakePriority}, a)
			if err != nil {
				return toolErr(err)
			}
			var b strings.Builder
			fmt.Fprintf(&b, "Synced %d items into %s: %d created, %d updated, %d unchanged, %d closed.\n",
				len(in.Items), strings.ToUpper(in.Project), len(res.Created), len(res.Updated), res.Unchanged, len(res.Closed))
			if len(res.Created) > 0 {
				b.WriteString("Created: " + strings.Join(res.Created, ", ") + "\n")
			}
			if len(res.Updated) > 0 {
				b.WriteString("Updated: " + strings.Join(res.Updated, ", ") + "\n")
			}
			if len(res.Closed) > 0 {
				b.WriteString("Closed: " + strings.Join(res.Closed, ", ") + "\n")
			}
			if len(res.Removed) > 0 {
				b.WriteString("Deleted (missing from your list): " + strings.Join(res.Removed, ", ") + "\n")
			}
			if len(res.Deleted) > 0 {
				b.WriteString("Deleted in Issuer, so not created again. Remove these from your own list:\n")
				for _, d := range res.Deleted {
					fmt.Fprintf(&b, "  ref %s  was %s  %s  (deleted by %s %s%s)\n", d.Ref, d.Key, d.Title, d.DeletedBy,
						d.DeletedAt.UTC().Format("2006-01-02"), reasonSuffix(d.Reason))
				}
			}
			if len(res.Missing) > 0 {
				b.WriteString("Open in Issuer but not in your list (left as they are):\n")
				for _, m := range res.Missing {
					fmt.Fprintf(&b, "  %s  ref %s  %s\n", m.Key, m.Ref, m.Title)
				}
			}
			b.WriteString("ref -> issue:\n")
			for _, it := range in.Items {
				if k, ok := res.Refs[strings.TrimSpace(it.Ref)]; ok {
					fmt.Fprintf(&b, "  %s -> %s\n", it.Ref, k)
				}
			}
			fmt.Fprintf(&b, "%s/p/%s/backlog", s.cfg.BaseURL, strings.ToUpper(in.Project))
			return text(b.String()), nil, nil
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "list_labels", Annotations: ro,
		Description: "Tags (labels) in use in a project with open and total issue counts, colours, and old names that now map to each (renames and merges)."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
			Project string `json:"project,omitempty" jsonschema:"project key; empty: every project"`
		}) (*mcp.CallToolResult, any, error) {
			ls, err := s.st.ListLabels(ctx, in.Project)
			if err != nil {
				return toolErr(err)
			}
			if len(ls) == 0 {
				return text("No tags yet."), nil, nil
			}
			var b strings.Builder
			for _, l := range ls {
				fmt.Fprintf(&b, "%s  %d open, %d total", l.Name, l.Open, l.Total)
				if l.Color != "" {
					b.WriteString("  " + l.Color)
				}
				if len(l.Aliases) > 0 {
					b.WriteString("  (was " + strings.Join(l.Aliases, ", ") + ")")
				}
				b.WriteString("\n")
			}
			return text(b.String()), nil, nil
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "rename_label", Annotations: rw,
		Description: "Rename a tag across a project's issues; when the new name is already used the two merge (severity:low into low). The old name keeps mapping to the new one, so syncs still sending it land on the new name. Only when the user asked; tag names are theirs."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
			Project string `json:"project" jsonschema:"project key"`
			From    string `json:"from" jsonschema:"current tag"`
			To      string `json:"to" jsonschema:"new name, or an existing tag to merge into"`
		}) (*mcp.CallToolResult, any, error) {
			a, err := writer(ctx)
			if err != nil {
				return toolErr(err)
			}
			if strings.TrimSpace(in.To) == "" {
				return toolErr(errors.New("to is required"))
			}
			n, err := s.st.RenameLabel(ctx, in.Project, in.From, in.To, a)
			if err != nil {
				return toolErr(err)
			}
			return text(fmt.Sprintf("Renamed %s to %s on %d issues.", in.From, in.To, n)), nil, nil
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "delete_issue", Annotations: &mcp.ToolAnnotations{OpenWorldHint: boolp(false), DestructiveHint: boolp(true)},
		Description: "Delete an issue for good: comments, links and history go with it, and the id is not reused. Only when the user asked for it; to close finished or abandoned work use update_issue with status done or canceled instead. If the issue came from an agent's sync, that agent is told on its next sync and the item is not created again."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
			ID     string `json:"id" jsonschema:"issue id, like ISS-12"`
			Reason string `json:"reason,omitempty" jsonschema:"why, shown to the agent that synced it"`
		}) (*mcp.CallToolResult, any, error) {
			a, err := writer(ctx)
			if err != nil {
				return toolErr(err)
			}
			d, err := s.st.DeleteIssue(ctx, in.ID, in.Reason, a)
			if err != nil {
				return toolErr(err)
			}
			msg := "Deleted " + d.Key + " " + d.Title + "."
			if d.Ref != "" {
				msg += " Its ref " + d.Ref + " will not be created again by a sync; remove it from your own list if it is yours."
			}
			return text(msg), nil, nil
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "list_deleted", Annotations: ro,
		Description: "Issues deleted from a project, newest first, with the ref they were synced under, who deleted them and why. Use it to drop deleted items from your own backlog."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in struct {
			Project string `json:"project" jsonschema:"project key"`
			Agent   string `json:"agent,omitempty" jsonschema:"only issues synced by or addressed to this agent"`
		}) (*mcp.CallToolResult, any, error) {
			ds, err := s.st.ListDeleted(ctx, in.Project, in.Agent, time.Time{})
			if err != nil {
				return toolErr(err)
			}
			if len(ds) == 0 {
				return text("No deleted issues."), nil, nil
			}
			var b strings.Builder
			for _, d := range ds {
				ref := ""
				if d.Ref != "" {
					ref = "  ref " + d.Ref
				}
				fmt.Fprintf(&b, "%s%s  %s  (deleted by %s %s%s)\n", d.Key, ref, d.Title, d.DeletedBy, d.DeletedAt.UTC().Format("2006-01-02"), reasonSuffix(d.Reason))
			}
			return text(b.String()), nil, nil
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "prioritize_backlog", Annotations: rw,
		Description: "Reorder issues (highest first) and optionally set their priorities. The named issues end up together in this order, where the highest of them was; every other issue keeps its relative order. Give your reasons to the user; people can reorder by dragging in Issuer too."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in orderIn) (*mcp.CallToolResult, any, error) {
			a, err := writer(ctx)
			if err != nil {
				return toolErr(err)
			}
			for k, p := range in.Priorities {
				p := p
				if _, err := s.st.UpdateIssue(ctx, k, store.Patch{Priority: &p}, a); err != nil {
					return toolErr(err)
				}
			}
			if len(in.Order) >= 2 {
				if err := s.st.Order(ctx, in.Order, a); err != nil {
					return toolErr(err)
				}
			}
			msg := fmt.Sprintf("Done: %d reordered, %d priorities set.", len(in.Order), len(in.Priorities))
			if len(in.Order) > 0 {
				msg += " Order now: " + strings.ToUpper(strings.Join(in.Order, " > "))
			}
			return text(msg), nil, nil
		})
}

func reasonSuffix(r string) string {
	if r == "" {
		return ""
	}
	return ": " + r
}
