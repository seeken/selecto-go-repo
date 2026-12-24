package repo_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	selecto "github.com/seeken/selecto-go"
	"github.com/seeken/selecto-go-repo/repo"
	"github.com/seeken/selecto-go/expr"
)

// repoWorlds are the rows of tenant 8 in databases with the same rows of tenant 7.
var repoWorlds = []string{"",
	`INSERT INTO customers VALUES (4, 8, 'Zed', 1); INSERT INTO orders VALUES (4, 8, 'n1', 'far', 40, 4, 0, 'w'), (5, 8, 'n9', 'open', 10, 1, 1, 'w'); INSERT INTO items VALUES (5, 8, 'n4', 4, 'd', 5, 'goods'), (6, 8, 'n1', 5, 'a', 1, 'goods')`,
	`INSERT INTO customers VALUES (4, 8, 'Ada', 0); INSERT INTO orders VALUES (4, 8, 'n3', 'open', 1, 4, 0, 'w'); INSERT INTO items VALUES (6, 8, 'n3', 4, 'fee', 9999, 'fee')`,
}

const repoOwnRows = `INSERT INTO customers VALUES (1, 7, 'Ada', 1), (2, 7, 'Bob', 0);
INSERT INTO orders VALUES (1, 7, 'n1', 'open', 10, 1, 2, 'x'), (2, 7, 'n2', 'open', 10, 2, 0, 'y'), (3, 7, 'n3', 'done', 30, NULL, 0, 'z');
INSERT INTO items VALUES (1, 7, 'n1', 1, 'a', 1, 'goods'), (2, 7, 'n1', 1, 'b', 2, 'goods'), (4, 7, 'n2', 2, 'c', 4, 'goods')`

// repoRequest is a random use of a session.
type repoRequest struct {
	Way    string         `json:"way"`
	Fields []string       `json:"fields"`
	Filter string         `json:"filter,omitempty"`
	Value  any            `json:"value,omitempty"`
	ID     int            `json:"id"`
	Attrs  map[string]any `json:"attrs,omitempty"`
	Delete bool           `json:"delete,omitempty"`
}

func randomRepoRequest(random *rand.Rand) repoRequest {
	one := func(values ...any) any { return values[random.Intn(len(values))] }
	r := repoRequest{Way: one("rows", "grouped", "count", "find row", "cones", "find cone", "create", "create", "update", "update", "update", "transaction").(string), ID: one(1, 1, 2, 3, 4, 5, 9).(int)}
	for _, field := range []string{"number", "status", "total", "customer.name", "customer.active", "items.sku", "items.qty"} {
		if random.Intn(3) == 0 {
			r.Fields = append(r.Fields, field)
		}
	}
	if len(r.Fields) == 0 {
		r.Fields = []string{"number"}
	}
	r.Filter = one("", "number", "total", "customer.name", "items.sku", "exists items").(string)
	switch r.Filter {
	case "total":
		r.Value = one(1, 10, 40)
	case "customer.name":
		r.Value = one("Ada", "Zed")
	default:
		r.Value = one("n1", "n3", "a", "d", "fee")
	}
	if r.Way != "create" && r.Way != "update" && r.Way != "transaction" {
		return r
	}
	r.Attrs = map[string]any{}
	if random.Intn(3) > 0 {
		r.Attrs["status"] = one("open", "new")
	}
	item := func(create bool) any {
		item := object{"sku": one("a", "s"), "qty": one(1, 8)}
		if create {
			item["id"] = 60
		} else {
			item["id"] = one(1, 2, 4, 5, 6, 99)
		}
		return item
	}
	switch {
	case r.Way == "create":
		r.ID = one(9, 9, 9, 4, 5).(int)
		r.Attrs["id"], r.Attrs["number"] = r.ID, one("n1", "n9")
		r.Attrs["items"] = []any{item(true)}
		if random.Intn(3) == 0 {
			r.Attrs["customer_id"] = one(1, 4, 77)
		}
	case random.Intn(3) == 0:
		r.Attrs["items"], r.Delete = []any{item(false)}, random.Intn(2) == 0
	case random.Intn(2) == 0:
		r.Attrs["items"] = object{"update": []any{item(false)}}
	case random.Intn(2) == 0:
		r.Attrs["items"] = object{"delete": []any{object{"id": one(1, 2, 5, 6, 99)}}}
	default:
		r.Attrs["items"] = object{"create": []any{item(true)}}
	}
	return r
}

func (r repoRequest) run(session *repo.Session, orders *repo.Repo) (any, error) {
	ctx := context.Background()
	q := orders.Query(session).OrderBy("id", "asc").Select(r.Fields...)
	switch r.Filter {
	case "":
	case "exists items":
		q = q.WhereExists("items", expr.Eq("sku", r.Value))
	default:
		q = q.Where(expr.Eq(r.Filter, r.Value))
	}
	show := func(cone *repo.Cone, err error) (any, error) {
		if err != nil {
			return nil, err
		}
		return []any{cone.ID(), cone.Data()}, nil
	}
	switch r.Way {
	case "rows":
		return q.Rows(ctx)
	case "grouped":
		return orders.Query(session).Select("status").SelectExpr(expr.CountAll().As("n"), expr.Sum("items.qty").As("items_qty")).GroupBy("status").OrderBy("status", "asc").Rows(ctx)
	case "count":
		return orders.Query(session).SelectExpr(expr.CountAll().As("n"), expr.Max("total").As("top")).Rows(ctx)
	case "find row":
		return q.FindRow(ctx, r.ID)
	case "cones":
		cones, err := q.Cones(ctx)
		var all []any
		for _, cone := range cones {
			all = append(all, cone.ID(), cone.Data())
		}
		return all, err
	case "find cone":
		return show(orders.Query(session).Select(r.Fields...).FindCone(ctx, r.ID))
	case "create":
		return show(orders.CreateCone(ctx, session, r.Attrs, r.Fields...))
	}
	cone, err := orders.Query(session).Select("number", "status", "items.sku", "items.qty").FindCone(ctx, r.ID)
	if err != nil {
		return nil, err
	}
	if r.Way == "transaction" { // the plan is made, previewed and carried out apart
		plan, err := cone.PrepareUpdate(ctx, r.Attrs, repo.UpdateOptions{AllowDelete: r.Delete})
		if err != nil {
			return nil, err
		}
		return show(plan.Execute(ctx))
	}
	return show(cone.Update(ctx, r.Attrs, repo.UpdateOptions{AllowDelete: r.Delete}))
}

