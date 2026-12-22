package repo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	selecto "github.com/seeken/selecto-go"
	"github.com/seeken/selecto-go/domain"
	"github.com/seeken/selecto-go/expr"
	"github.com/seeken/selecto-go/fault"
	"github.com/seeken/selecto-go/query"
)

type stubQueryAdapter struct{}

func (stubQueryAdapter) CompileQuery(context.Context, query.Query, selecto.Bindings) (selecto.Statement, error) {
	return selecto.Statement{}, nil
}

func (stubQueryAdapter) ExecuteQuery(context.Context, selecto.Statement) (selecto.QueryResult, error) {
	return selecto.QueryResult{}, nil
}

func buildTestDomains(t *testing.T) (*domain.Domain, *domain.Domain) {
	t.Helper()

	choiceDecl := domain.Declaration{
		SchemaVersion: 1,
		Name:          "option_choices",
		Schemas:       map[string]domain.Relation{},
		Joins:         map[string]domain.Join{},
		Source: domain.Relation{
			SourceTable: "option_choices",
			PrimaryKey:  "id",
			TenantField: "tenant_id",
			Fields:      []string{"id", "tenant_id", "group_id", "label", "price_cents", "event_code", "audit_tag"},
			Columns: map[string]domain.Column{
				"id":          {Type: "integer"},
				"tenant_id":   {Type: "integer"},
				"group_id":    {Type: "integer"},
				"label":       {Type: "string"},
				"price_cents": {Type: "integer"},
				"event_code":  {Type: "string"},
				"audit_tag":   {Type: "string"},
			},
		},
		Writes: domain.Writes{
			Operations: map[string]domain.WriteOperation{
				"insert": {Enabled: true},
				"update": {Enabled: true, RequireFilter: true},
				"delete": {Enabled: true, RequireFilter: true},
			},
			Scope: domain.WriteScope{
				Tenant: &domain.TenantScope{Required: true, Field: "tenant_id"},
			},
			HostBoundFields: map[string]domain.HostBoundField{
				"audit_tag": {Mode: "created_by", Source: []string{"context", "audit_tag"}},
			},
			Fields: map[string]domain.WriteField{
				"id":          {Insertable: false, Updatable: false, Immutable: true},
				"tenant_id":   {Insertable: true, Updatable: false, Immutable: true},
				"group_id":    {Insertable: true, Updatable: false, Immutable: true},
				"label":       {Insertable: true, Updatable: true},
				"price_cents": {Insertable: true, Updatable: true},
				"event_code":  {Insertable: true, Updatable: false, Immutable: true},
				"audit_tag":   {Insertable: false, Updatable: false},
			},
		},
	}
	choiceDomain, err := choiceDecl.Load()
	if err != nil {
		t.Fatalf("choice domain: %v", err)
	}

	maxFive := 5
	groupDecl := domain.Declaration{
		SchemaVersion: 1,
		Name:          "option_groups",
		Joins: map[string]domain.Join{
			"discount": {Type: "left"},
		},
		Source: domain.Relation{
			SourceTable: "option_groups",
			PrimaryKey:  "id",
			TenantField: "tenant_id",
			Fields:      []string{"id", "tenant_id", "event_code", "title", "discount_id", "locked_code", "host_actor"},
			Columns: map[string]domain.Column{
				"id":          {Type: "integer"},
				"tenant_id":   {Type: "integer"},
				"event_code":  {Type: "string"},
				"title":       {Type: "string"},
				"discount_id": {Type: "integer"},
				"locked_code": {Type: "string"},
				"host_actor":  {Type: "string"},
			},
			Associations: map[string]domain.Association{
				"discount": {
					Queryable:   "discounts",
					OwnerKey:    "discount_id",
					RelatedKey:  "id",
					Cardinality: "one",
				},
				"choices": {
					Queryable:   "option_choices",
					OwnerKey:    "id",
					RelatedKey:  "group_id",
					Cardinality: "many",
				},
			},
		},
		Schemas: map[string]domain.Relation{
			"discounts": {
				SourceTable: "discounts",
				PrimaryKey:  "id",
				Fields:      []string{"id", "code", "percent_off"},
				Columns: map[string]domain.Column{
					"id":          {Type: "integer"},
					"code":        {Type: "string"},
					"percent_off": {Type: "integer"},
				},
			},
			"option_choices": choiceDecl.Source,
		},
		Writes: domain.Writes{
			Operations: map[string]domain.WriteOperation{
				"insert": {Enabled: true},
				"update": {Enabled: true, RequireFilter: true},
				"delete": {Enabled: true, RequireFilter: true},
			},
			Scope: domain.WriteScope{
				Tenant: &domain.TenantScope{Required: true, Field: "tenant_id"},
			},
			HostBoundFields: map[string]domain.HostBoundField{
				"host_actor": {Mode: "created_by", Source: []string{"context", "actor_id"}},
			},
			Fields: map[string]domain.WriteField{
				"id":          {Insertable: false, Updatable: false, Immutable: true},
				"tenant_id":   {Insertable: true, Updatable: false, Immutable: true},
				"event_code":  {Insertable: true, Updatable: false, Immutable: true},
				"title":       {Insertable: true, Updatable: true},
				"discount_id": {Insertable: true, Updatable: true},
				"locked_code": {Insertable: true, Updatable: false, Immutable: true},
				"host_actor":  {Insertable: false, Updatable: false},
			},
			Relationships: map[string]domain.WriteRelationship{
				"choices": {
					Writable:       true,
					Enabled:        true,
					Cardinality:    "many",
					Ownership:      "owned",
					AllowedOps:     []string{"insert", "update", "delete"},
					Domain:         choiceDomain,
					ParentKey:      "id",
					ChildKey:       "group_id",
					IdentityFields: []string{"id"},
					Strategy:       "sync",
					MaxItems:       &maxFive,
				},
			},
		},
	}
	groupDomain, err := groupDecl.Load()
	if err != nil {
		t.Fatalf("group domain: %v", err)
	}
	return groupDomain, choiceDomain
}

