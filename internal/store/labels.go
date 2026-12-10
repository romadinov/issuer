package store

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"
)

// Tags are called labels in the data model and the API.

type querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// resolveLabels cleans tags and rewrites renamed or merged ones to their
// current name in the project.
func resolveLabels(ctx context.Context, q querier, projectKey string, in []string) ([]string, error) {
	ls := cleanLabels(in)
	if len(ls) == 0 {
		return ls, nil
	}
	rows, err := q.Query(ctx, `SELECT a.alias, a.name FROM label_aliases a JOIN projects p ON p.id = a.project_id
		WHERE p.key = $1 AND a.alias = ANY($2)`, strings.ToUpper(projectKey), ls)
	if err != nil {
		return nil, err
	}
	alias := map[string]string{}
	for rows.Next() {
		var a, n string
		if err := rows.Scan(&a, &n); err != nil {
			rows.Close()
			return nil, err
		}
		alias[a] = n
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(alias) == 0 {
		return ls, nil
	}
	out := make([]string, len(ls))
	for i, l := range ls {
		if n, ok := alias[l]; ok {
			l = n
		}
		out[i] = l
	}
	return cleanLabels(out), nil
}

func minusLabels(ls, drop []string) []string {
	out := []string{}
	for _, l := range ls {
		if !contains(drop, l) {
			out = append(out, l)
		}
	}
	return out
}

// mergeSynced is the tag set after a sync: the agent's tags now, plus
// whatever people added, minus the tags the agent sent last time and has
// dropped since.
func mergeSynced(cur, lastSynced, sent []string) []string {
	dropped := minusLabels(lastSynced, sent)
	return cleanLabels(append(minusLabels(cur, dropped), sent...))
}

type LabelInfo struct {
	Name    string   `json:"name"`
	Color   string   `json:"color,omitempty"`
	Open    int      `json:"open"`
	Total   int      `json:"total"`
	Aliases []string `json:"aliases,omitempty"`
}

// ListLabels returns a project's tags (every unarchived project's when
// project is empty) with open and total issue counts, most used first.
func (s *Store) ListLabels(ctx context.Context, project string) ([]LabelInfo, error) {
	project = strings.ToUpper(strings.TrimSpace(project))
	rows, err := s.DB.Query(ctx, `
		WITH used AS (
			SELECT l AS name, count(*) FILTER (WHERE i.status NOT IN ('done','canceled')) AS open, count(*) AS total
			FROM issues i JOIN projects p ON p.id = i.project_id, unnest(i.labels) l
			WHERE ($1 = '' AND NOT p.archived) OR p.key = $1
			GROUP BY l),
		meta AS (
			SELECT pl.name, max(pl.color) AS color FROM project_labels pl JOIN projects p ON p.id = pl.project_id
			WHERE (($1 = '' AND NOT p.archived) OR p.key = $1) AND pl.color <> '' GROUP BY pl.name),
		al AS (
			SELECT a.name, array_agg(a.alias ORDER BY a.alias) AS aliases FROM label_aliases a JOIN projects p ON p.id = a.project_id
			WHERE p.key = $1 GROUP BY a.name)
		SELECT coalesce(u.name, m.name), coalesce(m.color, ''), coalesce(u.open, 0), coalesce(u.total, 0), coalesce(al.aliases, '{}')
		FROM used u FULL JOIN meta m ON m.name = u.name LEFT JOIN al ON al.name = coalesce(u.name, m.name)
		ORDER BY 3 DESC, 4 DESC, 1 LIMIT 500`, project)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (LabelInfo, error) {
		var l LabelInfo
		return l, r.Scan(&l.Name, &l.Color, &l.Open, &l.Total, &l.Aliases)
	})
}

// LabelColors maps "KEY/name" to a colour for every coloured tag.
func (s *Store) LabelColors(ctx context.Context) (map[string]string, error) {
	rows, err := s.DB.Query(ctx, `SELECT p.key || '/' || pl.name, pl.color FROM project_labels pl JOIN projects p ON p.id = pl.project_id WHERE pl.color <> ''`)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for rows.Next() {
		var k, c string
		if err := rows.Scan(&k, &c); err != nil {
			rows.Close()
			return nil, err
		}
		out[k] = c
	}
	rows.Close()
	return out, rows.Err()
}

var colorRe = regexp.MustCompile(`^#[0-9a-f]{6}$`)

