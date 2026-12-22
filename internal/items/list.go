package items

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/aurimasniekis/go-orbit/internal/api"
	"github.com/aurimasniekis/go-orbit/internal/domain"
	"github.com/aurimasniekis/go-orbit/internal/query"
	"github.com/aurimasniekis/go-orbit/internal/store"
)

// Near is a "within radius of a point" filter.
type Near struct {
	Lat, Lng, RadiusM float64
}

// MaxNearRadius bounds the near radius (the distance is an equirectangular
// approximation, accurate to well under 1% at this range).
const MaxNearRadius = 100_000

// ParseNear parses "lat,lng,radius_m".
func ParseNear(s string) (*Near, error) {
	parts := strings.Split(s, ",")
	if len(parts) != 3 {
		return nil, domain.Invalid("near", "must be lat,lng,radius_m, e.g. 54.6872,25.2797,500")
	}
	var v [3]float64
	for i, p := range parts {
		f, err := strconv.ParseFloat(strings.TrimSpace(p), 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, domain.Invalid("near", "must be three numbers: lat,lng,radius_m")
		}
		v[i] = f
	}
	n := &Near{Lat: v[0], Lng: v[1], RadiusM: v[2]}
	if n.Lat < -90 || n.Lat > 90 || n.Lng < -180 || n.Lng > 180 {
		return nil, domain.Invalid("near", "lat must be -90..90 and lng -180..180")
	}
	if n.RadiusM <= 0 || n.RadiusM > MaxNearRadius {
		return nil, domain.Invalid("near", "radius_m must be between 1 and %d", MaxNearRadius)
	}
	return n, nil
}

const metresPerDegree = 111_320.0

// sql returns the radius predicate and the squared-distance expression. The
// longitude difference wraps at the antimeridian (179.9 and -179.9 are
// 0.2 degrees apart), and so does the bounding box.
func (n *Near) sql() (where string, args []any, dist string, distArgs []any) {
	k := metresPerDegree * math.Max(math.Cos(n.Lat*math.Pi/180), 0.01)
	dLat, dLng := n.RadiusM/metresPerDegree, n.RadiusM/k
	dlng := "((i.place_lng - ?) - 360.0 * round((i.place_lng - ?) / 360.0))"
	dist = "((i.place_lat - ?) * (i.place_lat - ?) * ? + " + dlng + " * " + dlng + " * ?)"
	distArgs = []any{n.Lat, n.Lat, metresPerDegree * metresPerDegree, n.Lng, n.Lng, n.Lng, n.Lng, k * k}
	lo, hi := n.Lng-dLng, n.Lng+dLng
	box, boxArgs := "i.place_lng BETWEEN ? AND ?", []any{lo, hi}
	switch {
	case dLng >= 180:
		box, boxArgs = "1", nil
	case lo < -180:
		box, boxArgs = "(i.place_lng >= ? OR i.place_lng <= ?)", []any{lo + 360, hi}
	case hi > 180:
		box, boxArgs = "(i.place_lng >= ? OR i.place_lng <= ?)", []any{lo, hi - 360}
	}
	where = "i.place_lat IS NOT NULL AND i.place_lat BETWEEN ? AND ? AND " + box + " AND " + dist + " <= ?"
	args = append([]any{n.Lat - dLat, n.Lat + dLat}, boxArgs...)
	args = append(args, distArgs...)
	args = append(args, n.RadiusM*n.RadiusM)
	return where, args, dist, distArgs
}

// ListParams select items.
type ListParams struct {
	Filter     string
	ViewFilter string
	// AnyOf, when UseAnyOf is set, keeps only the items that match at least
	// one of these filters (a view folder's All items). A filter that no
	// longer compiles is skipped; with none left nothing matches.
	AnyOf    []string
	UseAnyOf bool
	Q        string
	Near     *Near
	Sort     string
	Cursor   string
	Limit    int
}

// FTSQuery turns free text into an FTS5 query: every word must appear (as a
// prefix); quotes are escaped so user text is never FTS5 syntax.
func FTSQuery(q string) string {
	var terms []string
	for _, w := range strings.Fields(q) {
		w = strings.Trim(w, `"*^():{}[]-+`)
		if w == "" {
			continue
		}
		terms = append(terms, `"`+strings.ReplaceAll(w, `"`, `""`)+`"*`)
		if len(terms) == 16 {
			break
		}
	}
	return strings.Join(terms, " ")
}

type sortSpec struct {
	key      string // canonical sort string, part of the cursor
	expr     string
	args     []any
	desc     bool
	nullable bool
	// join, when set, is joined to items i (with joinArgs); expr may use it.
	join     string
	joinArgs []any
}

// Relevance weights: a match in the title counts ten times a match in the
// notes (bm25 column weights; item_id is unindexed).
const (
	relevanceTitleWeight = 10.0
	relevanceBodyWeight  = 1.0
)

