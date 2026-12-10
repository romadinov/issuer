package server

import (
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"

	"github.com/ideahelix/issuer/cli"
	"github.com/ideahelix/issuer/internal/auth"
	"github.com/ideahelix/issuer/internal/store"
)

//go:embed templates/*.html
var templatesFS embed.FS

//go:embed static/*
var staticFS embed.FS

// assetVersion changes whenever the embedded scripts or styles do; pages
// append it to their URLs so a deploy is never served a stale app.js.
var assetVersion = func() string {
	h := fnv.New32a()
	for _, n := range []string{"static/app.js", "static/style.css"} {
		b, _ := staticFS.ReadFile(n)
		h.Write(b)
	}
	return strconv.FormatUint(uint64(h.Sum32()), 36)
}()

func staticHandler() http.HandlerFunc {
	sub, _ := fs.Sub(staticFS, "static")
	h := http.StripPrefix("/static/", http.FileServer(http.FS(sub)))
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=300")
		h.ServeHTTP(w, r)
	}
}

var md = goldmark.New(goldmark.WithExtensions(extension.GFM)) // raw HTML is escaped (no WithUnsafe)

// issueRef matches ISS-12 where it is not already part of a link or path.
var issueRef = regexp.MustCompile(`(^|[\s(,;])([A-Z][A-Z0-9]{1,7}-\d{1,9})\b`)

func renderMarkdown(src string) template.HTML {
	src = issueRef.ReplaceAllString(src, "$1[$2](/issue/$2)")
	var buf bytes.Buffer
	if err := md.Convert([]byte(src), &buf); err != nil {
		return template.HTML(template.HTMLEscapeString(src))
	}
	return template.HTML(buf.String())
}

func ago(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	case d < 30*24*time.Hour:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
	return t.Format("2 Jan 2006")
}

func initials(email string) string {
	name := strings.SplitN(email, "@", 2)[0]
	parts := strings.FieldsFunc(name, func(r rune) bool { return r == '.' || r == '_' || r == '-' })
	out := ""
	for _, p := range parts {
		if len(out) < 2 && p != "" {
			out += strings.ToUpper(p[:1])
		}
	}
	return out
}

func via(actor, client string) string {
	switch actor {
	case "agent":
		if client != "" {
			return "via " + client
		}
		return "via Claude Code"
	case "api":
		return "via API"
	}
	return ""
}

// activityText turns one activity row into a sentence fragment.
func activityText(a store.Activity) string {
	name := func(s string) string {
		if n, ok := store.StatusNames[s]; ok {
			return n
		}
		return s
	}
	switch a.Field {
	case "created":
		return "created the issue"
	case "status":
		return "moved it from " + name(a.Old) + " to " + name(a.New)
	case "claimed":
		if a.Old != "" {
			return "took it over from " + a.Old + " for " + a.New
		}
		return "started work in " + a.New
	case "released":
		return "stopped work (" + a.Old + ")"
	case "description":
		return "edited the description"
	case "delegate":
		if a.New == "true" {
			return "delegated it to Claude Code"
		}
		return "removed the Claude Code delegation"
	case "link":
		return "linked " + a.New
	case "order":
		return "reordered the backlog (" + a.New + ")"
	case "blocked_by":
		if a.New == "" {
			return "removed the blocker " + a.Old
		}
		return "marked it blocked by " + a.New
	}
	if a.Field == "labels" {
		a.Field = "tags"
	}
	switch {
	case a.New == "":
		return "cleared " + a.Field + " (was " + a.Old + ")"
	case a.Old == "":
		return "set " + a.Field + " to " + a.New
	}
	return "changed " + a.Field + " from " + a.Old + " to " + a.New
}

