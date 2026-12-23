package repo

import (
	"context"
	"slices"
	"strings"

	selecto "github.com/seeken/selecto-go"
	"github.com/seeken/selecto-go/domain"
	"github.com/seeken/selecto-go/expr"
	"github.com/seeken/selecto-go/fault"
)

// relatedChild is a child relationship with the conditions that its association
// puts on the rows written through it.
type relatedChild struct {
	name     string
	parent   *domain.Domain
	child    *domain.Domain
	childKey string
	fixed    []expr.Predicate
	// compared are the conditions and the scope keys, which compare a field of
	// the parent with one of the child.
	compared []domain.JoinCondition
	// required are the child's fields among those conditions.
	required []string
	// undeclared are the fields among them that the child domain does not declare.
	undeclared []string
	through    *domain.AssociationThrough
	relatedKey string
	// tenant is the child's tenant field where the parent's tenant is required of it.
	tenant string
}

// tenantPair names the tenant columns of a parent and its children. The core's
// join compares them although the association names no scope keys.
type tenantPair struct{ parent, child string }

func tenantPairOf(parent, child *domain.Domain, assoc domain.Association) tenantPair {
	pair := tenantPair{parent: parent.Source().TenantField, child: child.Source().TenantField}
	if pair.child == "" {
		pair.child = parent.Schemas()[assoc.Queryable].TenantField
	}
	// A parent with a second tenant column for its writes pairs by name.
	if scope := parent.Writes().Scope.Tenant.FieldID(); scope != "" && (pair.parent == "" || pair.child == scope) {
		pair.parent = scope
	}
	if pair.parent == "" || pair.child == "" {
		return tenantPair{}
	}
	return pair
}

// relatedChildOf describes a relationship for writes. The session's own tenant
// limits parents and children alike, so only an unscoped one compares theirs.
func (s *Session) relatedChildOf(parent *domain.Domain, name string, rel domain.WriteRelationship) relatedChild {
	assoc := parent.Source().Associations[name]
	r := relatedChild{name: name, parent: parent, child: rel.Domain, childKey: rel.ChildKey, through: assoc.Through, relatedKey: assoc.RelatedKey}
	if r.childKey == "" {
		r.childKey = rel.ForeignKey
	}
	columns := r.child.Source().Columns
	declares := func(field string) bool {
		if _, ok := columns[field]; ok {
			return true
		}
		r.undeclared = append(r.undeclared, field)
		return false
	}
	where := map[string]any{}
	for _, field := range sortedNames(assoc.Where) {
		if declares(field) {
			where[field] = assoc.Where[field]
			r.required = append(r.required, field)
		}
	}
	r.fixed, _ = fixedConditions(r.child, where)
	conditions := slices.Clone(assoc.Conditions)
	if assoc.Through == nil && assoc.SourceScopeKey != "" && assoc.TargetScopeKey != "" {
		conditions = append(conditions, domain.JoinCondition{Left: assoc.SourceScopeKey, Op: "eq", Right: assoc.TargetScopeKey})
	}
	if pair := tenantPairOf(parent, rel.Domain, assoc); s.unscoped && pair.parent != "" {
		if equal := (domain.JoinCondition{Left: pair.parent, Op: "eq", Right: pair.child}); !slices.Contains(conditions, equal) {
			conditions = append(conditions, equal)
		}
		r.tenant = pair.child
	}
	for _, condition := range conditions {
		if declares(condition.Right) {
			r.compared = append(r.compared, condition)
			r.required = append(r.required, condition.Right)
		}
	}
	return r
}

// limited reports whether the association limits its children beyond their key.
func (r relatedChild) limited() bool {
	return len(r.fixed)+len(r.compared) > 0 || r.queried()
}

// queried reports whether only a query on the parent tells which children the
// association joins.
func (r relatedChild) queried() bool { return r.through != nil || len(r.undeclared) > 0 }

// comparesParent reports whether the parent's row decides which children belong to it.
func (r relatedChild) comparesParent() bool { return len(r.compared) > 0 || r.queried() }

// admitCreates refuses new children that cannot be shown to satisfy the association.
func (r relatedChild) admitCreates(rows []map[string]any) error {
	if len(rows) == 0 {
		return nil
	}
	if r.through != nil {
		return NewError(fault.ErrQueryRuleViolation, "a new child has no row in "+r.through.Table+", the join table of "+r.name, map[string]any{"relationship": r.name})
	}
	if len(r.undeclared) > 0 {
		return NewError(ErrMissingRequiredField, "a new child in "+r.name+" needs "+r.undeclared[0]+", which its domain does not declare", map[string]any{"relationship": r.name, "field": r.undeclared[0]})
	}
	hostBound := r.child.Writes().HostBoundFields
	for _, field := range r.required {
		if _, bound := hostBound[field]; bound || field == r.childKey || field == tenantFieldFor(r.child) && field != r.tenant {
			continue
		}
		for _, row := range rows {
			if _, supplied := row[field]; !supplied {
				return NewError(ErrMissingRequiredField, "a new child in "+r.name+" needs "+field+", which the association compares", map[string]any{"relationship": r.name, "field": field})
			}
		}
	}
	return nil
}

