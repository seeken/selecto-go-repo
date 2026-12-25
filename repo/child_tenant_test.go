package repo_test

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	selecto "github.com/seeken/selecto-go"
	"github.com/seeken/selecto-go-repo/repo"
	"github.com/seeken/selecto-go/expr"
	"github.com/seeken/selecto-go/fault"
	"github.com/seeken/selecto-go/sqlite"
)

const tenantTables = `
CREATE TABLE sales (id INTEGER PRIMARY KEY, tenant_id INTEGER, number TEXT, min_qty INTEGER, region TEXT);
CREATE TABLE lines (id INTEGER PRIMARY KEY, tenant_id INTEGER, sale_id INTEGER, sale_number TEXT, kind TEXT, qty INTEGER, region TEXT, sku TEXT);
CREATE TABLE parts (id INTEGER PRIMARY KEY, tenant_id INTEGER, line_id INTEGER, state TEXT, max_qty INTEGER);
INSERT INTO sales (id, tenant_id, number) VALUES (1, 7, 'n1'), (2, 8, 'n1'), (3, NULL, 'n3');
INSERT INTO lines (id, tenant_id, sale_id, sale_number, sku) VALUES (1, 7, 1, 'n1', 'own'), (2, 8, 1, 'n1', 'far'), (3, NULL, 1, 'n1', 'none'), (4, 8, 2, 'n1', 'other'), (5, NULL, 3, 'n3', 'null');
INSERT INTO parts (id, tenant_id, line_id, state) VALUES (1, 7, 1, 'x'), (2, 8, 1, 'y');`

// tenantContract describes sales, their lines and the lines' parts, all with a
// tenant column.
func tenantContract(association object) object {
	sale := saleDomain("sales", "id:integer", "tenant_id:integer", "number:string")
	line := saleDomain("lines", "id:integer", "tenant_id:integer", "sale_id:integer", "sale_number:string", "sku:string")
	part := saleDomain("parts", "id:integer", "tenant_id:integer", "line_id:integer", "state:string")
	for _, contract := range []object{sale, line, part} {
		contract["source"].(object)["tenant_field"] = "tenant_id"
	}
	owns(line, "parts", part, "line_id", nil)
	owns(sale, "lines", line, "sale_id", association)
	return sale
}

var authoredTenant = object{"source_scope_key": "tenant_id", "target_scope_key": "tenant_id"}

func eachTenantSale(t *testing.T, test func(t *testing.T, mine, every *repo.Session, db *sql.DB)) {
	t.Helper()
	eachAdapter(t, func(t *testing.T, adapter selecto.QueryAdapter, db *sql.DB) {
		if _, err := db.Exec(tenantTables); err != nil {
			t.Fatal(err)
		}
		test(t, sessionFor(t, adapter, repo.WithTenant(7)), sessionFor(t, adapter, repo.WithUnscoped()), db)
	})
}

func skusOf(rows []map[string]any) string {
	var out []string
	for _, row := range rows {
		var skus []string
		for _, line := range row["lines"].([]map[string]any) {
			skus = append(skus, line["sku"].(string))
		}
		out = append(out, strings.Join(skus, " "))
	}
	return strings.Join(out, "|")
}

func salesByNumber() object {
	byNumber := tenantContract(object{"owner_key": "number", "related_key": "sale_number"})
	relationship := section(byNumber, "writes", "relationships", "lines")
	relationship["parent_key"], relationship["child_key"] = "number", "sale_number"
	return byNumber
}

