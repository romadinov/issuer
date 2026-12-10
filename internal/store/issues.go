package store

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Statuses in workflow order. Triage holds issues nobody has accepted yet
// (typically filed by a Claude Code session in passing).
var Statuses = []string{"triage", "backlog", "todo", "in_progress", "in_review", "done", "canceled"}

var StatusNames = map[string]string{"triage": "Triage", "backlog": "Backlog", "todo": "Todo",
	"in_progress": "In Progress", "in_review": "In Review", "done": "Done", "canceled": "Canceled"}

var PriorityNames = []string{"No priority", "Urgent", "High", "Medium", "Low"}

func ValidStatus(s string) bool {
	_, ok := StatusNames[s]
	return ok
}

// Closed reports whether a status ends the work.
func Closed(status string) bool { return status == "done" || status == "canceled" }

// Actor is who makes a change and through what.
type Actor struct {
	Email  string
	Kind   string // human | agent | api
	Client string
}

// ---- projects ----

type Project struct {
	ID          int64    `json:"-"`
	Key         string   `json:"key"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Repos       []string `json:"repos"`
	Archived    bool     `json:"archived,omitempty"`
	Open        int      `json:"open"`
}

var keyRe = regexp.MustCompile(`^[A-Z][A-Z0-9]{1,7}$`)

// NormRepo reduces any git remote or URL to host/owner/name:
// git@github.com:Org/Repo.git and https://github.com/org/repo/ both give
// github.com/org/repo.
func NormRepo(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if i := strings.Index(s, "://"); i >= 0 {
		s = s[i+3:]
	}
	if i := strings.LastIndex(s, "@"); i >= 0 {
		s = s[i+1:]
	}
	s = strings.Replace(s, ":", "/", 1)
	s = strings.TrimSuffix(strings.TrimRight(s, "/"), ".git")
	return strings.Trim(s, "/")
}

func normRepos(in []string) []string {
	out := []string{}
	seen := map[string]bool{}
	for _, r := range in {
		if r = NormRepo(r); r != "" && !seen[r] {
			seen[r] = true
			out = append(out, r)
		}
	}
	return out
}

const projectCols = `p.id, p.key, p.name, p.description, p.repos, p.archived,
	(SELECT count(*) FROM issues i WHERE i.project_id = p.id AND i.status NOT IN ('done','canceled'))`

func scanProject(r pgx.Row) (Project, error) {
	var p Project
	err := r.Scan(&p.ID, &p.Key, &p.Name, &p.Description, &p.Repos, &p.Archived, &p.Open)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, ErrNotFound
	}
	return p, err
}

func (s *Store) ListProjects(ctx context.Context, archived bool) ([]Project, error) {
	rows, err := s.DB.Query(ctx, `SELECT `+projectCols+` FROM projects p WHERE ($1 OR NOT p.archived) ORDER BY p.archived, p.name`, archived)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Project, error) { return scanProject(r) })
}

func (s *Store) GetProject(ctx context.Context, key string) (Project, error) {
	return scanProject(s.DB.QueryRow(ctx, `SELECT `+projectCols+` FROM projects p WHERE p.key = $1`, strings.ToUpper(strings.TrimSpace(key))))
}

// ProjectByRepo finds the project a git remote belongs to.
func (s *Store) ProjectByRepo(ctx context.Context, repo string) (Project, error) {
	return scanProject(s.DB.QueryRow(ctx, `SELECT `+projectCols+` FROM projects p
		WHERE p.repos @> ARRAY[$1]::text[] ORDER BY p.archived, p.id LIMIT 1`, NormRepo(repo)))
}

func (s *Store) CreateProject(ctx context.Context, p Project, by string) (Project, error) {
	p.Key = strings.ToUpper(strings.TrimSpace(p.Key))
	p.Name = strings.TrimSpace(p.Name)
	if !keyRe.MatchString(p.Key) {
		return p, errors.New("key must be 2 to 8 letters or digits, starting with a letter (e.g. ISS)")
	}
	if p.Name == "" {
		return p, errors.New("name is required")
	}
	tag, err := s.DB.Exec(ctx, `INSERT INTO projects (key, name, description, repos, created_by)
		VALUES ($1, $2, $3, $4, $5) ON CONFLICT (key) DO NOTHING`, p.Key, p.Name, p.Description, normRepos(p.Repos), by)
	if err != nil {
		return p, err
	}
	if tag.RowsAffected() == 0 {
		return p, ErrExists
	}
	return s.GetProject(ctx, p.Key)
}

type ProjectPatch struct {
	Name        *string   `json:"name,omitempty"`
	Description *string   `json:"description,omitempty"`
	Repos       *[]string `json:"repos,omitempty"`
	AddRepo     *string   `json:"add_repo,omitempty"`
	Archived    *bool     `json:"archived,omitempty"`
}

func (s *Store) UpdateProject(ctx context.Context, key string, in ProjectPatch) (Project, error) {
	p, err := s.GetProject(ctx, key)
	if err != nil {
		return p, err
	}
	if in.Name != nil && strings.TrimSpace(*in.Name) != "" {
		p.Name = strings.TrimSpace(*in.Name)
	}
	if in.Description != nil {
		p.Description = *in.Description
	}
	if in.Repos != nil {
		p.Repos = *in.Repos
	}
	if in.AddRepo != nil {
		p.Repos = append(p.Repos, *in.AddRepo)
	}
	if in.Archived != nil {
		p.Archived = *in.Archived
	}
	_, err = s.DB.Exec(ctx, `UPDATE projects SET name=$2, description=$3, repos=$4, archived=$5 WHERE id=$1`,
		p.ID, p.Name, p.Description, normRepos(p.Repos), p.Archived)
	if err != nil {
		return p, err
	}
	return s.GetProject(ctx, p.Key)
}

// ---- issues ----

type Issue struct {
	ID            int64      `json:"-"`
	Key           string     `json:"key"` // ISS-12
	Project       string     `json:"project"`
	Number        int        `json:"number"`
	Title         string     `json:"title"`
	Description   string     `json:"description"`
	Status        string     `json:"status"`
	Priority      int        `json:"priority"`
	Assignee      string     `json:"assignee"`
	Delegate      bool       `json:"delegate"`
	Estimate      *int       `json:"estimate,omitempty"`
	Labels        []string   `json:"labels"`
	Parent        string     `json:"parent,omitempty"`
	Rank          float64    `json:"rank"`
	ClaimedBy     string     `json:"claimed_by,omitempty"`
	ClaimedAt     *time.Time `json:"claimed_at,omitempty"`
	Branch        string     `json:"branch,omitempty"`
	CreatedBy     string     `json:"created_by"`
	CreatedActor  string     `json:"created_actor"`
	CreatedClient string     `json:"created_client,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`
	UpdatedAt     time.Time  `json:"updated_at"`
	StartedAt     *time.Time `json:"started_at,omitempty"`
	CompletedAt   *time.Time `json:"completed_at,omitempty"`
	// BlockedBy lists open issues that must finish first.
	BlockedBy []string `json:"blocked_by,omitempty"`
	Children  int      `json:"children,omitempty"`
	ChildDone int      `json:"children_done,omitempty"`
	// ExternalRef is the item's id in the backlog it was synced from.
	ExternalRef string `json:"external_ref,omitempty"`
	// Agent is the registered agent the issue is addressed to.
	Agent string `json:"agent,omitempty"`
}

