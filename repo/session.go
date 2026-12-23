package repo

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	selecto "github.com/seeken/selecto-go"
	"github.com/seeken/selecto-go/domain"
	"github.com/seeken/selecto-go/fault"
	"github.com/seeken/selecto-go/postgres"
)

// Session binds a tenant scope and adapter or active transaction to repository
// queries and cone writes. Fails closed with ErrMissingTenant unless
// WithUnscoped() is explicitly passed.
type Session struct {
	adapter  selecto.QueryAdapter
	tx       *postgres.Transaction
	tenant   any
	unscoped bool
	bindings selecto.Bindings
}

type SessionOption func(*Session)

// WithTenant binds the trusted tenant value for all queries and writes.
func WithTenant(tenant any) SessionOption {
	return func(s *Session) { s.tenant = tenant }
}

// WithUnscoped opts out of tenant enforcement explicitly: no read or write is
// limited to a tenant, also where the domain declares a tenant column. A session
// with a tenant refuses a domain that declares none.
func WithUnscoped() SessionOption {
	return func(s *Session) { s.unscoped = true }
}

// WithBindings attaches trusted context bindings for reads and writes.
func WithBindings(bindings selecto.Bindings) SessionOption {
	return func(s *Session) {
		if bindings == nil {
			return
		}
		if s.bindings == nil {
			s.bindings = selecto.Bindings{}
		}
		for k, v := range bindings {
			s.bindings[k] = v
		}
	}
}

// NewSession constructs a fail-closed Session backed by a Selecto QueryAdapter
// (for example *postgres.Adapter or *sqlite.Adapter).
func NewSession(adapter selecto.QueryAdapter, opts ...SessionOption) (*Session, error) {
	if adapter == nil {
		return nil, NewError(ErrInvalidArgument, "session requires a database adapter", nil)
	}
	s := &Session{adapter: adapter, bindings: selecto.Bindings{}}
	for _, opt := range opts {
		opt(s)
	}
	if !s.unscoped && isBlankTenant(s.tenant) {
		return nil, NewError(ErrMissingTenant, "session requires a tenant context unless WithUnscoped() is set", map[string]any{"reason": "missing_tenant"})
	}
	return s, nil
}

// FromTransaction binds a Session to an active *postgres.Transaction so
// multiple domains share the same atomic transaction boundary.
func FromTransaction(tx *postgres.Transaction, opts ...SessionOption) (*Session, error) {
	if tx == nil {
		return nil, NewError(ErrInvalidArgument, "transaction session requires an active *postgres.Transaction", nil)
	}
	s := &Session{tx: tx, bindings: selecto.Bindings{}}
	for _, opt := range opts {
		opt(s)
	}
	if !s.unscoped && isBlankTenant(s.tenant) {
		return nil, NewError(ErrMissingTenant, "session requires a tenant context unless WithUnscoped() is set", map[string]any{"reason": "missing_tenant"})
	}
	return s, nil
}

// RunTransaction executes work inside an atomic PostgreSQL transaction with a
// transaction-bound *Session sharing this session's tenant and bindings. The
// database context declarations of the session's adapter apply to it, and its
// tenant is the one that a tenant binding is compared with.
//
// Inside a transaction, work joins the one that is active. Its options are
// settled, so any that opts names are refused with repo_invalid_argument.
func (s *Session) RunTransaction(ctx context.Context, db *sql.DB, opts postgres.TransactionOptions, work func(*Session) error) error {
	if s.tx != nil {
		if opts.Schema != "" || opts.Timeout != 0 || opts.ReadOnly || opts.DBContext != nil || opts.Tenant != nil {
			return NewError(ErrInvalidArgument, "the session is already in a transaction, whose options cannot change: pass empty TransactionOptions", nil)
		}
		return work(s)
	}
	if !s.unscoped && opts.Tenant == nil {
		opts.Tenant = s.tenant
	}
	run := func(work func(*postgres.Transaction) error) error {
		return postgres.RunTransaction(ctx, db, opts, work)
	}
	if adapter, ok := s.adapter.(*postgres.Adapter); ok && adapter.Executor != nil {
		executor := *adapter.Executor
		executor.DB = db
		run = func(work func(*postgres.Transaction) error) error {
			return (&postgres.Adapter{Executor: &executor}).RunTransaction(ctx, opts, work)
		}
	}
	return run(func(tx *postgres.Transaction) error {
		txSession := &Session{
			tx:       tx,
			tenant:   s.tenant,
			unscoped: s.unscoped,
			bindings: cloneBindings(s.bindings),
		}
		return work(txSession)
	})
}

