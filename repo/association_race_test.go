package repo_test

import (
	"context"
	"database/sql"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	selecto "github.com/seeken/selecto-go"
	"github.com/seeken/selecto-go-repo/repo"
	"github.com/seeken/selecto-go/expr"
	"github.com/seeken/selecto-go/fault"
	"github.com/seeken/selecto-go/postgres"
	"github.com/seeken/selecto-go/sqlite"
	"github.com/seeken/selecto-go/write"
)

// raceCase is an association that only a query on the parent tells, and how line 2
// leaves it.
type raceCase struct {
	name     string
	contract object
	leave    string
	// locks are what the other session holds, so that the write has to wait.
	locks []string
}

func raceCases() []raceCase {
	through := object{"through": object{"table": "picks", "owner_key": "sale_ref", "related_key": "line_ref"}, "related_key": "id"}
	row := "UPDATE lines SET qty = 7 WHERE id = 2"
	return []raceCase{
		{"join table", saleContract(through), "DELETE FROM picks WHERE line_ref = 2", []string{row, "LOCK TABLE lines IN SHARE MODE"}},
		{"undeclared field", undeclaredKind(), "UPDATE lines SET kind = 'fee' WHERE id = 2", []string{row}},
	}
}

var raceWrites = map[string]object{
	"update":  {"update": []any{object{"id": 2, "sku": "late"}}},
	"delete":  {"delete": []any{object{"id": 2}}},
	"several": {"update": []any{object{"id": 1, "sku": "good"}, object{"id": 2, "sku": "late"}}},
}

// Another session takes a child out of the association after the update has asked for
// the related children and before it writes them. PostgreSQL lets a query read the
// lines while that session holds a lock, and makes the write wait.
func TestChildLeavesAssociationDuringWrite(t *testing.T) {
	ctx := context.Background()
	for _, test := range raceCases() {
		sales := repo.Define(parseContract(t, test.contract))
		for name, lines := range raceWrites {
			for _, transaction := range []string{"", ", in a transaction"} {
				for _, lock := range test.locks {
					t.Run(test.name+", "+name+transaction+", "+lock, func(t *testing.T) {
						eachSale(t, func(t *testing.T, session *repo.Session, db *sql.DB) {
							var schema string
							if err := db.QueryRow("SELECT current_schema()").Scan(&schema); err != nil {
								t.Skip("the test of SQLite is TestChildLeavesAssociationBetweenTransactions")
							}
							update := func(session *repo.Session) error {
								cone, err := sales.Query(session).Select("number", "lines.sku").FindCone(ctx, 1)
								if err == nil {
									_, err = cone.Update(ctx, map[string]any{"lines": lines}, repo.UpdateOptions{})
								}
								return err
							}
							run := func() error { return update(session) }
							if transaction != "" {
								run = func() error {
									return session.RunTransaction(ctx, db, postgres.TransactionOptions{Schema: schema, Timeout: 20 * time.Second}, func(inner *repo.Session) error { return update(inner) })
								}
							}
							other, err := db.Begin()
							if err != nil {
								t.Fatal(err)
							}
							defer other.Rollback()
							if _, err := other.Exec(lock); err != nil {
								t.Fatal(err)
							}
							done := make(chan error, 1)
							go func() { done <- run() }()
							for waits, tries := false, 0; !waits; tries++ {
								if err := other.QueryRow("SELECT EXISTS (SELECT 1 FROM pg_locks WHERE NOT granted AND pg_backend_pid() = ANY (pg_blocking_pids(pid)))").Scan(&waits); err != nil || tries > 500 {
									t.Fatalf("the update does not wait: %v", err)
								}
								time.Sleep(10 * time.Millisecond)
							}
							if _, err := other.Exec(test.leave); err != nil {
								t.Fatal(err)
							}
							var before string
							if err := other.QueryRow("SELECT string_agg(id || sku, ' ' ORDER BY id) FROM lines").Scan(&before); err != nil {
								t.Fatal(err)
							}
							if err := other.Commit(); err != nil {
								t.Fatal(err)
							}
							requireLeft(t, <-done)
							var after string
							if err := db.QueryRow("SELECT string_agg(id || sku, ' ' ORDER BY id) FROM lines").Scan(&after); err != nil {
								t.Fatal(err)
							}
							if before != after {
								t.Errorf("lines %q, want %q", after, before)
							}
						})
					})
				}
			}
		}
	}
}

