package repo_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/seeken/selecto-go-repo/repo"
	"github.com/seeken/selecto-go-repo/repo/repohttp"
	"github.com/seeken/selecto-go/domain"
	"github.com/seeken/selecto-go/expr"
	"github.com/seeken/selecto-go/postgres"
)

var schemaSeq atomic.Uint64

func openEphemeralPG(t *testing.T) (*sql.DB, *postgres.Adapter, string) {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("SELECTO_GO_REPO_POSTGRES_URL"))
	if dsn == "" {
		t.Skip("SELECTO_GO_REPO_POSTGRES_URL not set; run via mise run pg:ram:start && mise run test:pg")
	}

	schema := fmt.Sprintf("selecto_repo_test_%d_%d", os.Getpid(), schemaSeq.Add(1))
	adminDB, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("open admin pg: %v", err)
	}
	if _, err := adminDB.Exec("CREATE SCHEMA " + schema); err != nil {
		_ = adminDB.Close()
		t.Fatalf("create schema %s: %v", schema, err)
	}

	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	scopedDSN := dsn + sep + "search_path=" + schema + ",public"
	db, err := sql.Open("pgx", scopedDSN)
	if err != nil {
		_, _ = adminDB.Exec("DROP SCHEMA IF EXISTS " + schema + " CASCADE")
		_ = adminDB.Close()
		t.Fatalf("open scoped pg: %v", err)
	}
	db.SetMaxOpenConns(4)

	ddl := `
CREATE TABLE discounts (
  id BIGSERIAL PRIMARY KEY,
  tenant_id INTEGER NOT NULL,
  code TEXT NOT NULL,
  percent_off INTEGER NOT NULL
);

CREATE TABLE option_groups (
  id BIGSERIAL PRIMARY KEY,
  tenant_id INTEGER NOT NULL,
  event_code TEXT NOT NULL,
  title TEXT NOT NULL,
  discount_id BIGINT REFERENCES discounts(id),
  update_count INTEGER NOT NULL DEFAULT 0
);

CREATE OR REPLACE FUNCTION bump_option_group_update_count()
RETURNS TRIGGER AS $$
BEGIN
  NEW.update_count := OLD.update_count + 1;
  RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_option_group_update_count
BEFORE UPDATE ON option_groups
FOR EACH ROW EXECUTE FUNCTION bump_option_group_update_count();

CREATE TABLE option_choices (
  id BIGSERIAL PRIMARY KEY,
  tenant_id INTEGER NOT NULL,
  group_id BIGINT NOT NULL REFERENCES option_groups(id) ON DELETE CASCADE,
  event_code TEXT NOT NULL,
  label TEXT NOT NULL,
  price_cents INTEGER NOT NULL
);

CREATE TABLE chore_areas (
  id BIGSERIAL PRIMARY KEY,
  tenant_id INTEGER NOT NULL,
  area_name TEXT NOT NULL
);

CREATE TABLE chore_shifts (
  id BIGSERIAL PRIMARY KEY,
  tenant_id INTEGER NOT NULL,
  area_id BIGINT NOT NULL REFERENCES chore_areas(id) ON DELETE CASCADE,
  shift_label TEXT NOT NULL,
  slots INTEGER NOT NULL
);
`
	if _, err := db.Exec(ddl); err != nil {
		_ = db.Close()
		_, _ = adminDB.Exec("DROP SCHEMA IF EXISTS " + schema + " CASCADE")
		_ = adminDB.Close()
		t.Fatalf("setup schema ddl: %v", err)
	}

	t.Cleanup(func() {
		_ = db.Close()
		_, _ = adminDB.Exec("DROP SCHEMA IF EXISTS " + schema + " CASCADE")
		_ = adminDB.Close()
	})

	return db, postgres.New(db), schema
}

