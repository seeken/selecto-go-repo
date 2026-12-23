package repo

import (
	"context"
	"fmt"
	"slices"
	"strconv"

	selecto "github.com/seeken/selecto-go"
	"github.com/seeken/selecto-go/expr"
	"github.com/seeken/selecto-go/query"
)

type loadMeta struct {
	rootRevisions  []string
	childRevisions []map[string]map[string]string
	// compared are the values of each row's compared fields, which are read to
	// attach children to their parents, or to compare the writes of a cone with, and
	// are not part of the row.
	compared []map[string]any
}

type projectionSlot struct {
	rootField string
	rimPath   []string
	compared  string
	rawAlias  string
	// column is the position of the value in a result row.
	column int
}

func loadTree(ctx context.Context, session *Session, q *Query, spec *Spec, mode queryMode) ([]map[string]any, loadMeta, error) {
	if err := session.admitReads(spec, false); err != nil {
		return nil, loadMeta{}, err
	}
	var held []string
	if mode == modeCone {
		held = spec.Withheld
	}
	return loadLevel(ctx, session, q, spec, mode, nil, false, held)
}

func loadLevel(
	ctx context.Context,
	session *Session,
	q *Query,
	spec *Spec,
	mode queryMode,
	extraPreds []expr.Predicate,
	held bool,
	compared []string,
) ([]map[string]any, loadMeta, error) {
	for _, key := range spec.matched {
		if !slices.Contains(compared, key) {
			compared = append(slices.Clip(compared), key)
		}
	}
	compared, err := session.comparedFields(spec, compared)
	if err != nil {
		return nil, loadMeta{}, err
	}
	engine, err := session.readEngine(spec.Domain, held)
	if err != nil {
		return nil, loadMeta{}, err
	}

	sq := engine.Query()
	slots := make([]projectionSlot, 0, len(spec.RootFields)+len(spec.RawSelects))
	selectFields := make([]string, 0, len(spec.RootFields))

	for _, f := range spec.RootFields {
		selectFields = append(selectFields, f)
		slots = append(slots, projectionSlot{rootField: f})
	}
	collectRimSlots("", nil, spec.Rims, &selectFields, &slots)
	for _, f := range compared {
		selectFields = append(selectFields, f)
		slots = append(slots, projectionSlot{compared: f})
	}

	if len(selectFields) > 0 {
		sq = sq.Select(selectFields...)
	}
	if len(spec.RawSelects) > 0 {
		sq = sq.SelectExpr(spec.RawSelects...)
		for _, raw := range spec.RawSelects {
			slots = append(slots, projectionSlot{rawAlias: outputName(raw)})
		}
	}

	if len(spec.GroupBy) > 0 {
		sq = sq.GroupBy(spec.GroupBy...)
	}
	if q != nil {
		if len(q.predicates) > 0 {
			sq = sq.Where(q.predicates...)
		}
		for _, ord := range q.orderBy {
			sq = sq.OrderByExpr(ord.Expr, ord.Direction)
		}
		if q.limit != nil {
			sq = sq.Limit(*q.limit)
		}
		if q.offset != nil {
			sq = sq.Offset(*q.offset)
		}
	}
	if len(extraPreds) > 0 {
		sq = sq.Where(extraPreds...)
	}
	if sq.Err() != nil {
		return nil, loadMeta{}, sq.Err()
	}

	var result selecto.QueryResult
	if mode == modeCone {
		result, err = engine.AllWithMetadata(ctx, sq, session.bindings)
	} else {
		result, err = engine.All(ctx, sq, session.bindings)
	}
	if err != nil {
		return nil, loadMeta{}, err
	}

	placeSlots(slots, sq)
	if err := nameUnnamedSlots(slots, spec, result.Columns); err != nil {
		return nil, loadMeta{}, err
	}

	rows := make([]map[string]any, 0, len(result.Rows))
	meta := loadMeta{
		rootRevisions:  append([]string(nil), result.RowRevisions...),
		childRevisions: make([]map[string]map[string]string, len(result.Rows)),
		compared:       make([]map[string]any, len(result.Rows)),
	}

	for rowIdx, rawRow := range result.Rows {
		m := make(map[string]any, len(spec.RootFields)+len(spec.Rims)+len(spec.Children))
		rimBuckets := map[string]map[string]any{}
		meta.compared[rowIdx] = map[string]any{}
		for _, slot := range slots {
			if slot.column >= len(rawRow) {
				return nil, loadMeta{}, fmt.Errorf("query returned %d columns, expected more than %d", len(rawRow), slot.column)
			}
			val := rawRow[slot.column]
			switch {
			case slot.rootField != "":
				m[slot.rootField] = val
			case len(slot.rimPath) > 0:
				assignNestedRim(rimBuckets, slot.rimPath, val)
			case slot.compared != "":
				meta.compared[rowIdx][slot.compared] = val
			default:
				m[slot.rawAlias] = val
			}
		}
		for rimName := range spec.Rims {
			m[rimName] = collapseAllNil(rimBuckets[rimName])
		}
		meta.childRevisions[rowIdx] = map[string]map[string]string{}
		rows = append(rows, m)
	}

	if len(rows) == 0 || len(spec.Children) == 0 {
		return rows, meta, nil
	}

	for _, relName := range sortedNames(spec.Children) {
		cs := spec.Children[relName]
		parentKey := func(row int) any {
			if value, shown := rows[row][cs.ParentKey]; shown {
				return value
			}
			return meta.compared[row][cs.ParentKey]
		}
		parentIDs := make([]any, 0, len(rows))
		seenID := map[string]bool{}
		for i := range rows {
			pv := parentKey(i)
			if pv == nil {
				continue
			}
			key := canonicalID(pv)
			if !seenID[key] {
				seenID[key] = true
				parentIDs = append(parentIDs, pv)
			}
		}
		if len(parentIDs) == 0 {
			for _, r := range rows {
				r[relName] = []map[string]any{}
			}
			continue
		}

		joined, tenants := session.joins(cs)
		var childFields []string
		if tenants.child != "" {
			childFields = []string{tenants.child}
		}
		// Children are grouped by their parent's key and, where it is compared, tenant.
		groupKey := func(key any, compared map[string]any, field string) string {
			if field == "" {
				return canonicalID(key)
			}
			return strconv.Quote(canonicalID(key)) + canonicalID(compared[field])
		}

		childQuery := &Query{
			orderBy: []query.Order{{Expr: expr.Field(cs.Spec.PrimaryKey), Direction: "asc"}},
		}
		childRows, childMeta, err := loadLevel(
			ctx,
			session,
			childQuery,
			cs.Spec,
			mode,
			append([]expr.Predicate{expr.In(cs.ChildKey, parentIDs...)}, cs.Fixed...),
			session.holds(spec, held, cs),
			childFields,
		)
		if err != nil {
			return nil, loadMeta{}, err
		}

		var related map[relatedPair]bool
		if joined && len(childRows) > 0 {
			if related, err = loadRelatedPairs(ctx, session, engine, cs, parentIDs); err != nil {
				return nil, loadMeta{}, err
			}
		}

		grouped := make(map[string][]map[string]any, len(parentIDs))
		groupedRevs := make(map[string]map[string]string, len(parentIDs))
		for idx, cr := range childRows {
			if joined && !related[relatedPair{parent: canonicalID(cr[cs.ChildKey]), child: canonicalID(cr[cs.Spec.PrimaryKey])}] {
				continue
			}
			if tenants.child != "" && childMeta.compared[idx][tenants.child] == nil {
				continue
			}
			fkKey := groupKey(cr[cs.ChildKey], childMeta.compared[idx], tenants.child)
			grouped[fkKey] = append(grouped[fkKey], cr)
			if mode == modeCone && idx < len(childMeta.rootRevisions) && childMeta.rootRevisions[idx] != "" {
				if groupedRevs[fkKey] == nil {
					groupedRevs[fkKey] = map[string]string{}
				}
				groupedRevs[fkKey][canonicalID(cr[cs.Spec.PrimaryKey])] = childMeta.rootRevisions[idx]
			}
		}

		for i, r := range rows {
			pKey := groupKey(parentKey(i), meta.compared[i], tenants.parent)
			list := grouped[pKey]
			if list == nil {
				list = []map[string]any{}
			}
			r[relName] = list
			if mode == modeCone && len(groupedRevs[pKey]) > 0 {
				meta.childRevisions[i][relName] = groupedRevs[pKey]
			}
		}
	}

	return rows, meta, nil
}