func sampleCone(t *testing.T, opts ...Option) *Cone {
	t.Helper()
	groupDomain, _ := buildTestDomains(t)
	r := Define(groupDomain, opts...)
	q := r.Query(nil).Select(
		"id", "tenant_id", "event_code", "title", "discount_id", "locked_code", "host_actor",
		"discount.id", "discount.code", "discount.percent_off",
		"choices.id", "choices.tenant_id", "choices.group_id", "choices.label", "choices.price_cents",
	)
	spec, err := buildSpec(groupDomain, q, modeCone)
	if err != nil {
		t.Fatalf("buildSpec: %v", err)
	}
	orig := map[string]any{
		"id":          int64(10),
		"tenant_id":   int64(7),
		"event_code":  "ES2026",
		"title":       "Meals",
		"discount_id": int64(3),
		"locked_code": "LOCK-1",
		"host_actor":  "sys",
		"discount": map[string]any{
			"id":          int64(3),
			"code":        "EARLY",
			"percent_off": int64(15),
		},
		"choices": []map[string]any{
			{"id": int64(101), "tenant_id": int64(7), "group_id": int64(10), "label": "Veg", "price_cents": int64(2500)},
			{"id": int64(102), "tenant_id": int64(7), "group_id": int64(10), "label": "Meat", "price_cents": int64(3000)},
		},
	}
	return &Cone{
		repo:        r,
		spec:        spec,
		id:          int64(10),
		rowRevision: "sr1_rev_1",
		original:    deepCloneMap(orig),
		data:        deepCloneMap(orig),
	}
}

func assertCode(t *testing.T, err error, want fault.Code) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error %q, got nil", want)
	}
	if !errors.Is(err, want) {
		t.Fatalf("expected code %q, got %q (%v)", want, EffectiveCodeOf(err), err)
	}
}

func TestSessionFailClosedWithoutTenant(t *testing.T) {
	_, err := NewSession(stubQueryAdapter{})
	assertCode(t, err, ErrMissingTenant)

	s, err := NewSession(stubQueryAdapter{}, WithUnscoped())
	if err != nil || s == nil {
		t.Fatalf("expected unscoped session to succeed, got %v", err)
	}
	s, err = NewSession(stubQueryAdapter{}, WithTenant(42))
	if err != nil || s == nil {
		t.Fatalf("expected tenant session to succeed, got %v", err)
	}
}

func TestStaticSpecConeRefusalsVsRows(t *testing.T) {
	groupDomain, _ := buildTestDomains(t)
	r := Define(groupDomain)

	cases := []struct {
		name string
		q    *Query
	}{
		{"group_by", r.Query(nil).Select("title").GroupBy("title")},
		{"distinct", r.Query(nil).Select("title").Distinct()},
		{"select_expr", r.Query(nil).Select("title").SelectExpr(expr.Count("id").As("n"))},
		{"to_many_where", r.Query(nil).Select("id", "title").Where(expr.Eq("choices.label", "Veg"))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := buildSpec(groupDomain, tc.q, modeCone)
			assertCode(t, err, ErrQueryNotUpdatable)
			if _, err := buildSpec(groupDomain, tc.q, modeRows); err != nil {
				t.Fatalf("expected modeRows to accept %s, got %v", tc.name, err)
			}
		})
	}
}