func (i Issue) StatusName() string   { return StatusNames[i.Status] }
func (i Issue) PriorityName() string { return PriorityNames[i.Priority] }

const issueCols = `i.id, p.key || '-' || i.number, p.key, i.number, i.title, i.description, i.status, i.priority,
	i.assignee, i.delegate, i.estimate, i.labels,
	coalesce((SELECT pp.key || '-' || pi.number FROM issues pi JOIN projects pp ON pp.id = pi.project_id WHERE pi.id = i.parent_id), ''),
	i.rank, i.claimed_by, i.claimed_at, i.branch, i.created_by, i.created_actor, i.created_client,
	i.created_at, i.updated_at, i.started_at, i.completed_at,
	coalesce((SELECT array_agg(bp.key || '-' || bi.number ORDER BY bi.id) FROM blocks b
		JOIN issues bi ON bi.id = b.blocker_id JOIN projects bp ON bp.id = bi.project_id
		WHERE b.blocked_id = i.id AND bi.status NOT IN ('done','canceled')), '{}'),
	(SELECT count(*) FROM issues c WHERE c.parent_id = i.id),
	(SELECT count(*) FROM issues c WHERE c.parent_id = i.id AND c.status IN ('done','canceled')),
	i.external_ref, i.agent`

const issueFrom = ` FROM issues i JOIN projects p ON p.id = i.project_id `

func scanIssue(r pgx.Row) (Issue, error) {
	var i Issue
	var est *int16
	err := r.Scan(&i.ID, &i.Key, &i.Project, &i.Number, &i.Title, &i.Description, &i.Status, &i.Priority,
		&i.Assignee, &i.Delegate, &est, &i.Labels, &i.Parent, &i.Rank, &i.ClaimedBy, &i.ClaimedAt, &i.Branch,
		&i.CreatedBy, &i.CreatedActor, &i.CreatedClient, &i.CreatedAt, &i.UpdatedAt, &i.StartedAt, &i.CompletedAt,
		&i.BlockedBy, &i.Children, &i.ChildDone, &i.ExternalRef, &i.Agent)
	if errors.Is(err, pgx.ErrNoRows) {
		return i, ErrNotFound
	}
	if est != nil {
		v := int(*est)
		i.Estimate = &v
	}
	return i, err
}

