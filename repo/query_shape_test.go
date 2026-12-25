package repo_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	selecto "github.com/seeken/selecto-go"
	"github.com/seeken/selecto-go-repo/repo"
	"github.com/seeken/selecto-go/expr"
	"github.com/seeken/selecto-go/postgres"
	"github.com/seeken/selecto-go/sqlite"
	_ "modernc.org/sqlite"
)

const orderTables = `
CREATE TABLE customers (id INTEGER PRIMARY KEY, tenant_id INTEGER, name TEXT, active INTEGER);
CREATE TABLE orders (id INTEGER PRIMARY KEY, tenant_id INTEGER, number TEXT, status TEXT, total INTEGER, customer_id INTEGER, min_qty INTEGER, customer TEXT);
CREATE TABLE items (id INTEGER PRIMARY KEY, tenant_id INTEGER, order_number TEXT, order_id INTEGER, sku TEXT, qty INTEGER, kind TEXT);
INSERT INTO customers VALUES (1, 7, 'Ada', 1), (2, 7, 'Bob', 0);
INSERT INTO orders VALUES (1, 7, 'n1', 'open', 10, 1, 2, 'x'), (2, 7, 'n2', 'open', 10, 2, 0, 'y'), (3, 7, 'n3', 'done', 30, 1, 0, 'z'), (4, 8, 'n4', 'far', 40, 1, 0, 'w');
INSERT INTO items VALUES (1, 7, 'n1', 1, 'a', 1, 'goods'), (2, 7, 'n1', 1, 'b', 2, 'goods'), (3, 7, 'n1', 1, 'fee', 3, 'fee'),
  (4, 7, 'n2', 2, 'c', 4, 'goods'), (5, 8, 'n4', 4, 'd', 5, 'goods');`

// orderContract describes orders with a customer and the items they own.
func orderContract() object {
	itemSource := object{
		"source_table": "items", "primary_key": "id", "tenant_field": "tenant_id",
		"fields": []any{"id", "tenant_id", "order_number", "order_id", "sku", "qty", "kind"},
		"columns": object{"id": typed("integer"), "tenant_id": typed("integer"), "order_number": typed("string"), "order_id": typed("integer"),
			"sku": typed("string"), "qty": typed("integer"), "kind": typed("string")},
		"associations": object{},
	}
	operations := object{
		"insert": object{"enabled": true}, "update": object{"enabled": true, "require_filter": true}, "delete": object{"enabled": true, "require_filter": true},
	}
	item := object{
		"schema_version": 1, "name": "items", "source": itemSource, "schemas": object{}, "joins": object{},
		"writes": object{
			"operations": operations, "row_revision": object{"columns": []any{"sku", "qty"}},
			"scope": object{"tenant": object{"required": true, "field": "tenant_id"}},
			"fields": object{"tenant_id": object{"insertable": true}, "order_id": object{"insertable": true}, "order_number": object{"insertable": true},
				"sku": writable(), "qty": writable(), "kind": writable()},
		},
	}
	return object{
		"schema_version": 1, "name": "orders",
		"source": object{
			"source_table": "orders", "primary_key": "id", "tenant_field": "tenant_id",
			"fields": []any{"id", "tenant_id", "number", "status", "total", "customer_id", "min_qty"},
			"columns": object{"id": typed("integer"), "tenant_id": typed("integer"), "number": typed("string"), "status": typed("string"),
				"total": typed("integer"), "customer_id": typed("integer"), "min_qty": typed("integer")},
			"associations": object{
				"customer": object{"queryable": "customers", "owner_key": "customer_id", "related_key": "id", "cardinality": "one"},
				"items":    object{"queryable": "items", "owner_key": "id", "related_key": "order_id", "cardinality": "many"},
			},
		},
		"schemas": object{
			"customers": object{
				"source_table": "customers", "primary_key": "id", "tenant_field": "tenant_id", "fields": []any{"id", "tenant_id", "name", "active"},
				"columns":      object{"id": typed("integer"), "tenant_id": typed("integer"), "name": typed("string"), "active": typed("integer")},
				"associations": object{},
			},
			"items": itemSource,
		},
		"joins": object{"customer": object{"type": "left"}, "items": object{"type": "left"}},
		"writes": object{
			"operations": operations, "row_revision": object{"columns": []any{"status", "total"}},
			"scope":  object{"tenant": object{"required": true, "field": "tenant_id"}},
			"fields": object{"tenant_id": object{"insertable": true}, "status": writable(), "total": writable(), "number": writable()},
			"relationships": object{"items": object{
				"enabled": true, "writable": true, "ownership": "owned", "cardinality": "many", "allowed_ops": []any{"insert", "update", "delete"},
				"parent_key": "id", "child_key": "order_id", "identity_fields": []any{"id"}, "strategy": "sync", "domain": item,
			}},
		},
	}
}

