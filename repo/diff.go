package repo

import (
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/seeken/selecto-go/domain"
)

// UpdateOptions controls diffing and optimistic concurrency enforcement.
type UpdateOptions struct {
	// IfMatch supplies a client-provided revision token (for example from an
	// HTTP If-Match header). When RequireIfMatch is true, IfMatch must be non-empty.
	IfMatch        string
	RequireIfMatch bool
	// AllowDelete enables full-set deletion of omitted children when the
	// relationship permits delete. Explicit {"delete": [...]} always works when
	// delete is allowed by the domain policy.
	AllowDelete bool
	// Mode overrides the collection diff mode ("full_set" or "append_only").
	Mode string
}

// ChildDelta captures explicit creates, updates, and deletes for one child
// collection without ever relying on delete_missing.
type ChildDelta struct {
	Creates []map[string]any `json:"create,omitempty"`
	Updates []map[string]any `json:"update,omitempty"`
	Deletes []map[string]any `json:"delete,omitempty"`
}

func (d ChildDelta) IsEmpty() bool {
	return len(d.Creates) == 0 && len(d.Updates) == 0 && len(d.Deletes) == 0
}

// DiffResult is the pure, deterministic diff between a Cone's baseline and a
// proposed document.
type DiffResult struct {
	RootSet  map[string]any        `json:"root_set,omitempty"`
	Children map[string]ChildDelta `json:"children,omitempty"`
	NoOp     bool                  `json:"no_op"`
}

// Diff computes a governed diff between a cone's original snapshot and proposed
// nested data without touching any database.
func Diff(cone *Cone, proposed map[string]any, opts UpdateOptions) (*DiffResult, error) {
	if cone == nil || cone.spec == nil {
		return nil, NewError(ErrInvalidArgument, "cone is required", nil)
	}
	if proposed == nil {
		return nil, NewError(ErrInvalidArgument, "proposed data is required", nil)
	}
	if opts.RequireIfMatch && strings.TrimSpace(opts.IfMatch) == "" {
		return nil, NewError(ErrRowRevisionRequired, "If-Match revision token is required", map[string]any{"domain": cone.spec.Domain.Name()})
	}
	if opts.IfMatch != "" && cone.rowRevision != "" && opts.IfMatch != cone.rowRevision {
		return nil, NewError(ErrStaleRevision, "revision token does not match loaded cone", map[string]any{
			"expected": cone.rowRevision,
			"actual":   opts.IfMatch,
		})
	}

	spec := cone.spec
	d := spec.Domain
	pk := spec.PrimaryKey
	tenantField := tenantFieldFor(d)
	hostBound := d.Writes().HostBoundFields
	writeFields := d.Writes().Fields
	writeRels := d.Writes().Relationships
	assocs := d.Source().Associations

	rootSet := map[string]any{}
	childDeltas := map[string]ChildDelta{}

	keys := sortedKeys(proposed)
	for _, key := range keys {
		newVal := proposed[key]

		// 1. Primary key: must not change.
		if key == pk {
			if !valuesEqual(cone.original[pk], newVal) {
				return nil, NewError(ErrIdentityChange, "cannot modify primary key "+pk, map[string]any{"field": pk})
			}
			continue
		}

		// 2. Tenant scope field: must not change.
		if tenantField != "" && key == tenantField {
			if owner, _ := cone.stored(tenantField); !valuesEqual(owner, newVal) {
				return nil, NewError(ErrScopeChangeForbidden, "cannot modify tenant scope field "+tenantField, map[string]any{"field": tenantField})
			}
			continue
		}

		// 3. Selected rim: read-only, echo allowed, mutation refused.
		if rim, isRim := spec.Rims[key]; isRim {
			if err := checkRimUnchanged(rim.Name, cone.original[key], newVal); err != nil {
				return nil, err
			}
			continue
		}

		// 4. Selected child collection.
		if cs, isChild := spec.Children[key]; isChild {
			delta, err := diffChildCollection(cone, cs, cone.original[key], newVal, opts)
			if err != nil {
				return nil, err
			}
			if !delta.IsEmpty() {
				childDeltas[key] = delta
			}
			continue
		}

		// 5. Unselected relationship (either declared write relationship or association).
		if _, isWRel := writeRels[key]; isWRel {
			return nil, NewError(ErrRelationshipNotSelected, "relationship "+key+" was not selected into this cone", map[string]any{"relationship": key})
		}
		if _, isAssoc := assocs[key]; isAssoc {
			return nil, NewError(ErrRelationshipNotSelected, "relationship "+key+" was not selected into this cone", map[string]any{"relationship": key})
		}

		// 6. Scalar field on root.
		if !spec.SelectedRootFields[key] && !slices.Contains(spec.Withheld, key) {
			if _, known := d.Source().Columns[key]; !known {
				return nil, NewError(ErrUnknownField, "unknown field "+key, map[string]any{"field": key})
			}
			// Field exists on domain but was not selected: reject if caller tries to mutate it.
			return nil, NewError(ErrFieldNotUpdatable, "field "+key+" was not selected into this cone", map[string]any{"field": key, "reason": "not_selected"})
		}

		if value, known := cone.stored(key); known && valuesEqual(value, newVal) {
			continue
		}

		if _, isHB := hostBound[key]; isHB {
			return nil, NewError(ErrHostBoundField, "field "+key+" is host-bound and cannot be modified", map[string]any{"field": key})
		}

		if !isFieldUpdatable(d, writeFields, key) {
			return nil, NewError(ErrFieldNotUpdatable, "field "+key+" is not updatable", map[string]any{"field": key})
		}

		rootSet[key] = newVal
	}

	noOp := len(rootSet) == 0 && len(childDeltas) == 0
	return &DiffResult{
		RootSet:  rootSet,
		Children: childDeltas,
		NoOp:     noOp,
	}, nil
}

