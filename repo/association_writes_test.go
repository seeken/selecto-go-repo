package repo_test

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"strings"
	"testing"

	selecto "github.com/seeken/selecto-go"
	"github.com/seeken/selecto-go-repo/repo"
	"github.com/seeken/selecto-go/fault"
	"github.com/seeken/selecto-go/sqlite"
)

const saleTables = `
CREATE TABLE sales (id INTEGER PRIMARY KEY, number TEXT, min_qty INTEGER, region TEXT);
CREATE TABLE lines (id INTEGER PRIMARY KEY, sale_id INTEGER, kind TEXT, qty INTEGER, region TEXT, sku TEXT);
CREATE TABLE parts (id INTEGER PRIMARY KEY, line_id INTEGER, state TEXT, max_qty INTEGER);
CREATE TABLE picks (sale_ref INTEGER, line_ref INTEGER);
INSERT INTO sales VALUES (1, 'n1', 2, 'eu'), (2, 'n2', 1, 'us'), (3, 'n3', NULL, NULL);
INSERT INTO lines VALUES (1, 1, 'goods', 1, 'us', 'a'), (2, 1, 'goods', 2, 'eu', 'b'), (3, 1, 'fee', 3, 'eu', 'fee'), (4, 1, NULL, NULL, NULL, 'none'), (5, 2, 'goods', 1, 'us', 'c');
INSERT INTO picks VALUES (1, 1), (1, 2), (2, 5);`

func saleDomain(table string, columns ...string) object {
	source := object{"source_table": table, "primary_key": "id", "associations": object{}}
	types, fields, writes := object{}, []any{}, object{}
	for _, column := range columns {
		name, kind, _ := strings.Cut(column, ":")
		types[name] = typed(kind)
		fields = append(fields, name)
		writes[name] = object{"insertable": true, "updatable": name != "id"}
	}
	source["columns"], source["fields"] = types, fields
	return object{
		"schema_version": 1, "name": table, "source": source, "schemas": object{}, "joins": object{},
		"writes": object{
			"operations": object{
				"insert": object{"enabled": true}, "update": object{"enabled": true, "require_filter": true}, "delete": object{"enabled": true, "require_filter": true},
			},
			"fields": writes, "relationships": object{},
		},
	}
}

func owns(parent object, name string, child object, childKey string, association object) {
	joined := object{"queryable": child["name"], "owner_key": "id", "related_key": childKey, "cardinality": "many"}
	for key, value := range association {
		joined[key] = value
	}
	parent["source"].(object)["associations"].(object)[name] = joined
	schema := object{}
	for key, value := range child["source"].(object) {
		schema[key] = value
	}
	schema["associations"] = object{}
	parent["schemas"].(object)[child["name"].(string)] = schema
	parent["joins"].(object)[name] = object{"type": "left"}
	parent["writes"].(object)["relationships"].(object)[name] = object{
		"writable": true, "ownership": "owned", "cardinality": "many", "allowed_ops": []any{"insert", "update", "delete"},
		"parent_key": "id", "child_key": childKey, "domain": child,
	}
}

// saleContract describes sales whose association with their lines has the
// properties given.
func saleContract(association object) object {
	sale := saleDomain("sales", "id:integer", "number:string", "min_qty:integer", "region:string")
	line := saleDomain("lines", "id:integer", "sale_id:integer", "kind:string", "qty:integer", "region:string", "sku:string")
	owns(sale, "lines", line, "sale_id", association)
	if through, ok := association["through"].(object); ok {
		// The join table has no tenant column, as the tables that it relates.
		table := through["table"].(string)
		links := saleDomain(table, "sale_ref:integer", "line_ref:integer")["source"].(object)
		links["primary_key"] = "line_ref"
		sale["schemas"].(object)[table] = links
	}
	return sale
}

func lineDomain(sale object) object {
	return sale["writes"].(object)["relationships"].(object)["lines"].(object)["domain"].(object)
}