// eachBackend runs test on SQLite and, when it is configured, on PostgreSQL.
func eachBackend(t *testing.T, test func(t *testing.T, session *repo.Session, db *sql.DB)) {
	t.Helper()
	eachAdapter(t, func(t *testing.T, adapter selecto.QueryAdapter, db *sql.DB) {
		session, err := repo.NewSession(adapter, repo.WithTenant(7))
		if err != nil {
			t.Fatal(err)
		}
		test(t, session, db)
	})
}

// eachAdapter is eachBackend for a test that makes its own sessions.
func eachAdapter(t *testing.T, test func(t *testing.T, adapter selecto.QueryAdapter, db *sql.DB)) {
	t.Helper()
	run := func(name string, open func(t *testing.T) (*sql.DB, selecto.QueryAdapter)) {
		t.Run(name, func(t *testing.T) {
			db, adapter := open(t)
			if _, err := db.Exec(orderTables); err != nil {
				t.Fatal(err)
			}
			test(t, adapter, db)
		})
	}
	run("sqlite", func(t *testing.T) (*sql.DB, selecto.QueryAdapter) {
		db, err := sql.Open("sqlite", ":memory:")
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		t.Cleanup(func() { _ = db.Close() })
		return db, sqlite.New(db)
	})
	run("postgresql", func(t *testing.T) (*sql.DB, selecto.QueryAdapter) {
		dsn := strings.TrimSpace(os.Getenv("SELECTO_GO_REPO_POSTGRES_URL"))
		if dsn == "" {
			t.Skip("SELECTO_GO_REPO_POSTGRES_URL not set; run via mise run pg:ram:start && mise run test:pg")
		}
		schema := fmt.Sprintf("selecto_repo_test_%d_%d", os.Getpid(), schemaSeq.Add(1))
		separator := "?"
		if strings.Contains(dsn, "?") {
			separator = "&"
		}
		db, err := sql.Open("pgx", dsn+separator+"search_path="+schema)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = db.Exec("DROP SCHEMA IF EXISTS " + schema + " CASCADE")
			_ = db.Close()
		})
		if _, err := db.Exec("CREATE SCHEMA " + schema); err != nil {
			t.Fatal(err)
		}
		return db, postgres.New(db)
	})
}

// rendered prints rows with their keys in order.
func rendered(rows []map[string]any) string {
	var lines []string
	for _, row := range rows {
		lines = append(lines, strings.TrimPrefix(fmt.Sprint(row), "map"))
	}
	return strings.Join(lines, " ")
}

type shapeCase struct {
	name   string
	change func(contract object)
	query  func(q *repo.Query) *repo.Query
	want   string
	// output is the name that a refusal gives in its details, under detail.
	detail, output string
}

func runShapes(t *testing.T, cases []shapeCase) {
	t.Helper()
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			contract := orderContract()
			if test.change != nil {
				test.change(contract)
			}
			d := parseContract(t, contract)
			eachBackend(t, func(t *testing.T, session *repo.Session, _ *sql.DB) {
				rows, err := test.query(repo.Define(d).Query(session)).Rows(context.Background())
				if test.detail != "" {
					requireRefusal(t, err, test.detail, test.output)
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if got := rendered(rows); got != test.want {
					t.Errorf("got  %s\nwant %s", got, test.want)
				}
			})
		})
	}
}