// limit returns the child domain with the association's conditions as required
// predicates, so that every match and every stored row satisfies them. value
// gives the parent's value of a field.
func (r relatedChild) limit(child *domain.Domain, creates bool, value func(field string) (any, error)) (*domain.Domain, error) {
	predicates := slices.Clone(r.fixed)
	for _, condition := range r.compared {
		left, err := value(condition.Left)
		if err != nil {
			return nil, err
		}
		if left == nil && !condition.Open {
			code := fault.ErrCardinalityMismatch
			if creates {
				code = fault.ErrQueryRuleViolation
			}
			return nil, NewError(code, r.name+" relates no child to a parent without a value of "+condition.Left, map[string]any{"relationship": r.name, "field": condition.Left})
		}
		predicates = append(predicates, comparedWith(condition, left))
	}
	return requiring(child, predicates)
}

// comparedWith is a condition on the child for a parent whose value is left.
func comparedWith(condition domain.JoinCondition, left any) expr.Predicate {
	right := condition.Right
	var predicate expr.Predicate
	switch condition.Op {
	case "eq":
		return expr.Eq(right, left)
	case "ne":
		return expr.Not(expr.Eq(right, left))
	case "lt":
		predicate = expr.GT(right, left)
	case "lte":
		predicate = expr.GTE(right, left)
	case "gt":
		predicate = expr.LT(right, left)
	default:
		predicate = expr.LTE(right, left)
	}
	if !condition.Open {
		return predicate
	}
	if left == nil {
		return expr.IsNull(right)
	}
	return expr.Or(expr.IsNull(right), predicate)
}

// withChildren returns d with the child domains given in its relationships.
func withChildren(d *domain.Domain, children map[string]*domain.Domain) (*domain.Domain, error) {
	if len(children) == 0 {
		return d, nil
	}
	declaration := d.Declaration()
	for name, child := range children {
		rel := declaration.Writes.Relationships[name]
		rel.Domain = child
		declaration.Writes.Relationships[name] = rel
	}
	return declaration.Load(domain.Options{})
}

// hasValues are the conditions for a parent to have one of the values given for
// each field.
func hasValues(values map[string][]any) []expr.Predicate {
	var predicates []expr.Predicate
	for _, field := range sortedNames(values) {
		alternatives := make([]expr.Predicate, 0, len(values[field]))
		for _, value := range values[field] {
			if value == nil {
				alternatives = append(alternatives, expr.IsNull(field))
			} else {
				alternatives = append(alternatives, expr.Eq(field, value))
			}
		}
		if len(alternatives) == 1 {
			predicates = append(predicates, alternatives[0])
		} else {
			predicates = append(predicates, expr.Or(alternatives...))
		}
	}
	return predicates
}

// requiring returns d with the predicates required of every matched and stored row.
func requiring(d *domain.Domain, predicates []expr.Predicate) (*domain.Domain, error) {
	if len(predicates) == 0 {
		return d, nil
	}
	return d.WithRequiredPredicate(expr.And(predicates...))
}

// limitCreates returns d for an insert of rows with their nested children, each
// collection limited by its association.
func (s *Session) limitCreates(d *domain.Domain, rows []map[string]any) (*domain.Domain, error) {
	children := map[string]*domain.Domain{}
	compared := map[string][]any{}
	relationships := d.Writes().Relationships
	for _, name := range sortedNames(relationships) {
		rel := relationships[name]
		if rel.Domain == nil {
			continue
		}
		var items []map[string]any
		for _, row := range rows {
			if item, one := row[name].(map[string]any); one {
				items = append(items, item)
			} else if many, ok := toMapSlice(row[name]); ok {
				items = append(items, many...)
			}
		}
		if len(items) == 0 {
			continue
		}
		child, err := s.limitCreates(rel.Domain, items)
		if err != nil {
			return nil, err
		}
		if related := s.relatedChildOf(d, name, rel); related.limited() {
			if err := related.admitCreates(items); err != nil {
				return nil, err
			}
			child, err = related.limit(child, true, func(field string) (any, error) {
				if s.limitsBy(d, field) {
					return s.tenant, nil
				}
				value, err := s.createdValue(d, name, field, rows)
				if err == nil {
					compared[field] = []any{value}
				}
				return value, err
			})
			if err != nil {
				return nil, err
			}
		}
		if child != rel.Domain {
			children[name] = child
		}
	}
	limited, err := withChildren(d, children)
	if err != nil {
		return nil, err
	}
	return requiring(limited, hasValues(compared))
}