var funcs = template.FuncMap{
	"md":       renderMarkdown,
	"ago":      ago,
	"date":     func(t time.Time) string { return t.Format("2 Jan 2006") },
	"datetime": func(t time.Time) string { return t.UTC().Format("2006-01-02 15:04 UTC") },
	"initials": initials,
	"via":      via,
	"activity": activityText,
	"statusName": func(s string) string {
		return store.StatusNames[s]
	},
	"prioName": func(p int) string { return store.PriorityNames[p] },
	"statuses": func() []string { return store.Statuses },
	"prios":    func() []int { return []int{0, 1, 2, 3, 4} },
	"labelClass": func(l string) string {
		h := fnv.New32a()
		h.Write([]byte(l))
		return "lc" + strconv.Itoa(int(h.Sum32()%8))
	},
	"join": strings.Join,
	// Tag filter links: each returns "?query" for the current filter F
	// with one change.
	"tagAdd":  func(f url.Values, t string) string { return tagQuery(f, t, "tag") },
	"tagNot":  func(f url.Values, t string) string { return tagQuery(f, t, "not") },
	"tagDel":  func(f url.Values, t string) string { return tagQuery(f, t, "") },
	"tagMode": func(f url.Values) string { return toggleAny(f) },
	"tagClear": func(f url.Values) string {
		g := cloneValues(f)
		g.Del("tag")
		g.Del("not")
		g.Del("any")
		return "?" + g.Encode()
	},
	// Colours go in data-tc and app.js applies them: the CSP blocks style
	// attributes.
	"colorStyle": func(c string) string {
		if hexColor.MatchString(c) {
			return c
		}
		return ""
	},
	// tagStyle colours a chip when its project gives the tag a colour.
	"tagStyle": func(colors map[string]string, project, tag string) string {
		if c, ok := colors[project+"/"+tag]; ok && hexColor.MatchString(c) {
			return c
		}
		return ""
	},
	"shortRef": func(l store.Link) string {
		if l.Kind == "commit" && len(l.Ref) > 10 && !strings.Contains(l.Ref, "/") {
			return l.Ref[:10]
		}
		return l.Ref
	},
	"isURL": func(s string) bool { return strings.HasPrefix(s, "https://") || strings.HasPrefix(s, "http://") },
	"json": func(v any) template.JS {
		b, _ := json.Marshal(v)
		return template.JS(b)
	},
}

var pages = map[string]*template.Template{}

func init() {
	names, _ := fs.Glob(templatesFS, "templates/*.html")
	for _, n := range names {
		base := strings.TrimPrefix(n, "templates/")
		if base == "layout.html" {
			continue
		}
		pages[base] = template.Must(template.New("layout.html").Funcs(funcs).
			ParseFS(templatesFS, "templates/layout.html", n))
	}
}

