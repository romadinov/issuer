package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/ideahelix/issuer/internal/auth"
	"github.com/ideahelix/issuer/internal/store"
)

// REST API for the web UI's scripts, the issuer CLI and hooks. Auth: a
// personal token (Authorization: Bearer isp_…), an OAuth access token, or a
// browser session with the X-CSRF-Token header.

func (s *Server) apiAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serve := func(p auth.Principal) {
			// A CLI run inside a Claude Code session names it, so the issue
			// shows which session did the work.
			if c := strings.TrimSpace(r.Header.Get("X-Issuer-Client")); c != "" && p.Kind != "human" {
				p.Kind, p.Client = "agent", truncate(c, 80)
			}
			if r.Method != http.MethodGet && !p.CanWrite() {
				apiErr(w, http.StatusForbidden, "this token is read only")
				return
			}
			next.ServeHTTP(w, r.WithContext(auth.WithPrincipal(r.Context(), p)))
		}
		if p, ok := s.principalFromBearer(r); ok {
			serve(p)
			return
		}
		if sess, ok := auth.SessionFromRequest(w, r, s.codec, s.cfg.Secure); ok && auth.EmailAllowed(sess.Email, s.cfg.AllowedDomains) {
			if r.Method != http.MethodGet && r.Header.Get("X-CSRF-Token") != sess.CSRF {
				apiErr(w, http.StatusForbidden, "X-CSRF-Token header required")
				return
			}
			serve(auth.Principal{Email: sess.Email, Name: sess.Name, Kind: "human", Scope: "read write",
				Admin: s.userAdmin(r.Context(), sess.Email)})
			return
		}
		apiErr(w, http.StatusUnauthorized, "send Authorization: Bearer <token>; create a personal token at "+s.cfg.BaseURL+"/access")
	})
}

func apiErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

// storeErr maps store errors to HTTP statuses.
func storeErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		apiErr(w, http.StatusNotFound, err.Error())
	case errors.Is(err, store.ErrExists), errors.Is(err, store.ErrClaimed):
		apiErr(w, http.StatusConflict, err.Error())
	default:
		apiErr(w, http.StatusBadRequest, err.Error())
	}
}

func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		apiErr(w, http.StatusRequestEntityTooLarge, "body too large")
		return false
	}
	if len(body) == 0 {
		return true
	}
	if err := json.Unmarshal(body, v); err != nil {
		apiErr(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return false
	}
	return true
}

func me(r *http.Request) auth.Principal {
	p, _ := auth.FromContext(r.Context())
	return p
}