// eachSale runs a test on each backend with a session that is not limited to a tenant.
func eachSale(t *testing.T, test func(t *testing.T, session *repo.Session, db *sql.DB)) {
	t.Helper()
	eachAdapter(t, func(t *testing.T, adapter selecto.QueryAdapter, db *sql.DB) {
		if _, err := db.Exec(saleTables); err != nil {
			t.Fatal(err)
		}
		test(t, sessionFor(t, adapter, repo.WithUnscoped()), db)
	})
}

func storedSales(t *testing.T, db *sql.DB) string {
	t.Helper()
	var out strings.Builder
	for _, statement := range []string{
		"SELECT id, number, min_qty, region, '', '' FROM sales ORDER BY id",
		"SELECT id, sale_id, kind, qty, region, sku FROM lines ORDER BY id",
		"SELECT id, line_id, state, max_qty, '', '' FROM parts ORDER BY id",
	} {
		rows, err := db.Query(statement)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var values [6]sql.NullString
			if err := rows.Scan(&values[0], &values[1], &values[2], &values[3], &values[4], &values[5]); err != nil {
				t.Fatal(err)
			}
			fmt.Fprintln(&out, values)
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
	}
	return out.String()
}

// refusedWrite requires a refusal that leaves the database as it was.
func refusedWrite(t *testing.T, db *sql.DB, name string, code fault.Code, status int, write func() (*repo.Cone, error)) {
	t.Helper()
	before := storedSales(t, db)
	_, err := write()
	if got := repo.EffectiveCodeOf(err); got != code || repo.HTTPStatus(err) != status {
		t.Errorf("%s: got %q, HTTP %d (%v), want %q, HTTP %d", name, got, repo.HTTPStatus(err), err, code, status)
	}
	if after := storedSales(t, db); after != before {
		t.Errorf("%s: stored\n%swant\n%s", name, after, before)
	}
}

func lineSkus(cone *repo.Cone) string {
	var skus []string
	lines, _ := cone.Data()["lines"].([]map[string]any)
	for _, line := range lines {
		skus = append(skus, fmt.Sprint(line["sku"]))
	}
	return strings.Join(skus, " ")
}

func with(row object, more object) map[string]any {
	out := map[string]any{}
	for _, values := range []object{row, more} {
		for key, value := range values {
			out[key] = value
		}
	}
	return out
}

func compares(left, op, right string, open bool) object {
	condition := object{"left": left, "op": op, "right": right}
	if open {
		condition["open"] = true
	}
	return object{"conditions": []any{condition}}
}