func requireLeft(t *testing.T, err error) {
	t.Helper()
	if repo.EffectiveCodeOf(err) != fault.ErrCardinalityMismatch || repo.HTTPStatus(err) != http.StatusConflict {
		t.Errorf("got %q, HTTP %d (%v)", repo.EffectiveCodeOf(err), repo.HTTPStatus(err), err)
	}
}

// leavingAdapter lets another connection write between the queries and the write of an
// update.
type leavingAdapter struct {
	*sqlite.Adapter
	leave func()
}

func (a leavingAdapter) ExecuteGraphWithGovernance(ctx context.Context, values selecto.Bindings, govern selecto.GraphGovernance) (write.Result, error) {
	a.leave()
	return a.Adapter.ExecuteGraphWithGovernance(ctx, values, govern)
}

func TestChildLeavesAssociationBetweenTransactions(t *testing.T) {
	ctx := context.Background()
	for _, test := range raceCases() {
		sales := repo.Define(parseContract(t, test.contract))
		for name, lines := range raceWrites {
			t.Run(test.name+", "+name, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "sales.db")
				open := func() *sql.DB {
					db, err := sql.Open("sqlite", path)
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = db.Close() })
					return db
				}
				db, other := open(), open()
				if _, err := db.Exec(saleTables); err != nil {
					t.Fatal(err)
				}
				left := ""
				adapter := leavingAdapter{sqlite.New(db), func() {
					if _, err := other.Exec(test.leave); err != nil {
						t.Error(err)
					}
					left = storedSales(t, other)
				}}
				cone, err := sales.Query(sessionFor(t, adapter, repo.WithUnscoped())).Select("number", "lines.sku").FindCone(ctx, 1)
				if err != nil {
					t.Fatal(err)
				}
				_, err = cone.Update(ctx, map[string]any{"lines": lines}, repo.UpdateOptions{})
				requireLeft(t, err)
				if after := storedSales(t, other); left == "" || after != left {
					t.Errorf("stored\n%swant\n%s", after, left)
				}
			})
		}
	}
}