func (s *Server) apiRoutes(r chi.Router) {
	r.Use(s.apiAuth)
	r.Get("/me", func(w http.ResponseWriter, r *http.Request) {
		p := me(r)
		writeJSON(w, 200, map[string]any{"email": p.Email, "kind": p.Kind, "client": p.Client, "scope": p.Scope, "admin": p.Admin})
	})
	r.Get("/users", func(w http.ResponseWriter, r *http.Request) {
		us, err := s.st.ListUsers(r.Context())
		if err != nil {
			apiErr(w, 500, err.Error())
			return
		}
		writeJSON(w, 200, us)
	})
	r.Get("/labels", func(w http.ResponseWriter, r *http.Request) {
		ls, err := s.st.Labels(r.Context())
		if err != nil {
			apiErr(w, 500, err.Error())
			return
		}
		writeJSON(w, 200, ls)
	})

	// Tags of a project with open/total counts, colours and aliases.
	r.Get("/projects/{key}/labels", func(w http.ResponseWriter, r *http.Request) {
		if _, err := s.st.GetProject(r.Context(), chi.URLParam(r, "key")); err != nil {
			storeErr(w, err)
			return
		}
		ls, err := s.st.ListLabels(r.Context(), chi.URLParam(r, "key"))
		if err != nil {
			storeErr(w, err)
			return
		}
		writeJSON(w, 200, ls)
	})
	// {"from": "severity:low", "to": "low"}: rename, or merge when "to" exists.
	r.Post("/projects/{key}/labels/rename", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ From, To string }
		if !readJSON(w, r, &in) {
			return
		}
		if strings.TrimSpace(in.To) == "" {
			apiErr(w, 400, "to is required; DELETE /projects/{key}/labels/{name} removes a tag")
			return
		}
		n, err := s.st.RenameLabel(r.Context(), chi.URLParam(r, "key"), in.From, in.To, actor(me(r)))
		if err != nil {
			storeErr(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"changed": n})
	})
	// {"color": "#c4314b"} or "" to clear.
	r.Patch("/projects/{key}/labels/{name}", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Color string }
		if !readJSON(w, r, &in) {
			return
		}
		if err := s.st.SetLabelColor(r.Context(), chi.URLParam(r, "key"), pathParam(r, "name"), in.Color); err != nil {
			storeErr(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true})
	})
	r.Delete("/projects/{key}/labels/{name}", func(w http.ResponseWriter, r *http.Request) {
		n, err := s.st.RenameLabel(r.Context(), chi.URLParam(r, "key"), pathParam(r, "name"), "", actor(me(r)))
		if err != nil {
			storeErr(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"changed": n})
	})

	r.Get("/projects", func(w http.ResponseWriter, r *http.Request) {
		// ?repo= resolves the project a git remote belongs to.
		if repo := r.URL.Query().Get("repo"); repo != "" {
			p, err := s.st.ProjectByRepo(r.Context(), repo)
			if err != nil {
				storeErr(w, err)
				return
			}
			writeJSON(w, 200, p)
			return
		}
		ps, err := s.st.ListProjects(r.Context(), r.URL.Query().Get("archived") == "1")
		if err != nil {
			apiErr(w, 500, err.Error())
			return
		}
		writeJSON(w, 200, ps)
	})
	r.Post("/projects", func(w http.ResponseWriter, r *http.Request) {
		var in store.Project
		if !readJSON(w, r, &in) {
			return
		}
		p, err := s.st.CreateProject(r.Context(), in, me(r).Email)
		if err != nil {
			storeErr(w, err)
			return
		}
		writeJSON(w, 201, p)
	})
	r.Patch("/projects/{key}", func(w http.ResponseWriter, r *http.Request) {
		var in store.ProjectPatch
		if !readJSON(w, r, &in) {
			return
		}
		p, err := s.st.UpdateProject(r.Context(), chi.URLParam(r, "key"), in)
		if err != nil {
			storeErr(w, err)
			return
		}
		writeJSON(w, 200, p)
	})

	// Agents register themselves (idempotent) and sync their own backlog.
	r.Get("/agents", func(w http.ResponseWriter, r *http.Request) {
		as, err := s.st.ListAgents(r.Context(), r.URL.Query().Get("project"))
		if err != nil {
			storeErr(w, err)
			return
		}
		if as == nil {
			as = []store.Agent{}
		}
		writeJSON(w, 200, as)
	})
	r.Post("/agents", func(w http.ResponseWriter, r *http.Request) {
		var in store.Registration
		if !readJSON(w, r, &in) {
			return
		}
		g, created, err := s.st.Register(r.Context(), in, actor(me(r)))
		if err != nil {
			storeErr(w, err)
			return
		}
		code := 200
		if created {
			code = 201
		}
		writeJSON(w, code, g)
	})
	r.Post("/projects/{key}/sync", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			store.SyncOptions
			Items []store.SyncItem `json:"items"`
		}
		if !readJSON(w, r, &in) {
			return
		}
		res, err := s.st.Sync(r.Context(), chi.URLParam(r, "key"), in.Items, in.SyncOptions, actor(me(r)))
		if err != nil {
			storeErr(w, err)
			return
		}
		writeJSON(w, 200, res)
	})
	// Deleted issues of a project: ?agent=NAME&since=RFC3339.
	r.Get("/projects/{key}/deleted", func(w http.ResponseWriter, r *http.Request) {
		var since time.Time
		if v := r.URL.Query().Get("since"); v != "" {
			t, err := time.Parse(time.RFC3339, v)
			if err != nil {
				apiErr(w, http.StatusBadRequest, "since: RFC 3339 time, like 2026-12-10T00:00:00Z")
				return
			}
			since = t
		}
		ds, err := s.st.ListDeleted(r.Context(), chi.URLParam(r, "key"), r.URL.Query().Get("agent"), since)
		if err != nil {
			storeErr(w, err)
			return
		}
		writeJSON(w, 200, ds)
	})
	// {"order": ["ISS-4", "ISS-2", ...]} highest first.
	r.Post("/order", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Order []string `json:"order"`
		}
		if !readJSON(w, r, &in) {
			return
		}
		if err := s.st.Order(r.Context(), in.Order, actor(me(r))); err != nil {
			storeErr(w, err)
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
	})

	r.Get("/issues", s.apiList)
	r.Post("/issues", func(w http.ResponseWriter, r *http.Request) {
		var in store.NewIssue
		if !readJSON(w, r, &in) {
			return
		}
		i, err := s.st.CreateIssue(r.Context(), in, actor(me(r)))
		if err != nil {
			storeErr(w, err)
			return
		}
		writeJSON(w, 201, i)
	})
	r.Post("/next", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Project string `json:"project"`
			Claim   bool   `json:"claim"`
			Session string `json:"session"`
			Branch  string `json:"branch"`
		}
		if !readJSON(w, r, &in) {
			return
		}
		i, err := s.next(r, in.Project, in.Claim, in.Session, in.Branch)
		if err != nil {
			storeErr(w, err)
			return
		}
		writeJSON(w, 200, i)
	})
	r.Route("/issues/{key}", func(r chi.Router) {
		r.Get("/", s.apiGet)
		r.Patch("/", func(w http.ResponseWriter, r *http.Request) {
			var in store.Patch
			if !readJSON(w, r, &in) {
				return
			}
			i, err := s.st.UpdateIssue(r.Context(), chi.URLParam(r, "key"), in, actor(me(r)))
			if err != nil {
				storeErr(w, err)
				return
			}
			writeJSON(w, 200, i)
		})
		// Body optional: {"reason": "..."}.
		r.Delete("/", func(w http.ResponseWriter, r *http.Request) {
			var in struct {
				Reason string `json:"reason"`
			}
			if !readJSON(w, r, &in) {
				return
			}
			d, err := s.st.DeleteIssue(r.Context(), chi.URLParam(r, "key"), in.Reason, actor(me(r)))
			if err != nil {
				storeErr(w, err)
				return
			}
			writeJSON(w, 200, d)
		})
		r.Post("/comments", func(w http.ResponseWriter, r *http.Request) {
			var in struct {
				Body string `json:"body"`
			}
			if !readJSON(w, r, &in) {
				return
			}
			c, err := s.st.AddComment(r.Context(), chi.URLParam(r, "key"), in.Body, actor(me(r)))
			if err != nil {
				storeErr(w, err)
				return
			}
			writeJSON(w, 201, c)
		})
		r.Post("/links", func(w http.ResponseWriter, r *http.Request) {
			var in store.Link
			if !readJSON(w, r, &in) {
				return
			}
			if err := s.st.AddLink(r.Context(), chi.URLParam(r, "key"), in, actor(me(r))); err != nil {
				storeErr(w, err)
				return
			}
			writeJSON(w, 201, map[string]bool{"ok": true})
		})
		r.Post("/claim", func(w http.ResponseWriter, r *http.Request) {
			var in struct {
				Session string `json:"session"`
				Branch  string `json:"branch"`
				Force   bool   `json:"force"`
			}
			if !readJSON(w, r, &in) {
				return
			}
			i, err := s.st.Claim(r.Context(), chi.URLParam(r, "key"), in.Session, in.Branch, in.Force, actor(me(r)))
			if err != nil {
				storeErr(w, err)
				return
			}
			writeJSON(w, 200, i)
		})
		r.Post("/release", func(w http.ResponseWriter, r *http.Request) {
			var in struct {
				Status string `json:"status"`
			}
			if !readJSON(w, r, &in) {
				return
			}
			i, err := s.st.Release(r.Context(), chi.URLParam(r, "key"), in.Status, actor(me(r)))
			if err != nil {
				storeErr(w, err)
				return
			}
			writeJSON(w, 200, i)
		})
		r.Post("/move", func(w http.ResponseWriter, r *http.Request) {
			var in struct {
				Before string `json:"before"`
				After  string `json:"after"`
			}
			if !readJSON(w, r, &in) {
				return
			}
			if (in.Before == "") == (in.After == "") {
				apiErr(w, 400, "give exactly one of before or after")
				return
			}
			if err := s.st.Move(r.Context(), chi.URLParam(r, "key"), in.Before, in.After); err != nil {
				storeErr(w, err)
				return
			}
			writeJSON(w, 200, map[string]bool{"ok": true})
		})
		r.Post("/blocks", func(w http.ResponseWriter, r *http.Request) {
			// {"blocked_by": "ISS-3"} or {"blocked_by": "ISS-3", "remove": true}
			var in struct {
				BlockedBy string `json:"blocked_by"`
				Remove    bool   `json:"remove"`
			}
			if !readJSON(w, r, &in) {
				return
			}
			if err := s.st.SetBlock(r.Context(), in.BlockedBy, chi.URLParam(r, "key"), in.Remove, actor(me(r))); err != nil {
				storeErr(w, err)
				return
			}
			writeJSON(w, 200, map[string]bool{"ok": true})
		})
	})
}

