package store

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func isUnique(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "23505"
}

// ---- agents ----

// Agent is a Claude Code session's standing identity in a repository. It
// registers itself with a project; issues can be addressed to it and its own
// backlog synced into the project.
type Agent struct {
	Name         string     `json:"name"`
	Project      string     `json:"project"`
	Repo         string     `json:"repo"`
	Description  string     `json:"description"`
	Owner        string     `json:"owner"`
	Client       string     `json:"client,omitempty"`
	RegisteredAt time.Time  `json:"registered_at"`
	LastSeenAt   time.Time  `json:"last_seen_at"`
	LastSyncAt   *time.Time `json:"last_sync_at,omitempty"`
	Open         int        `json:"open"`
}

var agentNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,39}$`)

const agentCols = `a.name, p.key, a.repo, a.description, a.owner, a.client, a.registered_at, a.last_seen_at, a.last_sync_at,
	(SELECT count(*) FROM issues i WHERE i.agent = a.name AND i.status NOT IN ('done','canceled'))`

func scanAgent(r pgx.Row) (Agent, error) {
	var g Agent
	err := r.Scan(&g.Name, &g.Project, &g.Repo, &g.Description, &g.Owner, &g.Client, &g.RegisteredAt, &g.LastSeenAt, &g.LastSyncAt, &g.Open)
	if errors.Is(err, pgx.ErrNoRows) {
		return g, ErrNotFound
	}
	return g, err
}

func (s *Store) GetAgent(ctx context.Context, name string) (Agent, error) {
	return scanAgent(s.DB.QueryRow(ctx, `SELECT `+agentCols+` FROM agents a JOIN projects p ON p.id = a.project_id
		WHERE a.name = $1`, strings.ToLower(strings.TrimSpace(name))))
}

// ListAgents lists registered agents, of one project when project is set.
func (s *Store) ListAgents(ctx context.Context, project string) ([]Agent, error) {
	rows, err := s.DB.Query(ctx, `SELECT `+agentCols+` FROM agents a JOIN projects p ON p.id = a.project_id
		WHERE $1 = '' OR p.key = $1 ORDER BY p.key, a.name`, strings.ToUpper(strings.TrimSpace(project)))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Agent, error) { return scanAgent(r) })
}

type Registration struct {
	Name        string `json:"name"`
	Project     string `json:"project,omitempty"`      // key; empty: the project covering repo
	ProjectName string `json:"project_name,omitempty"` // creates the project when it does not exist
	Repo        string `json:"repo,omitempty"`         // git remote of the agent's repository
	Description string `json:"description,omitempty"`
}

// Register records an agent (again: it is idempotent), creating its project
// when asked and linking its repository to the project.
func (s *Store) Register(ctx context.Context, in Registration, a Actor) (Agent, bool, error) {
	name := strings.ToLower(strings.TrimSpace(in.Name))
	if !agentNameRe.MatchString(name) {
		return Agent{}, false, errors.New("agent name: 1 to 40 lowercase letters, digits, '.', '_' or '-', e.g. mesangebleue")
	}
	repo := NormRepo(in.Repo)
	var p Project
	var err error
	if in.Project == "" {
		// Registering again without a project keeps the one it has.
		if g, gerr := s.GetAgent(ctx, name); gerr == nil {
			in.Project = g.Project
		}
	}
	switch {
	case in.Project != "":
		p, err = s.GetProject(ctx, in.Project)
		if errors.Is(err, ErrNotFound) && strings.TrimSpace(in.ProjectName) != "" {
			p, err = s.CreateProject(ctx, Project{Key: in.Project, Name: in.ProjectName, Repos: nonEmpty(repo)}, a.Email)
		}
		if errors.Is(err, ErrNotFound) {
			return Agent{}, false, fmt.Errorf("project %s does not exist; pass project_name to create it", strings.ToUpper(in.Project))
		}
	case repo != "":
		p, err = s.ProjectByRepo(ctx, repo)
		if errors.Is(err, ErrNotFound) {
			return Agent{}, false, fmt.Errorf("no project covers %s; pass project (a key) to join or, with project_name, create one", repo)
		}
	default:
		return Agent{}, false, errors.New("give project (a key) or repo (the git remote)")
	}
	if err != nil {
		return Agent{}, false, err
	}
	if repo != "" && !contains(p.Repos, repo) {
		if p, err = s.UpdateProject(ctx, p.Key, ProjectPatch{AddRepo: &repo}); err != nil {
			return Agent{}, false, err
		}
	}
	var created bool
	err = s.DB.QueryRow(ctx, `INSERT INTO agents (name, project_id, repo, description, owner, client)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (name) DO UPDATE SET project_id = $2,
			repo = CASE WHEN $3 <> '' THEN $3 ELSE agents.repo END,
			description = CASE WHEN $4 <> '' THEN $4 ELSE agents.description END,
			client = $6, last_seen_at = now()
		RETURNING (xmax = 0)`, name, p.ID, repo, strings.TrimSpace(in.Description), a.Email, a.Client).Scan(&created)
	if err != nil {
		return Agent{}, false, err
	}
	g, err := s.GetAgent(ctx, name)
	return g, created, err
}

func nonEmpty(s string) []string {
	if s == "" {
		return nil
	}
	return []string{s}
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

// ---- backlog sync ----

// SyncItem is one entry of an agent's own backlog.
type SyncItem struct {
	Ref         string   `json:"ref"` // stable id in the source backlog
	Title       string   `json:"title"`
	Description *string  `json:"description,omitempty"`
	Status      string   `json:"status,omitempty"`
	Priority    *int     `json:"priority,omitempty"`
	Labels      []string `json:"labels,omitempty"`
	Delegate    *bool    `json:"delegate,omitempty"`
	Estimate    *int     `json:"estimate,omitempty"`
}

type SyncOptions struct {
	Agent string `json:"agent,omitempty"`
	// Missing: what happens to synced open issues whose ref is no longer in
	// the source: "keep" (default; listed in the result), "done", "canceled"
	// or "delete".
	Missing string `json:"missing,omitempty"`
	// TakePriority: let the source overwrite priority on existing issues.
	// Off by default: after the first sync, Issuer owns priority and order.
	TakePriority bool `json:"take_priority,omitempty"`
}

type SyncMiss struct {
	Key   string `json:"key"`
	Ref   string `json:"ref"`
	Title string `json:"title"`
}

type SyncResult struct {
	Created   []string   `json:"created"`
	Updated   []string   `json:"updated"`
	Unchanged int        `json:"unchanged"`
	Closed    []string   `json:"closed"`
	Missing   []SyncMiss `json:"missing"`
	// Deleted: items whose issue was deleted in Issuer. They are not created
	// again; the agent should drop them from its own list.
	Deleted []Deleted         `json:"deleted"`
	Removed []string          `json:"removed"` // deleted because missing: "delete"
	Refs    map[string]string `json:"refs"`    // ref -> issue key
}

// Sync upserts an agent's backlog into a project, matching on ref. New items
// are appended in the order given. On existing issues the source wins for
// title, description, labels and estimate; status only moves forward to
// done/canceled or when the issue is not being worked on; priority and order
// stay as Issuer has them unless TakePriority.
func (s *Store) Sync(ctx context.Context, project string, items []SyncItem, o SyncOptions, a Actor) (SyncResult, error) {
	res := SyncResult{Created: []string{}, Updated: []string{}, Closed: []string{}, Missing: []SyncMiss{}, Deleted: []Deleted{}, Removed: []string{}, Refs: map[string]string{}}
	p, err := s.GetProject(ctx, project)
	if err != nil {
		return res, err
	}
	o.Agent = strings.ToLower(strings.TrimSpace(o.Agent))
	if o.Agent != "" {
		if _, err := s.GetAgent(ctx, o.Agent); err != nil {
			return res, fmt.Errorf("agent %q is not registered; register first", o.Agent)
		}
	}
	switch o.Missing {
	case "", "keep", "done", "canceled", "delete":
	default:
		return res, errors.New(`missing is "keep", "done", "canceled" or "delete"`)
	}
	if len(items) > 500 {
		return res, errors.New("at most 500 items per sync")
	}
	seen := map[string]bool{}
	for n, it := range items {
		it.Ref = strings.TrimSpace(it.Ref)
		if it.Ref == "" || len(it.Ref) > 200 {
			return res, fmt.Errorf("item %d: ref is required (a stable id from your backlog, at most 200 characters)", n+1)
		}
		if seen[it.Ref] {
			return res, fmt.Errorf("item %d: ref %q appears twice", n+1, it.Ref)
		}
		seen[it.Ref] = true
		if strings.TrimSpace(it.Title) == "" {
			return res, fmt.Errorf("item %q: title is required", it.Ref)
		}
		if it.Status != "" && !ValidStatus(it.Status) {
			return res, fmt.Errorf("item %q: status must be one of %s", it.Ref, strings.Join(Statuses, ", "))
		}
	}

	for _, it := range items {
		var key string
		err := s.DB.QueryRow(ctx, `SELECT p.key || '-' || i.number FROM issues i JOIN projects p ON p.id = i.project_id
			WHERE i.project_id = $1 AND i.external_ref = $2`, p.ID, strings.TrimSpace(it.Ref)).Scan(&key)
		if errors.Is(err, pgx.ErrNoRows) {
			// Deleted in Issuer: do not bring it back.
			d, derr := scanDeleted(s.DB.QueryRow(ctx, `SELECT `+deletedCols+` FROM deleted_issues d JOIN projects p ON p.id = d.project_id
				WHERE d.project_id = $1 AND d.external_ref = $2 ORDER BY d.deleted_at DESC LIMIT 1`, p.ID, strings.TrimSpace(it.Ref)))
			if derr == nil {
				res.Deleted = append(res.Deleted, d)
				continue
			}
			if !errors.Is(derr, ErrNotFound) {
				return res, derr
			}
			ni := NewIssue{Project: p.Key, Title: it.Title, Status: it.Status, Labels: it.Labels, Estimate: it.Estimate,
				Agent: o.Agent, ExternalRef: it.Ref, syncedLabels: true}
			if it.Description != nil {
				ni.Description = *it.Description
			}
			if it.Priority != nil {
				ni.Priority = *it.Priority
			}
			if it.Delegate != nil {
				ni.Delegate = *it.Delegate
			}
			i, err := s.CreateIssue(ctx, ni, a)
			if err != nil {
				return res, fmt.Errorf("item %q: %w", it.Ref, err)
			}
			res.Created = append(res.Created, i.Key)
			res.Refs[it.Ref] = i.Key
			continue
		}
		if err != nil {
			return res, err
		}
		res.Refs[strings.TrimSpace(it.Ref)] = key
		cur, err := s.GetIssue(ctx, key)
		if err != nil {
			return res, err
		}
		var pt Patch
		changed := false
		if t := strings.TrimSpace(it.Title); t != cur.Title {
			pt.Title, changed = &t, true
		}
		if it.Description != nil && *it.Description != cur.Description {
			pt.Description, changed = it.Description, true
		}
		if it.Labels != nil {
			// Merge: the agent's tags win for what it sends, people's tags stay.
			sent, err := resolveLabels(ctx, s.DB, p.Key, it.Labels)
			if err != nil {
				return res, err
			}
			var last []string
			if err := s.DB.QueryRow(ctx, `SELECT synced_labels FROM issues WHERE project_id = $1 AND external_ref = $2`, p.ID, strings.TrimSpace(it.Ref)).Scan(&last); err != nil {
				return res, err
			}
			merged := mergeSynced(cur.Labels, last, sent)
			if strings.Join(merged, ",") != strings.Join(cur.Labels, ",") || strings.Join(sent, ",") != strings.Join(last, ",") {
				ls := it.Labels
				pt.syncLabels, changed = &ls, true
			}
		}
		if it.Estimate != nil && (cur.Estimate == nil || *cur.Estimate != *it.Estimate) {
			pt.Estimate, changed = it.Estimate, true
		}
		if it.Delegate != nil && *it.Delegate != cur.Delegate {
			pt.Delegate, changed = it.Delegate, true
		}
		if it.Status != "" && it.Status != cur.Status {
			// Never pull back work in flight, except to close it.
			busy := cur.Status == "in_progress" || cur.Status == "in_review"
			if Closed(it.Status) || (!busy && !Closed(cur.Status)) {
				st := it.Status
				pt.Status, changed = &st, true
			}
		}
		if o.TakePriority && it.Priority != nil && *it.Priority != cur.Priority {
			pt.Priority, changed = it.Priority, true
		}
		if o.Agent != "" && cur.Agent == "" {
			ag := o.Agent
			pt.Agent, changed = &ag, true
		}
		if !changed {
			res.Unchanged++
			continue
		}
		if _, err := s.UpdateIssue(ctx, key, pt, a); err != nil {
			return res, fmt.Errorf("item %q (%s): %w", it.Ref, key, err)
		}
		res.Updated = append(res.Updated, key)
	}

	// Open synced issues whose ref has gone from the source.
	rows, err := s.DB.Query(ctx, `SELECT p.key || '-' || i.number, i.external_ref, i.title FROM issues i
		JOIN projects p ON p.id = i.project_id
		WHERE i.project_id = $1 AND i.external_ref <> '' AND i.status NOT IN ('done','canceled')
		  AND ($2 = '' OR i.agent = $2) ORDER BY i.rank`, p.ID, o.Agent)
	if err != nil {
		return res, err
	}
	all, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (SyncMiss, error) {
		var m SyncMiss
		return m, r.Scan(&m.Key, &m.Ref, &m.Title)
	})
	if err != nil {
		return res, err
	}
	for _, m := range all {
		if seen[m.Ref] {
			continue
		}
		if o.Missing == "delete" {
			if _, err := s.DeleteIssue(ctx, m.Key, "no longer in the agent's backlog", a); err != nil {
				return res, err
			}
			res.Removed = append(res.Removed, m.Key)
			continue
		}
		if o.Missing == "done" || o.Missing == "canceled" {
			st := o.Missing
			if _, err := s.UpdateIssue(ctx, m.Key, Patch{Status: &st}, a); err != nil {
				return res, err
			}
			res.Closed = append(res.Closed, m.Key)
			continue
		}
		res.Missing = append(res.Missing, m)
	}
	if o.Agent != "" {
		if _, err := s.DB.Exec(ctx, `UPDATE agents SET last_sync_at = now(), last_seen_at = now() WHERE name = $1`, o.Agent); err != nil {
			return res, err
		}
	}
	return res, nil
}

// ---- deleting ----

// Deleted is the tombstone of a deleted issue.
type Deleted struct {
	Key       string    `json:"key"`
	Ref       string    `json:"ref,omitempty"`
	Title     string    `json:"title"`
	Status    string    `json:"status"`
	Agent     string    `json:"agent,omitempty"`
	Reason    string    `json:"reason,omitempty"`
	DeletedBy string    `json:"deleted_by"`
	DeletedAt time.Time `json:"deleted_at"`
}

const deletedCols = `p.key || '-' || d.number, d.external_ref, d.title, d.status, d.agent, d.reason, d.deleted_by, d.deleted_at`

func scanDeleted(r pgx.Row) (Deleted, error) {
	var d Deleted
	err := r.Scan(&d.Key, &d.Ref, &d.Title, &d.Status, &d.Agent, &d.Reason, &d.DeletedBy, &d.DeletedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return d, ErrNotFound
	}
	return d, err
}

// DeleteIssue removes an issue with its comments, links and activity, and
// leaves a tombstone. Sub-issues lose their parent; blocks on it go.
func (s *Store) DeleteIssue(ctx context.Context, key, reason string, a Actor) (Deleted, error) {
	reason = strings.TrimSpace(reason)
	if len(reason) > 500 {
		return Deleted{}, errors.New("reason: at most 500 characters")
	}
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return Deleted{}, err
	}
	defer tx.Rollback(ctx)
	id, err := s.issueID(ctx, tx, key)
	if err != nil {
		return Deleted{}, err
	}
	by := a.Email
	if a.Client != "" {
		by += " (" + a.Client + ")"
	}
	if _, err := tx.Exec(ctx, `INSERT INTO deleted_issues (project_id, number, title, description, status, external_ref, agent, reason, deleted_by)
		SELECT project_id, number, title, description, status, external_ref, agent, $2, $3 FROM issues WHERE id = $1 FOR UPDATE`,
		id, reason, by); err != nil {
		return Deleted{}, err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM issues WHERE id = $1`, id); err != nil {
		return Deleted{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Deleted{}, err
	}
	return s.GetDeleted(ctx, key)
}

