package repo

import (
	"context"
	"strings"

	updato "github.com/seeken/selecto-go-updato"
	"github.com/seeken/selecto-go/domain"
	"github.com/seeken/selecto-go/expr"
	"github.com/seeken/selecto-go/query"
	"github.com/seeken/selecto-go/write"
)

// RepoPolicy configures cone-level write ergonomics that extend a domain's
// governed WriteRelationship definitions (such as append-only modes or
// create-time parent bindings).
type RepoPolicy struct {
	Modes        map[string]map[string]bool
	BindOnCreate map[string]map[string]string
	MaxItems     map[string]int
}

// Option customizes a Repo built by Define.
type Option func(*RepoPolicy)

// WithModes restricts a child relationship's allowed cone collection modes
// (for example "append_only" or "full_set").
func WithModes(relationship string, modes ...string) Option {
	return func(p *RepoPolicy) {
		if p.Modes == nil {
			p.Modes = map[string]map[string]bool{}
		}
		set := map[string]bool{}
		for _, m := range modes {
			set[strings.TrimSpace(m)] = true
		}
		p.Modes[relationship] = set
	}
}

// WithBindOnCreate copies a parent field value onto newly created child rows
// (e.g., copying the parent's foreign key or tenant/group reference on insert).
func WithBindOnCreate(relationship string, bindings map[string]string) Option {
	return func(p *RepoPolicy) {
		if p.BindOnCreate == nil {
			p.BindOnCreate = map[string]map[string]string{}
		}
		cp := map[string]string{}
		for k, v := range bindings {
			cp[k] = v
		}
		p.BindOnCreate[relationship] = cp
	}
}

// WithMaxItems caps the resulting number of child items for a relationship.
func WithMaxItems(relationship string, max int) Option {
	return func(p *RepoPolicy) {
		if p.MaxItems == nil {
			p.MaxItems = map[string]int{}
		}
		p.MaxItems[relationship] = max
	}
}

// Repo is a domain-scoped entry point for governed read-only nested queries
// (Rows / Row / FindRow) and editable cones (Cones / FindCone / CreateCone).
type Repo struct {
	domain *domain.Domain
	policy RepoPolicy
}

// Define binds a validated Selecto *domain.Domain to a Repo.
func Define(d *domain.Domain, opts ...Option) *Repo {
	policy := RepoPolicy{}
	for _, opt := range opts {
		opt(&policy)
	}
	return &Repo{domain: d, policy: policy}
}

// Domain returns the underlying Selecto domain.
func (r *Repo) Domain() *domain.Domain { return r.domain }

// Query builds a fluent, immutable query over a Repo bound to a Session.
type Query struct {
	repo        *Repo
	session     *Session
	selected    []string
	selectExprs []expr.Expr
	predicates  []expr.Predicate
	orderBy     []query.Order
	groupBy     []string
	distinct    bool
	limit       *int
	offset      *int
}

// Query starts a new fluent query against r using session.
func (r *Repo) Query(session *Session) *Query {
	return &Query{repo: r, session: session}
}

func (q *Query) clone() *Query {
	cp := *q
	cp.selected = append([]string(nil), q.selected...)
	cp.selectExprs = append([]expr.Expr(nil), q.selectExprs...)
	cp.predicates = append([]expr.Predicate(nil), q.predicates...)
	cp.orderBy = append([]query.Order(nil), q.orderBy...)
	cp.groupBy = append([]string(nil), q.groupBy...)
	if q.limit != nil {
		v := *q.limit
		cp.limit = &v
	}
	if q.offset != nil {
		v := *q.offset
		cp.offset = &v
	}
	return &cp
}

// Select adds apex, rim ("rim.field"), or child ("child.field") paths.
func (q *Query) Select(fields ...string) *Query {
	cp := q.clone()
	cp.selected = append(cp.selected, fields...)
	return cp
}

// SelectExpr adds computed or aggregate Selecto expressions (read-only Rows only).
func (q *Query) SelectExpr(exprs ...expr.Expr) *Query {
	cp := q.clone()
	cp.selectExprs = append(cp.selectExprs, exprs...)
	return cp
}

