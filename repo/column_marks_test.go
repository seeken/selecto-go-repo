package repo_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/seeken/selecto-go-repo/repo"
	"github.com/seeken/selecto-go/domain"
	"github.com/seeken/selecto-go/expr"
	"github.com/seeken/selecto-go/sqlite"
)

// A hidden, internal or redacted mark in the domain's own columns withholds
// that one path from the rows and cones of a Repo. Host code may still name it in a
// read-only selection, filter by it and write it.
func TestColumnMarksWithholdTheirPath(t *testing.T) {
	data, err := os.ReadFile("testdata/column_mark_cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases struct {
		Base    object
		Domains map[string]object
		Cases   []struct{ ID, Domain, Surface, Field, Expected string }
	}
	if err := json.Unmarshal(data, &cases); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(`CREATE TABLE cm_customers (id INTEGER, email TEXT, partner_id INTEGER);
CREATE TABLE cm_orders (id INTEGER, title TEXT, note TEXT, buyer_id INTEGER, seller_id INTEGER);
CREATE TABLE cm_items (id INTEGER, order_id INTEGER, cost INTEGER, sku TEXT);
INSERT INTO cm_customers VALUES (1, 'bob@x', 2), (2, 'sue@x', 1);
INSERT INTO cm_orders VALUES (1, 'T1', 'n1', 1, 2);
INSERT INTO cm_items VALUES (1, 1, 5, 'a')`); err != nil {
		t.Fatal(err)
	}
	session, err := repo.NewSession(sqlite.New(db), repo.WithUnscoped())
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range cases.Cases {
		surface, found := strings.CutPrefix(test.Surface, "repo.")
		if !found {
			continue
		}
		t.Run(test.ID, func(t *testing.T) {
			document := object{}
			for _, part := range []object{cases.Base, cases.Domains[test.Domain]} {
				for key, value := range part {
					document[key] = value
				}
			}
			item := object{"schema_version": 1, "name": "Items", "source": document["schemas"].(object)["items"], "schemas": object{}, "joins": object{}}
			document["writes"] = object{"operations": object{"update": object{"enabled": true, "require_filter": true}}, "fields": object{"note": writable(), "title": writable()}, "relationships": object{"items": object{"enabled": true, "writable": true, "ownership": "owned", "cardinality": "many",
				"allowed_ops": []any{"insert", "update"}, "parent_key": "id", "child_key": "order_id", "identity_fields": []any{"id"}, "strategy": "sync", "domain": item}}}
			loaded, _, err := domain.Normalize(document, domain.Options{Strict: true})
			if err != nil {
				t.Fatal(err)
			}
			define := repo.Define(loaded)
			query, ctx := define.Query(session), context.Background()
			reads := func(rows []map[string]any, err error) (bool, error) {
				if err != nil {
					return false, err
				}
				var value any = rows[0]
				for _, step := range strings.Split(test.Field, ".") {
					if list, ok := value.([]map[string]any); ok {
						value = list[0]
					}
					row, _ := value.(map[string]any)
					if value, found = row[step]; !found {
						return false, nil
					}
				}
				return true, nil
			}
			listed, refusal := true, repo.ErrQueryNotUpdatable
			switch surface {
			case "rows":
				listed, err = reads(query.Select("id", test.Field).Rows(ctx))
			case "cone":
				_, err = query.Select("id", test.Field).Cones(ctx)
			case "where":
				_, err = query.Select("id").Where(expr.Not(expr.Eq(test.Field, "x"))).Rows(ctx)
			case "order":
				refusal = repo.ErrInvalidArgument
				_, err = query.Select("id").OrderBy(test.Field, "asc").Rows(ctx)
			case "default":
				listed, err = reads(query.Rows(ctx))
				cone, coneErr := query.FindCone(ctx, 1)
				if coneErr != nil {
					t.Fatal(coneErr)
				}
				if _, shown := cone.Data()[test.Field]; shown != listed {
					t.Errorf("rows list the field: %v, a cone: %v", listed, shown)
				}
			case "update":
				cone, coneErr := query.FindCone(ctx, 1)
				if coneErr != nil {
					t.Fatal(coneErr)
				}
				if _, err = cone.Update(ctx, map[string]any{test.Field: "changed"}, repo.UpdateOptions{}); err == nil {
					var stored string
					if err = db.QueryRow("SELECT " + test.Field + " FROM cm_orders").Scan(&stored); stored != "changed" {
						t.Errorf("stored %q", stored)
					}
				}
			default:
				t.Skip("a Repo reads no collection without naming its fields")
			}
			switch test.Expected {
			case "open", "not_listed":
				if err != nil || listed != (test.Expected == "open") {
					t.Errorf("listed %v, error %v", listed, err)
				}
			case "refused":
				if repo.EffectiveCodeOf(err) != refusal {
					t.Errorf("got %v, want %s", err, refusal)
				}
			}
		})
	}
}