func checkRimUnchanged(name string, orig, proposed any) error {
	if deepEqualValues(orig, proposed) {
		return nil
	}
	return NewError(ErrRelationshipNotWritable, "rim "+name+" is read-only", map[string]any{
		"relationship": name,
		"reason":       "rim_read_only",
	})
}

func diffChildCollection(cone *Cone, cs *ChildSpec, origRaw, propRaw any, opts UpdateOptions) (ChildDelta, error) {
	origList, _ := toMapSlice(origRaw)

	// Check explicit delta object shape: {"create": [...], "update": [...], "delete": [...]}
	if propMap, isMap := propRaw.(map[string]any); isMap && isExplicitDeltaMap(propMap) {
		if !cs.Writable {
			return ChildDelta{}, NewError(ErrRelationshipNotWritable, "relationship "+cs.Name+" is not writable", map[string]any{"relationship": cs.Name})
		}
		return diffExplicitDelta(cone, cs, origList, propMap, opts)
	}

	propList, ok := toMapSlice(propRaw)
	if !ok {
		return ChildDelta{}, NewError(ErrInvalidArgument, "relationship "+cs.Name+" must be a list of maps or explicit delta object", map[string]any{"relationship": cs.Name})
	}

	// Fast path: untouched list echoed back (allowed even for non-writable child).
	if !cs.Writable {
		if slicesEqualMaps(origList, propList) {
			return ChildDelta{}, nil
		}
		return ChildDelta{}, NewError(ErrRelationshipNotWritable, "relationship "+cs.Name+" is not writable", map[string]any{"relationship": cs.Name})
	}

	return diffFullSet(cone, cs, origList, propList, opts)
}