func requireRefusal(t *testing.T, err error, detail, output string) {
	t.Helper()
	var refusal *repo.Error
	if !errors.As(err, &refusal) || refusal.Code != repo.ErrInvalidArgument {
		t.Fatalf("got %v, want %s", err, repo.ErrInvalidArgument)
	}
	if refusal.Details[detail] != output || !strings.Contains(refusal.Message, output) {
		t.Errorf("refusal does not name %q: %s %v", output, refusal.Message, refusal.Details)
	}
}

func selecting(fields ...string) func(*repo.Query) *repo.Query {
	return func(q *repo.Query) *repo.Query { return q.Select(fields...) }
}

func TestGroupedRowsSelectOnlyWhatWasAsked(t *testing.T) {
	runShapes(t, []shapeCase{
		{name: "no expression", want: "[status:done] [status:open]",
			query: func(q *repo.Query) *repo.Query { return q.Select("status").GroupBy("status").OrderBy("status", "asc") }},
		{name: "nothing selected", want: "[status:done total:30] [status:open total:10]",
			query: func(q *repo.Query) *repo.Query { return q.GroupBy("status", "total").OrderBy("status", "asc") }},
		{name: "nothing selected, by a related field", want: "[customer:map[name:Ada]] [customer:map[name:Bob]]",
			query: func(q *repo.Query) *repo.Query { return q.GroupBy("customer.name").OrderBy("customer.name", "asc") }},
		{name: "with an expression", want: "[n:1 status:done] [n:2 status:open]",
			query: func(q *repo.Query) *repo.Query {
				return q.Select("status").SelectExpr(expr.Count("id").As("n")).GroupBy("status").OrderBy("status", "asc")
			}},
		{name: "only an expression", want: "[n:3]",
			query: func(q *repo.Query) *repo.Query { return q.SelectExpr(expr.Count("id").As("n")) }},
		{name: "by the primary key", want: "[id:1 items:[map[id:1 order_id:1 sku:a] map[id:2 order_id:1 sku:b] map[id:3 order_id:1 sku:fee]] status:open]",
			query: func(q *repo.Query) *repo.Query {
				return q.Select("id", "status", "items.sku").GroupBy("id", "status").Where(expr.Eq("id", 1))
			}},
		{name: "ungrouped field", detail: "field", output: "number",
			query: func(q *repo.Query) *repo.Query { return q.Select("status", "number").GroupBy("status") }},
		{name: "ungrouped related field", detail: "field", output: "customer.name",
			query: func(q *repo.Query) *repo.Query { return q.Select("status", "customer.name").GroupBy("status") }},
		{name: "ungrouped field as an expression", detail: "field", output: "total",
			query: func(q *repo.Query) *repo.Query {
				return q.Select("status").SelectExpr(expr.Field("total").As("t")).GroupBy("status")
			}},
		{name: "ungrouped order", detail: "field", output: "number",
			query: func(q *repo.Query) *repo.Query {
				return q.Select("status").GroupBy("status").OrderBy("number", "asc")
			}},
		{name: "children without their parent key", detail: "field", output: "id",
			query: func(q *repo.Query) *repo.Query { return q.Select("status", "items.sku").GroupBy("status") }},
	})
}