// SetLabelColor sets a tag's colour in a project ("" clears it).
func (s *Store) SetLabelColor(ctx context.Context, project, name, color string) error {
	p, err := s.GetProject(ctx, project)
	if err != nil {
		return err
	}
	ls := cleanLabels([]string{name})
	if len(ls) == 0 {
		return errors.New("tag name is required")
	}
	color = strings.ToLower(strings.TrimSpace(color))
	if color != "" && !colorRe.MatchString(color) {
		return errors.New("colour is #rrggbb, like #c4314b, or empty")
	}
	_, err = s.DB.Exec(ctx, `INSERT INTO project_labels (project_id, name, color) VALUES ($1, $2, $3)
		ON CONFLICT (project_id, name) DO UPDATE SET color = EXCLUDED.color`, p.ID, ls[0], color)
	return err
}

// RenameLabel renames a tag across a project's issues; when the new name is
// already in use the two merge. The old name becomes an alias of the new
// one, so syncs still sending it land on the new name. With to empty the
// tag is removed from every issue instead (and no alias is kept, so it can
// be used again). Returns the number of issues changed.
func (s *Store) RenameLabel(ctx context.Context, project, from, to string, a Actor) (int, error) {
	p, err := s.GetProject(ctx, project)
	if err != nil {
		return 0, err
	}
	fs := cleanLabels([]string{from})
	if len(fs) == 0 {
		return 0, errors.New("the tag to rename is required")
	}
	from = fs[0]
	if ts := cleanLabels([]string{to}); len(ts) > 0 {
		to = ts[0]
	} else {
		to = ""
	}
	if from == to {
		return 0, nil
	}
	n := 0
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		// A rename onto a name that is itself an alias goes to its target.
		if to != "" {
			var t string
			if err := tx.QueryRow(ctx, `SELECT name FROM label_aliases WHERE project_id = $1 AND alias = $2`, p.ID, to).Scan(&t); err == nil {
				to = t
			} else if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		rows, err := tx.Query(ctx, `SELECT id, labels, synced_labels FROM issues WHERE project_id = $1 AND (labels @> ARRAY[$2]::text[] OR synced_labels @> ARRAY[$2]::text[]) FOR UPDATE`, p.ID, from)
		if err != nil {
			return err
		}
		type row struct {
			id         int64
			ls, synced []string
		}
		var rs []row
		for rows.Next() {
			var r row
			if err := rows.Scan(&r.id, &r.ls, &r.synced); err != nil {
				rows.Close()
				return err
			}
			rs = append(rs, r)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		swap := func(ls []string) []string {
			out := []string{}
			for _, l := range ls {
				if l == from {
					if to == "" {
						continue
					}
					l = to
				}
				out = append(out, l)
			}
			return cleanLabels(out)
		}
		for _, r := range rs {
			nl := swap(r.ls)
			if _, err := tx.Exec(ctx, `UPDATE issues SET labels = $2, synced_labels = $3, updated_at = now() WHERE id = $1`, r.id, nl, swap(r.synced)); err != nil {
				return err
			}
			if strings.Join(nl, ",") != strings.Join(r.ls, ",") {
				n++
				if err := logActivity(ctx, tx, r.id, a, "labels", strings.Join(r.ls, ", "), strings.Join(nl, ", ")); err != nil {
					return err
				}
			}
		}
		if to == "" {
			_, err := tx.Exec(ctx, `DELETE FROM project_labels WHERE project_id = $1 AND name = $2`, p.ID, from)
			if err != nil {
				return err
			}
			_, err = tx.Exec(ctx, `DELETE FROM label_aliases WHERE project_id = $1 AND name = $2`, p.ID, from)
			return err
		}
		// The colour moves with the tag unless the target has its own.
		if _, err := tx.Exec(ctx, `INSERT INTO project_labels (project_id, name, color)
			SELECT project_id, $3, color FROM project_labels WHERE project_id = $1 AND name = $2 AND color <> ''
			ON CONFLICT (project_id, name) DO UPDATE SET color = CASE WHEN project_labels.color = '' THEN EXCLUDED.color ELSE project_labels.color END`,
			p.ID, from, to); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM project_labels WHERE project_id = $1 AND name = $2`, p.ID, from); err != nil {
			return err
		}
		// from -> to; aliases of from follow; to is a real name again.
		if _, err := tx.Exec(ctx, `UPDATE label_aliases SET name = $3 WHERE project_id = $1 AND name = $2`, p.ID, from, to); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM label_aliases WHERE project_id = $1 AND alias = $2`, p.ID, to); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO label_aliases (project_id, alias, name) VALUES ($1, $2, $3)
			ON CONFLICT (project_id, alias) DO UPDATE SET name = EXCLUDED.name`, p.ID, from, to)
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("rename tag: %w", err)
	}
	return n, nil
}