// Engine configures a governed *selecto.Engine for d bound to this session's
// tenant and active transaction (if any). A session with a tenant refuses a
// domain that declares no tenant column with missing_tenant_scope.
func (s *Session) Engine(d *domain.Domain) (*selecto.Engine, error) {
	return s.engine(d, false)
}

// writeEngine is Engine for a write, which may also go to a table that all
// tenants share (writes.scope.shared).
func (s *Session) writeEngine(d *domain.Domain) (*selecto.Engine, error) {
	return s.engine(d, true)
}

func (s *Session) engine(d *domain.Domain, writes bool) (*selecto.Engine, error) {
	if d == nil {
		return nil, NewError(ErrInvalidArgument, "domain is required", nil)
	}
	shared := writes && d.Writes().Scope.Shared
	if !shared && !s.reads(d) {
		return nil, missingTenantColumn(d, writes)
	}
	engine, err := s.configure(d)
	if err != nil {
		return nil, err
	}
	if s.unscoped {
		return engine, nil
	}
	if shared {
		return engine.WithTrustedTenant(s.tenant)
	}
	return engine.WithTenant(s.tenant)
}

// reads reports whether the session may read d: its tenant limits the rows, or
// the session is explicitly unscoped.
func (s *Session) reads(d *domain.Domain) bool { return s.unscoped || hasTenantScope(d) }

// admitReads checks every domain that a selection reads, before the first query.
// held says that the rows of spec belong to parents that the tenant limits.
func (s *Session) admitReads(spec *Spec, held bool) error {
	if !held && !s.reads(spec.Domain) {
		return missingTenantColumn(spec.Domain, false)
	}
	for _, name := range sortedNames(spec.Children) {
		child := spec.Children[name]
		if err := s.admitReads(child.Spec, s.holds(spec, held, child)); err != nil {
			return err
		}
	}
	return nil
}

// holds reports whether the rows of a child collection without a tenant column
// are limited by their parents: the relationship owns them, and the parents are
// limited to the tenant themselves. A child that has the column is limited by it.
func (s *Session) holds(parent *Spec, held bool, child *ChildSpec) bool {
	if s.unscoped || hasTenantScope(child.Domain) || !child.Owned {
		return false
	}
	return hasTenantScope(parent.Domain) || held && !parent.Domain.Writes().Scope.Shared
}

// readEngine is the engine for one level of a selection. The tenant adds no
// condition to rows that their parents hold, but it still limits the relations
// joined to them, and a tenant binding is compared with it.
func (s *Session) readEngine(d *domain.Domain, held bool) (*selecto.Engine, error) {
	if !held {
		return s.Engine(d)
	}
	engine, err := s.configure(d)
	if err != nil {
		return nil, err
	}
	return engine.WithTrustedTenant(s.tenant)
}

func (s *Session) configure(d *domain.Domain) (*selecto.Engine, error) {
	if s.tx != nil {
		return s.tx.Engine(d)
	}
	return selecto.Configure(d, s.adapter)
}

func missingTenantColumn(d *domain.Domain, writes bool) error {
	message := "the session has a tenant, but the domain " + d.Name() + " does not say which column holds it: declare source.tenant_field, or use a session WithUnscoped()"
	if writes {
		message += "; if all tenants share the table, declare writes.scope.shared to write it"
	}
	return NewError(fault.ErrMissingTenantScope, message, map[string]any{"domain": d.Name(), "relation": d.SourceTable()})
}

func (s *Session) writeBindings() selecto.Bindings {
	out := cloneBindings(s.bindings)
	if !s.unscoped && s.tenant != nil {
		out["tenant_id"] = s.tenant
	}
	return out
}

func hasTenantScope(d *domain.Domain) bool {
	if d == nil {
		return false
	}
	if d.Source().TenantField != "" {
		return true
	}
	if d.Writes().Scope.Tenant != nil {
		return true
	}
	return false
}

func isBlankTenant(v any) bool {
	if v == nil {
		return true
	}
	if s, ok := v.(string); ok {
		return strings.TrimSpace(s) == ""
	}
	return strings.TrimSpace(fmt.Sprint(v)) == ""
}

func cloneBindings(in selecto.Bindings) selecto.Bindings {
	out := selecto.Bindings{}
	for k, v := range in {
		out[k] = v
	}
	return out
}