func diffFullSet(cone *Cone, cs *ChildSpec, origList, propList []map[string]any, opts UpdateOptions) (ChildDelta, error) {
	pk := cs.Spec.PrimaryKey
	origByID := make(map[string]map[string]any, len(origList))
	for _, row := range origList {
		origByID[canonicalID(row[pk])] = row
	}

	mode := resolveMode(cone.repo, cs.Name, opts.Mode)
	appendOnly := mode == "append_only"

	seenIDs := map[string]bool{}
	delta := ChildDelta{}

	for _, item := range propList {
		idVal, hasID := item[pk]
		if !hasID || isNilOrBlankID(idVal) {
			if !relAllowsOp(cs.RelSpec, "insert") {
				return ChildDelta{}, NewError(ErrRelationshipNotWritable, "relationship "+cs.Name+" does not allow inserts", map[string]any{"relationship": cs.Name, "operation": "insert"})
			}
			createRow, err := prepareChildCreate(cone, cs, item)
			if err != nil {
				return ChildDelta{}, err
			}
			delta.Creates = append(delta.Creates, createRow)
			continue
		}

		idKey := canonicalID(idVal)
		if seenIDs[idKey] {
			return ChildDelta{}, NewError(ErrDuplicateIdentity, "duplicate child identity "+idKey+" in "+cs.Name, map[string]any{"relationship": cs.Name, "id": idVal})
		}
		seenIDs[idKey] = true

		origRow, exists := origByID[idKey]
		if !exists {
			return ChildDelta{}, NewError(ErrUnknownChildIdentity, "unknown child identity "+idKey+" in "+cs.Name, map[string]any{"relationship": cs.Name, "id": idVal})
		}

		patch, changed, err := diffChildRow(cs, origRow, item)
		if err != nil {
			return ChildDelta{}, err
		}
		if changed {
			if appendOnly {
				return ChildDelta{}, NewError(ErrRelationshipNotWritable, "relationship "+cs.Name+" is append-only; existing rows cannot be updated", map[string]any{"relationship": cs.Name, "reason": "mode_append_only", "id": idVal})
			}
			if !relAllowsOp(cs.RelSpec, "update") {
				return ChildDelta{}, NewError(ErrRelationshipNotWritable, "relationship "+cs.Name+" does not allow updates", map[string]any{"relationship": cs.Name, "operation": "update"})
			}
			patch[pk] = origRow[pk]
			delta.Updates = append(delta.Updates, patch)
		}
	}

	// Check omitted children.
	for _, origRow := range origList {
		idKey := canonicalID(origRow[pk])
		if seenIDs[idKey] {
			continue
		}
		if appendOnly {
			return ChildDelta{}, NewError(ErrRelationshipDeleteForbidden, "relationship "+cs.Name+" is append-only; existing rows cannot be deleted", map[string]any{"relationship": cs.Name, "reason": "mode_append_only", "id": origRow[pk]})
		}
		if !relAllowsOp(cs.RelSpec, "delete") {
			return ChildDelta{}, NewError(ErrRelationshipDeleteForbidden, "relationship "+cs.Name+" does not allow deletes", map[string]any{"relationship": cs.Name, "id": origRow[pk]})
		}
		if !opts.AllowDelete {
			return ChildDelta{}, NewError(ErrChildOmitted, "child "+idKey+" in "+cs.Name+" was omitted without AllowDelete or explicit delete", map[string]any{"relationship": cs.Name, "id": origRow[pk]})
		}
		delta.Deletes = append(delta.Deletes, map[string]any{pk: origRow[pk]})
	}

	resultingCount := len(origList) - len(delta.Deletes) + len(delta.Creates)
	if err := checkMaxItems(cone.repo, cs, resultingCount); err != nil {
		return ChildDelta{}, err
	}

	return delta, nil
}