// Where appends Selecto filter predicates.
func (q *Query) Where(preds ...expr.Predicate) *Query {
	cp := q.clone()
	cp.predicates = append(cp.predicates, preds...)
	return cp
}

// WhereExists adds an EXISTS subquery predicate on a related path.
func (q *Query) WhereExists(path string, cond ...expr.Predicate) *Query {
	return q.Where(expr.Exists(path, cond...))
}

// OrderBy appends an ordering term (direction "asc" or "desc").
func (q *Query) OrderBy(field, direction string) *Query {
	cp := q.clone()
	cp.orderBy = append(cp.orderBy, query.Order{Expr: expr.Field(field), Direction: direction})
	return cp
}

// GroupBy adds GROUP BY fields (allowed on Rows/Row, refused on Cones/FindCone).
// Every other selected or ordering field must be inside an aggregate. Without
// a selection, the grouped fields are selected.
func (q *Query) GroupBy(fields ...string) *Query {
	cp := q.clone()
	cp.groupBy = append(cp.groupBy, fields...)
	return cp
}

// Distinct returns each combination of the selected fields once (allowed on
// Rows/Row, refused on Cones/FindCone). Rows can only be ordered by a selected
// field, and a computed output needs a GroupBy whose fields are all selected.
func (q *Query) Distinct() *Query {
	cp := q.clone()
	cp.distinct = true
	return cp
}

// Limit sets a row limit.
func (q *Query) Limit(n int) *Query {
	cp := q.clone()
	cp.limit = &n
	return cp
}

// Offset sets a row offset.
func (q *Query) Offset(n int) *Query {
	cp := q.clone()
	cp.offset = &n
	return cp
}

// Rows executes a read-only query returning plain nested maps (apex + rims +
// child arrays) with zero cone mutation overhead.
func (q *Query) Rows(ctx context.Context) ([]map[string]any, error) {
	if q.session == nil {
		return nil, NewError(ErrInvalidArgument, "query requires a Session", nil)
	}
	spec, err := buildSpec(q.repo.domain, q, modeRows)
	if err != nil {
		return nil, err
	}
	rows, _, err := loadTree(ctx, q.session, q, spec, modeRows)
	if err != nil {
		return nil, err
	}
	return rows, nil
}

// limitedTo caps the query at n rows and keeps a smaller limit it already has.
func (q *Query) limitedTo(n int) *Query {
	if q.limit != nil && *q.limit < n {
		return q
	}
	return q.Limit(n)
}

// Row executes a read-only query expecting a single nested map.
// Returns ErrRecordNotFound if 0 rows match and ErrMultipleMatches if >1 match.
// With Limit(1) it returns the first match.
func (q *Query) Row(ctx context.Context) (map[string]any, error) {
	rows, err := q.limitedTo(2).Rows(ctx)
	if err != nil {
		return nil, err
	}
	switch len(rows) {
	case 0:
		return nil, NewError(ErrRecordNotFound, "record not found", map[string]any{"domain": q.repo.domain.Name()})
	case 1:
		return rows[0], nil
	default:
		return nil, NewError(ErrMultipleMatches, "query matched multiple rows", map[string]any{"domain": q.repo.domain.Name()})
	}
}

// FindRow fetches a single read-only nested map by primary key.
func (q *Query) FindRow(ctx context.Context, id any) (map[string]any, error) {
	pk := q.repo.domain.Source().PrimaryKey
	return q.Where(expr.Eq(pk, id)).Row(ctx)
}

// Cone is an editable governed graph loaded from a Selecto query, retaining
// its original snapshot, opaque row revisions, and selection boundary.
type Cone struct {
	repo           *Repo
	session        *Session
	spec           *Spec
	id             any
	rowRevision    string
	childRevisions map[string]map[string]string
	original       map[string]any
	// held are the stored values of the root's withheld fields, which writes are
	// compared with and nobody is shown.
	held map[string]any
	data map[string]any
}

