package repo

import (
	"slices"
	"sort"
	"strings"

	"github.com/seeken/selecto-go/domain"
	"github.com/seeken/selecto-go/expr"
)

// RimSpec describes a selected read-only to-one association (recursively).
type RimSpec struct {
	Name       string
	Assoc      domain.Association
	Schema     domain.Relation
	Fields     []string
	NestedRims map[string]*RimSpec
}

// ChildSpec describes a selected to-many child relationship (recursively).
type ChildSpec struct {
	Name      string
	RelSpec   domain.WriteRelationship
	Writable  bool
	ParentKey string
	ChildKey  string
	Domain    *domain.Domain
	Spec      *Spec
	// Fixed are the association's fixed conditions on the child rows.
	Fixed []expr.Predicate
	// Joined is set when only the parent's join tells which children belong to
	// it: the association compares fields, has scope keys or goes over a bridge.
	Joined bool
	// Owned is set when each child row belongs to one parent row, by the key that
	// the relationship declares.
	Owned bool
	// tenants are the tenant columns that the join compares.
	tenants tenantPair
}

// Spec is the parsed apex / rim / child-collection tree for a query selection.
type Spec struct {
	Domain                 *domain.Domain
	PrimaryKey             string
	RootFields             []string
	SelectedRootFields     map[string]bool
	RawSelects             []expr.Expr
	GroupBy                []string
	Rims                   map[string]*RimSpec
	Children               map[string]*ChildSpec
	UpdatableRelationships []string
	// Withheld are the stored fields that the root domain withholds on the path of
	// this level. A selection cannot make them part of a cone.
	Withheld []string
	// matched are the withheld keys that children are matched by. They are read with
	// the rows and are not part of them.
	matched []string
}

// level is a place in the tree of a query: the domain that the query is for, and
// the path from its root, with a dot at the end, or empty.
type level struct {
	root *domain.Domain
	path string
}

// withholds reports whether the root domain hides, internalizes or redacts the
// field on the path of the level. What the root domain cannot resolve is open.
func (l level) withholds(field string) bool {
	resolved, err := l.root.ResolveAssociationField(l.root.FullPath(l.path + field))
	return err == nil && resolved.Column.Internal
}

// withheldOf returns the stored fields of a relation that the level withholds.
func (l level) withheldOf(relation domain.Relation) []string {
	return slices.DeleteFunc(slices.Clone(relation.Fields), func(field string) bool {
		return relation.Columns[field].Computed != nil || !l.withholds(field)
	})
}

// heldOf returns the withheld values that were read with a row of a cone.
func (s *Spec) heldOf(meta loadMeta, row int) map[string]any {
	held := make(map[string]any, len(s.Withheld))
	for _, field := range s.Withheld {
		if value, read := meta.compared[row][field]; read {
			held[field] = value
		}
	}
	return held
}

// checkPublic refuses what a query may not do with a withheld field. A read-only
// query may still select one of the root or a to-one relation by its name.
func checkPublic(d *domain.Domain, q *Query, mode queryMode) error {
	top := level{root: d}
	if pk := d.Source().PrimaryKey; pk != "" && top.withholds(pk) {
		return NewError(ErrInvalidArgument, "the domain must declare a public primary key", map[string]any{"domain": d.Name()})
	}
	for _, field := range q.selected {
		if top.withholds(field) && (mode == modeCone || crossesToMany(d, d.FullPath(field))) {
			return NewError(ErrQueryNotUpdatable, "field "+field+" is not a public field of this domain", map[string]any{"field": field, "reason": "private_field_selection"})
		}
	}
	for _, order := range q.orderBy {
		if order.Expr.Kind == expr.KindField && top.withholds(order.Expr.Name) {
			return NewError(ErrInvalidArgument, "field "+order.Expr.Name+" is not a public field of this domain", map[string]any{"field": order.Expr.Name})
		}
	}
	return nil
}

type queryMode int

const (
	modeRows queryMode = iota
	modeCone
)