func diffExplicitDelta(cone *Cone, cs *ChildSpec, origList []map[string]any, raw map[string]any, opts UpdateOptions) (ChildDelta, error) {
	pk := cs.Spec.PrimaryKey
	origByID := make(map[string]map[string]any, len(origList))
	for _, row := range origList {
		origByID[canonicalID(row[pk])] = row
	}
	mode := resolveMode(cone.repo, cs.Name, opts.Mode)
	appendOnly := mode == "append_only"

	delta := ChildDelta{}

	if createsRaw, ok := raw["create"]; ok && createsRaw != nil {
		items, ok := toMapSlice(createsRaw)
		if !ok {
			return ChildDelta{}, NewError(ErrInvalidArgument, "delta create must be a list of maps", map[string]any{"relationship": cs.Name})
		}
		if len(items) > 0 && !relAllowsOp(cs.RelSpec, "insert") {
			return ChildDelta{}, NewError(ErrRelationshipNotWritable, "relationship "+cs.Name+" does not allow inserts", map[string]any{"relationship": cs.Name, "operation": "insert"})
		}
		for _, item := range items {
			row, err := prepareChildCreate(cone, cs, item)
			if err != nil {
				return ChildDelta{}, err
			}
			delta.Creates = append(delta.Creates, row)
		}
	}

	seenUpdate := map[string]bool{}
	if updatesRaw, ok := raw["update"]; ok && updatesRaw != nil {
		items, ok := toMapSlice(updatesRaw)
		if !ok {
			return ChildDelta{}, NewError(ErrInvalidArgument, "delta update must be a list of maps", map[string]any{"relationship": cs.Name})
		}
		if len(items) > 0 {
			if appendOnly {
				return ChildDelta{}, NewError(ErrRelationshipNotWritable, "relationship "+cs.Name+" is append-only", map[string]any{"relationship": cs.Name, "reason": "mode_append_only"})
			}
			if !relAllowsOp(cs.RelSpec, "update") {
				return ChildDelta{}, NewError(ErrRelationshipNotWritable, "relationship "+cs.Name+" does not allow updates", map[string]any{"relationship": cs.Name, "operation": "update"})
			}
		}
		for _, item := range items {
			idVal, hasID := item[pk]
			if !hasID || isNilOrBlankID(idVal) {
				return ChildDelta{}, NewError(ErrInvalidIdentity, "delta update item missing "+pk, map[string]any{"relationship": cs.Name})
			}
			idKey := canonicalID(idVal)
			if seenUpdate[idKey] {
				return ChildDelta{}, NewError(ErrDuplicateIdentity, "duplicate update identity "+idKey, map[string]any{"relationship": cs.Name, "id": idVal})
			}
			seenUpdate[idKey] = true
			origRow, exists := origByID[idKey]
			if !exists {
				return ChildDelta{}, NewError(ErrUnknownChildIdentity, "unknown child identity "+idKey, map[string]any{"relationship": cs.Name, "id": idVal})
			}
			patch, changed, err := diffChildRow(cs, origRow, item)
			if err != nil {
				return ChildDelta{}, err
			}
			if changed {
				patch[pk] = origRow[pk]
				delta.Updates = append(delta.Updates, patch)
			}
		}
	}

	seenDelete := map[string]bool{}
	if deletesRaw, ok := raw["delete"]; ok && deletesRaw != nil {
		items, ok := toMapSlice(deletesRaw)
		if !ok {
			return ChildDelta{}, NewError(ErrInvalidArgument, "delta delete must be a list of maps", map[string]any{"relationship": cs.Name})
		}
		if len(items) > 0 {
			if appendOnly {
				return ChildDelta{}, NewError(ErrRelationshipDeleteForbidden, "relationship "+cs.Name+" is append-only", map[string]any{"relationship": cs.Name, "reason": "mode_append_only"})
			}
			if !relAllowsOp(cs.RelSpec, "delete") {
				return ChildDelta{}, NewError(ErrRelationshipDeleteForbidden, "relationship "+cs.Name+" does not allow deletes", map[string]any{"relationship": cs.Name})
			}
		}
		for _, item := range items {
			idVal, hasID := item[pk]
			if !hasID || isNilOrBlankID(idVal) {
				return ChildDelta{}, NewError(ErrInvalidIdentity, "delta delete item missing "+pk, map[string]any{"relationship": cs.Name})
			}
			idKey := canonicalID(idVal)
			if seenDelete[idKey] {
				return ChildDelta{}, NewError(ErrDuplicateIdentity, "duplicate delete identity "+idKey, map[string]any{"relationship": cs.Name, "id": idVal})
			}
			seenDelete[idKey] = true
			origRow, exists := origByID[idKey]
			if !exists {
				return ChildDelta{}, NewError(ErrUnknownChildIdentity, "unknown child identity "+idKey, map[string]any{"relationship": cs.Name, "id": idVal})
			}
			delta.Deletes = append(delta.Deletes, map[string]any{pk: origRow[pk]})
		}
	}

	resultingCount := len(origList) - len(delta.Deletes) + len(delta.Creates)
	if err := checkMaxItems(cone.repo, cs, resultingCount); err != nil {
		return ChildDelta{}, err
	}

	return delta, nil
}