var issueKeyRe = regexp.MustCompile(`^([A-Za-z][A-Za-z0-9]{1,7})-(\d{1,9})$`)

// ParseKey splits "iss-12" into ("ISS", 12).
func ParseKey(key string) (string, int, bool) {
	m := issueKeyRe.FindStringSubmatch(strings.TrimSpace(key))
	if m == nil {
		return "", 0, false
	}
	n, _ := strconv.Atoi(m[2])
	return strings.ToUpper(m[1]), n, true
}

func (s *Store) GetIssue(ctx context.Context, key string) (Issue, error) {
	pk, n, ok := ParseKey(key)
	if !ok {
		return Issue{}, ErrNotFound
	}
	return scanIssue(s.DB.QueryRow(ctx, `SELECT `+issueCols+issueFrom+` WHERE p.key = $1 AND i.number = $2`, pk, n))
}

func (s *Store) issueID(ctx context.Context, q pgx.Tx, key string) (int64, error) {
	pk, n, ok := ParseKey(key)
	if !ok {
		return 0, fmt.Errorf("%q is not an issue id like ISS-12", key)
	}
	var id int64
	err := q.QueryRow(ctx, `SELECT i.id FROM issues i JOIN projects p ON p.id = i.project_id WHERE p.key=$1 AND i.number=$2`, pk, n).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, fmt.Errorf("issue %s: %w", strings.ToUpper(key), ErrNotFound)
	}
	return id, err
}

type Filter struct {
	Project   string   // key
	Statuses  []string // empty: every open status
	All       bool     // include done and canceled when Statuses is empty
	Assignee  string   // email; "none" for unassigned
	Delegate  *bool
	Label     string   // kept for old callers; same as one entry in Labels
	Labels    []string // has every one of these tags
	AnyLabels []string // has at least one of these
	NotLabels []string // has none of these
	Parent    string   // children of this issue
	Query     string
	Unclaimed bool
	Agent     string // addressed to this registered agent
	Limit     int
}

// ListIssues returns issues in backlog order: workflow status, then rank.
func (s *Store) ListIssues(ctx context.Context, f Filter) ([]Issue, error) {
	where := []string{"true"}
	var args []any
	arg := func(v any) string { args = append(args, v); return "$" + strconv.Itoa(len(args)) }
	if f.Project != "" {
		where = append(where, "p.key = "+arg(strings.ToUpper(f.Project)))
	} else {
		where = append(where, "NOT p.archived")
	}
	if len(f.Statuses) > 0 {
		where = append(where, "i.status = ANY("+arg(f.Statuses)+")")
	} else if !f.All && f.Query == "" {
		where = append(where, "i.status NOT IN ('done','canceled')")
	}
	switch {
	case f.Assignee == "none":
		where = append(where, "i.assignee = ''")
	case f.Assignee != "":
		where = append(where, "i.assignee = "+arg(strings.ToLower(f.Assignee)))
	}
	if f.Delegate != nil {
		where = append(where, "i.delegate = "+arg(*f.Delegate))
	}
	all := cleanLabels(append(append([]string{}, f.Labels...), f.Label))
	if len(all) > 0 {
		where = append(where, "i.labels @> "+arg(all)+"::text[]")
	}
	if any := cleanLabels(f.AnyLabels); len(any) > 0 {
		where = append(where, "i.labels && "+arg(any)+"::text[]")
	}
	if not := cleanLabels(f.NotLabels); len(not) > 0 {
		where = append(where, "NOT (i.labels && "+arg(not)+"::text[])")
	}
	if f.Agent != "" {
		where = append(where, "i.agent = "+arg(strings.ToLower(f.Agent)))
	}
	if f.Unclaimed {
		where = append(where, "i.claimed_by = ''")
	}
	if f.Parent != "" {
		pk, n, ok := ParseKey(f.Parent)
		if !ok {
			return nil, fmt.Errorf("%q is not an issue id", f.Parent)
		}
		where = append(where, "i.parent_id = (SELECT x.id FROM issues x JOIN projects xp ON xp.id = x.project_id WHERE xp.key = "+arg(pk)+" AND x.number = "+arg(n)+")")
	}
	order := "array_position(ARRAY['in_progress','in_review','todo','backlog','triage','done','canceled'], i.status), i.rank, i.id"
	if q := strings.TrimSpace(f.Query); q != "" {
		if pk, n, ok := ParseKey(q); ok {
			where = append(where, "p.key = "+arg(pk)+" AND i.number = "+arg(n))
		} else {
			a := arg(q)
			l := arg("%" + likeEscape(q) + "%")
			where = append(where, "(i.search @@ websearch_to_tsquery('english', "+a+") OR i.title ILIKE "+l+")")
			order = "ts_rank(i.search, websearch_to_tsquery('english', " + a + ")) DESC, i.updated_at DESC"
		}
	}
	if f.Limit <= 0 || f.Limit > 1000 {
		f.Limit = 500
	}
	rows, err := s.DB.Query(ctx, `SELECT `+issueCols+issueFrom+` WHERE `+strings.Join(where, " AND ")+
		` ORDER BY `+order+` LIMIT `+strconv.Itoa(f.Limit), args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Issue, error) { return scanIssue(r) })
}