func buildSpec(d *domain.Domain, q *Query, mode queryMode) (*Spec, error) {
	if mode == modeCone {
		if len(q.groupBy) > 0 {
			return nil, NewError(ErrQueryNotUpdatable, "cones cannot be loaded from GROUP BY queries; use Rows() instead", map[string]any{"reason": "group_by"})
		}
		if q.distinct {
			return nil, NewError(ErrQueryNotUpdatable, "cones cannot be loaded from DISTINCT queries; use Rows() instead", map[string]any{"reason": "distinct"})
		}
		if len(q.selectExprs) > 0 {
			return nil, NewError(ErrQueryNotUpdatable, "computed or aggregate expressions are not allowed on editable cones; use Rows() instead", map[string]any{"reason": "non_column_selection"})
		}
		if hasToManyPredicate(d, q.predicates) {
			return nil, NewError(ErrQueryNotUpdatable, "direct to-many WHERE filters are not allowed on editable cones; use Rows() or WhereExists", map[string]any{"reason": "to_many_filter"})
		}
	}
	if err := checkPublic(d, q, mode); err != nil {
		return nil, err
	}
	groups := requiredGroups(d)
	if mode == modeCone && len(groups) > 0 {
		return nil, NewError(ErrQueryNotUpdatable, "cones cannot be loaded from a domain with required_group_by; use Rows() instead", map[string]any{"reason": "group_by"})
	}
	for _, field := range q.groupBy {
		if !slices.Contains(groups, field) {
			groups = append(groups, field)
		}
	}
	fields := q.selected
	if len(fields) == 0 && len(q.selectExprs) == 0 {
		if fields = groups; len(groups) == 0 {
			fields = d.Source().Fields
		}
		fields = slices.DeleteFunc(slices.Clone(fields), level{root: d}.withholds)
	}
	// A collapsed query returns no single root row per result, so nothing may
	// be selected beside what the caller asked for.
	collapsed := len(groups) > 0 || q.distinct || slices.ContainsFunc(q.selectExprs, func(e expr.Expr) bool { return aggregates(d, e) })
	for _, field := range d.RequiredSelected() {
		if (!collapsed || slices.Contains(groups, field)) && !crossesToMany(d, field) {
			fields = append(slices.Clone(fields), field)
		}
	}
	spec, err := buildSpecForDomain(level{root: d}, d, fields, q.selectExprs, collapsed, mode)
	if err != nil {
		return nil, err
	}
	if spec.GroupBy, err = resolveGrouping(spec, q, groups); err != nil {
		return nil, err
	}
	return spec, nil
}

func buildSpecForDomain(at level, d *domain.Domain, fields []string, rawExprs []expr.Expr, collapsed bool, mode queryMode) (*Spec, error) {
	src := d.Source()
	pk := src.PrimaryKey
	known := map[string]bool{}
	for _, f := range src.Fields {
		known[f] = true
	}
	assocs := src.Associations
	schemas := d.Schemas()
	writeRels := d.Writes().Relationships

	rootFields := []string{}
	selectedSet := map[string]bool{}
	rimPaths := map[string][]string{}
	childPaths := map[string][]string{}

	for _, item := range fields {
		parts := strings.SplitN(item, ".", 2)
		if len(parts) == 1 {
			if !known[parts[0]] {
				return nil, NewError(ErrUnknownField, "unknown field "+parts[0], map[string]any{"field": parts[0]})
			}
			if !selectedSet[parts[0]] {
				rootFields = append(rootFields, parts[0])
				selectedSet[parts[0]] = true
			}
			continue
		}
		relName, rest := parts[0], parts[1]
		assoc, hasAssoc := assocs[relName]
		wrel, hasWRel := writeRels[relName]
		switch {
		case hasWRel && (wrel.Cardinality == "" || wrel.Cardinality == "many"):
			childPaths[relName] = append(childPaths[relName], rest)
		case hasAssoc && assoc.Cardinality == "many":
			childPaths[relName] = append(childPaths[relName], rest)
		case hasAssoc:
			if _, ok := schemas[assoc.Queryable]; !ok {
				return nil, NewError(ErrUnknownRelationship, "unknown schema for relationship "+relName, map[string]any{"relationship": relName})
			}
			rimPaths[relName] = append(rimPaths[relName], rest)
		default:
			return nil, NewError(ErrUnknownRelationship, "unknown relationship "+relName, map[string]any{"relationship": relName})
		}
	}

	if pk != "" && !selectedSet[pk] && len(rawExprs) == 0 && !collapsed {
		rootFields = append([]string{pk}, rootFields...)
	}

	rims, err := buildRims(rimPaths, assocs, schemas)
	if err != nil {
		return nil, err
	}
	children, err := buildChildren(at, childPaths, d, assocs, writeRels, mode)
	if err != nil {
		return nil, err
	}

	// Children are matched to their parent by its key.
	var matched []string
	for _, name := range sortedNames(children) {
		key := children[name].ParentKey
		if containsStr(rootFields, key) || slices.ContainsFunc(rawExprs, func(e expr.Expr) bool { return isPlainField(e) && e.Name == key }) {
			continue
		}
		if collapsed {
			return nil, NewError(ErrInvalidArgument, "relationship "+name+" needs "+key+" to be selected when rows are grouped, distinct or aggregated", map[string]any{"relationship": name, "field": key})
		}
		if at.withholds(key) {
			if !slices.Contains(matched, key) {
				matched = append(matched, key)
			}
			continue
		}
		rootFields = append([]string{key}, rootFields...)
	}

	updatable := []string{}
	for name, c := range children {
		if c.Writable {
			updatable = append(updatable, name)
		}
	}
	sort.Strings(updatable)

	spec := &Spec{
		Domain:                 d,
		PrimaryKey:             pk,
		RootFields:             rootFields,
		SelectedRootFields:     selectedSet,
		RawSelects:             append([]expr.Expr(nil), rawExprs...),
		Rims:                   rims,
		Children:               children,
		UpdatableRelationships: updatable,
		Withheld:               at.withheldOf(src),
		matched:                matched,
	}
	if err := checkOutputNames(spec); err != nil {
		return nil, err
	}
	return spec, nil
}