// next finds the issue a session should take and, when asked, claims it. A
// lost race against another session moves on to the following issue.
func (s *Server) next(r *http.Request, project string, claim bool, session, branch string) (store.Issue, error) {
	for try := 0; ; try++ {
		i, err := s.st.Next(r.Context(), project)
		if err != nil || !claim {
			return i, err
		}
		c, err := s.st.Claim(r.Context(), i.Key, session, branch, false, actor(me(r)))
		if errors.Is(err, store.ErrClaimed) && try < 5 {
			continue
		}
		return c, err
	}
}

// pathParam is a URL parameter with any percent-encoding undone.
func pathParam(r *http.Request, name string) string {
	v := chi.URLParam(r, name)
	if u, err := url.PathUnescape(v); err == nil {
		return u
	}
	return v
}

// multi collects repeated and comma-separated query values.
func multi(q url.Values, names ...string) []string {
	var out []string
	for _, n := range names {
		for _, v := range q[n] {
			for _, x := range strings.Split(v, ",") {
				if x = strings.TrimSpace(x); x != "" {
					out = append(out, x)
				}
			}
		}
	}
	return out
}

func filterFromQuery(r *http.Request) store.Filter {
	q := r.URL.Query()
	f := store.Filter{Project: q.Get("project"), Assignee: q.Get("assignee"),
		Labels: multi(q, "label", "labels"), AnyLabels: multi(q, "any_label", "any_labels"),
		NotLabels: multi(q, "exclude_label", "exclude_labels", "not_label"),
		Parent:    q.Get("parent"), Query: q.Get("q"), All: q.Get("all") == "1", Unclaimed: q.Get("unclaimed") == "1",
		Agent: q.Get("agent")}
	if f.Assignee == "me" {
		f.Assignee = me(r).Email
	}
	for _, st := range strings.Split(q.Get("status"), ",") {
		switch st = strings.TrimSpace(st); st {
		case "":
		case "open":
			f.Statuses = append(f.Statuses, "todo", "in_progress", "in_review")
		case "active":
			f.Statuses = append(f.Statuses, "in_progress", "in_review")
		default:
			f.Statuses = append(f.Statuses, st)
		}
	}
	if d := q.Get("delegate"); d != "" {
		b := d == "1" || d == "true"
		f.Delegate = &b
	}
	f.Limit, _ = strconv.Atoi(q.Get("limit"))
	return f
}