type NewIssue struct {
	Project     string   `json:"project"`
	Title       string   `json:"title"`
	Description string   `json:"description,omitempty"`
	Status      string   `json:"status,omitempty"`
	Priority    int      `json:"priority,omitempty"`
	Assignee    string   `json:"assignee,omitempty"`
	Delegate    bool     `json:"delegate,omitempty"`
	Estimate    *int     `json:"estimate,omitempty"`
	Labels      []string `json:"labels,omitempty"`
	Parent      string   `json:"parent,omitempty"`
	BlockedBy   []string `json:"blocked_by,omitempty"`
	Agent       string   `json:"agent,omitempty"`
	ExternalRef string   `json:"external_ref,omitempty"`
	// syncedLabels: the tags a sync put on it (set by Sync only).
	syncedLabels bool
}

func cleanLabels(in []string) []string {
	out := []string{}
	seen := map[string]bool{}
	for _, l := range in {
		l = strings.ToLower(strings.TrimSpace(l))
		if len(l) > 40 {
			l = l[:40]
		}
		if l != "" && !seen[l] {
			seen[l] = true
			out = append(out, l)
		}
	}
	return out
}

func (s *Store) CreateIssue(ctx context.Context, in NewIssue, a Actor) (Issue, error) {
	in.Title = strings.TrimSpace(in.Title)
	if in.Title == "" {
		return Issue{}, errors.New("title is required")
	}
	if len(in.Title) > 300 {
		return Issue{}, errors.New("title is longer than 300 characters; put the detail in the description")
	}
	if in.Status == "" {
		in.Status = "backlog"
	}
	if !ValidStatus(in.Status) {
		return Issue{}, fmt.Errorf("status must be one of %s", strings.Join(Statuses, ", "))
	}
	if in.Priority < 0 || in.Priority > 4 {
		return Issue{}, errors.New("priority is 0 (none), 1 (urgent), 2 (high), 3 (medium) or 4 (low)")
	}
	var key string
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		var pid int64
		var pkey string
		var n int
		err := tx.QueryRow(ctx, `UPDATE projects SET next_number = next_number + 1 WHERE key = $1
			RETURNING id, key, next_number - 1`, strings.ToUpper(strings.TrimSpace(in.Project))).Scan(&pid, &pkey, &n)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("project %q: %w", in.Project, ErrNotFound)
		}
		if err != nil {
			return err
		}
		labels, err := resolveLabels(ctx, tx, pkey, in.Labels)
		if err != nil {
			return err
		}
		synced := []string{}
		if in.syncedLabels {
			synced = labels
		}
		var parent *int64
		if in.Parent != "" {
			id, err := s.issueID(ctx, tx, in.Parent)
			if err != nil {
				return err
			}
			parent = &id
		}
		var id int64
		err = tx.QueryRow(ctx, `INSERT INTO issues (project_id, number, title, description, status, priority, assignee,
				delegate, estimate, labels, parent_id, rank, created_by, created_actor, created_client, started_at, completed_at,
				agent, external_ref, synced_labels)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11,
				(SELECT coalesce(max(rank), 0) + 1 FROM issues WHERE project_id = $1), $12, $13, $14,
				CASE WHEN $5 IN ('in_progress','in_review') THEN now() END,
				CASE WHEN $5 IN ('done','canceled') THEN now() END, $15, $16, $17)
			RETURNING id`, pid, n, in.Title, in.Description, in.Status, in.Priority, strings.ToLower(strings.TrimSpace(in.Assignee)),
			in.Delegate, in.Estimate, labels, parent, a.Email, a.Kind, a.Client,
			strings.ToLower(strings.TrimSpace(in.Agent)), strings.TrimSpace(in.ExternalRef), synced).Scan(&id)
		if isUnique(err) {
			return fmt.Errorf("%w: an issue in %s already has external_ref %q", ErrExists, pkey, in.ExternalRef)
		}
		if err != nil {
			return err
		}
		for _, b := range in.BlockedBy {
			bid, err := s.issueID(ctx, tx, b)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO blocks (blocker_id, blocked_id) VALUES ($1, $2) ON CONFLICT DO NOTHING`, bid, id); err != nil {
				return err
			}
		}
		key = fmt.Sprintf("%s-%d", pkey, n)
		return logActivity(ctx, tx, id, a, "created", "", in.Status)
	})
	if err != nil {
		return Issue{}, err
	}
	return s.GetIssue(ctx, key)
}

func logActivity(ctx context.Context, tx pgx.Tx, id int64, a Actor, field, old, new string) error {
	_, err := tx.Exec(ctx, `INSERT INTO activity (issue_id, author, actor, client, field, old, new)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`, id, a.Email, a.Kind, a.Client, field, old, new)
	return err
}

// Patch changes the fields that are set. Clearing: assignee "", estimate -1,
// parent "".
type Patch struct {
	Title        *string   `json:"title,omitempty"`
	Description  *string   `json:"description,omitempty"`
	Status       *string   `json:"status,omitempty"`
	Priority     *int      `json:"priority,omitempty"`
	Assignee     *string   `json:"assignee,omitempty"`
	Delegate     *bool     `json:"delegate,omitempty"`
	Estimate     *int      `json:"estimate,omitempty"`
	Labels       *[]string `json:"labels,omitempty"`
	AddLabels    []string  `json:"add_labels,omitempty"`
	RemoveLabels []string  `json:"remove_labels,omitempty"`
	// syncLabels: the tags a sync sends; merged with the current ones (see
	// mergeSynced) and remembered. Set by Sync only.
	syncLabels *[]string
	Parent     *string `json:"parent,omitempty"`
	Branch     *string `json:"branch,omitempty"`
	Agent      *string `json:"agent,omitempty"`
}

func (s *Store) UpdateIssue(ctx context.Context, key string, in Patch, a Actor) (Issue, error) {
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		id, err := s.issueID(ctx, tx, key)
		if err != nil {
			return err
		}
		cur, err := scanIssue(tx.QueryRow(ctx, `SELECT `+issueCols+issueFrom+` WHERE i.id = $1 FOR UPDATE OF i`, id))
		if err != nil {
			return err
		}
		set := []string{"updated_at = now()"}
		var args []any
		arg := func(v any) string { args = append(args, v); return "$" + strconv.Itoa(len(args)) }
		change := func(field, col, old, new string, v any) error {
			if old == new {
				return nil
			}
			set = append(set, col+" = "+arg(v))
			if field == "description" {
				old, new = "", ""
			}
			return logActivity(ctx, tx, id, a, field, old, new)
		}
		if in.Title != nil {
			t := strings.TrimSpace(*in.Title)
			if t == "" || len(t) > 300 {
				return errors.New("title must be 1 to 300 characters")
			}
			if err := change("title", "title", cur.Title, t, t); err != nil {
				return err
			}
		}
		if in.Description != nil {
			if err := change("description", "description", cur.Description, *in.Description, *in.Description); err != nil {
				return err
			}
		}
		if in.Status != nil && *in.Status != cur.Status {
			st := *in.Status
			if !ValidStatus(st) {
				return fmt.Errorf("status must be one of %s", strings.Join(Statuses, ", "))
			}
			if err := change("status", "status", cur.Status, st, st); err != nil {
				return err
			}
			switch {
			case Closed(st):
				// Finished work is no longer anyone's claim.
				set = append(set, "completed_at = now()", "claimed_by = ''", "claimed_at = NULL")
			case st == "in_review":
				// Waiting on a person: the session's part is over.
				set = append(set, "started_at = coalesce(started_at, now())", "completed_at = NULL", "claimed_by = ''", "claimed_at = NULL")
			case st == "in_progress":
				set = append(set, "started_at = coalesce(started_at, now())", "completed_at = NULL")
			default:
				set = append(set, "completed_at = NULL", "claimed_by = ''", "claimed_at = NULL")
			}
		}
		if in.Priority != nil {
			if *in.Priority < 0 || *in.Priority > 4 {
				return errors.New("priority is 0 (none), 1 (urgent), 2 (high), 3 (medium) or 4 (low)")
			}
			if err := change("priority", "priority", PriorityNames[cur.Priority], PriorityNames[*in.Priority], *in.Priority); err != nil {
				return err
			}
		}
		if in.Assignee != nil {
			as := strings.ToLower(strings.TrimSpace(*in.Assignee))
			if err := change("assignee", "assignee", cur.Assignee, as, as); err != nil {
				return err
			}
		}
		if in.Delegate != nil {
			if err := change("delegate", "delegate", strconv.FormatBool(cur.Delegate), strconv.FormatBool(*in.Delegate), *in.Delegate); err != nil {
				return err
			}
		}
		if in.Estimate != nil {
			old, new := "", ""
			if cur.Estimate != nil {
				old = strconv.Itoa(*cur.Estimate)
			}
			var v any
			if *in.Estimate >= 0 {
				new, v = strconv.Itoa(*in.Estimate), *in.Estimate
			}
			if err := change("estimate", "estimate", old, new, v); err != nil {
				return err
			}
		}
		if in.Labels != nil || len(in.AddLabels) > 0 || len(in.RemoveLabels) > 0 || in.syncLabels != nil {
			ls := cur.Labels
			if in.Labels != nil {
				ls = *in.Labels
			}
			ls, err := resolveLabels(ctx, tx, cur.Project, append(append([]string{}, ls...), in.AddLabels...))
			if err != nil {
				return err
			}
			rm, err := resolveLabels(ctx, tx, cur.Project, in.RemoveLabels)
			if err != nil {
				return err
			}
			ls = minusLabels(ls, rm)
			if in.syncLabels != nil {
				sent, err := resolveLabels(ctx, tx, cur.Project, *in.syncLabels)
				if err != nil {
					return err
				}
				var last []string
				if err := tx.QueryRow(ctx, `SELECT synced_labels FROM issues WHERE id = $1`, id).Scan(&last); err != nil {
					return err
				}
				ls = mergeSynced(ls, last, sent)
				set = append(set, "synced_labels = "+arg(sent))
			}
			if err := change("labels", "labels", strings.Join(cur.Labels, ", "), strings.Join(ls, ", "), ls); err != nil {
				return err
			}
		}
		if in.Parent != nil {
			var pid *int64
			np := strings.ToUpper(strings.TrimSpace(*in.Parent))
			if np != "" {
				p, err := s.issueID(ctx, tx, np)
				if err != nil {
					return err
				}
				if p == id {
					return errors.New("an issue cannot be its own parent")
				}
				pid = &p
			}
			if err := change("parent", "parent_id", cur.Parent, np, pid); err != nil {
				return err
			}
		}
		if in.Branch != nil {
			if err := change("branch", "branch", cur.Branch, strings.TrimSpace(*in.Branch), strings.TrimSpace(*in.Branch)); err != nil {
				return err
			}
		}
		if in.Agent != nil {
			ag := strings.ToLower(strings.TrimSpace(*in.Agent))
			if ag != "" {
				var ok bool
				if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM agents WHERE name = $1)`, ag).Scan(&ok); err != nil {
					return err
				}
				if !ok {
					return fmt.Errorf("no registered agent %q", ag)
				}
			}
			if err := change("agent", "agent", cur.Agent, ag, ag); err != nil {
				return err
			}
		}
		if len(set) == 1 {
			return nil
		}
		_, err = tx.Exec(ctx, `UPDATE issues SET `+strings.Join(set, ", ")+` WHERE id = `+arg(id), args...)
		return err
	})
	if err != nil {
		return Issue{}, err
	}
	return s.GetIssue(ctx, key)
}