// ID returns the cone root's primary key value.
func (c *Cone) ID() any { return c.id }

// RowRevision returns the opaque optimistic-concurrency revision token for the root.
func (c *Cone) RowRevision() string { return c.rowRevision }

// Data returns a deep clone of the cone's nested apex/rim/child map.
func (c *Cone) Data() map[string]any { return deepCloneMap(c.data) }

// Original returns a deep clone of the immutable baseline snapshot.
func (c *Cone) Original() map[string]any { return deepCloneMap(c.original) }

// stored returns a root value that the cone loaded, shown or not.
func (c *Cone) stored(field string) (any, bool) {
	if value, shown := c.original[field]; shown {
		return value, true
	}
	value, held := c.held[field]
	return value, held
}

// UpdatableRelationships returns the sorted names of selected writable child relationships.
func (c *Cone) UpdatableRelationships() []string {
	return append([]string(nil), c.spec.UpdatableRelationships...)
}

// Cones executes a governed query and hydrates editable *Cone handles,
// capturing opaque row revisions for optimistic concurrency.
func (q *Query) Cones(ctx context.Context) ([]*Cone, error) {
	if q.session == nil {
		return nil, NewError(ErrInvalidArgument, "query requires a Session", nil)
	}
	spec, err := buildSpec(q.repo.domain, q, modeCone)
	if err != nil {
		return nil, err
	}
	rows, meta, err := loadTree(ctx, q.session, q, spec, modeCone)
	if err != nil {
		return nil, err
	}
	cones := make([]*Cone, 0, len(rows))
	for i, row := range rows {
		rev := ""
		if i < len(meta.rootRevisions) {
			rev = meta.rootRevisions[i]
		}
		var childRevs map[string]map[string]string
		if i < len(meta.childRevisions) {
			childRevs = meta.childRevisions[i]
		}
		cones = append(cones, &Cone{
			repo:           q.repo,
			session:        q.session,
			spec:           spec,
			id:             row[spec.PrimaryKey],
			rowRevision:    rev,
			held:           spec.heldOf(meta, i),
			childRevisions: childRevs,
			original:       deepCloneMap(row),
			data:           deepCloneMap(row),
		})
	}
	return cones, nil
}

// FindCone fetches a single editable *Cone by primary key.
func (q *Query) FindCone(ctx context.Context, id any) (*Cone, error) {
	pk := q.repo.domain.Source().PrimaryKey
	cones, err := q.Where(expr.Eq(pk, id)).limitedTo(2).Cones(ctx)
	if err != nil {
		return nil, err
	}
	switch len(cones) {
	case 0:
		return nil, NewError(ErrRecordNotFound, "cone not found", map[string]any{"domain": q.repo.domain.Name(), "id": id})
	case 1:
		return cones[0], nil
	default:
		return nil, NewError(ErrMultipleMatches, "query matched multiple cones", map[string]any{"domain": q.repo.domain.Name(), "id": id})
	}
}