func (s *Server) render(w http.ResponseWriter, r *http.Request, page string, data map[string]any) {
	if data == nil {
		data = map[string]any{}
	}
	if p, ok := auth.FromContext(r.Context()); ok {
		data["Me"] = p
		data["CSRF"] = p.CSRF
		// Sidebar and the page's scripts need these on every signed-in page.
		ps, _ := s.st.ListProjects(r.Context(), false)
		us, _ := s.st.ListUsers(r.Context())
		triage, mine, _ := s.st.Counts(r.Context(), p.Email)
		data["Projects"], data["TriageCount"], data["MineCount"] = ps, triage, mine
		data["Boot"] = map[string]any{"me": p.Email, "csrf": p.CSRF, "projects": ps, "users": us,
			"statuses": store.Statuses, "statusNames": store.StatusNames, "priorities": store.PriorityNames}
	}
	data["BaseURL"] = s.cfg.BaseURL
	data["Path"] = r.URL.Path
	data["AssetV"] = assetVersion
	t, ok := pages[page]
	if !ok {
		http.Error(w, "no template "+page, 500)
		return
	}
	var buf bytes.Buffer
	if err := t.Execute(&buf, data); err != nil {
		slog.Error("render", "page", page, "err", err)
		http.Error(w, "render failed", 500)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if code, ok := data["Status"].(int); ok {
		w.WriteHeader(code)
	}
	w.Write(buf.Bytes())
}

func (s *Server) renderError(w http.ResponseWriter, r *http.Request, code int, title, msg string) {
	s.render(w, r, "error.html", map[string]any{"Title": title, "Message": msg, "Status": code})
}

func (s *Server) uiRoutes(r chi.Router) {
	r.Get("/", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/my", http.StatusFound) })
	r.Get("/my", s.uiList("my"))
	r.Get("/triage", s.uiList("triage"))
	r.Get("/search", s.uiList("search"))
	r.Get("/p/{key}", s.uiList("active"))
	r.Get("/p/{key}/tags", s.uiTags)
	r.Post("/p/{key}/tags", s.uiTagsPost)
	r.Get("/p/{key}/{view}", s.uiList(""))
	r.Get("/issue/{key}", s.uiIssue)
	r.Post("/issue/{key}/edit", s.uiEditIssue)
	r.Post("/issue/{key}/comment", s.uiComment)
	r.Get("/projects", s.uiProjects)
	r.Post("/projects", s.uiCreateProject)
	r.Post("/projects/{key}", s.uiUpdateProject)
	r.Get("/access", s.uiAccess)
	r.Post("/access/tokens", s.uiCreateToken)
	r.Post("/access/revoke", s.uiRevokeToken)
	r.Get("/skill", func(w http.ResponseWriter, r *http.Request) {
		body := string(bytes.ReplaceAll(cli.Skill, []byte(defaultCLIURL), []byte(s.cfg.BaseURL)))
		// Drop the front matter; show the description above the body instead.
		desc := ""
		if strings.HasPrefix(body, "---\n") {
			if end := strings.Index(body[4:], "\n---\n"); end >= 0 {
				for _, l := range strings.Split(body[4:4+end], "\n") {
					if v, ok := strings.CutPrefix(l, "description: "); ok {
						desc = v
					}
				}
				body = body[4+end+5:]
			}
		}
		s.render(w, r, "skill.html", map[string]any{"Title": "Claude Code skill", "Body": body, "Desc": desc})
	})
	r.Get("/install", func(w http.ResponseWriter, r *http.Request) {
		s.render(w, r, "install.html", map[string]any{"Title": "Connect Claude Code"})
	})
}

type group struct {
	Status string
	Name   string
	Issues []store.Issue
}

// groupBy splits issues (already in backlog order) into one group per status
// in the order given; empty groups are kept when keepEmpty is set (boards).
func groupBy(is []store.Issue, order []string, keepEmpty bool) []group {
	by := map[string][]store.Issue{}
	for _, i := range is {
		by[i.Status] = append(by[i.Status], i)
	}
	var out []group
	for _, st := range order {
		if len(by[st]) > 0 || keepEmpty {
			out = append(out, group{Status: st, Name: store.StatusNames[st], Issues: by[st]})
		}
	}
	return out
}

var listOrder = []string{"in_review", "in_progress", "todo", "backlog", "triage", "done", "canceled"}

func (s *Server) uiList(fixed string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p := me(r)
		view := fixed
		if view == "" {
			view = chi.URLParam(r, "view")
		}
		q := r.URL.Query()
		// Tag filter: tag (all of them, or any with any=1), not (none of them).
		// label= is the old single-tag form.
		if q.Has("label") {
			for _, l := range q["label"] {
				q.Add("tag", l)
			}
			q.Del("label")
		}
		f := store.Filter{Assignee: q.Get("assignee"), Agent: q.Get("agent"), NotLabels: multi(q, "not")}
		tags := multi(q, "tag")
		if q.Get("any") == "1" && len(tags) > 1 {
			f.AnyLabels = tags
		} else {
			f.Labels = tags
		}
		if f.Assignee == "me" {
			f.Assignee = p.Email
		}
		if q.Get("delegate") == "1" {
			t := true
			f.Delegate = &t
		}
		data := map[string]any{"View": view, "Query": r.URL.RawQuery, "F": q,
			"Tags": tags, "NotTags": f.NotLabels, "AnyMode": q.Get("any") == "1"}
		data["Colors"], _ = s.st.LabelColors(r.Context())
		order := listOrder
		if key := chi.URLParam(r, "key"); key != "" {
			proj, err := s.st.GetProject(r.Context(), key)
			if err != nil {
				s.renderError(w, r, 404, "No such project", "There is no project "+strings.ToUpper(key)+".")
				return
			}
			f.Project = proj.Key
			data["Project"], data["Title"] = proj, proj.Name
		}
		switch view {
		case "my":
			f.Assignee = p.Email
			f.Statuses = []string{"in_review", "in_progress", "todo", "backlog"}
			data["Title"], data["Heading"] = "My issues", "My issues"
		case "triage":
			f.Statuses = []string{"triage"}
			data["Title"], data["Heading"] = "Triage", "Triage"
			data["Hint"] = "Issues nobody has accepted yet, usually filed by a Claude Code session in passing. Accept one by moving it to Backlog or Todo, or cancel it."
		case "search":
			f.Query = strings.TrimSpace(q.Get("q"))
			data["Title"], data["Heading"], data["Q"] = "Search", "Search: "+f.Query, f.Query
			if f.Query == "" {
				http.Redirect(w, r, "/my", http.StatusFound)
				return
			}
		case "active":
			f.Statuses = []string{"in_review", "in_progress", "todo"}
		case "backlog":
			f.Statuses = []string{"backlog", "triage"}
		case "all":
			f.All = true
		case "board":
			f.Statuses = []string{"backlog", "todo", "in_progress", "in_review", "done"}
			order = f.Statuses
		default:
			s.renderError(w, r, 404, "No such view", "Try Active, Backlog, Board or All.")
			return
		}
		is, err := s.st.ListIssues(r.Context(), f)
		if err != nil {
			s.renderError(w, r, 500, "Could not list issues", err.Error())
			return
		}
		if view == "board" {
			// A board shows only recently finished work in Done.
			kept := is[:0]
			for _, i := range is {
				if i.Status != "done" || (i.CompletedAt != nil && time.Since(*i.CompletedAt) < 14*24*time.Hour) {
					kept = append(kept, i)
				}
			}
			is = kept
		}
		data["Groups"], data["Count"] = groupBy(is, order, view == "board"), len(is)
		page := "list.html"
		if view == "board" {
			page = "board.html"
		}
		s.render(w, r, page, data)
	}
}

func (s *Server) uiIssue(w http.ResponseWriter, r *http.Request) {
	d, err := s.detail(r, chi.URLParam(r, "key"), true)
	if errors.Is(err, store.ErrNotFound) {
		if t, derr := s.st.GetDeleted(r.Context(), chi.URLParam(r, "key")); derr == nil {
			msg := strings.TrimSuffix(deletedErr(t).Error(), ": "+store.ErrNotFound.Error()) + "."
			if t.Ref != "" {
				msg += " It was synced by " + orDash(t.Agent) + " under ref " + t.Ref + "; a sync will not create it again."
			}
			s.renderError(w, r, 410, t.Key+" was deleted", msg+" It said: "+t.Title)
			return
		}
		s.renderError(w, r, 404, "No such issue", "There is no issue "+strings.ToUpper(chi.URLParam(r, "key"))+".")
		return
	}
	if err != nil {
		s.renderError(w, r, 500, "Could not load the issue", err.Error())
		return
	}
	if d.Key != chi.URLParam(r, "key") {
		http.Redirect(w, r, "/issue/"+d.Key, http.StatusFound)
		return
	}
	proj, _ := s.st.GetProject(r.Context(), d.Project)
	// One timeline: comments and field changes by time.
	type event struct {
		At      time.Time
		Comment *store.Comment
		Change  *store.Activity
	}
	var tl []event
	ci, ai := 0, 0
	for ci < len(d.Comments) || ai < len(d.Activity) {
		if ai >= len(d.Activity) || (ci < len(d.Comments) && d.Comments[ci].CreatedAt.Before(d.Activity[ai].CreatedAt)) {
			tl = append(tl, event{At: d.Comments[ci].CreatedAt, Comment: &d.Comments[ci]})
			ci++
		} else {
			tl = append(tl, event{At: d.Activity[ai].CreatedAt, Change: &d.Activity[ai]})
			ai++
		}
	}
	colors, _ := s.st.LabelColors(r.Context())
	s.render(w, r, "issue.html", map[string]any{"Title": d.Key + " " + d.Title, "I": d, "Project": proj,
		"Timeline": tl, "Editing": r.URL.Query().Get("edit") == "1", "Colors": colors})
}

func (s *Server) uiEditIssue(w http.ResponseWriter, r *http.Request) {
	key := chi.URLParam(r, "key")
	title, desc := r.FormValue("title"), strings.ReplaceAll(r.FormValue("description"), "\r\n", "\n")
	if _, err := s.st.UpdateIssue(r.Context(), key, store.Patch{Title: &title, Description: &desc}, actor(me(r))); err != nil {
		s.renderError(w, r, 400, "Could not save", err.Error())
		return
	}
	http.Redirect(w, r, "/issue/"+key, http.StatusSeeOther)
}

func (s *Server) uiComment(w http.ResponseWriter, r *http.Request) {
	key := chi.URLParam(r, "key")
	if _, err := s.st.AddComment(r.Context(), key, strings.ReplaceAll(r.FormValue("body"), "\r\n", "\n"), actor(me(r))); err != nil {
		s.renderError(w, r, 400, "Could not comment", err.Error())
		return
	}
	http.Redirect(w, r, "/issue/"+key+"#end", http.StatusSeeOther)
}

func (s *Server) uiProjects(w http.ResponseWriter, r *http.Request) {
	all, err := s.st.ListProjects(r.Context(), true)
	if err != nil {
		s.renderError(w, r, 500, "Could not list projects", err.Error())
		return
	}
	agents, err := s.st.ListAgents(r.Context(), "")
	if err != nil {
		s.renderError(w, r, 500, "Could not list agents", err.Error())
		return
	}
	byProject := map[string][]store.Agent{}
	for _, g := range agents {
		byProject[g.Project] = append(byProject[g.Project], g)
	}
	s.render(w, r, "projects.html", map[string]any{"Title": "Projects", "All": all, "Agents": byProject})
}

func splitRepos(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return r == '\n' || r == '\r' || r == ',' || r == ' ' })
}