// Claim marks the issue as being worked on by a session and moves it to In
// Progress. Another session's claim is refused unless force is set.
func (s *Store) Claim(ctx context.Context, key, session, branch string, force bool, a Actor) (Issue, error) {
	session = strings.TrimSpace(session)
	if session == "" {
		session = a.Client
	}
	if session == "" {
		session = a.Email
	}
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		id, err := s.issueID(ctx, tx, key)
		if err != nil {
			return err
		}
		var status, by, assignee string
		if err := tx.QueryRow(ctx, `SELECT status, claimed_by, assignee FROM issues WHERE id = $1 FOR UPDATE`, id).Scan(&status, &by, &assignee); err != nil {
			return err
		}
		if Closed(status) {
			return fmt.Errorf("%s is already %s", strings.ToUpper(key), StatusNames[status])
		}
		if by != "" && by != session && !force {
			return fmt.Errorf("%w by %q; pick another issue, or claim with force if that session is gone", ErrClaimed, by)
		}
		if assignee == "" {
			assignee = a.Email
		}
		if _, err := tx.Exec(ctx, `UPDATE issues SET claimed_by = $2, claimed_at = now(), status = 'in_progress',
				started_at = coalesce(started_at, now()), completed_at = NULL, assignee = $3,
				branch = CASE WHEN $4 <> '' THEN $4 ELSE branch END, updated_at = now() WHERE id = $1`,
			id, session, assignee, strings.TrimSpace(branch)); err != nil {
			return err
		}
		if by != session {
			if err := logActivity(ctx, tx, id, a, "claimed", by, session); err != nil {
				return err
			}
		}
		if status != "in_progress" {
			return logActivity(ctx, tx, id, a, "status", status, "in_progress")
		}
		return nil
	})
	if err != nil {
		return Issue{}, err
	}
	return s.GetIssue(ctx, key)
}