// joins reports whether only the parent's join tells which children belong to it
// in this session, and otherwise the tenant columns to compare. The session's own
// tenant limits parents and children alike, so only an unscoped one compares theirs.
func (s *Session) joins(cs *ChildSpec) (bool, tenantPair) {
	if cs.Joined || !s.unscoped || cs.tenants.child == "" {
		return cs.Joined, tenantPair{}
	}
	if _, declared := cs.Domain.Source().Columns[cs.tenants.child]; !declared {
		return true, tenantPair{}
	}
	return false, cs.tenants
}

// comparedFields adds the tenant fields that the children of spec are compared
// with. Rows that are not of one parent cannot have one.
func (s *Session) comparedFields(spec *Spec, fields []string) ([]string, error) {
	fields = slices.Clone(fields)
	for _, name := range sortedNames(spec.Children) {
		_, tenants := s.joins(spec.Children[name])
		if tenants.parent == "" || slices.Contains(fields, tenants.parent) {
			continue
		}
		single := !slices.ContainsFunc(spec.RawSelects, func(e expr.Expr) bool { return aggregates(spec.Domain, e) })
		if len(spec.GroupBy) > 0 {
			single = groupHolds(spec.Domain, spec.GroupBy, tenants.parent)
		}
		if !single {
			return nil, NewError(ErrInvalidArgument, "relationship "+name+" needs "+tenants.parent+" to be selected when an unscoped session groups its rows", map[string]any{"relationship": name, "field": tenants.parent})
		}
		fields = append(fields, tenants.parent)
	}
	return fields, nil
}

