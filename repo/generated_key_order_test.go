package repo_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/seeken/selecto-go-repo/repo"
)

// New lines take the keys that the database generates in the order of the update, also
// beside changed and deleted lines.
func TestNewLinesTakeTheirKeysInOrder(t *testing.T) {
	for _, test := range []struct{ creates, updates, deletes, others int }{
		{2, 4, 0, 0}, {3, 0, 1, 0}, {20, 20, 2, 0}, {1, 4, 1, 0}, {5, 0, 0, 0},
		// A large table, with lines of another invoice, gets another plan.
		{20, 0, 0, 5000}, {20, 20, 0, 5000},
	} {
		t.Run(fmt.Sprintf("%+v", test), func(t *testing.T) {
			db, adapter := openInvoices(t, false)
			if _, err := db.Exec(`DELETE FROM invoice_lines; INSERT INTO invoice_lines (id, tenant_id, invoice_id, sku, qty)
				SELECT i, 101, 1, 'old ' || i, 1 FROM generate_series(1, 25) i`); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(`INSERT INTO invoice_lines (id, tenant_id, invoice_id, sku, qty)
				SELECT 100000 + i, 202, 2, 'other ' || i, 1 FROM generate_series(1, $1::int) i`, test.others); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec("ANALYZE invoice_lines"); err != nil {
				t.Fatal(err)
			}
			delta, want := object{}, []string{}
			for index := range test.creates {
				// Without a sku, whose unique key would keep the lines apart from a MERGE.
				note := fmt.Sprint("new ", index)
				want = append(want, note)
				delta["create"] = append(asRows(delta["create"]), object{"note": note, "qty": 7})
			}
			for index := range test.updates {
				delta["update"] = append(asRows(delta["update"]), object{"id": index + 1, "qty": 9})
			}
			for index := range test.deletes {
				delta["delete"] = append(asRows(delta["delete"]), object{"id": 25 - index})
			}
			session, err := repo.NewSession(adapter, repo.WithTenant(101))
			if err != nil {
				t.Fatal(err)
			}
			invoice, _ := invoiceContracts()
			cone, err := repo.Define(parseContract(t, invoice)).Query(session).Select("id", "title", "lines.id", "lines.qty", "lines.note").FindCone(t.Context(), 1)
			if err != nil {
				t.Fatal(err)
			}
			updated, err := cone.Update(t.Context(), object{"lines": delta}, repo.UpdateOptions{})
			if err != nil {
				t.Fatal(err)
			}
			var stored string
			if err := db.QueryRow("SELECT string_agg(note, ',' ORDER BY id) FROM invoice_lines WHERE note LIKE 'new%'").Scan(&stored); err != nil {
				t.Fatal(err)
			}
			if stored != strings.Join(want, ",") {
				t.Errorf("keys in the order %s", stored)
			}
			if lines := asRows(updated.Data()["lines"]); len(lines) != 25+test.creates-test.deletes {
				t.Errorf("%d lines", len(lines))
			}
		})
	}
}

func asRows(value any) []map[string]any {
	rows, _ := value.([]map[string]any)
	return rows
}