func buildRims(rimPaths map[string][]string, assocs map[string]domain.Association, schemas map[string]domain.Relation) (map[string]*RimSpec, error) {
	out := map[string]*RimSpec{}
	for relName, subPaths := range rimPaths {
		assoc := assocs[relName]
		schema := schemas[assoc.Queryable]
		rim, err := buildRimNode(relName, assoc, schema, subPaths, schemas)
		if err != nil {
			return nil, err
		}
		out[relName] = rim
	}
	return out, nil
}

func buildRimNode(relName string, assoc domain.Association, schema domain.Relation, subPaths []string, rootSchemas map[string]domain.Relation) (*RimSpec, error) {
	known := map[string]bool{}
	for _, f := range schema.Fields {
		known[f] = true
	}
	fields := []string{}
	seen := map[string]bool{}
	nestedPaths := map[string][]string{}
	for _, p := range subPaths {
		parts := strings.SplitN(p, ".", 2)
		if len(parts) == 1 {
			if !known[parts[0]] {
				return nil, NewError(ErrUnknownField, "unknown field "+parts[0]+" on rim "+relName, map[string]any{"relationship": relName, "field": parts[0]})
			}
			if !seen[parts[0]] {
				fields = append(fields, parts[0])
				seen[parts[0]] = true
			}
			continue
		}
		subRel, rest := parts[0], parts[1]
		if _, ok := schema.Associations[subRel]; !ok {
			return nil, NewError(ErrUnknownRelationship, "unknown nested rim "+subRel+" on "+relName, map[string]any{"relationship": subRel, "parent": relName})
		}
		nestedPaths[subRel] = append(nestedPaths[subRel], rest)
	}
	for _, field := range fields {
		if _, both := nestedPaths[field]; both {
			return nil, duplicateOutput(relName + "." + field)
		}
	}
	nested, err := buildRims(nestedPaths, schema.Associations, rootSchemas)
	if err != nil {
		return nil, err
	}
	return &RimSpec{
		Name:       relName,
		Assoc:      assoc,
		Schema:     schema,
		Fields:     fields,
		NestedRims: nested,
	}, nil
}