// placeSlots finds the result column of each slot. The engine puts the
// domain's required selections first and drops repeated fields, so a value is
// not always at the position it was selected at.
func placeSlots(slots []projectionSlot, sq query.Query) {
	fields := map[string]int{}
	computed := []int{}
	for position, output := range sq.EffectiveSelects() {
		if isPlainField(output) {
			fields[output.Name] = position
		} else {
			computed = append(computed, position)
		}
	}
	for index, selected := range sq.Selects() {
		if isPlainField(selected) {
			slots[index].column = fields[selected.Name]
			continue
		}
		slots[index].column, computed = computed[0], computed[1:]
	}
}

// nameUnnamedSlots gives an expression without a name the one the database
// chose, which must not be the name of another output.
func nameUnnamedSlots(slots []projectionSlot, spec *Spec, columns []string) error {
	named := *spec
	named.RawSelects = slices.Clone(spec.RawSelects)
	first := len(slots) - len(named.RawSelects)
	for index, raw := range named.RawSelects {
		slot := &slots[first+index]
		if slot.rawAlias == "" && slot.column < len(columns) {
			slot.rawAlias = columns[slot.column]
			named.RawSelects[index] = raw.As(slot.rawAlias)
		}
	}
	return checkOutputNames(&named)
}

// relatedPair is one parent key and the primary key of a child related to it.
type relatedPair struct{ parent, child string }