func (s *Server) apiList(w http.ResponseWriter, r *http.Request) {
	is, err := s.st.ListIssues(r.Context(), filterFromQuery(r))
	if err != nil {
		storeErr(w, err)
		return
	}
	if is == nil {
		is = []store.Issue{}
	}
	writeJSON(w, 200, is)
}

// issueDetail is an issue with everything attached to it.
type issueDetail struct {
	store.Issue
	URL      string           `json:"url"`
	Blocks   []string         `json:"blocks,omitempty"`
	Links    []store.Link     `json:"links"`
	Comments []store.Comment  `json:"comments"`
	Activity []store.Activity `json:"activity,omitempty"`
	Subs     []store.Issue    `json:"children_list,omitempty"`
}

func (s *Server) detail(r *http.Request, key string, withActivity bool) (issueDetail, error) {
	ctx := r.Context()
	i, err := s.st.GetIssue(ctx, key)
	if errors.Is(err, store.ErrNotFound) {
		if t, derr := s.st.GetDeleted(ctx, key); derr == nil {
			return issueDetail{}, deletedErr(t)
		}
	}
	if err != nil {
		return issueDetail{}, err
	}
	d := issueDetail{Issue: i, URL: s.cfg.BaseURL + "/issue/" + i.Key}
	if d.Blocks, err = s.st.Blocking(ctx, i.ID); err != nil {
		return d, err
	}
	if d.Links, err = s.st.ListLinks(ctx, i.ID); err != nil {
		return d, err
	}
	if d.Comments, err = s.st.ListComments(ctx, i.ID); err != nil {
		return d, err
	}
	if i.Children > 0 {
		if d.Subs, err = s.st.ListIssues(ctx, store.Filter{Parent: i.Key, All: true}); err != nil {
			return d, err
		}
	}
	if withActivity {
		if d.Activity, err = s.st.ListActivity(ctx, i.ID); err != nil {
			return d, err
		}
	}
	return d, nil
}

// deletedErr says who deleted an issue; it matches store.ErrNotFound.
func deletedErr(t store.Deleted) error {
	msg := t.Key + " was deleted by " + t.DeletedBy + " on " + t.DeletedAt.UTC().Format("2006-01-02 15:04 UTC")
	if t.Reason != "" {
		msg += " (" + t.Reason + ")"
	}
	return fmt.Errorf("%s: %w", msg, store.ErrNotFound)
}

func (s *Server) apiGet(w http.ResponseWriter, r *http.Request) {
	d, err := s.detail(r, chi.URLParam(r, "key"), r.URL.Query().Get("activity") == "1")
	if err != nil {
		storeErr(w, err)
		return
	}
	writeJSON(w, 200, d)
}
