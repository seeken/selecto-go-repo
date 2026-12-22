package repo

import (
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
}

// Spec is the parsed apex / rim / child-collection tree for a query selection.
type Spec struct {
	Domain                 *domain.Domain
	PrimaryKey             string
	RootFields             []string
	SelectedRootFields     map[string]bool
	RawSelects             []expr.Expr
	Rims                   map[string]*RimSpec
	Children               map[string]*ChildSpec
	UpdatableRelationships []string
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
	fields := q.selected
	if len(fields) == 0 && len(q.selectExprs) == 0 {
		fields = append([]string(nil), d.Source().Fields...)
	}
	spec, err := buildSpecForDomain(d, fields, q.selectExprs, mode)
	if err != nil {
		return nil, err
	}
	return spec, nil
}

func buildSpecForDomain(d *domain.Domain, fields []string, rawExprs []expr.Expr, mode queryMode) (*Spec, error) {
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

	if pk != "" && !selectedSet[pk] && len(rawExprs) == 0 {
		rootFields = append([]string{pk}, rootFields...)
	}

	rims, err := buildRims(rimPaths, assocs, schemas)
	if err != nil {
		return nil, err
	}
	children, err := buildChildren(childPaths, d, assocs, writeRels, mode)
	if err != nil {
		return nil, err
	}

	updatable := []string{}
	for name, c := range children {
		if c.Writable {
			updatable = append(updatable, name)
		}
	}
	sort.Strings(updatable)

	return &Spec{
		Domain:                 d,
		PrimaryKey:             pk,
		RootFields:             rootFields,
		SelectedRootFields:     selectedSet,
		RawSelects:             append([]expr.Expr(nil), rawExprs...),
		Rims:                   rims,
		Children:               children,
		UpdatableRelationships: updatable,
	}, nil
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

func buildChildren(childPaths map[string][]string, parentDomain *domain.Domain, assocs map[string]domain.Association, writeRels map[string]domain.WriteRelationship, mode queryMode) (map[string]*ChildSpec, error) {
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
		childSpec, err := buildSpecForDomain(wrel.Domain, subPaths, nil, mode)
		if err != nil {
			return nil, err
		}
		if !containsStr(childSpec.RootFields, childKey) {
			childSpec.RootFields = append([]string{childKey}, childSpec.RootFields...)
		}
		out[relName] = &ChildSpec{
			Name:      relName,
			RelSpec:   wrel,
			Writable:  wrel.Writable || wrel.Enabled,
			ParentKey: parentKey,
			ChildKey:  childKey,
			Domain:    wrel.Domain,
			Spec:      childSpec,
		}
	}
	return out, nil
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