// limitsBy reports whether field holds the tenant that every row of d belongs to
// in this session.
func (s *Session) limitsBy(d *domain.Domain, field string) bool {
	return !s.unscoped && field == tenantFieldFor(d)
}

// createdValue is the value of a field that new parents have in common.
func (s *Session) createdValue(d *domain.Domain, relationship, field string, rows []map[string]any) (any, error) {
	details := map[string]any{"relationship": relationship, "field": field}
	for index, row := range rows {
		value, supplied := row[field]
		if !supplied {
			return nil, NewError(ErrMissingRequiredField, "new children in "+relationship+" need "+field+" of their parent, which the association compares", details)
		}
		if index > 0 && !valuesEqual(value, rows[0][field]) {
			return nil, NewError(ErrInvalidArgument, "the parents of new children in "+relationship+" have different values of "+field+": create them separately", details)
		}
	}
	return rows[0][field], nil
}

// readsParents refuses children whose association compares them with a parent
// that the session may not read.
func (s *Session) readsParents(d *domain.Domain, written func(name string) bool) error {
	if s.reads(d) {
		return nil
	}
	relationships := d.Writes().Relationships
	for _, name := range sortedNames(relationships) {
		rel := relationships[name]
		if rel.Domain != nil && written(name) && s.relatedChildOf(d, name, rel).comparesParent() {
			return missingTenantColumn(d, false)
		}
	}
	return nil
}

// relatedCheck holds changed children that only a query on the parent relates to it.
type relatedCheck struct {
	child *ChildSpec
	ids   []any
	// rejoined: the same update writes the join table too, perhaps before the
	// children, so only the rows before the update tell which children it may write.
	rejoined bool
}

// limitedChanges is how the associations of the written children limit an update.
type limitedChanges struct {
	// domain is the cone's domain with each written collection limited.
	domain *domain.Domain
	// root are the values that the parent must still have, because its children
	// were compared with them.
	root   []expr.Predicate
	checks []relatedCheck
}

func (c *Cone) limitChanges(ctx context.Context, diff *DiffResult) (*limitedChanges, error) {
	d := c.spec.Domain
	related := map[string]relatedChild{}
	var fields []string
	for _, name := range sortedNames(diff.Children) {
		r := c.session.relatedChildOf(d, name, c.spec.Children[name].RelSpec)
		if !r.limited() {
			continue
		}
		if err := r.admitCreates(diff.Children[name].Creates); err != nil {
			return nil, err
		}
		related[name] = r
		for _, condition := range r.compared {
			if !c.session.limitsBy(d, condition.Left) && !slices.Contains(fields, condition.Left) {
				fields = append(fields, condition.Left)
			}
		}
	}
	if err := c.session.readsParents(d, func(name string) bool { _, written := diff.Children[name]; return written }); err != nil {
		return nil, err
	}
	stored, err := c.storedValues(ctx, fields)
	if err != nil {
		return nil, err
	}
	before, after := make(map[string][]any, len(fields)), make(map[string][]any, len(fields))
	for _, field := range fields {
		before[field], after[field] = []any{stored[field]}, []any{stored[field]}
		if changed, ok := diff.RootSet[field]; ok {
			stored[field] = changed
			after[field] = append(after[field], changed)
		}
	}

	children := map[string]*domain.Domain{}
	limited := &limitedChanges{root: hasValues(before)}
	for _, name := range sortedNames(related) {
		r, cs, delta := related[name], c.spec.Children[name], diff.Children[name]
		child, err := r.limit(r.child, len(delta.Creates) > 0, func(field string) (any, error) {
			if c.session.limitsBy(d, field) {
				return c.session.tenant, nil
			}
			return stored[field], nil
		})
		if err != nil {
			return nil, err
		}
		if child != r.child {
			children[name] = child
		}
		if !r.queried() {
			continue
		}
		if err := r.keepsKeys(d, diff.RootSet, delta.Updates); err != nil {
			return nil, err
		}
		check := relatedCheck{child: cs}
		for _, row := range slices.Concat(delta.Updates, delta.Deletes) {
			check.ids = append(check.ids, row[cs.Spec.PrimaryKey])
		}
		if r.through != nil {
			for other := range diff.Children {
				check.rejoined = check.rejoined || unqualified(c.spec.Children[other].Domain.SourceTable()) == unqualified(r.through.Table)
			}
		}
		limited.checks = append(limited.checks, check)
	}
	if limited.domain, err = withChildren(d, children); err != nil {
		return nil, err
	}
	if d.Writes().RowRevision == nil {
		// A revision belongs to the domain as the host declared it, so only a
		// domain without one can also check the parent that is stored.
		if limited.domain, err = requiring(limited.domain, hasValues(after)); err != nil {
			return nil, err
		}
	}
	return limited, nil
}

