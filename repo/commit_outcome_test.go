package repo_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	selecto "github.com/seeken/selecto-go"
	"github.com/seeken/selecto-go-repo/repo"
	"github.com/seeken/selecto-go-repo/repo/repohttp"
	"github.com/seeken/selecto-go/fault"
	"github.com/seeken/selecto-go/postgres"
	"github.com/seeken/selecto-go/write"
)

// lossyConn loses the server's answer to the next COMMIT once armed.
type lossyConn struct {
	net.Conn
	armed *atomic.Bool
	lost  atomic.Bool
}

func (c *lossyConn) Write(message []byte) (int, error) {
	if bytes.Contains(bytes.ToLower(message), []byte("commit\x00")) && c.armed.CompareAndSwap(true, false) {
		c.lost.Store(true)
	}
	return c.Conn.Write(message)
}

func (c *lossyConn) Read(buffer []byte) (int, error) {
	n, err := c.Conn.Read(buffer)
	if c.lost.Load() { // the server has answered, so it is done
		c.Conn.Close()
		return 0, io.EOF
	}
	return n, err
}

func publicAnswer(t *testing.T, err error) (int, map[string]any) {
	t.Helper()
	recorder := httptest.NewRecorder()
	repohttp.WriteError(recorder, err)
	var body map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	return recorder.Code, body["error"].(map[string]any)
}

func wantUnknownOutcome(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, fault.ErrTransactionOutcomeUnknown) || repo.EffectiveCodeOf(err) != fault.ErrTransactionOutcomeUnknown {
		t.Fatalf("got %v", err)
	}
	status, body := publicAnswer(t, err)
	if want := (map[string]any{"code": "transaction_outcome_unknown", "message": "The connection was lost while the write was being saved. It may have been saved.",
		"details": map[string]any{"transaction_state": "unknown"}}); status != 500 || !reflect.DeepEqual(body, want) {
		t.Fatalf("HTTP %d %v", status, body)
	}
}

// Needs no server.
func TestUnknownOutcomeInAnHTTPAnswer(t *testing.T) {
	cause := errors.New("private driver text")
	err := write.NewError("transaction_outcome_unknown", "The connection was lost while the write was being saved. It may have been saved.", map[string]any{"transaction_state": "unknown"}).WithCause(cause)
	wantUnknownOutcome(t, err)
	wantUnknownOutcome(t, errors.Join(err, context.DeadlineExceeded))
}

// Needs PostgreSQL.
func TestCommitOutcomes(t *testing.T) {
	ctx := context.Background()
	sales := repo.Define(parseContract(t, saleContract(object{})))
	eachSale(t, func(t *testing.T, _ *repo.Session, db *sql.DB) {
		var schema string
		if err := db.QueryRow("SELECT current_schema()").Scan(&schema); err != nil {
			t.Skip("COMMIT answers are lost on PostgreSQL only")
		}
		if _, err := db.Exec("ALTER TABLE sales ADD UNIQUE (number) DEFERRABLE INITIALLY DEFERRED"); err != nil {
			t.Fatal(err)
		}
		config, err := pgx.ParseConfig(os.Getenv("SELECTO_GO_REPO_POSTGRES_URL"))
		if err != nil {
			t.Fatal(err)
		}
		config.RuntimeParams["search_path"] = schema
		armed, dial := &atomic.Bool{}, config.DialFunc
		config.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
			conn, err := dial(ctx, network, address)
			return &lossyConn{Conn: conn, armed: armed}, err
		}
		lossy := stdlib.OpenDB(*config)
		defer lossy.Close()
		var adapter selecto.QueryAdapter = postgres.New(lossy)
		session := sessionFor(t, adapter, repo.WithUnscoped())
		create := func(session *repo.Session, id int, number string) error {
			_, err := sales.CreateCone(ctx, session, map[string]any{"id": id, "number": number, "lines": []any{object{"id": id, "sku": "new", "qty": 1}}})
			return err
		}
		inTransaction := func(id int, number string) error {
			return session.RunTransaction(ctx, lossy, postgres.TransactionOptions{Schema: schema, Timeout: 20 * time.Second}, func(tx *repo.Session) error { return create(tx, id, number) })
		}
		saved := func(id int) (rows int) {
			t.Helper()
			if err := db.QueryRow("SELECT COUNT(*) FROM sales JOIN lines ON sale_id = sales.id WHERE sales.id = $1", id).Scan(&rows); err != nil {
				t.Fatal(err)
			}
			return rows
		}
		for i, run := range []func(int, string) error{func(id int, number string) error { return create(session, id, number) }, inTransaction} {
			id := 70 + 10*i
			armed.Store(true)
			err := run(id, "lost"+string(rune('a'+i)))
			wantUnknownOutcome(t, err)
			if saved(id) != 1 || armed.Load() {
				t.Fatal("the fixture did not commit")
			}
			err = run(id+1, "n1") // the number of the first sale, refused at COMMIT
			if repo.EffectiveCodeOf(err) != fault.ErrDatabaseUniqueViolation || saved(id+1) != 0 {
				t.Fatalf("refused at COMMIT: %v", err)
			}
			if status, body := publicAnswer(t, err); status != 409 || body["code"] != "database_unique_violation" {
				t.Fatalf("refused at COMMIT: HTTP %d %v", status, body)
			}
			if err = run(id+2, "after"+string(rune('a'+i))); err != nil || saved(id+2) != 1 {
				t.Fatalf("the next write: %v", err)
			}
		}
	})
}