func TestDistinctRows(t *testing.T) {
	runShapes(t, []shapeCase{
		{name: "fields", want: "[status:done total:30] [status:open total:10]",
			query: func(q *repo.Query) *repo.Query {
				return q.Select("status", "total").Distinct().OrderBy("status", "asc")
			}},
		{name: "limit after distinct", want: "[status:done]",
			query: func(q *repo.Query) *repo.Query {
				return q.Select("status").Distinct().OrderBy("status", "desc").Limit(1).Offset(1)
			}},
		{name: "related field", want: "[customer:map[name:Ada]] [customer:map[name:Bob]]",
			query: func(q *repo.Query) *repo.Query {
				return q.Select("customer.name").Distinct().OrderBy("customer.name", "asc")
			}},
		{name: "duplicates from a to-many filter", want: "[id:1 number:n1]",
			query: func(q *repo.Query) *repo.Query {
				return q.Select("id", "number").Where(expr.GT("items.qty", 0), expr.Eq("id", 1)).Distinct()
			}},
		{name: "with the parent key of the children", want: "[id:2 items:[map[id:4 order_id:2 sku:c]]]",
			query: func(q *repo.Query) *repo.Query { return q.Select("id", "items.sku").Distinct().Where(expr.Eq("id", 2)) }},
		{name: "renamed field", want: "[s:done] [s:open]",
			query: func(q *repo.Query) *repo.Query {
				return q.SelectExpr(expr.Field("status").As("s")).Distinct().OrderBy("status", "asc")
			}},
		{name: "every field", want: "[customer_id:1 id:3 min_qty:0 number:n3 status:done tenant_id:7 total:30]",
			query: func(q *repo.Query) *repo.Query { return q.Distinct().Where(expr.Eq("id", 3)) }},
		{name: "some of the grouped fields", want: "[status:done] [status:open]",
			query: func(q *repo.Query) *repo.Query {
				return q.Select("status").GroupBy("status", "number").Distinct().OrderBy("status", "asc")
			}},
		{name: "groups with an aggregate", want: "[n:1 status:done] [n:2 status:open]",
			query: func(q *repo.Query) *repo.Query {
				return q.Select("status").SelectExpr(expr.Count("id").As("n")).GroupBy("status").Distinct().OrderBy("status", "asc")
			}},
		{name: "expression", detail: "output", output: "n",
			query: func(q *repo.Query) *repo.Query {
				return q.Select("status").SelectExpr(expr.Count("id").As("n")).Distinct()
			}},
		{name: "aggregate over fields left out", detail: "field", output: "number",
			query: func(q *repo.Query) *repo.Query {
				return q.Select("status").SelectExpr(expr.Count("id").As("n")).GroupBy("status", "number").Distinct()
			}},
		{name: "order left out", detail: "field", output: "number",
			query: func(q *repo.Query) *repo.Query { return q.Select("status").Distinct().OrderBy("number", "asc") }},
		{name: "children without their parent key", detail: "field", output: "id",
			query: func(q *repo.Query) *repo.Query { return q.Select("status", "items.sku").Distinct() }},
	})
}

func TestOneNameForTwoOutputsIsRefused(t *testing.T) {
	named := func(contract object, association string) {
		source := section(contract, "source")
		source["fields"] = append(source["fields"].([]any), association)
		section(source, "columns")[association] = typed("string")
	}
	expressions := func(values ...expr.Expr) func(*repo.Query) *repo.Query {
		return func(q *repo.Query) *repo.Query { return q.Select("status").SelectExpr(values...) }
	}
	runShapes(t, []shapeCase{
		{name: "field and alias", query: expressions(expr.Field("total").As("status")), detail: "output", output: "status"},
		{name: "two aliases", query: expressions(expr.Field("total").As("x"), expr.Field("number").As("x")), detail: "output", output: "x"},
		{name: "two unnamed functions", detail: "output", output: "count",
			query: func(q *repo.Query) *repo.Query { return q.SelectExpr(expr.Count("id"), expr.Count("total")) }},
		{name: "alias and related record", detail: "output", output: "customer",
			query: func(q *repo.Query) *repo.Query {
				return q.Select("customer.name").SelectExpr(expr.Field("total").As("customer"))
			}},
		{name: "alias and children", detail: "output", output: "items",
			query: func(q *repo.Query) *repo.Query {
				return q.Select("id", "items.sku").SelectExpr(expr.Field("total").As("items"))
			}},
		{name: "field and related record", change: func(contract object) { named(contract, "customer") },
			query: selecting("customer", "customer.name"), detail: "output", output: "customer"},
		{name: "alias and added parent key", detail: "output", output: "id",
			query: func(q *repo.Query) *repo.Query {
				return q.Select("items.sku").SelectExpr(expr.Field("total").As("id"))
			}},
		{name: "one field in both selections", want: "[id:1 number:n1 total:10]",
			query: func(q *repo.Query) *repo.Query {
				return q.Select("id", "total").SelectExpr(expr.Field("total"), expr.Field("number")).Where(expr.Eq("id", 1))
			}},
		{name: "one field twice", query: selecting("id", "status", "status"),
			want: "[id:1 status:open] [id:2 status:open] [id:3 status:done]"},
		{name: "different names", want: "[status:open t:10] [status:open t:10] [status:done t:30]",
			query: expressions(expr.Field("total").As("t"))},
	})

	contract := orderContract()
	named(contract, "customer")
	d := parseContract(t, contract)
	eachBackend(t, func(t *testing.T, session *repo.Session, _ *sql.DB) {
		_, err := repo.Define(d).Query(session).Select("customer", "customer.name").FindCone(context.Background(), 1)
		requireRefusal(t, err, "output", "customer")
	})
}