// GetDeleted returns the tombstone of a deleted issue.
func (s *Store) GetDeleted(ctx context.Context, key string) (Deleted, error) {
	pk, n, ok := ParseKey(key)
	if !ok {
		return Deleted{}, ErrNotFound
	}
	return scanDeleted(s.DB.QueryRow(ctx, `SELECT `+deletedCols+` FROM deleted_issues d JOIN projects p ON p.id = d.project_id
		WHERE p.key = $1 AND d.number = $2`, pk, n))
}

// ListDeleted returns a project's tombstones, newest first; agent and since
// narrow it down.
func (s *Store) ListDeleted(ctx context.Context, project, agent string, since time.Time) ([]Deleted, error) {
	rows, err := s.DB.Query(ctx, `SELECT `+deletedCols+` FROM deleted_issues d JOIN projects p ON p.id = d.project_id
		WHERE p.key = $1 AND ($2 = '' OR d.agent = $2) AND d.deleted_at >= $3 ORDER BY d.deleted_at DESC LIMIT 500`,
		strings.ToUpper(strings.TrimSpace(project)), strings.ToLower(strings.TrimSpace(agent)), since)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Deleted, error) { return scanDeleted(r) })
}

// ---- prioritising ----

// Order puts the given issues together in this order, highest first, at the
// place of the highest-ranked of them; every other issue keeps its relative
// order. All must be in one project.
func (s *Store) Order(ctx context.Context, keys []string, a Actor) error {
	if len(keys) < 2 {
		return errors.New("give at least two issue ids, highest priority first")
	}
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		named := make([]int64, len(keys))
		pos := map[int64]int{}
		var pid int64
		for n, k := range keys {
			id, err := s.issueID(ctx, tx, k)
			if err != nil {
				return err
			}
			if _, dup := pos[id]; dup {
				return fmt.Errorf("%s appears twice", strings.ToUpper(k))
			}
			pos[id] = n
			var p int64
			if err := tx.QueryRow(ctx, `SELECT project_id FROM issues WHERE id = $1`, id).Scan(&p); err != nil {
				return err
			}
			if n > 0 && p != pid {
				return errors.New("issues are ordered within one project")
			}
			pid, named[n] = p, id
		}
		// Lock the project's issues and read the current order.
		rows, err := tx.Query(ctx, `SELECT id, rank FROM issues WHERE project_id = $1 ORDER BY rank, id FOR UPDATE`, pid)
		if err != nil {
			return err
		}
		type row struct {
			id   int64
			rank float64
		}
		cur, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (row, error) {
			var x row
			return x, r.Scan(&x.id, &x.rank)
		})
		if err != nil {
			return err
		}
		var order []int64
		placed := false
		for _, x := range cur {
			if _, isNamed := pos[x.id]; isNamed {
				if !placed {
					order = append(order, named...)
					placed = true
				}
				continue
			}
			order = append(order, x.id)
		}
		old := map[int64]float64{}
		for _, x := range cur {
			old[x.id] = x.rank
		}
		for n, id := range order {
			rank := float64(n + 1)
			if old[id] == rank {
				continue
			}
			if _, err := tx.Exec(ctx, `UPDATE issues SET rank = $2 WHERE id = $1`, id, rank); err != nil {
				return err
			}
		}
		for n, id := range named {
			if _, err := tx.Exec(ctx, `UPDATE issues SET updated_at = now() WHERE id = $1`, id); err != nil {
				return err
			}
			if err := logActivity(ctx, tx, id, a, "order", "", fmt.Sprintf("%d of %d", n+1, len(named))); err != nil {
				return err
			}
		}
		return nil
	})
}