var errNotClaimed = errors.New("not claimed")

// Release drops the claim; status says where the issue goes (default todo).
func (s *Store) Release(ctx context.Context, key, status string, a Actor) (Issue, error) {
	explicit := status != ""
	if !explicit {
		status = "todo"
	}
	if !ValidStatus(status) {
		return Issue{}, fmt.Errorf("status must be one of %s", strings.Join(Statuses, ", "))
	}
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		id, err := s.issueID(ctx, tx, key)
		if err != nil {
			return err
		}
		var by string
		if err := tx.QueryRow(ctx, `SELECT claimed_by FROM issues WHERE id = $1 FOR UPDATE`, id).Scan(&by); err != nil {
			return err
		}
		if by == "" {
			if !explicit {
				return errNotClaimed
			}
			return nil
		}
		if _, err := tx.Exec(ctx, `UPDATE issues SET claimed_by = '', claimed_at = NULL, updated_at = now() WHERE id = $1`, id); err != nil {
			return err
		}
		return logActivity(ctx, tx, id, a, "released", by, "")
	})
	if errors.Is(err, errNotClaimed) {
		// Nobody was working on it: leave it where it is.
		return s.GetIssue(ctx, key)
	}
	if err != nil {
		return Issue{}, err
	}
	return s.UpdateIssue(ctx, key, Patch{Status: &status}, a)
}

