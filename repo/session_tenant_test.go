package repo_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	selecto "github.com/seeken/selecto-go"
	"github.com/seeken/selecto-go-repo/repo"
	"github.com/seeken/selecto-go/expr"
	"github.com/seeken/selecto-go/fault"
	"github.com/seeken/selecto-go/postgres"
	"github.com/seeken/selecto-go/sqlite"
)

// withoutTenant removes the tenant column from a domain, and says that all
// tenants share its table if shared is set.
func withoutTenant(contract object, shared bool) {
	delete(contract["source"].(object), "tenant_field")
	writes := contract["writes"].(object)
	delete(writes, "scope")
	writes["fields"].(object)["id"] = object{"insertable": true}
	if shared {
		writes["scope"] = object{"shared": true}
	}
}

func itemContract(contract object) object {
	return contract["writes"].(object)["relationships"].(object)["items"].(object)["domain"].(object)
}

func requireMissingTenant(t *testing.T, name, relation string, err error) {
	t.Helper()
	var refusal *repo.Error
	if !errors.As(err, &refusal) || refusal.Code != fault.ErrMissingTenantScope || refusal.Details["relation"] != relation {
		t.Errorf("%s: got %v, want missing_tenant_scope for %s", name, err, relation)
	} else if repo.HTTPStatus(err) != http.StatusForbidden {
		t.Errorf("%s: status %d", name, repo.HTTPStatus(err))
	}
}

func sessionFor(t *testing.T, adapter selecto.QueryAdapter, options ...repo.SessionOption) *repo.Session {
	t.Helper()
	session, err := repo.NewSession(adapter, options...)
	if err != nil {
		t.Fatal(err)
	}
	return session
}

// A session with a tenant refuses to read a domain that has no tenant column, in
// each way there is, before it sends a statement: the database is closed here.
func TestTenantSessionRefusesDomainWithoutTenantColumn(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	session := sessionFor(t, sqlite.New(db), repo.WithTenant(7))
	ctx := context.Background()
	for _, shared := range []bool{false, true} {
		contract := orderContract()
		withoutTenant(contract, shared)
		orders := repo.Define(parseContract(t, contract))
		contract = orderContract()
		withoutTenant(itemContract(contract), shared)
		contract["writes"].(object)["relationships"].(object)["items"].(object)["ownership"] = "join_only"
		preloading := repo.Define(parseContract(t, contract))

		q, below := orders.Query(session), preloading.Query(session).Select("number", "items.sku")
		for name, read := range map[string]func() error{
			"rows":       func() error { _, err := q.Rows(ctx); return err },
			"row":        func() error { _, err := q.Row(ctx); return err },
			"find row":   func() error { _, err := q.FindRow(ctx, 1); return err },
			"cones":      func() error { _, err := q.Cones(ctx); return err },
			"find cone":  func() error { _, err := q.FindCone(ctx, 1); return err },
			"count":      func() error { _, err := q.SelectExpr(expr.CountAll().As("n")).Rows(ctx); return err },
			"grouped":    func() error { _, err := q.GroupBy("status").Rows(ctx); return err },
			"distinct":   func() error { _, err := q.Select("status").Distinct().Rows(ctx); return err },
			"exists":     func() error { _, err := q.WhereExists("items").Rows(ctx); return err },
			"to-one":     func() error { _, err := q.Select("customer.name").Rows(ctx); return err },
			"collection": func() error { _, err := q.Select("items.sku").Rows(ctx); return err },
			"engine":     func() error { _, err := session.Engine(orders.Domain()); return err },
		} {
			requireMissingTenant(t, fmt.Sprint(name, ", shared ", shared), "orders", read())
		}
		for name, read := range map[string]func() error{
			"preload":         func() error { _, err := below.Rows(ctx); return err },
			"preload of cone": func() error { _, err := below.FindCone(ctx, 1); return err },
			"read back": func() error {
				_, err := preloading.CreateCone(ctx, session, object{"number": "n"}, "items.sku")
				return err
			},
		} {
			requireMissingTenant(t, fmt.Sprint(name, ", shared ", shared), "items", read())
		}
		if !shared {
			_, err := orders.CreateCone(ctx, session, object{"number": "n"})
			requireMissingTenant(t, "create", "orders", err)
		} else {
			for _, fields := range [][]string{{"customer.name"}, {"items.sku"}} {
				_, err := orders.CreateCone(ctx, session, object{"number": "n"}, fields...)
				requireMissingTenant(t, "create and read "+fields[0], "orders", err)
			}
		}
	}
}