func (s *Service) sortSpec(ctx context.Context, raw string, near *Near, fts string) (sortSpec, error) {
	if raw == "" {
		raw = "created_at:desc"
		switch {
		case fts != "":
			raw = "relevance:desc"
		case near != nil:
			raw = "distance:asc"
		}
	}
	srt, err := query.ParseSort(raw)
	if err != nil {
		return sortSpec{}, domain.Invalid("sort", "%s", err.Error())
	}
	sp := sortSpec{key: srt.String(), desc: srt.Desc}
	switch srt.Field {
	case "created_at", "updated_at", "sort_key":
		sp.expr = "i." + srt.Field
	case "due_at", "start_at":
		sp.expr, sp.nullable = "i."+srt.Field, true
	case "title":
		sp.expr = "lower(i.title)"
	case "relevance":
		if fts == "" {
			return sortSpec{}, domain.Invalid("sort", "relevance needs the q parameter")
		}
		// bm25 is lower for better matches: negate it so desc is most
		// relevant first. It is computed once per match in a joined
		// subquery (a correlated MATCH per row is quadratic: item_id is
		// unindexed). The value is deterministic for an unchanged index, so
		// keyset cursors (score, id) page stably.
		sp.join = "JOIN (SELECT item_id, -bm25(items_fts, 0.0, ?, ?) AS score FROM items_fts WHERE items_fts MATCH ?) f ON f.item_id = i.id"
		sp.joinArgs = []any{relevanceTitleWeight, relevanceBodyWeight, fts}
		sp.expr = "f.score"
	case "distance":
		if near == nil {
			return sortSpec{}, domain.Invalid("sort", "distance needs the near parameter")
		}
		_, _, sp.expr, sp.args = near.sql()
		sp.key = "distance:" + map[bool]string{true: "desc", false: "asc"}[srt.Desc]
	case "label":
		sp.nullable = true
		var typ, values string
		err := s.DB.R.QueryRowContext(ctx, `SELECT type, values_json FROM label_keys WHERE key = ?`, srt.Key).Scan(&typ, &values)
		var known []struct {
			Value string `json:"value"`
		}
		_ = json.Unmarshal([]byte(values), &known)
		switch {
		case err == nil && typ == "enum" && len(known) > 0:
			// Order by the key's value list; unknown values after known ones.
			var b strings.Builder
			b.WriteString("(SELECT CASE l.value")
			for i, k := range known {
				b.WriteString(" WHEN ? THEN " + strconv.Itoa(i))
				sp.args = append(sp.args, k.Value)
			}
			b.WriteString(" ELSE " + strconv.Itoa(len(known)) + " END FROM item_labels l WHERE l.item_id = i.id AND l.key = ?)")
			sp.expr = b.String()
			sp.args = append(sp.args, srt.Key)
		case err == nil && typ == "number":
			sp.expr, sp.args = "(SELECT l.num FROM item_labels l WHERE l.item_id = i.id AND l.key = ?)", []any{srt.Key}
		default:
			sp.expr, sp.args = "(SELECT l.value FROM item_labels l WHERE l.item_id = i.id AND l.key = ?)", []any{srt.Key}
		}
	}
	return sp, nil
}

// cursor is the keyset position after the last returned row.
type cursor struct {
	Sort  string `json:"s"`
	Null  bool   `json:"n,omitempty"`
	Value any    `json:"v,omitempty"`
	ID    string `json:"id"`
}

func encodeCursor(c cursor) string {
	b, _ := json.Marshal(c)
	return api.EncodeCursor(string(b))
}

func decodeCursor(raw, sortKey string) (*cursor, error) {
	s, err := api.DecodeCursor(raw)
	if err != nil || s == "" {
		return nil, err
	}
	var c cursor
	d := json.NewDecoder(bytes.NewReader([]byte(s)))
	d.UseNumber()
	if err := d.Decode(&c); err != nil || c.ID == "" {
		return nil, api.Invalid("invalid cursor", api.Field("cursor", "malformed cursor"))
	}
	if c.Sort != sortKey {
		return nil, api.Invalid("the cursor belongs to a different sort order", api.Field("cursor", "sort changed"))
	}
	switch v := c.Value.(type) {
	case nil, string:
	case json.Number:
		if i, err := v.Int64(); err == nil {
			c.Value = i
		} else if f, err := v.Float64(); err == nil {
			c.Value = f
		} else {
			c.Value = nil
		}
	default:
		c.Value = struct{}{} // objects, arrays, booleans: never produced by encodeCursor
	}
	if c.Value == (struct{}{}) || (c.Value == nil && !c.Null) {
		return nil, api.Invalid("invalid cursor", api.Field("cursor", "malformed cursor"))
	}
	return &c, nil
}