// Next is the issue a Claude Code session should take: delegated, Todo,
// unclaimed, nothing open blocking it; urgent first, then backlog order.
func (s *Store) Next(ctx context.Context, project string) (Issue, error) {
	return scanIssue(s.DB.QueryRow(ctx, `SELECT `+issueCols+issueFrom+`
		WHERE p.key = $1 AND i.status = 'todo' AND i.delegate AND i.claimed_by = ''
		  AND NOT EXISTS (SELECT 1 FROM blocks b JOIN issues bi ON bi.id = b.blocker_id
		                  WHERE b.blocked_id = i.id AND bi.status NOT IN ('done','canceled'))
		ORDER BY CASE WHEN i.priority = 0 THEN 5 ELSE i.priority END, i.rank, i.id LIMIT 1`, strings.ToUpper(strings.TrimSpace(project))))
}

// Move re-ranks an issue to sit just before or after another one in the same
// project. Exactly one of before/after is set.
func (s *Store) Move(ctx context.Context, key, before, after string) error {
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		id, err := s.issueID(ctx, tx, key)
		if err != nil {
			return err
		}
		ref, toBefore := after, false
		if before != "" {
			ref, toBefore = before, true
		}
		rid, err := s.issueID(ctx, tx, ref)
		if err != nil {
			return err
		}
		var pid, rpid int64
		var rrank float64
		if err := tx.QueryRow(ctx, `SELECT project_id FROM issues WHERE id = $1`, id).Scan(&pid); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT project_id, rank FROM issues WHERE id = $1`, rid).Scan(&rpid, &rrank); err != nil {
			return err
		}
		if pid != rpid {
			return errors.New("issues are ordered within one project")
		}
		// The neighbour on the other side of the gap, ignoring the moved issue.
		var other *float64
		q := `SELECT max(rank) FROM issues WHERE project_id = $1 AND rank < $2 AND id <> $3`
		if !toBefore {
			q = `SELECT min(rank) FROM issues WHERE project_id = $1 AND rank > $2 AND id <> $3`
		}
		if err := tx.QueryRow(ctx, q, pid, rrank, id).Scan(&other); err != nil {
			return err
		}
		var rank float64
		switch {
		case other != nil:
			rank = (rrank + *other) / 2
		case toBefore:
			rank = rrank - 1
		default:
			rank = rrank + 1
		}
		_, err = tx.Exec(ctx, `UPDATE issues SET rank = $2, updated_at = now() WHERE id = $1`, id, rank)
		return err
	})
}

// ---- comments, activity, links, blocks ----

type Comment struct {
	ID        int64     `json:"id"`
	Author    string    `json:"author"`
	Actor     string    `json:"actor"`
	Client    string    `json:"client,omitempty"`
	Body      string    `json:"body"`
	CreatedAt time.Time `json:"created_at"`
}

func (s *Store) AddComment(ctx context.Context, key, body string, a Actor) (Comment, error) {
	body = strings.TrimSpace(body)
	if body == "" {
		return Comment{}, errors.New("comment is empty")
	}
	c := Comment{Author: a.Email, Actor: a.Kind, Client: a.Client, Body: body}
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		id, err := s.issueID(ctx, tx, key)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE issues SET updated_at = now() WHERE id = $1`, id); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `INSERT INTO comments (issue_id, author, actor, client, body) VALUES ($1, $2, $3, $4, $5)
			RETURNING id, created_at`, id, a.Email, a.Kind, a.Client, body).Scan(&c.ID, &c.CreatedAt)
	})
	return c, err
}