// Line 2 belongs to sale 1 under each of these associations.
func TestChildWritesStayWithinAssociation(t *testing.T) {
	ctx := context.Background()
	for _, test := range []struct {
		name            string
		association     object
		inside, outside object
	}{
		{"fixed value", object{"where": object{"kind": "goods"}}, object{"kind": "goods"}, object{"kind": "fee"}},
		{"fixed value, outside null", object{"where": object{"kind": "goods"}}, object{"kind": "goods"}, object{"kind": nil}},
		{"two values", object{"where": object{"kind": "goods", "region": "eu"}}, object{"kind": "goods", "region": "eu"}, object{"kind": "goods", "region": "us"}},
		{"compared, lte", compares("min_qty", "lte", "qty", false), object{"qty": 2}, object{"qty": 1}},
		{"compared, gte", compares("min_qty", "gte", "qty", false), object{"qty": 2}, object{"qty": 3}},
		{"compared, lt", compares("id", "lt", "qty", false), object{"qty": 11}, object{"qty": 1}},
		{"compared, gt", object{"conditions": []any{object{"left": "min_qty", "op": "gt", "right": "sale_id"}, object{"left": "min_qty", "op": "eq", "right": "qty"}}}, object{"qty": 2}, object{"qty": 1}},
		{"compared, eq", compares("region", "eq", "region", false), object{"region": "eu"}, object{"region": "us"}},
		{"compared, ne", compares("number", "ne", "region", false), object{"region": "eu"}, object{"region": "n1"}},
		{"compared, ne, outside null", compares("number", "ne", "region", false), object{"region": "eu"}, object{"region": nil}},
		{"compared, open", compares("min_qty", "lte", "qty", true), object{"qty": nil}, object{"qty": 1}},
		{"both", with(object{"where": object{"kind": "goods"}}, compares("min_qty", "lte", "qty", false)), object{"kind": "goods", "qty": 2}, object{"kind": "goods", "qty": 1}},
		{"scope keys", object{"source_scope_key": "region", "target_scope_key": "region"}, object{"region": "eu"}, object{"region": "us"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			code, status := fault.ErrCardinalityMismatch, http.StatusConflict
			if test.name == "scope keys" {
				code, status = fault.ErrQueryRuleViolation, http.StatusUnprocessableEntity
			}
			sales := repo.Define(parseContract(t, saleContract(test.association)))
			reload := []string{"number", "lines.sku", "lines.kind", "lines.qty", "lines.region"}
			eachSale(t, func(t *testing.T, session *repo.Session, db *sql.DB) {
				load := func() *repo.Cone {
					t.Helper()
					cone, err := sales.Query(session).Select(reload...).FindCone(ctx, 1)
					if err != nil {
						t.Fatal(err)
					}
					return cone
				}
				update := func(cone *repo.Cone, root object, lines object) func() (*repo.Cone, error) {
					return func() (*repo.Cone, error) {
						return cone.Update(ctx, with(root, object{"lines": lines}), repo.UpdateOptions{})
					}
				}
				in := func(id int, sku string) map[string]any { return with(object{"id": id, "sku": sku}, test.inside) }
				out := func(id int, sku string) map[string]any { return with(object{"id": id, "sku": sku}, test.outside) }

				for _, root := range []object{{}, {"number": "n1b"}} {
					if _, compared := root["number"]; compared && strings.HasPrefix(test.name, "compared, ne") {
						continue
					}
					cone := load()
					refusedWrite(t, db, "update out", code, status,
						update(cone, root, object{"update": []any{with(object{"id": 2}, test.outside)}}))
					refusedWrite(t, db, "insert outside", code, status,
						update(cone, root, object{"create": []any{out(60, "new")}}))
					refusedWrite(t, db, "one insert outside", code, status,
						update(cone, root, object{"create": []any{in(60, "new"), out(61, "out")}}))
				}
				attrs := object{"id": 9, "number": "n1", "min_qty": 2, "region": "eu"}
				if test.name == "compared, gt" {
					// It compares the sale's key too.
					attrs["id"] = 0
				}
				create := func(lines ...any) func() (*repo.Cone, error) {
					return func() (*repo.Cone, error) {
						return sales.CreateCone(ctx, session, with(attrs, object{"lines": lines}), reload...)
					}
				}
				refusedWrite(t, db, "CreateCone", code, status, create(in(70, "in"), out(71, "out")))
				created, err := create(in(70, "in"))()
				if err != nil {
					t.Fatal(err)
				}
				if got := lineSkus(created); got != "in" {
					t.Errorf("CreateCone holds %q", got)
				}

				cone, err := update(load(), object{}, object{"update": []any{object{"id": 2, "sku": "b2"}}, "create": []any{in(60, "new")}})()
				if err != nil {
					t.Fatal(err)
				}
				if got := lineSkus(cone); !strings.Contains(got, "b2") || !strings.HasSuffix(got, "new") {
					t.Errorf("updated cone holds %q", got)
				}

				// Line 2 leaves the association after the cone was loaded.
				for column, value := range test.outside {
					if _, err := db.Exec("UPDATE lines SET "+column+" = $1 WHERE id = 2", value); err != nil {
						t.Fatal(err)
					}
				}
				for name, lines := range map[string]object{
					"update of a row that left":                        {"update": []any{object{"id": 2, "sku": "late"}}},
					"delete of a row that left":                        {"delete": []any{object{"id": 2}}},
					"several changes, one of a row that left":          {"update": []any{object{"id": 60, "sku": "good"}, object{"id": 2, "sku": "late"}}},
					"update that gives a row that left its old values": {"update": []any{with(object{"id": 2, "sku": "late"}, test.inside)}},
				} {
					refusedWrite(t, db, name, fault.ErrCardinalityMismatch, http.StatusConflict, update(cone, object{}, lines))
				}
				cone, err = update(load(), object{}, object{"delete": []any{object{"id": 60}}})()
				if err != nil {
					t.Fatal(err)
				}
				if got := lineSkus(cone); strings.Contains(got, "new") || strings.Contains(got, "b2") {
					t.Errorf("cone holds %q after the delete", got)
				}
			})
		})
	}
}