// takesKey reports whether the request asks for the key of an order of tenant 8,
// which the database refuses.
func (r repoRequest) takesKey() bool { return r.Way == "create" && r.ID != 9 }

func (r repoRequest) smaller() []repoRequest {
	var result []repoRequest
	for index := range r.Fields {
		if len(r.Fields) > 1 {
			next := r
			next.Fields = slices.Delete(slices.Clone(r.Fields), index, index+1)
			result = append(result, next)
		}
	}
	if r.Filter != "" {
		next := r
		next.Filter = ""
		result = append(result, next)
	}
	return result
}

// TestTwoWorldsOfASession uses a session of tenant 7 in databases that differ only in
// the rows of tenant 8. Every answer is the same in each, and so are the rows of tenant
// 7 after it; those of tenant 8 stay as they were. SELECTO_TWO_WORLDS_CASES and
// SELECTO_TWO_WORLDS_SEED change the size of the run and its requests.
func TestTwoWorldsOfASession(t *testing.T) {
	size := func(name string, usual int) int {
		value, err := strconv.Atoi(os.Getenv(name))
		if err != nil {
			return usual
		}
		return value
	}
	count, seed := size("SELECTO_TWO_WORLDS_CASES", 150), size("SELECTO_TWO_WORLDS_SEED", 1)
	stored := func(t *testing.T, db *sql.DB, tenant string) string {
		var all []string
		for table, columns := range map[string]string{"customers": "id, tenant_id, name, active", "orders": "id, tenant_id, number, status, total, customer_id", "items": "id, tenant_id, order_id, sku, qty"} {
			rows, err := db.Query("SELECT " + columns + " FROM " + table + " WHERE tenant_id " + tenant)
			if err != nil {
				t.Fatal(err)
			}
			for rows.Next() {
				values, targets := make([]any, strings.Count(columns, ",")+1), []any{}
				for index := range values {
					targets = append(targets, &values[index])
				}
				if err := rows.Scan(targets...); err != nil {
					t.Fatal(err)
				}
				all = append(all, fmt.Sprint(table, values))
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			rows.Close()
		}
		slices.Sort(all)
		return strings.Join(all, " ")
	}
	contract := orderContract()
	for _, d := range []object{contract, itemContract(contract)} {
		d["writes"].(object)["fields"].(object)["id"] = object{"insertable": true}
	}
	contract["writes"].(object)["fields"].(object)["customer_id"] = object{"insertable": true, "updatable": true}
	orders := repo.Define(parseContract(t, contract))
	eachAdapter(t, func(t *testing.T, adapter selecto.QueryAdapter, db *sql.DB) {
		session := sessionFor(t, adapter, repo.WithTenant(7))
		tell := func(r repoRequest) (string, bool) {
			first := ""
			for world, rows := range repoWorlds {
				for _, statement := range strings.Split("DELETE FROM items; DELETE FROM orders; DELETE FROM customers;"+repoOwnRows+";"+rows, ";") {
					if strings.TrimSpace(statement) == "" {
						continue
					}
					if _, err := db.Exec(statement); err != nil {
						t.Fatal(err)
					}
				}
				others := stored(t, db, "<> 7")
				result, err := r.run(session, orders)
				text, _ := json.Marshal(result)
				if err != nil {
					details, _ := json.Marshal(err)
					text = fmt.Appendf(nil, "refused %v %s", err, details)
				}
				answer := string(text) + "\n    " + stored(t, db, "= 7")
				if after := stored(t, db, "<> 7"); after != others {
					return fmt.Sprintf("world %d: tenant 8 had %s\n  and has %s", world, others, after), true
				}
				if world == 0 {
					first = answer
				} else if answer != first && !r.takesKey() {
					return fmt.Sprintf("without tenant 8: %s\n  world %d: %s", first, world, answer), true
				}
			}
			return first, false
		}
		random, answered, leaks := rand.New(rand.NewSource(int64(seed))), 0, 0
		for range count {
			r := randomRepoRequest(random)
			answer, apart := tell(r)
			if !strings.HasPrefix(answer, "refused ") {
				answered++
			}
			if !apart {
				continue
			}
			if leaks++; leaks > 4 {
				continue
			}
			for found := true; found; {
				found = false
				for _, smaller := range r.smaller() {
					if text, apart := tell(smaller); apart {
						r, answer, found = smaller, text, true
						break
					}
				}
			}
			text, _ := json.Marshal(r)
			t.Errorf("%s\n  %s", text, answer)
		}
		t.Logf("%d of %d answered, %d leaks", answered, count, leaks)
		if answered*2 < count {
			t.Errorf("only %d of %d requests were answered", answered, count)
		}
	})
}