func buildChildren(at level, childPaths map[string][]string, parentDomain *domain.Domain, assocs map[string]domain.Association, writeRels map[string]domain.WriteRelationship, mode queryMode) (map[string]*ChildSpec, error) {
	out := map[string]*ChildSpec{}
	for relName, subPaths := range childPaths {
		wrel, hasWRel := writeRels[relName]
		assoc := assocs[relName]
		if !hasWRel || wrel.Domain == nil {
			return nil, NewError(ErrUnknownRelationship, "child relationship "+relName+" must declare a child Domain", map[string]any{"relationship": relName})
		}
		parentKey := wrel.ParentKey
		if parentKey == "" {
			parentKey = parentDomain.Source().PrimaryKey
		}
		childKey := wrel.ChildKey
		if childKey == "" {
			childKey = wrel.ForeignKey
		}
		if childKey == "" {
			childKey = assoc.RelatedKey
		}
		below := level{root: at.root, path: at.path + relName + "."}
		if below.withholds(wrel.Domain.Source().PrimaryKey) || below.withholds(childKey) {
			return nil, NewError(ErrInvalidArgument, "relationship "+relName+" needs a public primary key and parent key", map[string]any{"relationship": relName})
		}
		childSpec, err := buildSpecForDomain(below, wrel.Domain, subPaths, nil, false, mode)
		if err != nil {
			return nil, err
		}
		if !containsStr(childSpec.RootFields, childKey) {
			childSpec.RootFields = append([]string{childKey}, childSpec.RootFields...)
			if err := checkOutputNames(childSpec); err != nil {
				return nil, err
			}
		}
		fixed, declared := fixedConditions(wrel.Domain, assoc.Where)
		joined := !declared || len(assoc.Conditions) > 0 || assoc.Through != nil || assoc.SourceScopeKey != "" || assoc.TargetScopeKey != ""
		if _, ok := parentDomain.Joins()[relName]; joined && !ok {
			return nil, NewError(ErrInvalidArgument, "relationship "+relName+" needs a declared join to apply its association's conditions", map[string]any{"relationship": relName})
		}
		out[relName] = &ChildSpec{
			Name:      relName,
			RelSpec:   wrel,
			Writable:  wrel.Writable || wrel.Enabled,
			ParentKey: parentKey,
			ChildKey:  childKey,
			Domain:    wrel.Domain,
			Spec:      childSpec,
			Fixed:     fixed,
			Joined:    joined,
			Owned:     ownedByKey(parentDomain, wrel, assoc, parentKey),
			tenants:   tenantPairOf(parentDomain, wrel.Domain, assoc),
		}
	}
	return out, nil
}

// ownedByKey reports whether the relationship owns its children by a declared
// key that names one parent row, and the association goes by the same key.
func ownedByKey(parent *domain.Domain, rel domain.WriteRelationship, assoc domain.Association, parentKey string) bool {
	childKey := rel.ChildKey
	if childKey == "" {
		childKey = rel.ForeignKey
	}
	if rel.Ownership != "owned" || childKey == "" || assoc.Through != nil ||
		assoc.OwnerKey != "" && assoc.OwnerKey != parentKey || assoc.RelatedKey != "" && assoc.RelatedKey != childKey {
		return false
	}
	// A key that several parents may have would mix their children.
	return parentKey == parent.PrimaryKey() || slices.ContainsFunc(parent.Writes().Operations["upsert"].ConflictTargets,
		func(target []string) bool { return len(target) == 1 && target[0] == parentKey })
}

// fixedConditions returns an association's fixed conditions as filters on the
// child domain, and whether that domain declares every field they name.
func fixedConditions(child *domain.Domain, where map[string]any) ([]expr.Predicate, bool) {
	columns := child.Source().Columns
	predicates := make([]expr.Predicate, 0, len(where))
	for _, field := range sortedNames(where) {
		if _, ok := columns[field]; !ok {
			return nil, false
		}
		if where[field] == nil {
			predicates = append(predicates, expr.IsNull(field))
		} else {
			predicates = append(predicates, expr.Eq(field, where[field]))
		}
	}
	return predicates, true
}

func hasToManyPredicate(d *domain.Domain, preds []expr.Predicate) bool {
	toMany := map[string]bool{}
	for name, assoc := range d.Source().Associations {
		if assoc.Cardinality == "many" {
			toMany[name] = true
		}
	}
	for name, rel := range d.Writes().Relationships {
		if rel.Cardinality == "" || rel.Cardinality == "many" {
			toMany[name] = true
		}
	}
	for _, p := range preds {
		for _, f := range expr.PredicateFields(p) {
			if parts := strings.SplitN(f, ".", 2); len(parts) == 2 && toMany[parts[0]] {
				return true
			}
		}
	}
	return false
}

func containsStr(slice []string, target string) bool {
	for _, v := range slice {
		if v == target {
			return true
		}
	}
	return false
}