// keepsKeys refuses to change what the association joins its rows by, where only
// a query on the parent could tell whether they still belong together.
func (r relatedChild) keepsKeys(d *domain.Domain, root map[string]any, updates []map[string]any) error {
	assoc := d.Source().Associations[r.name]
	refuse := func(field string) error {
		return NewError(fault.ErrQueryRuleViolation, r.name+" joins its children by "+field+", which cannot change with them", map[string]any{"relationship": r.name, "field": field})
	}
	parent := []string{assoc.OwnerKey, assoc.SourceScopeKey}
	child := []string{assoc.TargetScopeKey}
	if r.through != nil {
		parent = append(parent, r.through.SourceScopeKey)
		child = append(child, r.through.TargetScopeKey)
		if r.relatedKey != r.child.PrimaryKey() {
			child = append(child, r.relatedKey)
		}
	}
	for _, condition := range assoc.Conditions {
		if slices.Contains(r.undeclared, condition.Right) {
			parent = append(parent, condition.Left)
		}
	}
	for _, field := range parent {
		if _, changed := root[field]; field != "" && changed {
			return refuse(field)
		}
	}
	for _, field := range child {
		if field != "" && slices.ContainsFunc(updates, func(row map[string]any) bool { _, changed := row[field]; return changed }) {
			return refuse(field)
		}
	}
	return nil
}

// storedValues reads fields of the cone's root row.
func (c *Cone) storedValues(ctx context.Context, fields []string) (map[string]any, error) {
	values := make(map[string]any, len(fields))
	if len(fields) == 0 {
		return values, nil
	}
	engine, err := c.session.readEngine(c.spec.Domain, false)
	if err != nil {
		return nil, err
	}
	selects := make([]expr.Expr, 0, len(fields))
	for _, field := range fields {
		selects = append(selects, expr.Field(field).As("selecto_"+field))
	}
	result, err := engine.All(ctx, engine.Query().SelectExpr(selects...).Where(expr.Eq(c.spec.PrimaryKey, c.id)), c.session.bindings)
	if err != nil {
		return nil, err
	}
	if len(result.Rows) != 1 {
		return nil, NewError(ErrRecordNotFound, "cone root row no longer exists", map[string]any{"domain": c.spec.Domain.Name(), "id": c.id})
	}
	for _, field := range fields {
		column := slices.Index(result.Columns, "selecto_"+field)
		if column < 0 {
			return nil, NewError(ErrUnknownField, "the query returned no "+field, map[string]any{"field": field})
		}
		values[field] = result.Rows[0][column]
	}
	return values, nil
}

func unqualified(table string) string { return table[strings.LastIndex(table, ".")+1:] }

// limit returns engine with the children limited, in the statements that write them,
// to those that the association joins to the cone's parent.
func (check relatedCheck) limit(c *Cone, engine *selecto.Engine) (*selecto.Engine, error) {
	if check.rejoined {
		return engine, nil
	}
	name, key := check.child.Name, check.child.Spec.PrimaryKey
	parent, _ := c.stored(check.child.ParentKey)
	return engine.WithGraphMembers(name, key, engine.Query().
		SelectExpr(expr.Field(name+"."+key).As("selecto_child")).
		Where(expr.Eq(check.child.ParentKey, parent)))
}

// match refuses to change or delete children that the association does not join.
func (check relatedCheck) match(ctx context.Context, c *Cone, engine *selecto.Engine) error {
	parent, _ := c.stored(check.child.ParentKey)
	related, err := loadRelatedPairs(ctx, c.session, engine, check.child, []any{parent})
	if err != nil {
		return err
	}
	for _, id := range check.ids {
		if !related[relatedPair{parent: canonicalID(parent), child: canonicalID(id)}] {
			return NewError(fault.ErrCardinalityMismatch, check.child.Name+" does not relate the child "+canonicalID(id)+" to its parent", map[string]any{"relationship": check.child.Name, "id": id})
		}
	}
	return nil
}
