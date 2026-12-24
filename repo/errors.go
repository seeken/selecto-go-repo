package repo

import (
	"errors"
	"net/http"

	"github.com/seeken/selecto-go/fault"
	"github.com/seeken/selecto-go/write"
)

// Repo refusal codes matching the cross-language Selecto.Repo cone contract.
const (
	ErrRecordNotFound              fault.Code = "repo_record_not_found"
	ErrMultipleMatches             fault.Code = "repo_multiple_matches"
	ErrMissingTenant               fault.Code = "repo_missing_tenant"
	ErrChildOmitted                fault.Code = "repo_child_omitted"
	ErrDuplicateIdentity           fault.Code = "repo_duplicate_identity"
	ErrUnknownChildIdentity        fault.Code = "repo_unknown_child_identity"
	ErrRelationshipNotSelected     fault.Code = "repo_relationship_not_selected"
	ErrRelationshipNotWritable     fault.Code = "repo_relationship_not_writable"
	ErrRelationshipDeleteForbidden fault.Code = "repo_relationship_delete_forbidden"
	ErrFieldNotUpdatable           fault.Code = "repo_field_not_updatable"
	ErrScopeChangeForbidden        fault.Code = "repo_scope_change_forbidden"
	ErrParentReassignmentForbidden fault.Code = "repo_parent_reassignment_forbidden"
	ErrIdentityChange              fault.Code = "repo_identity_change"
	ErrUnknownField                fault.Code = "repo_unknown_field"
	ErrUnknownRelationship         fault.Code = "repo_unknown_relationship"
	ErrQueryNotUpdatable           fault.Code = "repo_query_not_updatable"
	ErrInvalidArgument             fault.Code = "repo_invalid_argument"
	ErrInvalidIdentity             fault.Code = "repo_invalid_identity"
	ErrMissingRequiredField        fault.Code = "repo_missing_required_field"

	ErrStaleRevision       fault.Code = fault.ErrStaleRevision
	ErrRowRevisionRequired fault.Code = fault.ErrRowRevisionRequired
	ErrInvalidRowRevision  fault.Code = fault.ErrInvalidRowRevision
	ErrHostBoundField      fault.Code = fault.ErrHostBoundField
)

// Error is a structured repository refusal implementing fault.Coded.
type Error struct {
	Code    fault.Code     `json:"code"`
	Message string         `json:"message"`
	Details map[string]any `json:"details,omitempty"`
	Cause   error          `json:"-"`
}

func NewError(code fault.Code, message string, details map[string]any) *Error {
	if details == nil {
		details = map[string]any{}
	}
	return &Error{Code: code, Message: message, Details: details}
}

func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	if e.Cause == nil {
		return e.Message
	}
	return e.Message + ": " + e.Cause.Error()
}

func (e *Error) Unwrap() error         { return e.Cause }
func (e *Error) ErrorCode() fault.Code { return e.Code }
func (e *Error) Is(target error) bool  { return fault.Match(e.Code, target) }

// EffectiveCodeOf returns the most specific Selecto or Repo fault code in err's
// unwrap chain, looking past generic execution/preview wrapper codes.
func EffectiveCodeOf(err error) fault.Code {
	var best fault.Code
	for cur := err; cur != nil; cur = errors.Unwrap(cur) {
		var coded fault.Coded
		if errors.As(cur, &coded) {
			code := coded.ErrorCode()
			if best == "" {
				best = code
			}
			if code != "" && code != fault.ErrExecutionFailed && code != "preview_failed" {
				return code
			}
		}
	}
	return best
}

func normalizeWriteError(err error) error {
	if err == nil {
		return nil
	}
	var re *Error
	if errors.As(err, &re) {
		return re
	}
	code := EffectiveCodeOf(err)
	if code == "" {
		return err
	}
	var core *write.Error
	if code == fault.ErrTransactionOutcomeUnknown && errors.As(err, &core) {
		return &Error{Code: code, Message: core.Message, Details: core.Details, Cause: err}
	}
	return &Error{
		Code:    code,
		Message: err.Error(),
		Details: map[string]any{},
		Cause:   err,
	}
}

// HTTPStatus maps a Selecto or Repo refusal code to its canonical HTTP status.
func HTTPStatus(err error) int {
	switch EffectiveCodeOf(err) {
	case ErrRecordNotFound:
		return http.StatusNotFound
	case ErrStaleRevision:
		return http.StatusPreconditionFailed
	case ErrRowRevisionRequired:
		return http.StatusPreconditionRequired
	case ErrMultipleMatches, ErrChildOmitted, ErrDuplicateIdentity, ErrUnknownChildIdentity,
		fault.ErrCardinalityMismatch, fault.ErrDatabaseUniqueViolation:
		return http.StatusConflict
	case ErrRelationshipNotSelected, ErrRelationshipNotWritable, ErrRelationshipDeleteForbidden,
		ErrFieldNotUpdatable, ErrScopeChangeForbidden, ErrParentReassignmentForbidden,
		ErrMissingTenant, ErrHostBoundField, fault.ErrMissingTenantScope, fault.ErrTenantMismatch:
		return http.StatusForbidden
	case ErrIdentityChange, ErrUnknownField, ErrUnknownRelationship, ErrQueryNotUpdatable,
		ErrInvalidRowRevision, ErrMissingRequiredField, fault.ErrQueryRuleViolation,
		fault.ErrInvalidWrite, fault.ErrInvalidGraph, fault.ErrDatabaseCheckViolation,
		fault.ErrDatabaseForeignKeyViolation, fault.ErrDatabaseNotNullViolation:
		return http.StatusUnprocessableEntity
	case ErrInvalidArgument, ErrInvalidIdentity:
		return http.StatusBadRequest
	default: // fault.ErrTransactionOutcomeUnknown too: the write may have been saved
		return http.StatusInternalServerError
	}
}