func prepareChildCreate(cone *Cone, cs *ChildSpec, item map[string]any) (map[string]any, error) {
	cd := cs.Domain
	pk := cs.Spec.PrimaryKey
	tenantField := tenantFieldFor(cd)
	hostBound := cd.Writes().HostBoundFields
	writeFields := cd.Writes().Fields

	out := map[string]any{}
	for _, key := range sortedKeys(item) {
		val := item[key]
		if key == pk && isNilOrBlankID(val) {
			continue
		}
		if _, isRim := cs.Spec.Rims[key]; isRim {
			return nil, NewError(ErrRelationshipNotWritable, "cannot set read-only rim "+key+" on child "+cs.Name, map[string]any{"relationship": key, "reason": "rim_read_only"})
		}
		if key == cs.ChildKey {
			if owner, _ := cone.stored(cs.ParentKey); !valuesEqual(owner, val) {
				return nil, NewError(ErrParentReassignmentForbidden, "cannot assign child "+cs.Name+" to a different parent", map[string]any{"relationship": cs.Name, "field": key})
			}
			continue
		}
		if tenantField != "" && key == tenantField {
			scoped := cone.session != nil && !cone.session.unscoped
			owner, known := cone.stored(tenantFieldFor(cone.spec.Domain))
			if scoped {
				owner, known = cone.session.tenant, true
			}
			if known && !valuesEqual(owner, val) {
				return nil, NewError(ErrScopeChangeForbidden, "cannot set cross-tenant scope on child "+cs.Name, map[string]any{"relationship": cs.Name, "field": key})
			}
			if scoped {
				// The session stores its own tenant.
				continue
			}
		}
		if _, isHB := hostBound[key]; isHB {
			return nil, NewError(ErrHostBoundField, "child field "+key+" is host-bound", map[string]any{"relationship": cs.Name, "field": key})
		}
		if _, known := cd.Source().Columns[key]; !known {
			return nil, NewError(ErrUnknownField, "unknown field "+key+" on child "+cs.Name, map[string]any{"relationship": cs.Name, "field": key})
		}
		if !isFieldInsertable(cd, writeFields, key) {
			return nil, NewError(ErrFieldNotUpdatable, "field "+key+" is not insertable on child "+cs.Name, map[string]any{"relationship": cs.Name, "field": key})
		}
		out[key] = val
	}

	if cone.repo != nil {
		if binds := cone.repo.policy.BindOnCreate[cs.Name]; len(binds) > 0 {
			for childField, parentField := range binds {
				if pv, ok := cone.stored(parentField); ok {
					out[childField] = pv
				}
			}
		}
	}

	return out, nil
}