// A cone does not show a withheld field, and compares and copies its stored value
// in a write as before.
func TestWritesOfAConeKnowItsWithheldFields(t *testing.T) {
	eachBackend(t, func(t *testing.T, session *repo.Session, db *sql.DB) {
		contract, ctx := orderContract(), context.Background()
		contract["columns"] = object{"min_qty": object{"hidden": true}, "tenant_id": object{"internal": true}}
		item := contract["writes"].(object)["relationships"].(object)["items"].(object)["domain"].(object)
		item["writes"].(object)["fields"].(object)["id"] = object{"insertable": true}
		loaded, _, err := domain.Normalize(contract, domain.Options{Strict: true})
		if err != nil {
			t.Fatal(err)
		}
		cone, err := repo.Define(loaded, repo.WithBindOnCreate("items", map[string]string{"qty": "min_qty"})).Query(session).
			Select("number", "status", "items.sku", "items.qty").FindCone(ctx, 1)
		if err != nil {
			t.Fatal(err)
		}
		if _, shown := cone.Data()["min_qty"]; shown {
			t.Error("the cone shows min_qty")
		}
		if _, err := cone.Update(ctx, object{"tenant_id": 8}, repo.UpdateOptions{}); repo.EffectiveCodeOf(err) != repo.ErrScopeChangeForbidden {
			t.Errorf("another tenant: %v", err)
		}
		// min_qty is not writable, so only its stored value is accepted.
		if _, err := cone.Update(ctx, object{"min_qty": 9}, repo.UpdateOptions{}); repo.EffectiveCodeOf(err) != repo.ErrFieldNotUpdatable {
			t.Errorf("another min_qty: %v", err)
		}
		if _, err := cone.Update(ctx, object{"tenant_id": 7, "min_qty": 2, "items": object{"create": []any{object{"id": 100, "sku": "new"}}}}, repo.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		var quantity int
		if err := db.QueryRow("SELECT qty FROM items WHERE sku = 'new'").Scan(&quantity); err != nil || quantity != 2 {
			t.Errorf("the new item has qty %d (%v), want the order's min_qty", quantity, err)
		}
	})
}

// A Repo finds rows by their keys, so those must be public.
func TestARepoNeedsPublicKeys(t *testing.T) {
	eachBackend(t, func(t *testing.T, session *repo.Session, _ *sql.DB) {
		for _, key := range []string{"id", "items.id", "items.order_id"} {
			contract := orderContract()
			contract["columns"] = object{key: object{"hidden": true}}
			loaded, _, err := domain.Normalize(contract, domain.Options{Strict: true})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := repo.Define(loaded).Query(session).Select("number", "items.sku").Rows(context.Background()); repo.EffectiveCodeOf(err) != repo.ErrInvalidArgument {
				t.Errorf("%s: %v", key, err)
			}
		}
	})
}