// loadRelatedPairs asks the parent's engine which children its association
// joins, with every condition the association has.
func loadRelatedPairs(ctx context.Context, session *Session, engine *selecto.Engine, cs *ChildSpec, parentIDs []any) (map[relatedPair]bool, error) {
	const parentColumn, childColumn = "selecto_parent", "selecto_child"
	sq := engine.Query().
		SelectExpr(expr.Field(cs.ParentKey).As(parentColumn), expr.Field(cs.Name+"."+cs.Spec.PrimaryKey).As(childColumn)).
		Where(expr.In(cs.ParentKey, parentIDs...))
	if sq.Err() != nil {
		return nil, sq.Err()
	}
	result, err := engine.All(ctx, sq, session.bindings)
	if err != nil {
		return nil, err
	}
	parent, child := slices.Index(result.Columns, parentColumn), slices.Index(result.Columns, childColumn)
	if parent < 0 || child < 0 {
		return nil, fmt.Errorf("relationship %s returned no keys", cs.Name)
	}
	related := make(map[relatedPair]bool, len(result.Rows))
	for _, row := range result.Rows {
		if row[child] != nil {
			related[relatedPair{parent: canonicalID(row[parent]), child: canonicalID(row[child])}] = true
		}
	}
	return related, nil
}

func collectRimSlots(prefix string, path []string, rims map[string]*RimSpec, selectFields *[]string, slots *[]projectionSlot) {
	if len(rims) == 0 {
		return
	}
	for _, name := range sortedNames(rims) {
		rim := rims[name]
		curPath := append(append([]string(nil), path...), name)
		curPrefix := name
		if prefix != "" {
			curPrefix = prefix + "." + name
		}
		for _, field := range rim.Fields {
			*selectFields = append(*selectFields, curPrefix+"."+field)
			*slots = append(*slots, projectionSlot{rimPath: append(append([]string(nil), curPath...), field)})
		}
		collectRimSlots(curPrefix, curPath, rim.NestedRims, selectFields, slots)
	}
}

func assignNestedRim(root map[string]map[string]any, path []string, val any) {
	if len(path) < 2 {
		return
	}
	top := root[path[0]]
	if top == nil {
		top = map[string]any{}
		root[path[0]] = top
	}
	cur := top
	for _, seg := range path[1 : len(path)-1] {
		next, ok := cur[seg].(map[string]any)
		if !ok || next == nil {
			next = map[string]any{}
			cur[seg] = next
		}
		cur = next
	}
	cur[path[len(path)-1]] = val
}

// collapseAllNil converts an all-nil joined rim map into nil so LEFT JOIN
// NULL foreign keys surface cleanly as nil instead of {field: nil}.
func collapseAllNil(m map[string]any) any {
	if len(m) == 0 {
		return nil
	}
	allNil := true
	for k, v := range m {
		if sub, ok := v.(map[string]any); ok {
			collapsed := collapseAllNil(sub)
			m[k] = collapsed
			if collapsed != nil {
				allNil = false
			}
		} else if v != nil {
			allNil = false
		}
	}
	if allNil {
		return nil
	}
	return m
}

func canonicalID(v any) string {
	switch t := v.(type) {
	case nil:
		return "<nil>"
	case int:
		return fmt.Sprintf("%d", t)
	case int8:
		return fmt.Sprintf("%d", t)
	case int16:
		return fmt.Sprintf("%d", t)
	case int32:
		return fmt.Sprintf("%d", t)
	case int64:
		return fmt.Sprintf("%d", t)
	case uint:
		return fmt.Sprintf("%d", t)
	case uint8:
		return fmt.Sprintf("%d", t)
	case uint16:
		return fmt.Sprintf("%d", t)
	case uint32:
		return fmt.Sprintf("%d", t)
	case uint64:
		return fmt.Sprintf("%d", t)
	case float64:
		if t == float64(int64(t)) {
			return fmt.Sprintf("%d", int64(t))
		}
		return fmt.Sprintf("%g", t)
	default:
		return fmt.Sprint(v)
	}
}
