package repo

import (
	"context"
	"sort"

	updato "github.com/seeken/selecto-go-updato"
	"github.com/seeken/selecto-go/expr"
	"github.com/seeken/selecto-go/write"
)

// Plan is a compiled, governed cone update ready for dry-run Preview or atomic
// Execute. Child-only plans use updato's ReferenceOnly Anchor root so the
// parent row is locked and revision-checked without issuing an UPDATE.
type Plan struct {
	cone      *Cone
	diff      *DiffResult
	op        *updato.Operation
	useAnchor bool
	checks    []relatedCheck
}

// Diff returns the underlying pure DiffResult.
func (p *Plan) Diff() *DiffResult { return p.diff }

// IsNoOp reports whether the proposed document produced zero mutations.
func (p *Plan) IsNoOp() bool { return p.diff == nil || p.diff.NoOp }

// UsesAnchor reports whether the plan anchors the root row without updating it.
func (p *Plan) UsesAnchor() bool { return p.useAnchor }

// PrepareUpdate validates and compiles a cone update into an executable Plan
// without issuing any database write.
func (c *Cone) PrepareUpdate(ctx context.Context, proposed map[string]any, opts UpdateOptions) (*Plan, error) {
	diff, err := Diff(c, proposed, opts)
	if err != nil {
		return nil, err
	}
	if diff.NoOp {
		return &Plan{cone: c, diff: diff}, nil
	}

	if _, err := c.session.writeEngine(c.spec.Domain); err != nil {
		return nil, err
	}
	limited, err := c.limitChanges(ctx, diff)
	if err != nil {
		return nil, err
	}
	engine, err := c.session.writeEngine(limited.domain)
	if err != nil {
		return nil, err
	}
	for _, check := range limited.checks {
		if engine, err = check.limit(c, engine); err != nil {
			return nil, err
		}
	}
	client, err := updato.New(engine)
	if err != nil {
		return nil, normalizeWriteError(err)
	}

	values := map[string]any{}
	for k, v := range diff.RootSet {
		values[k] = v
	}
	relNames := make([]string, 0, len(diff.Children))
	for name := range diff.Children {
		relNames = append(relNames, name)
	}
	sort.Strings(relNames)
	for _, name := range relNames {
		d := diff.Children[name]
		deltaMap := map[string]any{}
		if len(d.Creates) > 0 {
			deltaMap["create"] = d.Creates
		}
		if len(d.Updates) > 0 {
			deltaMap["update"] = d.Updates
		}
		if len(d.Deletes) > 0 {
			deltaMap["delete"] = d.Deletes
		}
		values[name] = deltaMap
	}

	pk := c.spec.PrimaryKey
	useAnchor := len(diff.RootSet) == 0 && len(diff.Children) > 0

	var op updato.Operation
	if useAnchor {
		op = client.Anchor(values)
	} else {
		op = client.Update(values).
			ExpectedCardinality(write.ExactlyN(1))
	}
	op = op.Where(append(limited.root, expr.Eq(pk, c.id))...).WithContext(c.session.writeBindings())

	if !c.session.reads(c.spec.Domain) {
		op = op.Returning(c.spec.RootFields...)
	}

	revToken := opts.IfMatch
	if revToken == "" {
		revToken = c.rowRevision
	}
	if revToken != "" {
		op = op.WithRowRevision(revToken)
	} else if !c.session.reads(c.spec.Domain) && c.spec.Domain.Writes().RowRevision != nil {
		// The session could not read the revision that other cones carry.
		return nil, NewError(ErrRowRevisionRequired, "the session may not read "+c.spec.Domain.Name()+", so its cone has no row revision: pass IfMatch", map[string]any{"domain": c.spec.Domain.Name()})
	}

	if _, err := op.CompilePortable(ctx); err != nil {
		return nil, normalizeWriteError(err)
	}

	return &Plan{
		cone:      c,
		diff:      diff,
		op:        &op,
		useAnchor: useAnchor,
		checks:    limited.checks,
	}, nil
}

// Preview compiles and previews the SQL statements without mutating the database.
func (p *Plan) Preview(ctx context.Context) (write.Preview, error) {
	if p.IsNoOp() || p.op == nil {
		return write.Preview{
			Statements: []write.Statement{},
			Metadata: map[string]any{
				"no_op":    true,
				"relation": p.cone.spec.Domain.Source().SourceTable,
			},
		}, nil
	}
	preview, err := p.op.Preview(ctx)
	if err != nil {
		return write.Preview{}, normalizeWriteError(err)
	}
	return preview, nil
}

// Execute runs the compiled plan atomically and reloads the refreshed *Cone
// with updated row revisions.
func (p *Plan) Execute(ctx context.Context) (*Cone, error) {
	if p.IsNoOp() || p.op == nil {
		return p.cone, nil
	}
	// The statements that write the children decide, but this names the child.
	if len(p.checks) > 0 {
		engine, err := p.cone.session.readEngine(p.cone.spec.Domain, false)
		if err != nil {
			return nil, err
		}
		for _, check := range p.checks {
			if err := check.match(ctx, p.cone, engine); err != nil {
				return nil, err
			}
		}
	}
	result, err := p.op.Execute(ctx)
	if err != nil {
		return nil, normalizeWriteError(err)
	}
	if !p.cone.session.reads(p.cone.spec.Domain) {
		return writtenCone(p.cone, result)
	}
	return reloadCone(ctx, p.cone)
}

// Update prepares and executes a cone update in one step, returning the
// refreshed *Cone (with updated row revision).
func (c *Cone) Update(ctx context.Context, proposed map[string]any, opts UpdateOptions) (*Cone, error) {
	plan, err := c.PrepareUpdate(ctx, proposed, opts)
	if err != nil {
		return nil, err
	}
	return plan.Execute(ctx)
}

func reloadCone(ctx context.Context, prev *Cone) (*Cone, error) {
	pk := prev.spec.PrimaryKey
	q := &Query{
		repo:       prev.repo,
		session:    prev.session,
		predicates: []expr.Predicate{expr.Eq(pk, prev.id)},
	}
	rows, meta, err := loadTree(ctx, prev.session, q, prev.spec, modeCone)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, NewError(ErrRecordNotFound, "updated cone could not be reloaded", map[string]any{"domain": prev.spec.Domain.Name(), "id": prev.id})
	}
	rev := ""
	if len(meta.rootRevisions) > 0 {
		rev = meta.rootRevisions[0]
	}
	var childRevs map[string]map[string]string
	if len(meta.childRevisions) > 0 {
		childRevs = meta.childRevisions[0]
	}
	return &Cone{
		repo:           prev.repo,
		session:        prev.session,
		spec:           prev.spec,
		id:             rows[0][pk],
		rowRevision:    rev,
		held:           prev.spec.heldOf(meta, 0),
		childRevisions: childRevs,
		original:       deepCloneMap(rows[0]),
		data:           deepCloneMap(rows[0]),
	}, nil
}