func TestTenantWritesByNumber(t *testing.T) {
	ctx := context.Background()
	for _, unique := range []bool{false, true} {
		contract := salesByNumber()
		name := "shared number"
		if unique {
			name = "unique number"
			section(contract, "writes", "operations")["upsert"] = object{"enabled": true, "conflict_targets": []any{[]any{"number"}}}
		}
		sales := repo.Define(parseContract(t, contract))
		t.Run(name, func(t *testing.T) {
			eachAdapter(t, func(t *testing.T, adapter selecto.QueryAdapter, db *sql.DB) {
				fixture := tenantTables
				if unique {
					fixture += `
UPDATE sales SET number = 'n2' WHERE id = 2;
UPDATE lines SET sale_number = 'n2' WHERE id = 4;
CREATE UNIQUE INDEX sale_numbers ON sales(number);`
				}
				if _, err := db.Exec(fixture); err != nil {
					t.Fatal(err)
				}
				mine := sessionFor(t, adapter, repo.WithTenant(7))
				cone, err := sales.Query(mine).Select("number", "lines.sku").FindCone(ctx, 1)
				if err != nil || lineSkus(cone) != "own" {
					t.Fatalf("expected only the tenant's line: %v, %v", cone, err)
				}
				write := func(id int) func() (*repo.Cone, error) {
					return func() (*repo.Cone, error) {
						return cone.Update(ctx, object{"lines": object{"update": rows(object{"id": id, "sku": "edited"})}}, repo.UpdateOptions{})
					}
				}
				refusedWrite(t, db, "foreign line", repo.ErrUnknownChildIdentity, 409, write(2))
				if !unique {
					code := fault.ErrInvalidDomain
					if _, ok := adapter.(*sqlite.Adapter); ok {
						code = fault.ErrOwnedKeyComparisonNotEvaluable
					}
					refusedWrite(t, db, "ambiguous parent", code, 500, write(1))
					return
				}
				updated, err := write(1)()
				if err != nil || lineSkus(updated) != "edited" {
					t.Fatalf("expected the edited line: %v, %v", updated, err)
				}
				var untouched int
				if err := db.QueryRow("SELECT count(*) FROM lines WHERE tenant_id = 8 AND ((id = 2 AND sku = 'far') OR (id = 4 AND sku = 'other'))").Scan(&untouched); err != nil || untouched != 2 {
					t.Fatalf("other tenant's lines changed: %d, %v", untouched, err)
				}
			})
		})
	}
}