func pgDomains(t *testing.T) (*repo.Repo, *repo.Repo) {
	t.Helper()

	choiceDecl := domain.Declaration{
		SchemaVersion: 1,
		Name:          "option_choices",
		Schemas:       map[string]domain.Relation{},
		Joins:         map[string]domain.Join{},
		Source: domain.Relation{
			SourceTable: "option_choices",
			PrimaryKey:  "id",
			TenantField: "tenant_id",
			Fields:      []string{"id", "tenant_id", "group_id", "event_code", "label", "price_cents"},
			Columns: map[string]domain.Column{
				"id":          {Type: "integer"},
				"tenant_id":   {Type: "integer"},
				"group_id":    {Type: "integer"},
				"event_code":  {Type: "string"},
				"label":       {Type: "string"},
				"price_cents": {Type: "integer"},
			},
		},
		Writes: domain.Writes{
			RowRevision: &domain.RowRevision{Columns: []string{"label", "price_cents"}},
			Operations: map[string]domain.WriteOperation{
				"insert": {Enabled: true, Returning: []string{"id"}},
				"update": {Enabled: true, RequireFilter: true, Returning: []string{"id"}},
				"delete": {Enabled: true, RequireFilter: true},
			},
			Scope: domain.WriteScope{Tenant: &domain.TenantScope{Required: true, Field: "tenant_id"}},
			Fields: map[string]domain.WriteField{
				"id":          {Insertable: false, Updatable: false, Immutable: true},
				"tenant_id":   {Insertable: true, Updatable: false, Immutable: true},
				"group_id":    {Insertable: true, Updatable: false, Immutable: true},
				"event_code":  {Insertable: true, Updatable: false, Immutable: true},
				"label":       {Insertable: true, Updatable: true},
				"price_cents": {Insertable: true, Updatable: true},
			},
		},
	}
	choiceDomain, err := choiceDecl.Load()
	if err != nil {
		t.Fatalf("choice domain: %v", err)
	}

	groupDecl := domain.Declaration{
		SchemaVersion: 1,
		Name:          "option_groups",
		Joins: map[string]domain.Join{
			"discount": {Type: "left"},
		},
		Source: domain.Relation{
			SourceTable: "option_groups",
			PrimaryKey:  "id",
			TenantField: "tenant_id",
			Fields:      []string{"id", "tenant_id", "event_code", "title", "discount_id", "update_count"},
			Columns: map[string]domain.Column{
				"id":           {Type: "integer"},
				"tenant_id":    {Type: "integer"},
				"event_code":   {Type: "string"},
				"title":        {Type: "string"},
				"discount_id":  {Type: "integer"},
				"update_count": {Type: "integer"},
			},
			Associations: map[string]domain.Association{
				"discount": {
					Queryable:   "discounts",
					OwnerKey:    "discount_id",
					RelatedKey:  "id",
					Cardinality: "one",
				},
				"choices": {
					Queryable:   "option_choices",
					OwnerKey:    "id",
					RelatedKey:  "group_id",
					Cardinality: "many",
				},
			},
		},
		Schemas: map[string]domain.Relation{
			"discounts": {
				SourceTable: "discounts",
				PrimaryKey:  "id",
				TenantField: "tenant_id",
				Fields:      []string{"id", "tenant_id", "code", "percent_off"},
				Columns: map[string]domain.Column{
					"id":          {Type: "integer"},
					"tenant_id":   {Type: "integer"},
					"code":        {Type: "string"},
					"percent_off": {Type: "integer"},
				},
			},
			"option_choices": choiceDecl.Source,
		},
		Writes: domain.Writes{
			RowRevision: &domain.RowRevision{Columns: []string{"title", "discount_id", "update_count"}},
			Operations: map[string]domain.WriteOperation{
				"insert": {Enabled: true, Returning: []string{"id"}},
				"update": {Enabled: true, RequireFilter: true, Returning: []string{"id"}},
				"delete": {Enabled: true, RequireFilter: true},
			},
			Scope: domain.WriteScope{Tenant: &domain.TenantScope{Required: true, Field: "tenant_id"}},
			Fields: map[string]domain.WriteField{
				"id":           {Insertable: false, Updatable: false, Immutable: true},
				"tenant_id":    {Insertable: true, Updatable: false, Immutable: true},
				"event_code":   {Insertable: true, Updatable: false, Immutable: true},
				"title":        {Insertable: true, Updatable: true},
				"discount_id":  {Insertable: true, Updatable: true},
				"update_count": {Insertable: false, Updatable: false, ServerManaged: true},
			},
			Relationships: map[string]domain.WriteRelationship{
				"choices": {
					Writable:       true,
					Enabled:        true,
					Cardinality:    "many",
					Ownership:      "owned",
					AllowedOps:     []string{"insert", "update", "delete"},
					Domain:         choiceDomain,
					ParentKey:      "id",
					ChildKey:       "group_id",
					IdentityFields: []string{"id"},
					Strategy:       "sync",
				},
			},
		},
	}
	groupDomain, err := groupDecl.Load()
	if err != nil {
		t.Fatalf("group domain: %v", err)
	}

	shiftDecl := domain.Declaration{
		SchemaVersion: 1,
		Name:          "chore_shifts",
		Schemas:       map[string]domain.Relation{},
		Joins:         map[string]domain.Join{},
		Source: domain.Relation{
			SourceTable: "chore_shifts",
			PrimaryKey:  "id",
			TenantField: "tenant_id",
			Fields:      []string{"id", "tenant_id", "area_id", "shift_label", "slots"},
			Columns: map[string]domain.Column{
				"id":          {Type: "integer"},
				"tenant_id":   {Type: "integer"},
				"area_id":     {Type: "integer"},
				"shift_label": {Type: "string"},
				"slots":       {Type: "integer"},
			},
		},
		Writes: domain.Writes{
			RowRevision: &domain.RowRevision{Columns: []string{"shift_label", "slots"}},
			Operations: map[string]domain.WriteOperation{
				"insert": {Enabled: true, Returning: []string{"id"}},
				"update": {Enabled: true, RequireFilter: true, Returning: []string{"id"}},
				"delete": {Enabled: true, RequireFilter: true},
			},
			Scope: domain.WriteScope{Tenant: &domain.TenantScope{Required: true, Field: "tenant_id"}},
			Fields: map[string]domain.WriteField{
				"id":          {Insertable: false, Updatable: false, Immutable: true},
				"tenant_id":   {Insertable: true, Updatable: false, Immutable: true},
				"area_id":     {Insertable: true, Updatable: false, Immutable: true},
				"shift_label": {Insertable: true, Updatable: true},
				"slots":       {Insertable: true, Updatable: true},
			},
		},
	}
	shiftDomain, err := shiftDecl.Load()
	if err != nil {
		t.Fatalf("shift domain: %v", err)
	}

	areaDecl := domain.Declaration{
		SchemaVersion: 1,
		Name:          "chore_areas",
		Joins:         map[string]domain.Join{},
		Source: domain.Relation{
			SourceTable: "chore_areas",
			PrimaryKey:  "id",
			TenantField: "tenant_id",
			Fields:      []string{"id", "tenant_id", "area_name"},
			Columns: map[string]domain.Column{
				"id":        {Type: "integer"},
				"tenant_id": {Type: "integer"},
				"area_name": {Type: "string"},
			},
			Associations: map[string]domain.Association{
				"shifts": {
					Queryable:   "chore_shifts",
					OwnerKey:    "id",
					RelatedKey:  "area_id",
					Cardinality: "many",
				},
			},
		},
		Schemas: map[string]domain.Relation{
			"chore_shifts": shiftDecl.Source,
		},
		Writes: domain.Writes{
			RowRevision: &domain.RowRevision{Columns: []string{"area_name"}},
			Operations: map[string]domain.WriteOperation{
				"insert": {Enabled: true, Returning: []string{"id"}},
				"update": {Enabled: true, RequireFilter: true, Returning: []string{"id"}},
				"delete": {Enabled: true, RequireFilter: true},
			},
			Scope: domain.WriteScope{Tenant: &domain.TenantScope{Required: true, Field: "tenant_id"}},
			Fields: map[string]domain.WriteField{
				"id":        {Insertable: false, Updatable: false, Immutable: true},
				"tenant_id": {Insertable: true, Updatable: false, Immutable: true},
				"area_name": {Insertable: true, Updatable: true},
			},
			Relationships: map[string]domain.WriteRelationship{
				"shifts": {
					Writable:       true,
					Enabled:        true,
					Cardinality:    "many",
					Ownership:      "owned",
					AllowedOps:     []string{"insert", "update", "delete"},
					Domain:         shiftDomain,
					ParentKey:      "id",
					ChildKey:       "area_id",
					IdentityFields: []string{"id"},
					Strategy:       "sync",
				},
			},
		},
	}
	areaDomain, err := areaDecl.Load()
	if err != nil {
		t.Fatalf("area domain: %v", err)
	}

	groupsRepo := repo.Define(groupDomain, repo.WithBindOnCreate("choices", map[string]string{"event_code": "event_code"}))
	areasRepo := repo.Define(areaDomain)
	return groupsRepo, areasRepo
}