// CreateCone inserts a new root row (and any nested child collections) through
// selecto-go-updato under session's tenant/transaction scope, then re-loads it
// as an editable *Cone using reloadFields (or all source fields when empty).
//
// A session with a tenant may write a table that all tenants share
// (writes.scope.shared), but not read it. The cone then holds the stored values of
// the root's reloadFields as the write returned them, and no row revision.
func (r *Repo) CreateCone(ctx context.Context, session *Session, attrs map[string]any, reloadFields ...string) (*Cone, error) {
	if session == nil {
		return nil, NewError(ErrInvalidArgument, "CreateCone requires a Session", nil)
	}
	d := r.domain
	pk := d.Source().PrimaryKey
	clean, err := prepareCreateAttrs(d, &r.policy, attrs)
	if err != nil {
		return nil, err
	}
	if _, err := session.writeEngine(d); err != nil {
		return nil, err
	}
	// What cannot be read back is refused before the row is written.
	q := r.Query(session)
	if len(reloadFields) > 0 {
		q = q.Select(reloadFields...)
	}
	spec, err := buildSpec(d, q, modeCone)
	if err != nil {
		return nil, err
	}
	returning := []string{pk}
	reload := session.reads(d) || !rootOnly(spec)
	if reload {
		if err := session.admitReads(spec, false); err != nil {
			return nil, err
		}
	} else {
		returning = spec.RootFields
	}
	err = session.readsParents(d, func(name string) bool {
		items, many := toMapSlice(clean[name])
		_, one := clean[name].(map[string]any)
		return one || many && len(items) > 0
	})
	if err != nil {
		return nil, err
	}
	limited, err := session.limitCreates(d, []map[string]any{clean})
	if err != nil {
		return nil, err
	}
	engine, err := session.writeEngine(limited)
	if err != nil {
		return nil, err
	}
	client, err := updato.New(engine)
	if err != nil {
		return nil, normalizeWriteError(err)
	}
	op := client.Insert(clean).
		WithContext(session.writeBindings()).
		Returning(returning...).
		ExpectedCardinality(write.ExactlyN(1))

	res, err := op.Execute(ctx)
	if err != nil {
		return nil, normalizeWriteError(err)
	}
	var newID any
	if len(res.Rows) > 0 {
		newID = res.Rows[0][pk]
	}
	if newID == nil {
		newID = clean[pk]
	}
	if newID == nil {
		return nil, NewError(ErrInvalidIdentity, "insert did not return primary key "+pk, map[string]any{"domain": d.Name()})
	}
	if !reload {
		return writtenCone(&Cone{repo: r, session: session, spec: spec, id: newID}, res)
	}
	return q.FindCone(ctx, newID)
}

// rootOnly reports whether a selection holds nothing but fields of the root.
func rootOnly(spec *Spec) bool { return len(spec.Rims)+len(spec.Children) == 0 }

// writtenCone is prev with the root fields that a write returned, for a table that
// the session may write and not read.
func writtenCone(prev *Cone, result write.Result) (*Cone, error) {
	if len(result.Rows) != 1 {
		return nil, NewError(ErrRecordNotFound, "written cone was not returned", map[string]any{"domain": prev.spec.Domain.Name(), "id": prev.id})
	}
	row := make(map[string]any, len(prev.spec.RootFields))
	for _, field := range prev.spec.RootFields {
		row[field] = result.Rows[0][field]
	}
	return &Cone{repo: prev.repo, session: prev.session, spec: prev.spec, id: prev.id, original: deepCloneMap(row), data: row}, nil
}

func prepareCreateAttrs(d *domain.Domain, policy *RepoPolicy, attrs map[string]any) (map[string]any, error) {
	out := map[string]any{}
	hostBound := d.Writes().HostBoundFields
	writeRels := d.Writes().Relationships
	for k, v := range attrs {
		if _, isHB := hostBound[k]; isHB {
			return nil, NewError(ErrHostBoundField, "field "+k+" is host-bound and cannot be supplied by caller", map[string]any{"field": k})
		}
		if rel, isRel := writeRels[k]; isRel && (rel.Writable || rel.Enabled) {
			if items, ok := toMapSlice(v); ok {
				bound := make([]map[string]any, 0, len(items))
				for _, item := range items {
					cp := deepCloneMap(item)
					if rel.Domain != nil {
						for ck := range cp {
							if _, isChildHB := rel.Domain.Writes().HostBoundFields[ck]; isChildHB {
								return nil, NewError(ErrHostBoundField, "child field "+ck+" is host-bound", map[string]any{"relationship": k, "field": ck})
							}
						}
					}
					if binds := policy.BindOnCreate[k]; len(binds) > 0 {
						for childField, parentField := range binds {
							if pv, exists := attrs[parentField]; exists {
								cp[childField] = pv
							}
						}
					}
					bound = append(bound, cp)
				}
				out[k] = bound
				continue
			}
		}
		out[k] = v
	}
	return out, nil
}