func TestUnscopedCollectionsHoldTheirParentsTenant(t *testing.T) {
	ctx := context.Background()
	byNumber := salesByNumber()
	undeclared := tenantContract(nil)
	delete(undeclared["joins"].(object), "lines")
	for _, test := range []struct {
		name     string
		contract object
		want     string
	}{
		{"paired by the domains", tenantContract(nil), "own|other|"},
		{"without a declared join", undeclared, "own|other|"},
		{"named by the association", tenantContract(authoredTenant), "own|other|"},
		{"a key that two tenants use", byNumber, "own|far other|"},
	} {
		t.Run(test.name, func(t *testing.T) {
			sales := repo.Define(parseContract(t, test.contract))
			eachTenantSale(t, func(t *testing.T, _, every *repo.Session, _ *sql.DB) {
				for _, fields := range [][]string{{"id", "lines.sku"}, {"id", "tenant_id", "lines.tenant_id", "lines.sku"}} {
					q := sales.Query(every).Select(fields...).OrderBy("id", "asc")
					rows, err := q.Rows(ctx)
					if err != nil {
						t.Fatal(err)
					}
					cones, err := q.Cones(ctx)
					if err != nil {
						t.Fatal(err)
					}
					edited := make([]map[string]any, len(cones))
					for i, cone := range cones {
						edited[i] = cone.Data()
					}
					for _, got := range [][]map[string]any{rows, edited} {
						if skusOf(got) != test.want {
							t.Errorf("%v: got %s, want %s", fields, skusOf(got), test.want)
						}
						// What is read to compare is not returned.
						_, parent := got[0]["tenant_id"]
						_, child := got[0]["lines"].([]map[string]any)[0]["tenant_id"]
						if chosen := len(fields) > 2; parent != chosen || child != chosen {
							t.Errorf("%v: tenant returned: parent %v, child %v", fields, parent, child)
						}
					}
				}
			})
		})
	}

	sales := repo.Define(parseContract(t, tenantContract(nil)))
	eachTenantSale(t, func(t *testing.T, mine, every *repo.Session, _ *sql.DB) {
		row, err := sales.Query(every).Select("lines.sku", "lines.parts.state").FindRow(ctx, 1)
		if err != nil {
			t.Fatal(err)
		}
		if parts := row["lines"].([]map[string]any)[0]["parts"].([]map[string]any); len(parts) != 1 || parts[0]["state"] != "x" {
			t.Errorf("parts of another tenant below a line: %v", parts)
		}
		for name, q := range map[string]*repo.Query{
			"grouped by the key": sales.Query(every).Select("id", "lines.sku").GroupBy("id"),
			"distinct":           sales.Query(every).Select("id", "lines.sku").Distinct(),
		} {
			rows, err := q.OrderBy("id", "asc").Rows(ctx)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if got := skusOf(rows); got != "own|other|" {
				t.Errorf("%s: %s", name, got)
			}
		}
		shared := repo.Define(parseContract(t, byNumber))
		grouped := func(session *repo.Session) *repo.Query {
			return shared.Query(session).Select("number", "lines.sku").SelectExpr(expr.CountAll().As("n")).GroupBy("number")
		}
		if _, err := grouped(every).Rows(ctx); repo.EffectiveCodeOf(err) != repo.ErrInvalidArgument {
			t.Errorf("rows of several tenants: %v", err)
		}
		rows, err := grouped(mine).Rows(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if got := skusOf(rows); got != "own" {
			t.Errorf("a session with a tenant: %s", got)
		}
	})
}

func TestTenantGivenForNewChild(t *testing.T) {
	ctx := context.Background()
	for name, association := range map[string]object{"paired by the domains": nil, "named by the association": authoredTenant} {
		t.Run(name, func(t *testing.T) {
			sales := repo.Define(parseContract(t, tenantContract(association)))
			eachTenantSale(t, func(t *testing.T, mine, every *repo.Session, db *sql.DB) {
				next := 20
				// The cone knows the parent's tenant only when it is selected.
				for _, reload := range [][]string{{"number", "lines.sku"}, {"number", "tenant_id", "lines.sku"}} {
					load := func(session *repo.Session, id int) *repo.Cone {
						t.Helper()
						cone, err := sales.Query(session).Select(reload...).FindCone(ctx, id)
						if err != nil {
							t.Fatal(err)
						}
						return cone
					}
					update := func(cone *repo.Cone, root object, lines object) func() (*repo.Cone, error) {
						return func() (*repo.Cone, error) {
							return cone.Update(ctx, with(root, object{"lines": map[string]any(lines)}), repo.UpdateOptions{})
						}
					}
					line := func(id int, more object) []map[string]any {
						return rows(with(object{"id": id, "sku": "new"}, more))
					}
					create := func(session *repo.Session, id int, root object, more object) func() (*repo.Cone, error) {
						return func() (*repo.Cone, error) {
							return sales.CreateCone(ctx, session, with(object{"id": id, "number": "n", "lines": line(id, more)}, root), reload...)
						}
					}
					accepted := func(name string, id, tenant int, write func() (*repo.Cone, error)) {
						t.Helper()
						if _, err := write(); err != nil {
							t.Errorf("%s: %v", name, err)
							return
						}
						var stored sql.NullInt64
						if err := db.QueryRow("SELECT tenant_id FROM lines WHERE sku = 'new' ORDER BY id DESC LIMIT 1").Scan(&stored); err != nil || stored.Int64 != int64(tenant) {
							t.Errorf("%s: stored tenant %v (%v), want %d", name, stored, err, tenant)
						}
					}

					for _, tenant := range []any{8, nil, "7x"} {
						refusedWrite(t, db, "another tenant than the session's", repo.ErrScopeChangeForbidden, 403, update(load(mine, 1), nil, object{"create": line(90, object{"tenant_id": tenant})}))
						before := storedSales(t, db)
						if _, err := create(mine, 90, nil, object{"tenant_id": tenant})(); err == nil {
							t.Errorf("CreateCone took a child of tenant %v", tenant)
						}
						if storedSales(t, db) != before {
							t.Errorf("CreateCone stored a child of tenant %v", tenant)
						}
					}
					accepted("the session's tenant", next, 7, update(load(mine, 1), nil, object{"create": line(next, object{"tenant_id": 7})}))
					accepted("no tenant", next+1, 7, update(load(mine, 1), nil, object{"create": line(next+1, nil)}))
					accepted("CreateCone", next+2, 7, create(mine, next+2, nil, object{"tenant_id": 7}))

					for _, root := range []object{nil, {"number": "changed"}} {
						cone := load(every, 1)
						foreign := []struct {
							code   fault.Code
							status int
						}{{fault.ErrTenantMismatch, 403}, {repo.ErrScopeChangeForbidden, 403}}[len(reload)-2]
						for _, tenant := range []any{8, nil} {
							refusedWrite(t, db, "another tenant than the parent's", foreign.code, foreign.status, update(cone, root, object{"create": line(90, object{"tenant_id": tenant})}))
						}
						refusedWrite(t, db, "one of two", foreign.code, foreign.status, update(cone, root, object{"create": append(line(90, object{"tenant_id": 7}), line(91, object{"tenant_id": 8})...)}))
						refusedWrite(t, db, "a new child without a tenant", repo.ErrMissingRequiredField, 422, update(cone, root, object{"create": line(90, nil)}))
						refusedWrite(t, db, "a child of another tenant", repo.ErrUnknownChildIdentity, 409, update(cone, root, object{"update": rows(object{"id": 2, "sku": "taken"})}))
						// A child that moved to another tenant after the cone was loaded.
						if _, err := db.Exec("UPDATE lines SET tenant_id = 8 WHERE id = 1"); err != nil {
							t.Fatal(err)
						}
						refusedWrite(t, db, "a moved child, updated", fault.ErrCardinalityMismatch, 409, update(cone, root, object{"update": rows(object{"id": 1, "sku": "late"})}))
						refusedWrite(t, db, "a moved child, deleted", fault.ErrCardinalityMismatch, 409, update(cone, root, object{"delete": rows(object{"id": 1})}))
						if _, err := db.Exec("UPDATE lines SET tenant_id = 7 WHERE id = 1"); err != nil {
							t.Fatal(err)
						}
					}
					if len(reload) == 2 {
						refusedWrite(t, db, "a parent without a tenant", fault.ErrQueryRuleViolation, 422, update(load(every, 3), nil, object{"create": line(90, object{"tenant_id": 7})}))
					}
					eight := object{"tenant_id": 8}
					refusedWrite(t, db, "CreateCone, another tenant", fault.ErrTenantMismatch, 403, create(every, 90, eight, object{"tenant_id": 7}))
					refusedWrite(t, db, "CreateCone, null", fault.ErrTenantMismatch, 403, create(every, 90, eight, object{"tenant_id": nil}))
					refusedWrite(t, db, "CreateCone, no tenant", repo.ErrMissingRequiredField, 422, create(every, 90, eight, nil))
					refusedWrite(t, db, "CreateCone, a parent without a tenant", repo.ErrMissingRequiredField, 422, create(every, 90, nil, eight))
					accepted("unscoped, the parent's tenant", next+3, 7, update(load(every, 1), object{"number": "n1"}, object{"create": line(next+3, object{"tenant_id": 7}), "update": rows(object{"id": 1, "sku": "own"})}))
					accepted("unscoped CreateCone", next+4, 8, create(every, next+4, eight, eight))
					next += 10
				}
			})
		})
	}
}