func TestDiffSharedInvariants(t *testing.T) {
	t.Run("clean echo including json.Number numeric parity is no-op", func(t *testing.T) {
		cone := sampleCone(t)
		prop := cone.Data()
		prop["id"] = json.Number("10")
		prop["discount_id"] = float64(3)
		prop["choices"].([]map[string]any)[0]["price_cents"] = json.Number("2500")

		diff, err := Diff(cone, prop, UpdateOptions{})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !diff.NoOp {
			t.Fatalf("expected NoOp=true, got %+v", diff)
		}
	})

	t.Run("rim mutation refused as rim_read_only", func(t *testing.T) {
		cone := sampleCone(t)
		prop := cone.Data()
		prop["discount"].(map[string]any)["code"] = "HACKED"
		_, err := Diff(cone, prop, UpdateOptions{})
		assertCode(t, err, ErrRelationshipNotWritable)
	})

	t.Run("unselected relationship refused", func(t *testing.T) {
		groupDomain, _ := buildTestDomains(t)
		r := Define(groupDomain)
		spec, err := buildSpec(groupDomain, r.Query(nil).Select("id", "title"), modeCone)
		if err != nil {
			t.Fatalf("spec: %v", err)
		}
		cone := &Cone{
			repo:     r,
			spec:     spec,
			id:       int64(10),
			original: map[string]any{"id": int64(10), "title": "Meals"},
			data:     map[string]any{"id": int64(10), "title": "Meals"},
		}
		prop := cone.Data()
		prop["choices"] = []map[string]any{{"label": "Sneaky"}}
		_, err = Diff(cone, prop, UpdateOptions{})
		assertCode(t, err, ErrRelationshipNotSelected)
	})

	t.Run("immutable and host-bound fields refused", func(t *testing.T) {
		cone := sampleCone(t)
		prop := cone.Data()
		prop["locked_code"] = "CHANGED"
		_, err := Diff(cone, prop, UpdateOptions{})
		assertCode(t, err, ErrFieldNotUpdatable)

		prop2 := cone.Data()
		prop2["host_actor"] = "attacker"
		_, err = Diff(cone, prop2, UpdateOptions{})
		assertCode(t, err, ErrHostBoundField)
	})

	t.Run("identity and scope changes refused", func(t *testing.T) {
		cone := sampleCone(t)
		prop := cone.Data()
		prop["id"] = int64(999)
		_, err := Diff(cone, prop, UpdateOptions{})
		assertCode(t, err, ErrIdentityChange)

		prop2 := cone.Data()
		prop2["tenant_id"] = int64(8)
		_, err = Diff(cone, prop2, UpdateOptions{})
		assertCode(t, err, ErrScopeChangeForbidden)
	})

	t.Run("child omission requires AllowDelete or explicit delete", func(t *testing.T) {
		cone := sampleCone(t)
		prop := cone.Data()
		prop["choices"] = prop["choices"].([]map[string]any)[:1]

		_, err := Diff(cone, prop, UpdateOptions{})
		assertCode(t, err, ErrChildOmitted)

		diff, err := Diff(cone, prop, UpdateOptions{AllowDelete: true})
		if err != nil {
			t.Fatalf("allow delete failed: %v", err)
		}
		if len(diff.Children["choices"].Deletes) != 1 {
			t.Fatalf("expected 1 delete, got %+v", diff.Children["choices"])
		}
	})

	t.Run("explicit delta allows omitting untouched siblings", func(t *testing.T) {
		cone := sampleCone(t, WithBindOnCreate("choices", map[string]string{"event_code": "event_code"}))
		prop := cone.Data()
		prop["choices"] = map[string]any{
			"create": []map[string]any{{"label": "Vegan", "price_cents": 2700}},
			"update": []map[string]any{{"id": 101, "price_cents": 2600}},
			"delete": []map[string]any{{"id": 102}},
		}
		diff, err := Diff(cone, prop, UpdateOptions{})
		if err != nil {
			t.Fatalf("explicit delta failed: %v", err)
		}
		cd := diff.Children["choices"]
		if len(cd.Creates) != 1 || cd.Creates[0]["event_code"] != "ES2026" {
			t.Fatalf("expected bind_on_create event_code=ES2026 on created child, got %+v", cd.Creates)
		}
		if len(cd.Updates) != 1 || cd.Updates[0]["price_cents"] != 2600 {
			t.Fatalf("unexpected update delta: %+v", cd.Updates)
		}
		if len(cd.Deletes) != 1 || canonicalID(cd.Deletes[0]["id"]) != "102" {
			t.Fatalf("unexpected delete delta: %+v", cd.Deletes)
		}
	})

	t.Run("duplicate, unknown, and parent-reassignment child refusals", func(t *testing.T) {
		cone := sampleCone(t)
		prop := cone.Data()
		list := prop["choices"].([]map[string]any)
		prop["choices"] = []map[string]any{list[0], list[0]}
		_, err := Diff(cone, prop, UpdateOptions{AllowDelete: true})
		assertCode(t, err, ErrDuplicateIdentity)

		prop2 := cone.Data()
		prop2["choices"] = append(prop2["choices"].([]map[string]any), map[string]any{"id": int64(9999), "label": "Ghost"})
		_, err = Diff(cone, prop2, UpdateOptions{})
		assertCode(t, err, ErrUnknownChildIdentity)

		prop3 := cone.Data()
		prop3["choices"].([]map[string]any)[0]["group_id"] = int64(99)
		_, err = Diff(cone, prop3, UpdateOptions{})
		assertCode(t, err, ErrParentReassignmentForbidden)
	})

	t.Run("append_only mode refuses updates and deletes while allowing creates", func(t *testing.T) {
		cone := sampleCone(t, WithModes("choices", "append_only"))

		propCreate := cone.Data()
		propCreate["choices"] = append(propCreate["choices"].([]map[string]any), map[string]any{"label": "Extra", "price_cents": 100})
		diff, err := Diff(cone, propCreate, UpdateOptions{})
		if err != nil || len(diff.Children["choices"].Creates) != 1 {
			t.Fatalf("expected append_only create to succeed, got diff=%+v err=%v", diff, err)
		}

		propUpdate := cone.Data()
		propUpdate["choices"].([]map[string]any)[0]["label"] = "Edited"
		_, err = Diff(cone, propUpdate, UpdateOptions{})
		assertCode(t, err, ErrRelationshipNotWritable)

		propDelete := cone.Data()
		propDelete["choices"] = propDelete["choices"].([]map[string]any)[:1]
		_, err = Diff(cone, propDelete, UpdateOptions{AllowDelete: true})
		assertCode(t, err, ErrRelationshipDeleteForbidden)
	})

	t.Run("max_items enforced", func(t *testing.T) {
		cone := sampleCone(t, WithMaxItems("choices", 2))
		prop := cone.Data()
		prop["choices"] = append(prop["choices"].([]map[string]any), map[string]any{"label": "Overflow", "price_cents": 100})
		_, err := Diff(cone, prop, UpdateOptions{})
		assertCode(t, err, ErrInvalidArgument)
	})

	t.Run("If-Match precondition checks", func(t *testing.T) {
		cone := sampleCone(t)
		_, err := Diff(cone, cone.Data(), UpdateOptions{RequireIfMatch: true})
		assertCode(t, err, ErrRowRevisionRequired)

		_, err = Diff(cone, cone.Data(), UpdateOptions{IfMatch: "sr1_wrong", RequireIfMatch: true})
		assertCode(t, err, ErrStaleRevision)

		diff, err := Diff(cone, cone.Data(), UpdateOptions{IfMatch: "sr1_rev_1", RequireIfMatch: true})
		if err != nil || !diff.NoOp {
			t.Fatalf("expected matching If-Match to pass, got diff=%+v err=%v", diff, err)
		}
	})

	t.Run("randomized echo and omission invariants", func(t *testing.T) {
		for n := 1; n <= 5; n++ {
			cone := sampleCone(t)
			choices := make([]map[string]any, 0, n)
			for i := 1; i <= n; i++ {
				choices = append(choices, map[string]any{
					"id": int64(200 + i), "tenant_id": int64(7), "group_id": int64(10),
					"label": fmt.Sprintf("Choice-%d", i), "price_cents": int64(i * 100),
				})
			}
			cone.original["choices"] = deepCloneVal(choices)
			cone.data["choices"] = deepCloneVal(choices)

			// Full echo is always NoOp.
			diff, err := Diff(cone, cone.Data(), UpdateOptions{})
			if err != nil || !diff.NoOp {
				t.Fatalf("n=%d echo failed: diff=%+v err=%v", n, diff, err)
			}

			// Dropping any single child without AllowDelete always returns ErrChildOmitted.
			dropped := cone.Data()
			dropped["choices"] = choices[:n-1]
			_, err = Diff(cone, dropped, UpdateOptions{})
			assertCode(t, err, ErrChildOmitted)
		}
	})
}
