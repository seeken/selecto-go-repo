package repo

import (
	"slices"
	"sort"
	"strings"

	"github.com/seeken/selecto-go/domain"
	"github.com/seeken/selecto-go/expr"
)

// requiredGroups returns the fields that the domain groups every query by.
func requiredGroups(d *domain.Domain) []string {
	groups := []string{}
	for _, value := range d.RequiredGroupBy() {
		if field, ok := value.(string); ok && !slices.Contains(groups, field) {
			groups = append(groups, field)
		}
	}
	return groups
}

// resolveGrouping returns the fields to group the query by. Distinct rows are
// the groups of every selected field.
func resolveGrouping(spec *Spec, q *Query, groups []string) ([]string, error) {
	outputs := outputFields(spec)
	if len(groups) > 0 {
		for _, field := range outputs {
			if !groupHolds(spec.Domain, groups, field) {
				return nil, NewError(ErrInvalidArgument, "field "+field+" must be in GroupBy or inside an aggregate", map[string]any{"field": field, "reason": "group_by"})
			}
		}
	}
	if q.distinct {
		computed := slices.IndexFunc(spec.RawSelects, func(e expr.Expr) bool { return e.Kind != expr.KindField })
		if computed >= 0 {
			// One row per group is distinct as long as its whole key is in the row.
			if len(groups) == 0 {
				name := outputName(spec.RawSelects[computed])
				return nil, NewError(ErrInvalidArgument, "Distinct needs GroupBy beside the computed output "+name, map[string]any{"output": name, "reason": "distinct"})
			}
			for _, field := range groups {
				if !slices.Contains(outputs, field) {
					return nil, NewError(ErrInvalidArgument, "Distinct needs the grouped field "+field+" to be selected", map[string]any{"field": field, "reason": "distinct"})
				}
			}
		} else {
			for _, field := range requiredGroups(spec.Domain) {
				if !slices.Contains(outputs, field) {
					return nil, NewError(ErrInvalidArgument, "Distinct needs the grouped field "+field+" to be selected", map[string]any{"field": field, "reason": "distinct"})
				}
			}
			groups = outputs
		}
	}
	if len(groups) > 0 {
		for _, order := range q.orderBy {
			if order.Expr.Kind == expr.KindField && !groupHolds(spec.Domain, groups, order.Expr.Name) {
				if q.distinct {
					return nil, NewError(ErrInvalidArgument, "Distinct rows cannot be ordered by "+order.Expr.Name+", which is not selected", map[string]any{"field": order.Expr.Name, "reason": "distinct"})
				}
				return nil, NewError(ErrInvalidArgument, "grouped rows cannot be ordered by "+order.Expr.Name+", which is not in GroupBy", map[string]any{"field": order.Expr.Name, "reason": "group_by"})
			}
		}
	}
	return groups, nil
}

// outputFields returns every selected field by its path, without repeats.
func outputFields(spec *Spec) []string {
	fields := slices.Clone(spec.RootFields)
	collectRimSlots("", nil, spec.Rims, &fields, &[]projectionSlot{})
	for _, raw := range spec.RawSelects {
		if raw.Kind == expr.KindField {
			fields = append(fields, raw.Name)
		}
	}
	unique := fields[:0]
	for _, field := range fields {
		if !slices.Contains(unique, field) {
			unique = append(unique, field)
		}
	}
	return unique
}

// groupHolds reports whether field has one value in a group: it is grouped
// itself, or the primary key of its relation is.
func groupHolds(d *domain.Domain, groups []string, field string) bool {
	if slices.Contains(groups, field) {
		return true
	}
	cut := strings.LastIndex(field, ".")
	if cut < 0 {
		return slices.Contains(groups, d.Source().PrimaryKey)
	}
	_, relation, _, err := d.ResolveAssociationPath(field[:cut])
	return err == nil && slices.Contains(groups, field[:cut]+"."+relation.PrimaryKey)
}

// crossesToMany reports whether field belongs to a to-many relationship.
func crossesToMany(d *domain.Domain, field string) bool {
	cut := strings.LastIndex(field, ".")
	if cut < 0 {
		return false
	}
	steps, _, _, err := d.ResolveAssociationPath(field[:cut])
	return err != nil || slices.ContainsFunc(steps, func(step domain.JoinStep) bool { return step.Association.Cardinality == "many" })
}

// aggregates reports whether an expression collapses the rows of the query.
// Windows and related collections do not.
func aggregates(d *domain.Domain, e expr.Expr) bool {
	switch e.Kind {
	case expr.KindWindow, expr.KindRelatedCollection, expr.KindRelatedRows:
		return false
	case expr.KindGrouping, expr.KindDimensionDisplay, expr.KindCountBucket:
		return true
	case expr.KindFunction:
		switch strings.ToLower(e.Name) {
		case "count", "count_all", "count_field", "count_distinct", "sum", "sum_zero", "avg", "min", "max",
			"true_count", "false_count", "true_percentage", "ratio_of_sums":
			return true
		}
		if _, statistical := expr.StatisticalAggregate(e.Name); statistical {
			if _, registered := d.Functions()[e.Name]; !registered {
				return true
			}
		}
	}
	return slices.ContainsFunc(e.Args, func(arg expr.Expr) bool { return aggregates(d, arg) })
}

// isPlainField reports whether an expression is a field under its own name.
func isPlainField(e expr.Expr) bool { return e.Kind == expr.KindField && e.Alias == "" }

// outputName is the name an expression has in a row, or "" when only the
// database names it.
func outputName(e expr.Expr) string {
	if e.Alias != "" {
		return e.Alias
	}
	return e.Name
}

// checkOutputNames refuses a selection that gives two outputs one name, since
// a row holds one value per name.
func checkOutputNames(spec *Spec) error {
	seen := map[string]bool{}
	names := slices.Clone(spec.RootFields)
	names = append(names, sortedNames(spec.Rims)...)
	names = append(names, sortedNames(spec.Children)...)
	for _, raw := range spec.RawSelects {
		repeated := isPlainField(raw) && slices.Contains(spec.RootFields, raw.Name)
		if name := outputName(raw); name != "" && !repeated {
			names = append(names, name)
		}
	}
	for _, name := range names {
		if seen[name] {
			return duplicateOutput(name)
		}
		seen[name] = true
	}
	return nil
}

func duplicateOutput(name string) *Error {
	return NewError(ErrInvalidArgument, "two selected outputs are named "+name+"; rename one with As", map[string]any{"output": name})
}

func sortedNames[V any](m map[string]V) []string {
	names := make([]string, 0, len(m))
	for name := range m {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