// A role that may delete lines but not update them deletes one of an association.
func TestRestrictedRoleDeletesAssociatedChild(t *testing.T) {
	ctx := context.Background()
	sales := repo.Define(parseContract(t, raceCases()[0].contract))
	eachSale(t, func(t *testing.T, session *repo.Session, db *sql.DB) {
		var schema string
		if err := db.QueryRow("SELECT current_schema()").Scan(&schema); err != nil {
			t.Skip("SQLite has no roles")
		}
		role := schema + "_role"
		db.SetMaxOpenConns(1) // SET ROLE is of the connection
		for _, statement := range []string{
			"CREATE ROLE " + role, "GRANT USAGE ON SCHEMA " + schema + " TO " + role,
			"GRANT SELECT, UPDATE ON sales TO " + role, "GRANT SELECT ON picks TO " + role, "GRANT SELECT, DELETE ON lines TO " + role, "SET ROLE " + role,
		} {
			if _, err := db.Exec(statement); err != nil {
				t.Fatal(err)
			}
		}
		t.Cleanup(func() {
			_, _ = db.Exec("RESET ROLE")
			_, _ = db.Exec("DROP OWNED BY " + role)
			_, _ = db.Exec("DROP ROLE " + role)
		})
		cone, err := sales.Query(session).Select("number", "lines.sku").FindCone(ctx, 1)
		if err != nil {
			t.Fatal(err)
		}
		if cone, err = cone.Update(ctx, map[string]any{"lines": raceWrites["delete"]}, repo.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		if got := lineSkus(cone); got != "a" {
			t.Errorf("cone holds %q", got)
		}
	})
}

// One update may write a line and the pick that relates it, in either order.
func TestChildWrittenWithItsJoinRow(t *testing.T) {
	ctx := context.Background()
	for _, picks := range []string{"apicks", "zpicks"} {
		for name, lines := range raceWrites {
			t.Run(picks+", "+name, func(t *testing.T) {
				contract := saleContract(object{"through": object{"table": "picked", "owner_key": "sale_ref", "related_key": "line_ref"}, "related_key": "id"})
				owns(contract, picks, saleDomain("picked", "id:integer", "sale_ref:integer", "line_ref:integer"), "sale_ref", nil)
				sales := repo.Define(parseContract(t, contract))
				eachSale(t, func(t *testing.T, session *repo.Session, db *sql.DB) {
					for _, statement := range []string{"CREATE TABLE picked (id INTEGER PRIMARY KEY, sale_ref INTEGER, line_ref INTEGER)", "INSERT INTO picked VALUES (1, 1, 1), (2, 1, 2)"} {
						if _, err := db.Exec(statement); err != nil {
							t.Fatal(err)
						}
					}
					cone, err := sales.Query(session).Select("number", "lines.sku", picks+".line_ref").FindCone(ctx, 1)
					if err != nil {
						t.Fatal(err)
					}
					cone, err = cone.Update(ctx, map[string]any{"lines": lines, picks: object{"delete": []any{object{"id": 2}}}}, repo.UpdateOptions{})
					if err != nil {
						t.Fatal(err)
					}
					want := map[string]string{"update": "a", "delete": "a", "several": "good"}[name]
					if got := lineSkus(cone); got != want {
						t.Errorf("cone holds %q, want %q", got, want)
					}
				})
			})
		}
	}
}

// A join table may name the parent by another key than its primary key, also by one
// that the domain withholds, so that the cone does not show it.
func TestJoinTableOnAnotherParentKey(t *testing.T) {
	ctx := context.Background()
	contract := func(change func(sale object)) object {
		sale := saleContract(object{"through": object{"table": "picked", "owner_key": "sale_ref", "related_key": "line_ref"}, "owner_key": "number", "related_key": "id"})
		writes := sale["writes"].(object)
		writes["operations"].(object)["upsert"] = object{"enabled": true, "conflict_targets": []any{[]any{"number"}}}
		lines := writes["relationships"].(object)["lines"].(object)
		lines["parent_key"], lines["child_key"] = "number", "region"
		change(sale)
		return sale
	}
	for _, test := range []struct {
		name   string
		change func(sale object)
	}{
		{"public", func(object) {}},
		{"redacted", func(sale object) { sale["source"].(object)["redact_fields"] = []any{"number"} }},
		{"hidden", func(sale object) {
			sale["source"].(object)["columns"].(object)["number"] = object{"type": "string", "hidden": true}
		}},
		{"marked", func(sale object) { sale["columns"] = object{"number": object{"internal": true}} }},
	} {
		t.Run(test.name, func(t *testing.T) {
			sales := repo.Define(parseContract(t, contract(test.change)))
			eachSale(t, func(t *testing.T, session *repo.Session, db *sql.DB) {
				for _, statement := range []string{
					"CREATE TABLE picked (sale_ref TEXT, line_ref INTEGER)", "INSERT INTO picked VALUES ('n1', 1), ('n1', 2)",
					"CREATE UNIQUE INDEX sale_numbers ON sales (number)", "UPDATE lines SET region = 'n1' WHERE sale_id = 1",
				} {
					if _, err := db.Exec(statement); err != nil {
						t.Fatal(err)
					}
				}
				cone, err := sales.Query(session).Select("min_qty", "lines.sku").FindCone(ctx, 1)
				if err != nil {
					t.Fatal(err)
				}
				if got := lineSkus(cone); got != "a b" {
					t.Fatalf("cone holds %q", got)
				}
				if _, shown := cone.Data()["number"]; shown != (test.name == "public") {
					t.Errorf("the cone shows its number: %t", shown)
				}
				rows, err := sales.Query(session).Select("min_qty", "lines.sku").Where(expr.Eq("id", 1)).Rows(ctx)
				if err != nil {
					t.Fatal(err)
				}
				lines, _ := rows[0]["lines"].([]map[string]any)
				if _, shown := rows[0]["number"]; len(lines) != 2 || shown != (test.name == "public") {
					t.Errorf("rows %v", rows)
				}
				for number, code := range map[string]fault.Code{"n1": fault.ErrQueryRuleViolation, "n2": repo.ErrParentReassignmentForbidden} {
					_, err := cone.Update(ctx, map[string]any{"lines": object{"create": []any{object{"id": 60, "region": number}}}}, repo.UpdateOptions{})
					if got := repo.EffectiveCodeOf(err); got != code {
						t.Errorf("a new line of %s: %q (%v)", number, got, err)
					}
				}
				for _, step := range []struct {
					lines object
					want  string
				}{{object{"update": []any{object{"id": 2, "sku": "b2"}}}, "a b2"}, {object{"delete": []any{object{"id": 2}}}, "a"}} {
					if cone, err = cone.Update(ctx, map[string]any{"lines": step.lines}, repo.UpdateOptions{}); err != nil {
						t.Fatal(err)
					}
					if got := lineSkus(cone); got != step.want {
						t.Errorf("cone holds %q, want %q", got, step.want)
					}
				}
			})
		})
	}
}
