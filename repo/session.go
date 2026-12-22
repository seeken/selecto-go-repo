package repo

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	selecto "github.com/seeken/selecto-go"
	"github.com/seeken/selecto-go/domain"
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

// WithUnscoped opts out of tenant enforcement explicitly.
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
// transaction-bound *Session sharing this session's tenant and bindings.
func (s *Session) RunTransaction(ctx context.Context, db *sql.DB, opts postgres.TransactionOptions, work func(*Session) error) error {
	if s.tx != nil {
		return work(s)
	}
	return postgres.RunTransaction(ctx, db, opts, func(tx *postgres.Transaction) error {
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
// tenant and active transaction (if any).
func (s *Session) Engine(d *domain.Domain) (*selecto.Engine, error) {
	if d == nil {
		return nil, NewError(ErrInvalidArgument, "domain is required", nil)
	}
	var (
		engine *selecto.Engine
		err    error
	)
	if s.tx != nil {
		engine, err = s.tx.Engine(d)
	} else {
		engine, err = selecto.Configure(d, s.adapter)
	}
	if err != nil {
		return nil, err
	}
	if !s.unscoped && hasTenantScope(d) {
		engine, err = engine.WithTenant(s.tenant)
		if err != nil {
			return nil, err
		}
	}
	return engine, nil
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