func (s *Server) uiCreateProject(w http.ResponseWriter, r *http.Request) {
	p, err := s.st.CreateProject(r.Context(), store.Project{Key: r.FormValue("key"), Name: r.FormValue("name"),
		Description: r.FormValue("description"), Repos: splitRepos(r.FormValue("repos"))}, me(r).Email)
	if errors.Is(err, store.ErrExists) {
		s.renderError(w, r, 409, "Key already used", "Another project has the key "+strings.ToUpper(r.FormValue("key"))+".")
		return
	}
	if err != nil {
		s.renderError(w, r, 400, "Could not create the project", err.Error())
		return
	}
	http.Redirect(w, r, "/p/"+p.Key+"/backlog", http.StatusSeeOther)
}

func (s *Server) uiUpdateProject(w http.ResponseWriter, r *http.Request) {
	name, desc, repos := r.FormValue("name"), r.FormValue("description"), splitRepos(r.FormValue("repos"))
	arch := r.FormValue("archived") == "1"
	if _, err := s.st.UpdateProject(r.Context(), chi.URLParam(r, "key"),
		store.ProjectPatch{Name: &name, Description: &desc, Repos: &repos, Archived: &arch}); err != nil {
		s.renderError(w, r, 400, "Could not save the project", err.Error())
		return
	}
	http.Redirect(w, r, "/projects", http.StatusSeeOther)
}