func TestChildrenBesideExpressions(t *testing.T) {
	runShapes(t, []shapeCase{
		{name: "parent key added", want: "[id:1 items:[map[id:1 order_id:1 sku:a] map[id:2 order_id:1 sku:b] map[id:3 order_id:1 sku:fee]] status:open total:10]",
			query: func(q *repo.Query) *repo.Query {
				return q.Select("status", "items.sku").SelectExpr(expr.Field("total")).Where(expr.Eq("id", 1))
			}},
		{name: "parent key among the expressions", want: "[id:2 items:[map[id:4 order_id:2 sku:c]]]",
			query: func(q *repo.Query) *repo.Query {
				return q.Select("items.sku").SelectExpr(expr.Field("id")).Where(expr.Eq("id", 2))
			}},
		{name: "window", want: "[id:2 items:[map[id:4 order_id:2 sku:c]] place:1]",
			query: func(q *repo.Query) *repo.Query {
				return q.Select("items.sku").SelectExpr(expr.RowNumber(expr.WindowSpec{}).As("place")).Where(expr.Eq("id", 2))
			}},
		{name: "aggregate of all rows", detail: "field", output: "id",
			query: func(q *repo.Query) *repo.Query {
				return q.Select("items.sku").SelectExpr(expr.Add(expr.Count("id"), expr.Literal(1)).As("n"))
			}},
		{name: "another parent key", want: "[id:2 items:[map[id:4 order_number:n2 sku:c]] number:n2]",
			change: func(contract object) {
				writes := section(contract, "writes")
				writes["operations"] = with(section(writes, "operations"), object{
					"upsert": object{"enabled": true, "conflict_targets": []any{[]any{"number"}}},
				})
				relationship := section(contract, "writes", "relationships", "items")
				relationship["parent_key"], relationship["child_key"] = "number", "order_number"
				association := section(contract, "source", "associations", "items")
				association["owner_key"], association["related_key"] = "number", "order_number"
			},
			query: func(q *repo.Query) *repo.Query { return q.Select("items.sku").Where(expr.Eq("id", 2)) }},
	})
}