// New children are compared with the value that the same update gives the parent.
func TestChildWritesCompareWithChangedParent(t *testing.T) {
	ctx := context.Background()
	sales := repo.Define(parseContract(t, saleContract(compares("min_qty", "lte", "qty", false))))
	eachSale(t, func(t *testing.T, session *repo.Session, db *sql.DB) {
		cone, err := sales.Query(session).Select("min_qty", "lines.sku").FindCone(ctx, 1)
		if err != nil {
			t.Fatal(err)
		}
		update := func(minimum any, qty int) func() (*repo.Cone, error) {
			return func() (*repo.Cone, error) {
				return cone.Update(ctx, map[string]any{"min_qty": minimum, "lines": object{"create": []any{object{"id": 60, "sku": "new", "qty": qty}}}}, repo.UpdateOptions{})
			}
		}
		refusedWrite(t, db, "too few for the new value", fault.ErrCardinalityMismatch, http.StatusConflict, update(5, 4))
		refusedWrite(t, db, "parent without a value", fault.ErrCardinalityMismatch, http.StatusConflict, update(nil, 4))
		updated, err := update(5, 5)()
		if err != nil {
			t.Fatal(err)
		}
		if got := lineSkus(updated); got != "new" {
			t.Errorf("cone holds %q", got)
		}

		// The parent's value changes after the update was prepared.
		plan, err := updated.PrepareUpdate(ctx, map[string]any{"lines": object{"create": []any{object{"id": 61, "sku": "late", "qty": 5}}}}, repo.UpdateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("UPDATE sales SET min_qty = 6 WHERE id = 1"); err != nil {
			t.Fatal(err)
		}
		refusedWrite(t, db, "parent changed since", fault.ErrCardinalityMismatch, http.StatusConflict, func() (*repo.Cone, error) { return plan.Execute(ctx) })
	})
}

// undeclaredKind describes sales whose lines are goods, by a field that only the
// parent's side declares.
func undeclaredKind() object {
	sale := saleContract(object{"where": object{"kind": "goods"}})
	line := lineDomain(sale)
	delete(line["source"].(object)["columns"].(object), "kind")
	delete(line["writes"].(object)["fields"].(object), "kind")
	line["source"].(object)["fields"] = []any{"id", "sale_id", "qty", "region", "sku"}
	sale["schemas"].(object)["lines"] = object{
		"source_table": "lines", "primary_key": "id", "associations": object{}, "fields": []any{"id", "sale_id", "kind"}, "columns": object{"id": typed("integer"), "sale_id": typed("integer"), "kind": typed("string")},
	}
	return sale
}

// What the child's own domain does not tell is matched too, and new children that are
// not related are refused.
func TestChildWritesThroughQueriedAssociation(t *testing.T) {
	ctx := context.Background()
	through := object{"through": object{"table": "picks", "owner_key": "sale_ref", "related_key": "line_ref"}, "related_key": "id"}
	for _, test := range []struct {
		name     string
		contract object
		leave    string
		code     fault.Code
		status   int
	}{
		{"join table", saleContract(through), "DELETE FROM picks WHERE line_ref = 2", fault.ErrQueryRuleViolation, http.StatusUnprocessableEntity},
		{"undeclared field", undeclaredKind(), "UPDATE lines SET kind = 'fee' WHERE id = 2", fault.ErrCardinalityMismatch, http.StatusConflict},
	} {
		t.Run(test.name, func(t *testing.T) {
			sales := repo.Define(parseContract(t, test.contract))
			eachSale(t, func(t *testing.T, session *repo.Session, db *sql.DB) {
				cone, err := sales.Query(session).Select("number", "lines.sku").FindCone(ctx, 1)
				if err != nil {
					t.Fatal(err)
				}
				if got := lineSkus(cone); got != "a b" {
					t.Fatalf("cone holds %q", got)
				}
				update := func(lines object) func() (*repo.Cone, error) {
					return func() (*repo.Cone, error) {
						return cone.Update(ctx, map[string]any{"lines": lines}, repo.UpdateOptions{})
					}
				}
				refusedWrite(t, db, "create", test.code, test.status, update(object{"create": []any{object{"id": 60, "sku": "new"}}}))
				refusedWrite(t, db, "CreateCone", test.code, test.status, func() (*repo.Cone, error) {
					return sales.CreateCone(ctx, session, map[string]any{"id": 9, "number": "n9", "lines": []any{object{"id": 70, "sku": "new"}}})
				})
				if cone, err = update(object{"update": []any{object{"id": 2, "sku": "b2"}}})(); err != nil {
					t.Fatal(err)
				}
				if got := lineSkus(cone); got != "a b2" {
					t.Errorf("cone holds %q", got)
				}
				if _, err := db.Exec(test.leave); err != nil {
					t.Fatal(err)
				}
				refusedWrite(t, db, "update of a row that left", fault.ErrCardinalityMismatch, http.StatusConflict, update(object{"update": []any{object{"id": 1, "sku": "good"}, object{"id": 2, "sku": "late"}}}))
				refusedWrite(t, db, "delete of a row that left", fault.ErrCardinalityMismatch, http.StatusConflict, update(object{"delete": []any{object{"id": 2}}}))
				if cone, err = update(object{"delete": []any{object{"id": 1}}})(); err != nil {
					t.Fatal(err)
				}
				if got := lineSkus(cone); got != "" {
					t.Errorf("cone holds %q after the delete", got)
				}
			})
		})
	}
}

// CreateCone writes collections of any depth, each within its association.
func TestCreateConeLimitsNestedChildren(t *testing.T) {
	ctx := context.Background()
	contract := func(association object) *repo.Repo {
		sale := saleContract(object{"where": object{"kind": "goods"}})
		owns(lineDomain(sale), "parts", saleDomain("parts", "id:integer", "line_id:integer", "state:string", "max_qty:integer"), "line_id", association)
		return repo.Define(parseContract(t, sale))
	}
	eachSale(t, func(t *testing.T, session *repo.Session, db *sql.DB) {
		create := func(sales *repo.Repo, parts ...object) func() (*repo.Cone, error) {
			return func() (*repo.Cone, error) {
				lines := []any{}
				for index, part := range parts {
					lines = append(lines, map[string]any{"id": 70 + index, "sku": "s", "kind": "goods", "qty": 1 + index, "parts": []any{map[string]any(part)}})
				}
				return sales.CreateCone(ctx, session, map[string]any{"id": 9, "number": "n9", "lines": lines}, "number", "lines.parts.state")
			}
		}
		live := contract(object{"where": object{"state": "live"}})
		refusedWrite(t, db, "fixed value", fault.ErrCardinalityMismatch, http.StatusConflict, create(live, object{"id": 80, "state": "live"}, object{"id": 81, "state": "old"}))
		refusedWrite(t, db, "missing fixed value", fault.ErrCardinalityMismatch, http.StatusConflict, create(live, object{"id": 80}))
		small := contract(compares("qty", "gte", "max_qty", false))
		refusedWrite(t, db, "compared", fault.ErrCardinalityMismatch, http.StatusConflict, create(small, object{"id": 80, "max_qty": 2}))
		refusedWrite(t, db, "one of two parents", fault.ErrCardinalityMismatch, http.StatusConflict, create(small, object{"id": 80, "max_qty": 1}, object{"id": 81, "max_qty": 3}))
		if _, err := create(small, object{"id": 80, "max_qty": 1}, object{"id": 81, "max_qty": 2})(); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("DELETE FROM sales WHERE id = 9; DELETE FROM lines WHERE id >= 70; DELETE FROM parts"); err != nil {
			t.Fatal(err)
		}
		if _, err := create(live, object{"id": 80, "state": "live"}, object{"id": 81, "state": "live"})(); err != nil {
			t.Fatal(err)
		}
	})
}

// These refusals come before the first statement: the database is closed here.
func TestChildWritesRefusedBeforeSQL(t *testing.T) {
	ctx := context.Background()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	unscoped := sessionFor(t, sqlite.New(db), repo.WithUnscoped())
	keys := object{"source_scope_key": "region", "target_scope_key": "region"}
	for name, row := range map[string]map[string]any{
		"lines needs region": {"id": 9, "region": "eu", "lines": []any{object{"id": 70, "sku": "new"}}},
		"need region":        {"id": 9, "lines": []any{object{"id": 70, "region": "eu"}}},
	} {
		_, err := repo.Define(parseContract(t, saleContract(keys))).CreateCone(ctx, unscoped, row)
		if repo.EffectiveCodeOf(err) != repo.ErrMissingRequiredField || repo.HTTPStatus(err) != http.StatusUnprocessableEntity || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: %v", name, err)
		}
	}

	contract := saleContract(compares("min_qty", "lte", "qty", false))
	contract["writes"].(object)["scope"] = object{"shared": true}
	lineDomain(contract)["writes"].(object)["scope"] = object{"shared": true}
	_, err = repo.Define(parseContract(t, contract)).CreateCone(ctx, sessionFor(t, sqlite.New(db), repo.WithTenant(7)), map[string]any{"id": 9, "min_qty": 1, "lines": []any{object{"id": 70, "qty": 5}}}, "number")
	requireMissingTenant(t, "parent that the session may not read", "sales", err)
}