func diffChildRow(cs *ChildSpec, origRow, item map[string]any) (map[string]any, bool, error) {
	cd := cs.Domain
	pk := cs.Spec.PrimaryKey
	tenantField := tenantFieldFor(cd)
	hostBound := cd.Writes().HostBoundFields
	writeFields := cd.Writes().Fields

	patch := map[string]any{}
	for _, key := range sortedKeys(item) {
		val := item[key]
		if key == pk {
			if !valuesEqual(origRow[pk], val) {
				return nil, false, NewError(ErrIdentityChange, "cannot modify child primary key "+pk, map[string]any{"relationship": cs.Name, "field": pk})
			}
			continue
		}
		if key == cs.ChildKey {
			if !valuesEqual(origRow[cs.ChildKey], val) {
				return nil, false, NewError(ErrParentReassignmentForbidden, "cannot reassign child "+cs.Name+" to another parent", map[string]any{"relationship": cs.Name, "field": key})
			}
			continue
		}
		if tenantField != "" && key == tenantField {
			if !valuesEqual(origRow[tenantField], val) {
				return nil, false, NewError(ErrScopeChangeForbidden, "cannot modify child tenant scope "+tenantField, map[string]any{"relationship": cs.Name, "field": key})
			}
			continue
		}
		if rim, isRim := cs.Spec.Rims[key]; isRim {
			if err := checkRimUnchanged(rim.Name, origRow[key], val); err != nil {
				return nil, false, err
			}
			continue
		}
		if !cs.Spec.SelectedRootFields[key] && !slices.Contains(cs.Spec.Withheld, key) {
			if _, known := cd.Source().Columns[key]; !known {
				return nil, false, NewError(ErrUnknownField, "unknown field "+key+" on child "+cs.Name, map[string]any{"relationship": cs.Name, "field": key})
			}
			return nil, false, NewError(ErrFieldNotUpdatable, "child field "+key+" was not selected", map[string]any{"relationship": cs.Name, "field": key, "reason": "not_selected"})
		}
		if value, known := origRow[key]; known && valuesEqual(value, val) {
			continue
		}
		if _, isHB := hostBound[key]; isHB {
			return nil, false, NewError(ErrHostBoundField, "child field "+key+" is host-bound", map[string]any{"relationship": cs.Name, "field": key})
		}
		if !isFieldUpdatable(cd, writeFields, key) {
			return nil, false, NewError(ErrFieldNotUpdatable, "child field "+key+" is not updatable", map[string]any{"relationship": cs.Name, "field": key})
		}
		patch[key] = val
	}
	return patch, len(patch) > 0, nil
}

func checkMaxItems(r *Repo, cs *ChildSpec, count int) error {
	limit := 0
	if cs.RelSpec.MaxItems != nil && *cs.RelSpec.MaxItems > 0 {
		limit = *cs.RelSpec.MaxItems
	}
	if r != nil {
		if configured := r.policy.MaxItems[cs.Name]; configured > 0 && (limit == 0 || configured < limit) {
			limit = configured
		}
	}
	if limit > 0 && count > limit {
		return NewError(ErrInvalidArgument, fmt.Sprintf("relationship %s exceeds max_items (%d > %d)", cs.Name, count, limit), map[string]any{
			"relationship": cs.Name,
			"max_items":    limit,
			"actual":       count,
		})
	}
	return nil
}

func resolveMode(r *Repo, relName, optMode string) string {
	if optMode != "" {
		return optMode
	}
	if r != nil {
		if modes := r.policy.Modes[relName]; len(modes) > 0 {
			if modes["append_only"] && !modes["full_set"] {
				return "append_only"
			}
		}
	}
	return "full_set"
}

func isExplicitDeltaMap(m map[string]any) bool {
	if len(m) == 0 {
		return false
	}
	for k := range m {
		if k != "create" && k != "update" && k != "delete" {
			return false
		}
	}
	return true
}

func relAllowsOp(rel domain.WriteRelationship, op string) bool {
	for _, a := range rel.AllowedOps {
		switch strings.ToLower(strings.TrimSpace(a)) {
		case op:
			return true
		case "create":
			if op == "insert" {
				return true
			}
		}
	}
	return false
}