func TestAssociationAndDomainPropertiesHoldOnReads(t *testing.T) {
	goods := func(contract object) {
		section(contract, "source", "associations", "items")["where"] = object{"kind": "goods"}
	}
	enough := func(contract object) {
		section(contract, "source", "associations", "items")["conditions"] = []any{object{"left": "min_qty", "op": "lte", "right": "qty"}}
	}
	runShapes(t, []shapeCase{
		{name: "fixed condition of a related record", change: func(contract object) {
			section(contract, "source", "associations", "customer")["where"] = object{"active": 1}
		}, query: selecting("id", "customer.name"),
			want: "[customer:map[name:Ada] id:1] [customer:<nil> id:2] [customer:map[name:Ada] id:3]"},
		{name: "fixed condition of the children", change: goods, query: selecting("id", "items.sku"),
			want: "[id:1 items:[map[id:1 order_id:1 sku:a] map[id:2 order_id:1 sku:b]]] [id:2 items:[map[id:4 order_id:2 sku:c]]] [id:3 items:[]]"},
		{name: "compared fields of the children", change: enough, query: selecting("id", "items.sku"),
			want: "[id:1 items:[map[id:2 order_id:1 sku:b] map[id:3 order_id:1 sku:fee]]] [id:2 items:[map[id:4 order_id:2 sku:c]]] [id:3 items:[]]"},
		{name: "required filter of the children", change: func(contract object) {
			section(contract, "writes", "relationships", "items", "domain")["required_filters"] = []any{[]any{"eq", "kind", "fee"}}
		}, query: selecting("id", "items.sku"),
			want: "[id:1 items:[map[id:3 order_id:1 sku:fee]]] [id:2 items:[]] [id:3 items:[]]"},
		{name: "required selection", change: func(contract object) { contract["required_selected"] = []any{"number"} },
			query: selecting("id", "status"), want: "[id:1 number:n1 status:open] [id:2 number:n2 status:open] [id:3 number:n3 status:done]"},
		{name: "required selection already selected", change: func(contract object) { contract["required_selected"] = []any{"status"} },
			query: selecting("id", "status"), want: "[id:1 status:open] [id:2 status:open] [id:3 status:done]"},
		{name: "required selection of distinct rows", change: func(contract object) { contract["required_selected"] = []any{"number"} },
			query: func(q *repo.Query) *repo.Query { return q.Select("status").Distinct().OrderBy("status", "asc") }, want: "[status:done] [status:open]"},
		{name: "required selection beside an aggregate", change: func(contract object) { contract["required_selected"] = []any{"number"} },
			query: func(q *repo.Query) *repo.Query { return q.SelectExpr(expr.Count("id").As("n")) }, want: "[n:3]"},
		{name: "required selection beside an expression", change: func(contract object) { contract["required_selected"] = []any{"number"} },
			query: func(q *repo.Query) *repo.Query {
				return q.SelectExpr(expr.Field("total").As("t"), expr.Field("number")).Where(expr.Eq("id", 1))
			}, want: "[number:n1 t:10]"},
		{name: "required selection of a related field", change: func(contract object) { contract["required_selected"] = []any{"customer.name"} },
			query: selecting("id"), want: "[customer:map[name:Ada] id:1] [customer:map[name:Bob] id:2] [customer:map[name:Ada] id:3]"},
		{name: "required selection of the children's fields", change: func(contract object) {
			section(contract, "writes", "relationships", "items", "domain")["required_selected"] = []any{"qty"}
		}, query: func(q *repo.Query) *repo.Query { return q.Select("id", "items.sku").Where(expr.Eq("id", 2)) },
			want: "[id:2 items:[map[id:4 order_id:2 sku:c]]]"},
		{name: "required group", change: func(contract object) { contract["required_group_by"] = []any{"status"} },
			query: func(q *repo.Query) *repo.Query {
				return q.SelectExpr(expr.Count("id").As("n")).Select("status").OrderBy("status", "asc")
			}, want: "[n:1 status:done] [n:2 status:open]"},
		{name: "fixed condition of children without a declared join", change: func(contract object) {
			goods(contract)
			delete(section(contract, "joins"), "items")
		}, query: selecting("id", "items.sku"),
			want: "[id:1 items:[map[id:1 order_id:1 sku:a] map[id:2 order_id:1 sku:b]]] [id:2 items:[map[id:4 order_id:2 sku:c]]] [id:3 items:[]]"},
		{name: "fixed null condition of the children", change: func(contract object) {
			section(contract, "source", "associations", "items")["where"] = object{"kind": nil}
		}, query: func(q *repo.Query) *repo.Query { return q.Select("id", "items.sku").Where(expr.Eq("id", 1)) }, want: "[id:1 items:[]]"},
		{name: "compared fields of children without a declared join", change: func(contract object) {
			enough(contract)
			delete(section(contract, "joins"), "items")
		}, query: selecting("id", "items.sku"), detail: "relationship", output: "items"},
		{name: "scope keys of the children", change: func(contract object) {
			association := section(contract, "source", "associations", "items")
			association["source_scope_key"], association["target_scope_key"] = "min_qty", "qty"
		}, query: selecting("id", "items.sku"),
			want: "[id:1 items:[map[id:2 order_id:1 sku:b]]] [id:2 items:[]] [id:3 items:[]]"},
		{name: "required order", change: func(contract object) { contract["required_order_by"] = []any{[]any{"number", "desc"}} },
			query: selecting("id"), want: "[id:3] [id:2] [id:1]"},
	})

	for name, change := range map[string]func(object){"where": goods, "conditions": enough} {
		contract := orderContract()
		change(contract)
		d := parseContract(t, contract)
		t.Run("cone "+name, func(t *testing.T) {
			eachBackend(t, func(t *testing.T, session *repo.Session, _ *sql.DB) {
				cone, err := repo.Define(d).Query(session).Select("id", "status", "items.id", "items.sku").FindCone(context.Background(), 1)
				if err != nil {
					t.Fatal(err)
				}
				if got := len(cone.Data()["items"].([]map[string]any)); got != 2 {
					t.Errorf("%d items, want 2: %v", got, cone.Data())
				}
				outside := map[string]int{"where": 3, "conditions": 1}[name]
				_, err = cone.Update(context.Background(), object{"items": object{"delete": rows(object{"id": outside})}}, repo.UpdateOptions{})
				if !errors.Is(err, repo.ErrUnknownChildIdentity) {
					t.Errorf("an item outside the relationship was reached: %v", err)
				}
			})
		})
	}

	contract := orderContract()
	contract["required_selected"] = []any{"number"}
	d := parseContract(t, contract)
	eachBackend(t, func(t *testing.T, session *repo.Session, db *sql.DB) {
		cone, err := repo.Define(d).Query(session).Select("id", "status", "total").FindCone(context.Background(), 1)
		if err != nil {
			t.Fatal(err)
		}
		if got := rendered(rows(cone.Data())); got != "[id:1 number:n1 status:open total:10]" || cone.RowRevision() == "" {
			t.Errorf("cone %s %q", got, cone.RowRevision())
		}
	})
}