// A limited association keeps the tenant and the row revision.
func TestLimitedChildWritesKeepTenantAndRevision(t *testing.T) {
	ctx := context.Background()
	contract := orderContract()
	association := contract["source"].(object)["associations"].(object)["items"].(object)
	association["where"] = object{"kind": "goods"}
	association["source_scope_key"], association["target_scope_key"] = "tenant_id", "tenant_id"
	association["conditions"] = []any{object{"left": "min_qty", "op": "lte", "right": "qty"}}
	contract["writes"].(object)["fields"].(object)["id"] = object{"insertable": true}
	contract["writes"].(object)["fields"].(object)["min_qty"] = writable()
	itemContract(contract)["writes"].(object)["fields"].(object)["id"] = object{"insertable": true}
	orders := repo.Define(parseContract(t, contract))
	eachAdapter(t, func(t *testing.T, adapter selecto.QueryAdapter, db *sql.DB) {
		session := sessionFor(t, adapter, repo.WithTenant(7))
		find := func(id int) *repo.Cone {
			t.Helper()
			cone, err := orders.Query(session).Select("status", "min_qty", "items.sku", "items.qty").FindCone(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			return cone
		}
		stale := find(1)
		cone, err := stale.Update(ctx, map[string]any{"status": "sent", "items": object{"update": []any{object{"id": 2, "sku": "b2"}}, "create": []any{object{"id": 60, "sku": "new", "qty": 2, "kind": "goods"}}}}, repo.UpdateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if got := rendered(cone.Data()["items"].([]map[string]any)); !strings.Contains(got, "b2") || !strings.Contains(got, "new") {
			t.Errorf("cone holds %s", got)
		}
		for _, items := range []object{{"update": []any{object{"id": 2, "sku": "late"}}}, {"create": []any{object{"id": 61, "sku": "late", "qty": 2, "kind": "goods"}}}} {
			_, err = stale.Update(ctx, map[string]any{"items": items}, repo.UpdateOptions{})
			if repo.EffectiveCodeOf(err) != repo.ErrStaleRevision {
				t.Errorf("stale cone: %v", err)
			}
		}
		_, err = cone.Update(ctx, map[string]any{"items": object{"create": []any{object{"id": 61, "sku": "few", "qty": 1, "kind": "goods"}}}}, repo.UpdateOptions{})
		if repo.EffectiveCodeOf(err) != fault.ErrCardinalityMismatch {
			t.Errorf("too few: %v", err)
		}
		created, err := orders.CreateCone(ctx, session, map[string]any{"id": 9, "number": "n9", "status": "open", "min_qty": 1, "items": []any{object{"id": 70, "sku": "in", "qty": 1, "kind": "goods"}}}, "status", "items.sku")
		if err != nil {
			t.Fatal(err)
		}
		if got := rendered(created.Data()["items"].([]map[string]any)); !strings.Contains(got, "sku:in") {
			t.Errorf("created cone holds %s", got)
		}
	})
}
