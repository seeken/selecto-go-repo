package repo_test

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"testing"
	"time"

	selecto "github.com/seeken/selecto-go"
	"github.com/seeken/selecto-go-repo/repo"
	"github.com/seeken/selecto-go/postgres"
)

// A transaction keeps its options: they apply to every write in it, and a call
// inside it cannot ask for others.
func TestSessionTransactionOptions(t *testing.T) {
	ctx := context.Background()
	sales := repo.Define(parseContract(t, saleContract(compares("min_qty", "lte", "qty", false))))
	eachSale(t, func(t *testing.T, session *repo.Session, db *sql.DB) {
		var schema string
		if err := db.QueryRow("SELECT current_schema()").Scan(&schema); err != nil {
			t.Skip("transactions of a session are PostgreSQL ones")
		}
		create := func(tx *repo.Session, id, qty int) error {
			_, err := sales.CreateCone(ctx, tx, map[string]any{"id": id, "min_qty": 2, "lines": []any{object{"id": id, "sku": "new", "qty": qty}}})
			return err
		}
		options := postgres.TransactionOptions{Schema: schema, Timeout: 5 * time.Second}
		readOnly := options
		readOnly.ReadOnly = true
		before := storedSales(t, db)
		if err := session.RunTransaction(ctx, db, readOnly, func(tx *repo.Session) error { return create(tx, 70, 2) }); err == nil {
			t.Error("a read-only transaction wrote")
		}
		short := options
		short.Timeout = 20 * time.Millisecond
		err := session.RunTransaction(ctx, db, short, func(tx *repo.Session) error {
			time.Sleep(60 * time.Millisecond)
			return create(tx, 70, 2)
		})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("after the timeout: %v", err)
		}
		if after := storedSales(t, db); after != before {
			t.Errorf("stored\n%swant\n%s", after, before)
		}

		err = session.RunTransaction(ctx, db, options, func(tx *repo.Session) error {
			if err := create(tx, 70, 2); err != nil {
				return err
			}
			for name, inner := range map[string]postgres.TransactionOptions{
				"schema": {Schema: schema}, "timeout": {Timeout: time.Second}, "read only": {ReadOnly: true},
				"context": {DBContext: &selecto.DBContext{}}, "tenant": {Tenant: 7},
			} {
				entered := false
				err := tx.RunTransaction(ctx, db, inner, func(*repo.Session) error { entered = true; return nil })
				if entered || repo.EffectiveCodeOf(err) != repo.ErrInvalidArgument || repo.HTTPStatus(err) != http.StatusBadRequest {
					t.Errorf("%s inside a transaction: entered %v, %v", name, entered, err)
				}
			}
			return tx.RunTransaction(ctx, db, postgres.TransactionOptions{}, func(tx *repo.Session) error { return create(tx, 71, 2) })
		})
		if err != nil {
			t.Fatal(err)
		}
		before = storedSales(t, db)
		err = session.RunTransaction(ctx, db, options, func(tx *repo.Session) error {
			if err := create(tx, 72, 2); err != nil {
				return err
			}
			return create(tx, 73, 1)
		})
		if repo.HTTPStatus(err) != http.StatusUnprocessableEntity {
			t.Errorf("child outside its association: %v", err)
		}
		if after := storedSales(t, db); after != before {
			t.Errorf("stored\n%swant\n%s", after, before)
		}
	})
}