func isFieldUpdatable(d *domain.Domain, fields map[string]domain.WriteField, name string) bool {
	if fields == nil {
		return true
	}
	f, ok := fields[name]
	if !ok {
		return false
	}
	if f.Immutable || f.ServerManaged || f.WriteOnce {
		return false
	}
	return f.Updatable
}

func isFieldInsertable(d *domain.Domain, fields map[string]domain.WriteField, name string) bool {
	if fields == nil {
		return true
	}
	f, ok := fields[name]
	if !ok {
		return false
	}
	if f.ServerManaged {
		return false
	}
	return f.Insertable
}

func tenantFieldFor(d *domain.Domain) string {
	if d == nil {
		return ""
	}
	if tf := d.Writes().Scope.Tenant.FieldID(); tf != "" {
		return tf
	}
	return d.Source().TenantField
}

func isNilOrBlankID(v any) bool {
	if v == nil {
		return true
	}
	if s, ok := v.(string); ok {
		return strings.TrimSpace(s) == ""
	}
	return false
}

// valuesEqual compares two scalar values with numeric/JSON-number awareness
// (e.g., int64(5) == float64(5) == json.Number("5"), while "5" != 5).
func valuesEqual(a, b any) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	if fa, okA := asFloat64(a); okA {
		if fb, okB := asFloat64(b); okB {
			return math.Abs(fa-fb) == 0
		}
		return false
	}
	return reflect.DeepEqual(a, b)
}

func deepEqualValues(a, b any) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	ma, okA := a.(map[string]any)
	mb, okB := b.(map[string]any)
	if okA && okB {
		if len(ma) != len(mb) {
			return false
		}
		for k, va := range ma {
			vb, exists := mb[k]
			if !exists || !deepEqualValues(va, vb) {
				return false
			}
		}
		return true
	}
	sa, okSA := toMapSlice(a)
	sb, okSB := toMapSlice(b)
	if okSA && okSB {
		return slicesEqualMaps(sa, sb)
	}
	return valuesEqual(a, b)
}

func slicesEqualMaps(a, b []map[string]any) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !deepEqualValues(a[i], b[i]) {
			return false
		}
	}
	return true
}

func asFloat64(v any) (float64, bool) {
	switch t := v.(type) {
	case int:
		return float64(t), true
	case int8:
		return float64(t), true
	case int16:
		return float64(t), true
	case int32:
		return float64(t), true
	case int64:
		return float64(t), true
	case uint:
		return float64(t), true
	case uint8:
		return float64(t), true
	case uint16:
		return float64(t), true
	case uint32:
		return float64(t), true
	case uint64:
		return float64(t), true
	case float32:
		return float64(t), true
	case float64:
		return t, true
	case json.Number:
		f, err := strconv.ParseFloat(t.String(), 64)
		return f, err == nil
	default:
		return 0, false
	}
}

func toMapSlice(v any) ([]map[string]any, bool) {
	if v == nil {
		return nil, false
	}
	if ms, ok := v.([]map[string]any); ok {
		return ms, true
	}
	if anySlice, ok := v.([]any); ok {
		out := make([]map[string]any, 0, len(anySlice))
		for _, el := range anySlice {
			m, ok := el.(map[string]any)
			if !ok {
				return nil, false
			}
			out = append(out, m)
		}
		return out, true
	}
	return nil, false
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func deepCloneMap(in map[string]any) map[string]any {
	if in == nil {
		return nil
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = deepCloneVal(v)
	}
	return out
}

func deepCloneVal(v any) any {
	switch t := v.(type) {
	case map[string]any:
		return deepCloneMap(t)
	case []map[string]any:
		cp := make([]map[string]any, len(t))
		for i, item := range t {
			cp[i] = deepCloneMap(item)
		}
		return cp
	case []any:
		cp := make([]any, len(t))
		for i, item := range t {
			cp[i] = deepCloneVal(item)
		}
		return cp
	default:
		return v
	}
}