func TestPostgresEndToEndConesRowsAnchorConcurrencyAndTransactions(t *testing.T) {
	ctx := context.Background()
	db, adapter, schema := openEphemeralPG(t)
	groupsRepo, areasRepo := pgDomains(t)

	// Seed a discount rim row for tenant 101.
	var discountID int64
	if err := db.QueryRowContext(ctx, `INSERT INTO discounts (tenant_id, code, percent_off) VALUES (101, 'EARLY26', 20) RETURNING id`).Scan(&discountID); err != nil {
		t.Fatalf("seed discount: %v", err)
	}

	sessA, err := repo.NewSession(adapter, repo.WithTenant(101))
	if err != nil {
		t.Fatalf("session A: %v", err)
	}
	sessB, err := repo.NewSession(adapter, repo.WithTenant(202))
	if err != nil {
		t.Fatalf("session B: %v", err)
	}

	// 1. CreateCone with nested choices (event_code bound via WithBindOnCreate).
	created, err := groupsRepo.CreateCone(ctx, sessA, map[string]any{
		"event_code":  "ES2026",
		"title":       "Meal Plan",
		"discount_id": discountID,
		"choices": []map[string]any{
			{"label": "Vegetarian", "price_cents": 2500},
			{"label": "Omnivore", "price_cents": 3000},
		},
	},
		"id", "tenant_id", "event_code", "title", "discount_id", "update_count",
		"discount.id", "discount.code", "discount.percent_off",
		"choices.id", "choices.tenant_id", "choices.group_id", "choices.event_code", "choices.label", "choices.price_cents",
	)
	if err != nil {
		t.Fatalf("CreateCone: %v", err)
	}
	if created.RowRevision() == "" {
		t.Fatalf("expected non-empty RowRevision on created cone")
	}
	data := created.Data()
	disc, ok := data["discount"].(map[string]any)
	if !ok || disc["code"] != "EARLY26" {
		t.Fatalf("expected hydrated discount rim EARLY26, got %#v", data["discount"])
	}
	choices := data["choices"].([]map[string]any)
	if len(choices) != 2 || choices[0]["event_code"] != "ES2026" {
		t.Fatalf("expected 2 choices with bound event_code, got %#v", choices)
	}

	// Verify HTTP ETag rendering on WriteCone.
	rec := httptest.NewRecorder()
	repohttp.WriteCone(rec, http.StatusOK, created)
	if rec.Header().Get("ETag") != `"`+created.RowRevision()+`"` {
		t.Fatalf("unexpected ETag %q", rec.Header().Get("ETag"))
	}

	// 2. Create a second group with NULL discount_id to verify nil rim collapse and read-only Rows + aggregates.
	noDisc, err := groupsRepo.CreateCone(ctx, sessA, map[string]any{
		"event_code": "ES2026",
		"title":      "Camp Parking",
	}, "id", "title", "discount.id", "discount.code")
	if err != nil {
		t.Fatalf("CreateCone no discount: %v", err)
	}
	if noDisc.Data()["discount"] != nil {
		t.Fatalf("expected nil rim when discount_id is NULL, got %#v", noDisc.Data()["discount"])
	}

	readRows, err := groupsRepo.Query(sessA).
		Select("id", "title", "discount.code", "choices.id", "choices.label").
		OrderBy("id", "asc").
		Rows(ctx)
	if err != nil {
		t.Fatalf("Rows: %v", err)
	}
	if len(readRows) != 2 || readRows[0]["discount"].(map[string]any)["code"] != "EARLY26" || readRows[1]["discount"] != nil {
		t.Fatalf("unexpected read-only Rows shape: %#v", readRows)
	}

	aggRows, err := groupsRepo.Query(sessA).
		Select("event_code").
		SelectExpr(expr.Count("id").As("group_count")).
		GroupBy("event_code").
		Rows(ctx)
	if err != nil {
		t.Fatalf("aggregate Rows: %v", err)
	}
	if len(aggRows) != 1 || fmt.Sprint(aggRows[0]["group_count"]) != "2" {
		t.Fatalf("unexpected aggregate Rows: %#v", aggRows)
	}

	// 3. Cross-tenant isolation: sessB cannot see or edit sessA's cone.
	if _, err := groupsRepo.Query(sessB).Select("id", "title").FindCone(ctx, created.ID()); !errors.Is(err, repo.ErrRecordNotFound) {
		t.Fatalf("expected ErrRecordNotFound for cross-tenant FindCone, got %v", err)
	}

	// 4. Child-only Anchor trigger proof:
	//    Modify ONLY choices (add Vegan, update Vegetarian price, delete Omnivore)
	//    and assert BEFORE UPDATE trigger on option_groups did NOT fire (update_count == 0)!
	propChildOnly := created.Data()
	propChildOnly["choices"] = map[string]any{
		"create": []map[string]any{{"label": "Vegan", "price_cents": 2700}},
		"update": []map[string]any{{"id": choices[0]["id"], "price_cents": 2600}},
		"delete": []map[string]any{{"id": choices[1]["id"]}},
	}
	plan, err := created.PrepareUpdate(ctx, propChildOnly, repo.UpdateOptions{
		IfMatch:        created.RowRevision(),
		RequireIfMatch: true,
	})
	if err != nil {
		t.Fatalf("PrepareUpdate child-only: %v", err)
	}
	if !plan.UsesAnchor() {
		t.Fatalf("expected child-only plan to use ReferenceOnly Anchor")
	}
	preview, err := plan.Preview(ctx)
	if err != nil || len(preview.Statements) != 2 {
		t.Fatalf("Preview failed (expected anchor + single PG17+ MERGE): err=%v preview=%+v", err, preview)
	}
	if !strings.HasPrefix(preview.Statements[1].Text, `MERGE INTO "option_choices" AS target`) {
		t.Fatalf("expected PG17+ MERGE INTO statement for child delta, got: %s", preview.Statements[1].Text)
	}

	afterChildEdit, err := plan.Execute(ctx)
	if err != nil {
		t.Fatalf("Execute child-only anchor: %v", err)
	}
	var updateCount int
	if err := db.QueryRowContext(ctx, `SELECT update_count FROM option_groups WHERE id = $1`, created.ID()).Scan(&updateCount); err != nil {
		t.Fatalf("check update_count: %v", err)
	}
	if updateCount != 0 {
		t.Fatalf("child-only Anchor fired root BEFORE UPDATE trigger! update_count=%d want 0", updateCount)
	}
	updatedChoices := afterChildEdit.Data()["choices"].([]map[string]any)
	if len(updatedChoices) != 2 {
		t.Fatalf("expected 2 choices after create+update+delete, got %#v", updatedChoices)
	}

	// 5. Two-connection optimistic concurrency proof (412 Precondition Failed):
	//    Load two handles to the same cone; handle1 updates title (bumping revision & update_count=1);
	//    handle2 attempts BOTH a scalar update and a child-only anchor update with its stale revision.
	sel := []string{"id", "tenant_id", "event_code", "title", "discount_id", "update_count", "choices.id", "choices.tenant_id", "choices.group_id", "choices.event_code", "choices.label", "choices.price_cents"}
	handle1, err := groupsRepo.Query(sessA).Select(sel...).FindCone(ctx, created.ID())
	if err != nil {
		t.Fatalf("load handle1: %v", err)
	}
	handle2, err := groupsRepo.Query(sessA).Select(sel...).FindCone(ctx, created.ID())
	if err != nil {
		t.Fatalf("load handle2: %v", err)
	}

	prop1 := handle1.Data()
	prop1["title"] = "Updated Meal Plan"
	refreshed1, err := handle1.Update(ctx, prop1, repo.UpdateOptions{IfMatch: handle1.RowRevision(), RequireIfMatch: true})
	if err != nil {
		t.Fatalf("handle1 update: %v", err)
	}
	if refreshed1.RowRevision() == handle1.RowRevision() {
		t.Fatalf("expected root RowRevision to change after scalar update")
	}

	// Stale scalar update on handle2 -> ErrStaleRevision (412).
	prop2Scalar := handle2.Data()
	prop2Scalar["title"] = "Conflicting Title"
	_, err = handle2.Update(ctx, prop2Scalar, repo.UpdateOptions{IfMatch: handle2.RowRevision(), RequireIfMatch: true})
	if !errors.Is(err, repo.ErrStaleRevision) || repo.HTTPStatus(err) != http.StatusPreconditionFailed {
		t.Fatalf("expected ErrStaleRevision (412) for stale scalar update, got %v (status=%d)", err, repo.HTTPStatus(err))
	}

	// Stale child-only anchor update on handle2 -> ErrStaleRevision (412).
	prop2Child := handle2.Data()
	prop2Child["choices"] = map[string]any{
		"create": []map[string]any{{"label": "Late Entry", "price_cents": 100}},
	}
	_, err = handle2.Update(ctx, prop2Child, repo.UpdateOptions{IfMatch: handle2.RowRevision(), RequireIfMatch: true})
	if !errors.Is(err, repo.ErrStaleRevision) || repo.HTTPStatus(err) != http.StatusPreconditionFailed {
		t.Fatalf("expected ErrStaleRevision (412) for stale child-only anchor, got %v (status=%d)", err, repo.HTTPStatus(err))
	}

	// 6. Multi-domain atomic transaction rollback via Session.RunTransaction:
	//    Insert a chore_area + update option_group inside one transaction, then abort.
	//    Neither write may survive!
	rollbackSentinel := errors.New("intentional multi-domain rollback")
	err = sessA.RunTransaction(ctx, db, postgres.TransactionOptions{Schema: schema, Timeout: 10 * time.Second}, func(txSess *repo.Session) error {
		_, err := areasRepo.CreateCone(ctx, txSess, map[string]any{
			"area_name": "Kitchen Cleanup",
			"shifts":    []map[string]any{{"shift_label": "Morning", "slots": 4}},
		}, "id", "area_name", "shifts.id", "shifts.shift_label")
		if err != nil {
			return err
		}
		g, err := groupsRepo.Query(txSess).Select("id", "title").FindCone(ctx, created.ID())
		if err != nil {
			return err
		}
		p := g.Data()
		p["title"] = "Should Roll Back"
		if _, err := g.Update(ctx, p, repo.UpdateOptions{}); err != nil {
			return err
		}
		return rollbackSentinel
	})
	if !errors.Is(err, rollbackSentinel) {
		t.Fatalf("expected rollbackSentinel, got %v", err)
	}

	areasAfter, err := areasRepo.Query(sessA).Select("id", "area_name").Rows(ctx)
	if err != nil {
		t.Fatalf("query chore_areas after rollback: %v", err)
	}
	if len(areasAfter) != 0 {
		t.Fatalf("expected 0 chore_areas after rollback, got %#v", areasAfter)
	}
	groupAfter, err := groupsRepo.Query(sessA).Select("id", "title").FindRow(ctx, created.ID())
	if err != nil {
		t.Fatalf("FindRow after rollback: %v", err)
	}
	if groupAfter["title"] != "Updated Meal Plan" {
		t.Fatalf("expected rolled-back title 'Updated Meal Plan', got %#v", groupAfter["title"])
	}
}