func TestRowKeepsTheCallersLimit(t *testing.T) {
	d := parseContract(t, orderContract())
	eachBackend(t, func(t *testing.T, session *repo.Session, _ *sql.DB) {
		ctx := context.Background()
		q := repo.Define(d).Query(session).Select("id").OrderBy("id", "asc")
		row, err := q.Limit(1).Row(ctx)
		if err != nil || fmt.Sprint(row["id"]) != "1" {
			t.Errorf("Limit(1).Row: %v %v", row, err)
		}
		for name, many := range map[string]*repo.Query{"no limit": q, "larger limit": q.Limit(5)} {
			if _, err := many.Row(ctx); !errors.Is(err, repo.ErrMultipleMatches) {
				t.Errorf("%s: %v", name, err)
			}
		}
		if _, err := q.Limit(0).Row(ctx); !errors.Is(err, repo.ErrRecordNotFound) {
			t.Errorf("Limit(0).Row: %v", err)
		}
		if row, err := q.Limit(1).FindRow(ctx, 2); err != nil || fmt.Sprint(row["id"]) != "2" {
			t.Errorf("Limit(1).FindRow: %v %v", row, err)
		}
		if cone, err := q.Limit(1).FindCone(ctx, 2); err != nil || fmt.Sprint(cone.ID()) != "2" {
			t.Errorf("Limit(1).FindCone: %v", err)
		}
	})
}