func (s *Server) uiAccess(w http.ResponseWriter, r *http.Request) {
	toks, _ := s.st.ListUserTokens(r.Context(), me(r).Email)
	s.render(w, r, "access.html", map[string]any{"Title": "Access", "Tokens": toks})
}

func (s *Server) uiCreateToken(w http.ResponseWriter, r *http.Request) {
	p := me(r)
	name := strings.TrimSpace(r.FormValue("name"))
	if name == "" {
		name = "token"
	}
	scope := "read write"
	if r.FormValue("scope") == "read" {
		scope = "read"
	}
	days, _ := strconv.Atoi(r.FormValue("days"))
	if days <= 0 || days > 365 {
		days = 90
	}
	secret, err := s.st.IssueToken(r.Context(), store.Token{Kind: "pat", UserEmail: p.Email, Name: truncate(name, 60),
		Scope: scope}, time.Duration(days)*24*time.Hour)
	if err != nil {
		s.renderError(w, r, 500, "Could not create token", err.Error())
		return
	}
	toks, _ := s.st.ListUserTokens(r.Context(), p.Email)
	s.render(w, r, "access.html", map[string]any{"Title": "Access", "Tokens": toks, "NewToken": secret, "NewName": name})
}

func (s *Server) uiRevokeToken(w http.ResponseWriter, r *http.Request) {
	_ = s.st.RevokeToken(r.Context(), me(r).Email, r.FormValue("id"))
	http.Redirect(w, r, "/access", http.StatusSeeOther)
}