// An unscoped session reads and writes such a domain, and a session with a tenant
// keeps its limit on the domains that have the column.
func TestUnscopedSessionReadsDomainWithoutTenantColumn(t *testing.T) {
	contract := orderContract()
	withoutTenant(contract, false)
	withoutTenant(itemContract(contract), false)
	orders := repo.Define(parseContract(t, contract))
	limited := repo.Define(parseContract(t, orderContract()))
	eachAdapter(t, func(t *testing.T, adapter selecto.QueryAdapter, db *sql.DB) {
		ctx := context.Background()
		for _, options := range [][]repo.SessionOption{{repo.WithUnscoped()}, {repo.WithTenant(7), repo.WithUnscoped()}} {
			session := sessionFor(t, adapter, options...)
			rows, err := orders.Query(session).Select("number", "items.sku").Rows(ctx)
			if err != nil || len(rows) != 4 {
				t.Fatalf("%d rows, %v", len(rows), err)
			}
			cone, err := orders.Query(session).Select("status", "total", "items.sku", "items.qty").FindCone(ctx, 4)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := cone.Update(ctx, object{"status": "seen", "items": object{"create": []map[string]any{{"id": 90 + len(options), "sku": "new"}}}}, repo.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
		}
		rows, err := limited.Query(sessionFor(t, adapter, repo.WithTenant(7))).Select("number", "items.sku").Rows(ctx)
		if err != nil || len(rows) != 3 {
			t.Fatalf("limited: %d rows, %v", len(rows), err)
		}
	})
}

// A session with a tenant writes a table that all tenants share. The cone holds
// what the write returned, since the session may not read the table.
func TestTenantSessionWritesSharedTable(t *testing.T) {
	contract := orderContract()
	withoutTenant(contract, true)
	orders := repo.Define(parseContract(t, contract))
	eachAdapter(t, func(t *testing.T, adapter selecto.QueryAdapter, db *sql.DB) {
		ctx := context.Background()
		cone, err := orders.CreateCone(ctx, sessionFor(t, adapter, repo.WithTenant(7)), object{"id": 50, "number": "n50", "total": 5}, "number", "total", "status")
		if err != nil {
			t.Fatal(err)
		}
		if got := fmt.Sprint(cone.ID(), cone.Data(), cone.RowRevision() == ""); got != "50 map[id:50 number:n50 status:<nil> total:5] true" {
			t.Fatal(got)
		}
		_, err = cone.Update(ctx, object{"status": "open"}, repo.UpdateOptions{})
		if repo.EffectiveCodeOf(err) != repo.ErrRowRevisionRequired {
			t.Fatalf("update without a revision: %v", err)
		}
		free := orderContract()
		withoutTenant(free, true)
		delete(free["writes"].(object), "row_revision")
		cone, err = repo.Define(parseContract(t, free)).CreateCone(ctx, sessionFor(t, adapter, repo.WithTenant(7)), object{"id": 51, "number": "n51"}, "number", "status")
		if err != nil {
			t.Fatal(err)
		}
		if cone, err = cone.Update(ctx, object{"status": "open"}, repo.UpdateOptions{}); err != nil || cone.Data()["status"] != "open" {
			t.Fatalf("%v", err)
		}
		var stored string
		if err := db.QueryRow("SELECT status FROM orders WHERE id = 51 AND tenant_id IS NULL").Scan(&stored); err != nil || stored != "open" {
			t.Fatal(stored, err)
		}
		// A child below the shared root still needs its own column or mark.
		contract := orderContract()
		withoutTenant(contract, true)
		withoutTenant(itemContract(contract), false)
		_, err = repo.Define(parseContract(t, contract)).CreateCone(ctx, sessionFor(t, adapter, repo.WithTenant(7)), object{"id": 52, "number": "n52", "items": []map[string]any{{"id": 95, "sku": "x"}}}, "number")
		if repo.EffectiveCodeOf(err) != fault.ErrMissingTenantScope {
			t.Fatalf("child without a tenant column: %v", err)
		}
		if err := db.QueryRow("SELECT number FROM orders WHERE id = 52").Scan(&stored); !errors.Is(err, sql.ErrNoRows) {
			t.Fatal("the refused graph stored its root", err)
		}
	})
}

// A transaction keeps the tenant binding of the session's adapter, and the session
// names its tenant to it.
func TestSessionTransactionKeepsTenantBinding(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("SELECTO_GO_REPO_POSTGRES_URL"))
	if dsn == "" {
		t.Skip("SELECTO_GO_REPO_POSTGRES_URL not set; run via mise run pg:ram:start && mise run test:pg")
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("selecto_repo_bound_%d", os.Getpid())
	exec := func(statement string) {
		t.Helper()
		if _, err := db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { _ = db.Close() })
	exec("CREATE SCHEMA " + name + "; CREATE ROLE " + name + " NOLOGIN")
	t.Cleanup(func() { exec("DROP SCHEMA " + name + " CASCADE; DROP OWNED BY " + name + "; DROP ROLE " + name) })
	exec("SET search_path = " + name + ";" + orderTables + "; RESET search_path")
	exec("GRANT USAGE ON SCHEMA " + name + " TO " + name + "; GRANT ALL ON ALL TABLES IN SCHEMA " + name + " TO " + name)
	adapter, err := postgres.NewWithDBContext(db, selecto.DBContextConfig{AllowedRoles: []string{name}, AllowedSettings: []string{"app."}, Mode: selecto.DBContextRequired,
		TenantBinding: &selecto.TenantBinding{Setting: "app.tenant"}})
	if err != nil {
		t.Fatal(err)
	}
	as := func(settings map[string]string) context.Context {
		return selecto.WithDBContext(context.Background(), &selecto.DBContext{Role: name, Settings: settings})
	}
	own := as(map[string]string{"app.tenant": "7"})
	orders := repo.Define(parseContract(t, orderContract()))
	options := postgres.TransactionOptions{Schema: name, Timeout: 5 * time.Second}
	for _, test := range []struct {
		name    string
		ctx     context.Context
		session *repo.Session
		code    fault.Code
	}{
		{"matching", own, sessionFor(t, adapter, repo.WithTenant(7)), ""},
		{"another tenant", own, sessionFor(t, adapter, repo.WithTenant(8)), fault.ErrDBContextTenantMismatch},
		{"unscoped", own, sessionFor(t, adapter, repo.WithTenant(7), repo.WithUnscoped()), fault.ErrDBContextTenantMismatch},
		{"no setting", as(nil), sessionFor(t, adapter, repo.WithTenant(7)), fault.ErrDBContextTenantMismatch},
		{"no context", context.Background(), sessionFor(t, adapter, repo.WithTenant(7)), "db_context_required"},
	} {
		entered := false
		err := test.session.RunTransaction(test.ctx, db, options, func(tx *repo.Session) error {
			entered = true
			rows, err := orders.Query(tx).Select("number").Rows(test.ctx)
			if err == nil && len(rows) != 3 {
				return fmt.Errorf("%d rows", len(rows))
			}
			return err
		})
		if entered != (test.code == "") || repo.EffectiveCodeOf(err) != test.code || test.code == "" && err != nil {
			t.Errorf("%s: entered %v, %v", test.name, entered, err)
		}
	}
}

const noteTables = `
CREATE TABLE notes (id INTEGER PRIMARY KEY, item_id INTEGER, body TEXT);
CREATE TABLE marks (id INTEGER PRIMARY KEY, tenant_id INTEGER, note_id INTEGER, label TEXT);
CREATE TABLE stamps (id INTEGER PRIMARY KEY, mark_id INTEGER, ink TEXT);
INSERT INTO notes VALUES (1, 1, 'own a'), (2, 2, 'own b'), (3, 4, 'own c'), (4, 5, 'far d');
INSERT INTO marks VALUES (1, 7, 1, 'own'), (2, 8, 1, 'far'), (3, 8, 4, 'far');
INSERT INTO stamps VALUES (1, 1, 'own'), (2, 2, 'far'), (3, 3, 'far');`

// childContract describes a table by its text column and the key of its parent.
func childContract(table, parentKey, text string) object {
	enabled := object{"enabled": true, "require_filter": true}
	return object{
		"schema_version": 1, "name": table, "schemas": object{}, "joins": object{},
		"source": object{
			"source_table": table, "primary_key": "id", "fields": []any{"id", parentKey, text},
			"columns": object{"id": typed("integer"), parentKey: typed("integer"), text: typed("string")}, "associations": object{},
		},
		"writes": object{
			"operations": object{"insert": object{"enabled": true}, "update": enabled, "delete": enabled},
			"fields":     object{"id": object{"insertable": true}, parentKey: object{"insertable": true}, text: writable()},
		},
	}
}

// own adds an owned child collection to a domain.
func own(parent object, name, childKey string, child object) object {
	relationship := object{
		"enabled": true, "writable": true, "ownership": "owned", "cardinality": "many", "allowed_ops": []any{"insert", "update", "delete"},
		"parent_key": "id", "child_key": childKey, "identity_fields": []any{"id"}, "strategy": "sync", "domain": child,
	}
	parent["writes"].(object)["relationships"] = object{name: relationship}
	return relationship
}

// ownedContract is orders with a tenant column, items and notes without one,
// marks with one, and stamps without one.
func ownedContract() object {
	contract := orderContract()
	items := itemContract(contract)
	withoutTenant(items, false)
	notes, marks := childContract("notes", "item_id", "body"), childContract("marks", "note_id", "label")
	source := marks["source"].(object)
	source["tenant_field"] = "tenant_id"
	source["fields"] = append(source["fields"].([]any), "tenant_id")
	source["columns"].(object)["tenant_id"] = typed("integer")
	own(items, "notes", "item_id", notes)
	own(notes, "marks", "note_id", marks)
	own(marks, "stamps", "mark_id", childContract("stamps", "mark_id", "ink"))
	return contract
}

// A session with a tenant reads the children that its own rows hold, at any depth,
// and no child of another tenant's row.
func TestTenantSessionReadsOwnedChildren(t *testing.T) {
	orders := repo.Define(parseContract(t, ownedContract()))
	const deep = "items.notes.marks.stamps.ink"
	eachAdapter(t, func(t *testing.T, adapter selecto.QueryAdapter, db *sql.DB) {
		if _, err := db.Exec(noteTables); err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		own, far := sessionFor(t, adapter, repo.WithTenant(7)), sessionFor(t, adapter, repo.WithTenant(8))
		from := func(session *repo.Session) *repo.Query { return orders.Query(session).OrderBy("id", "asc") }
		fields := []string{"number", "items.sku", "items.notes.body", "items.notes.marks.label", deep}
		for _, test := range []struct {
			name  string
			query *repo.Query
			want  string
		}{
			{"all", from(own).Select(fields...), "n1[a[own a[own[own]]] b[own b[]] fee[]] n2[c[own c[]]] n3[]"},
			{"other tenant", from(far).Select(fields...), "n4[d[far d[far[far]]]]"},
			{"first page", from(own).Select(fields...).Limit(1), "n1[a[own a[own[own]]] b[own b[]] fee[]]"},
			{"second page", from(own).Select(fields...).Limit(1).Offset(1), "n2[c[own c[]]]"},
			{"page after the last row", from(own).Select(fields...).Limit(5).Offset(3), ""},
			{"key of another tenant", from(own).Select(fields...).Where(expr.Eq("id", 4)), ""},
			{"filter on the child", from(own).Select(fields...).Where(expr.Eq("items.sku", "c")), "n2[c[own c[]]]"},
			{"filter on another tenant's child", from(own).Select(fields...).Where(expr.Eq("items.sku", "d")), ""},
			{"filter on both tenants' children", from(own).Select(fields...).Where(expr.In("items.sku", "c", "d")), "n2[c[own c[]]]"},
			{"child exists", from(own).Select(fields...).WhereExists("items", expr.Eq("sku", "c")), "n2[c[own c[]]]"},
			{"another tenant's child exists", from(own).Select(fields...).WhereExists("items", expr.Eq("sku", "d")), ""},
		} {
			rows, err := test.query.Rows(ctx)
			if got := outline(rows); err != nil || got != test.want {
				t.Errorf("%s: %s, %v; want %s", test.name, got, err, test.want)
			}
		}

		// No other output may stand in for the key that finds the children.
		rows, err := orders.Query(own).Select("items.sku").SelectExpr(expr.Literal(4).As("id")).Rows(ctx)
		if err == nil {
			t.Errorf("a chosen parent key was read: %v", rows)
		}

		if _, err := orders.Query(own).Select("number", "items.sku").FindCone(ctx, 4); repo.EffectiveCodeOf(err) != repo.ErrRecordNotFound {
			t.Errorf("cone of another tenant: %v", err)
		}
		cone, err := orders.Query(own).Select("number", "items.sku", "items.notes.body").FindCone(ctx, 2)
		if err != nil {
			t.Fatal(err)
		}
		if got := outline([]map[string]any{cone.Data()}); got != "n2[c[own c]]" {
			t.Error(got)
		}
		cone, err = cone.Update(ctx, object{"number": "n2b", "items": object{"create": []map[string]any{{"id": 60, "sku": "new"}}}}, repo.UpdateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if got := outline([]map[string]any{cone.Data()}); got != "n2b[c[own c] new[]]" {
			t.Error(got)
		}
		// The key of another tenant's child does not bring it below an own parent.
		_, err = cone.Update(ctx, object{"items": object{"update": []map[string]any{{"id": 5, "sku": "taken"}}}}, repo.UpdateOptions{})
		var sku string
		if scan := db.QueryRow("SELECT sku FROM items WHERE id = 5 AND order_id = 4").Scan(&sku); err == nil || scan != nil || sku != "d" {
			t.Errorf("item of another tenant: %q, %v, %v", sku, err, scan)
		}

		for name, domain := range map[string]object{"items": itemContract(ownedContract()), "stamps": childContract("stamps", "mark_id", "ink")} {
			_, err := repo.Define(parseContract(t, domain)).Query(own).Rows(ctx)
			requireMissingTenant(t, name+" on its own", name, err)
		}
	})
}

// outline writes rows as number, sku, body, label or ink, with their children.
func outline(rows []map[string]any) string {
	parts := make([]string, 0, len(rows))
	for _, row := range rows {
		var text string
		for _, field := range []string{"number", "sku", "body", "label", "ink"} {
			if value, ok := row[field]; ok {
				text = fmt.Sprint(value)
			}
		}
		for _, relation := range []string{"items", "notes", "marks", "stamps"} {
			if children, ok := row[relation].([]map[string]any); ok {
				text += "[" + outline(children) + "]"
			}
		}
		parts = append(parts, text)
	}
	return strings.Join(parts, " ")
}

// What does not hold the children to one tenant's row is refused, before the first
// statement: the database is closed here.
func TestTenantSessionRefusesChildrenNotHeld(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	session := sessionFor(t, sqlite.New(db), repo.WithTenant(7))
	ctx := context.Background()
	items := func(contract object) object {
		return contract["writes"].(object)["relationships"].(object)["items"].(object)
	}
	association := func(contract object) object {
		return contract["source"].(object)["associations"].(object)["items"].(object)
	}
	for _, test := range []struct {
		name, relation string
		change         func(contract object)
	}{
		{"held", "", func(object) {}},
		{"held, without an association", "", func(c object) {
			delete(c["source"].(object)["associations"].(object), "items")
			delete(c["joins"].(object), "items")
		}},
		{"held, declared unique parent key", "", func(c object) {
			items(c)["parent_key"], items(c)["child_key"] = "number", "order_number"
			association(c)["owner_key"], association(c)["related_key"] = "number", "order_number"
			c["writes"].(object)["operations"].(object)["upsert"] = object{"enabled": true, "conflict_targets": []any{[]any{"number"}}}
		}},
		{"held and marked", "", func(c object) { withoutTenant(itemContract(c), true) }},
		{"no ownership", "items", func(c object) { delete(items(c), "ownership") }},
		{"shared reference", "items", func(c object) { items(c)["ownership"] = "shared_reference" }},
		{"join only", "items", func(c object) { items(c)["ownership"] = "join_only" }},
		{"no declared child key", "items", func(c object) { delete(items(c), "child_key") }},
		{"another child key", "items", func(c object) { association(c)["related_key"] = "qty" }},
		{"another parent key", "items", func(c object) { association(c)["owner_key"] = "total" }},
		{"parent key of several rows", "items", func(c object) {
			items(c)["parent_key"], items(c)["child_key"] = "number", "order_number"
			association(c)["owner_key"], association(c)["related_key"] = "number", "order_number"
		}},
	} {
		contract := orderContract()
		withoutTenant(itemContract(contract), false)
		test.change(contract)
		_, err := repo.Define(parseContract(t, contract)).Query(session).Select("number", "items.sku").Rows(ctx)
		if test.relation == "" {
			if err == nil || repo.EffectiveCodeOf(err) == fault.ErrMissingTenantScope {
				t.Errorf("%s: got %v, want the closed database's error", test.name, err)
			}
			continue
		}
		requireMissingTenant(t, test.name, test.relation, err)
	}

	for name, test := range map[string]struct {
		relation string
		change   func(items object)
	}{
		"below a marked parent": {"notes", func(items object) { withoutTenant(items, true) }},
		"below a parent that is not held": {"notes", func(items object) {
			items["writes"].(object)["relationships"].(object)["notes"].(object)["ownership"] = "join_only"
		}},
	} {
		contract := orderContract()
		child := itemContract(contract)
		own(child, "notes", "item_id", childContract("notes", "item_id", "body"))
		withoutTenant(child, false)
		test.change(child)
		_, err := repo.Define(parseContract(t, contract)).Query(session).Select("items.notes.body").Rows(ctx)
		requireMissingTenant(t, name, test.relation, err)
	}
	for _, shared := range []bool{false, true} {
		contract := ownedContract()
		withoutTenant(contract, shared)
		_, err := repo.Define(parseContract(t, contract)).Query(session).Select("number", "items.sku").Rows(ctx)
		requireMissingTenant(t, fmt.Sprint("below an unlimited root, shared ", shared), "orders", err)
	}
}