// List returns one page of visible items and the cursor of the next page.
func (s *Service) List(ctx context.Context, p ListParams) ([]Item, string, error) {
	env := query.Env{Now: s.Clock.Now(), Loc: s.Loc}
	env.UserID, _ = domain.Viewer(ctx)
	vis, args := domain.VisibleItems(ctx, "i")
	where := []string{vis}
	for _, src := range []struct{ name, expr string }{{"filter", p.Filter}, {"view", p.ViewFilter}} {
		if src.expr == "" {
			continue
		}
		w, err := query.Compile(src.expr, env)
		if err != nil {
			if src.name == "filter" {
				return nil, "", filterError(err)
			}
			return nil, "", domain.Conflict("the view's filter no longer compiles: %s", err.Error())
		}
		where = append(where, "("+w.SQL+")")
		args = append(args, w.Args...)
	}
	if p.UseAnyOf {
		var ors []string
		for _, f := range p.AnyOf {
			w, err := query.Compile(f, env)
			if err != nil {
				continue // it was valid when saved; a view that no longer compiles shows nothing either
			}
			ors = append(ors, "("+w.SQL+")")
			args = append(args, w.Args...)
		}
		if len(ors) == 0 {
			return []Item{}, "", nil
		}
		where = append(where, "("+strings.Join(ors, " OR ")+")")
	}
	fts := FTSQuery(p.Q)
	sp, err := s.sortSpec(ctx, p.Sort, p.Near, fts)
	if err != nil {
		return nil, "", err
	}
	if fts != "" && sp.join == "" { // the relevance join already restricts to matches
		where = append(where, "i.id IN (SELECT item_id FROM items_fts WHERE items_fts MATCH ?)")
		args = append(args, fts)
	}
	if p.Near != nil {
		w, a, _, _ := p.Near.sql()
		where = append(where, w)
		args = append(args, a...)
	}
	cur, err := decodeCursor(p.Cursor, sp.key)
	if err != nil {
		return nil, "", err
	}
	cmp, idCmp := ">", ">"
	if sp.desc {
		cmp, idCmp = "<", "<"
	}
	if cur != nil {
		e := "(" + sp.expr + ")"
		if cur.Null {
			where = append(where, "("+e+" IS NULL AND i.id "+idCmp+" ?)")
			args = append(args, sp.args...)
			args = append(args, cur.ID)
		} else {
			// Non-null values sort before nulls in both directions.
			where = append(where, "("+e+" IS NULL OR "+e+" "+cmp+" ? OR ("+e+" = ? AND i.id "+idCmp+" ?))")
			args = append(args, sp.args...)
			args = append(args, sp.args...)
			args = append(args, cur.Value)
			args = append(args, sp.args...)
			args = append(args, cur.Value, cur.ID)
		}
	}
	dir := "ASC"
	if sp.desc {
		dir = "DESC"
	}
	limit := p.Limit
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	// Nulls sort last; a key that is never null needs no such term, and
	// without it SQLite can walk an index (created_at, updated_at) and stop
	// after one page instead of testing and sorting every row.
	nulls := ""
	if sp.nullable {
		nulls = "(sort_value IS NULL), "
	}
	sqlText := `SELECT ` + cols + `, (` + sp.expr + `) AS sort_value FROM items i ` + sp.join + ` WHERE ` + strings.Join(where, " AND ") +
		` ORDER BY ` + nulls + `sort_value ` + dir + `, i.id ` + dir + ` LIMIT ?`
	all := append(append(append([]any{}, sp.args...), sp.joinArgs...), args...)
	all = append(all, limit+1)
	type row struct {
		it Item
		sv any
	}
	rows, err := store.Query(ctx, s.DB.R, func(sc store.Scanner) (row, error) {
		var r row
		it, err := scanItem(sc, &r.sv)
		r.it = it
		return r, err
	}, sqlText, all...)
	if err != nil {
		return nil, "", fmt.Errorf("list items: %w", err)
	}
	next := ""
	if len(rows) > limit {
		rows = rows[:limit]
		last := rows[len(rows)-1]
		c := cursor{Sort: sp.key, ID: last.it.ID}
		if last.sv == nil {
			c.Null = true
		} else {
			c.Value = last.sv
		}
		next = encodeCursor(c)
	}
	out := make([]Item, len(rows))
	ptrs := make([]*Item, len(rows))
	for i := range rows {
		out[i] = rows[i].it
		ptrs[i] = &out[i]
	}
	if err := s.withAttachments(ctx, ptrs); err != nil {
		return nil, "", err
	}
	return out, next, nil
}

func filterError(err error) error {
	var qe *query.Error
	if errors.As(err, &qe) {
		return api.Errorf(http.StatusUnprocessableEntity, "invalid_filter", "filter: "+qe.Message).
			WithFields(api.Field("filter", qe.Message)).WithPosition(qe.Position)
	}
	return err
}