func orDash(s string) string {
	if s == "" {
		return "an agent"
	}
	return s
}

var hexColor = regexp.MustCompile(`^#[0-9a-f]{6}$`)

func cloneValues(v url.Values) url.Values {
	out := url.Values{}
	for k, vs := range v {
		out[k] = append([]string{}, vs...)
	}
	return out
}

// tagQuery puts tag t in list ("tag" or "not") of the filter, or takes it
// out of both when list is empty.
func tagQuery(f url.Values, t, list string) string {
	g := cloneValues(f)
	for _, k := range []string{"tag", "not"} {
		var keep []string
		for _, v := range multi(g, k) {
			if v != t {
				keep = append(keep, v)
			}
		}
		g[k] = keep
		if len(keep) == 0 {
			g.Del(k)
		}
	}
	if list != "" {
		g.Add(list, t)
	}
	if len(g["tag"]) < 2 {
		g.Del("any")
	}
	return "?" + g.Encode()
}

func toggleAny(f url.Values) string {
	g := cloneValues(f)
	if g.Get("any") == "1" {
		g.Del("any")
	} else {
		g.Set("any", "1")
	}
	return "?" + g.Encode()
}

func (s *Server) uiTags(w http.ResponseWriter, r *http.Request) {
	proj, err := s.st.GetProject(r.Context(), chi.URLParam(r, "key"))
	if err != nil {
		s.renderError(w, r, 404, "No such project", "There is no project "+strings.ToUpper(chi.URLParam(r, "key"))+".")
		return
	}
	ls, err := s.st.ListLabels(r.Context(), proj.Key)
	if err != nil {
		s.renderError(w, r, 500, "Could not list tags", err.Error())
		return
	}
	s.render(w, r, "tags.html", map[string]any{"Title": proj.Name + ": tags", "Project": proj, "Labels": ls,
		"Msg": r.URL.Query().Get("msg")})
}

func (s *Server) uiTagsPost(w http.ResponseWriter, r *http.Request) {
	key := chi.URLParam(r, "key")
	name := r.FormValue("name")
	var msg string
	var err error
	switch r.FormValue("op") {
	case "color":
		err = s.st.SetLabelColor(r.Context(), key, name, r.FormValue("color"))
	case "nocolor":
		err = s.st.SetLabelColor(r.Context(), key, name, "")
	case "rename":
		to := r.FormValue("to")
		if strings.TrimSpace(to) == "" {
			err = errors.New("give the new name, or an existing tag to merge into")
			break
		}
		var n int
		n, err = s.st.RenameLabel(r.Context(), key, name, to, actor(me(r)))
		msg = fmt.Sprintf("Renamed %s to %s on %d issues.", name, strings.ToLower(strings.TrimSpace(to)), n)
	case "delete":
		var n int
		n, err = s.st.RenameLabel(r.Context(), key, name, "", actor(me(r)))
		msg = fmt.Sprintf("Removed %s from %d issues.", name, n)
	default:
		err = errors.New("unknown action")
	}
	if err != nil {
		s.renderError(w, r, 400, "Could not change the tag", err.Error())
		return
	}
	u := "/p/" + strings.ToUpper(key) + "/tags"
	if msg != "" {
		u += "?msg=" + url.QueryEscape(msg)
	}
	http.Redirect(w, r, u, http.StatusSeeOther)
}