func (s *Store) ListComments(ctx context.Context, issueID int64) ([]Comment, error) {
	rows, err := s.DB.Query(ctx, `SELECT id, author, actor, client, body, created_at FROM comments WHERE issue_id = $1 ORDER BY id`, issueID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Comment])
}

type Activity struct {
	Author    string    `json:"author"`
	Actor     string    `json:"actor"`
	Client    string    `json:"client,omitempty"`
	Field     string    `json:"field"`
	Old       string    `json:"old,omitempty"`
	New       string    `json:"new,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

func (s *Store) ListActivity(ctx context.Context, issueID int64) ([]Activity, error) {
	rows, err := s.DB.Query(ctx, `SELECT author, actor, client, field, old, new, created_at FROM activity WHERE issue_id = $1 ORDER BY id`, issueID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Activity])
}

type Link struct {
	ID        int64     `json:"id"`
	Kind      string    `json:"kind"` // commit | pr | branch | url
	Ref       string    `json:"ref"`
	Title     string    `json:"title,omitempty"`
	Author    string    `json:"author,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

func (s *Store) AddLink(ctx context.Context, key string, l Link, a Actor) error {
	l.Ref = strings.TrimSpace(l.Ref)
	if l.Ref == "" {
		return errors.New("link ref is empty")
	}
	switch l.Kind {
	case "commit", "pr", "branch", "url":
	default:
		return errors.New("link kind is commit, pr, branch or url")
	}
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		id, err := s.issueID(ctx, tx, key)
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `INSERT INTO links (issue_id, kind, ref, title, author) VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT DO NOTHING`, id, l.Kind, l.Ref, strings.TrimSpace(l.Title), a.Email)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		return logActivity(ctx, tx, id, a, "link", "", l.Kind+" "+l.Ref)
	})
}

func (s *Store) ListLinks(ctx context.Context, issueID int64) ([]Link, error) {
	rows, err := s.DB.Query(ctx, `SELECT id, kind, ref, title, author, created_at FROM links WHERE issue_id = $1 ORDER BY id`, issueID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Link])
}

// SetBlock adds (or with remove, deletes) "blocker blocks blocked".
func (s *Store) SetBlock(ctx context.Context, blocker, blocked string, remove bool, a Actor) error {
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		bid, err := s.issueID(ctx, tx, blocker)
		if err != nil {
			return err
		}
		did, err := s.issueID(ctx, tx, blocked)
		if err != nil {
			return err
		}
		if bid == did {
			return errors.New("an issue cannot block itself")
		}
		if remove {
			tag, err := tx.Exec(ctx, `DELETE FROM blocks WHERE blocker_id = $1 AND blocked_id = $2`, bid, did)
			if err != nil || tag.RowsAffected() == 0 {
				return err
			}
			return logActivity(ctx, tx, did, a, "blocked_by", strings.ToUpper(blocker), "")
		}
		var cycle bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM blocks WHERE blocker_id = $1 AND blocked_id = $2)`, did, bid).Scan(&cycle); err != nil {
			return err
		}
		if cycle {
			return fmt.Errorf("%s already blocks %s", strings.ToUpper(blocked), strings.ToUpper(blocker))
		}
		tag, err := tx.Exec(ctx, `INSERT INTO blocks (blocker_id, blocked_id) VALUES ($1, $2) ON CONFLICT DO NOTHING`, bid, did)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		return logActivity(ctx, tx, did, a, "blocked_by", "", strings.ToUpper(blocker))
	})
}

// Blocking lists the open issues this one blocks.
func (s *Store) Blocking(ctx context.Context, issueID int64) ([]string, error) {
	rows, err := s.DB.Query(ctx, `SELECT p.key || '-' || i.number FROM blocks b JOIN issues i ON i.id = b.blocked_id
		JOIN projects p ON p.id = i.project_id WHERE b.blocker_id = $1 ORDER BY i.id`, issueID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// Labels lists every label in use, most used first.
func (s *Store) Labels(ctx context.Context) ([]string, error) {
	rows, err := s.DB.Query(ctx, `SELECT l FROM issues, unnest(labels) l GROUP BY l ORDER BY count(*) DESC, l LIMIT 200`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// Counts for the sidebar: triage size and the caller's open issues.
func (s *Store) Counts(ctx context.Context, email string) (triage, mine int, err error) {
	err = s.DB.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM issues i JOIN projects p ON p.id = i.project_id WHERE i.status = 'triage' AND NOT p.archived),
		(SELECT count(*) FROM issues i JOIN projects p ON p.id = i.project_id WHERE i.assignee = $1 AND i.status NOT IN ('done','canceled','triage') AND NOT p.archived)`,
		email).Scan(&triage, &mine)
	return
}
