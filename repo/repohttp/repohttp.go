// Package repohttp provides thin, stdlib net/http helpers for Selecto.Repo
// cones, read-only rows, strong ETag / If-Match preconditions, and structured
// error responses.
package repohttp

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/seeken/selecto-go-repo/repo"
	"github.com/seeken/selecto-go/fault"
	"github.com/seeken/selecto-go/write"
)

// FetchIfMatch extracts and validates a strong HTTP If-Match header token.
// Weak ETags ("W/..."), wildcards ("*"), and malformed values return
// ErrInvalidRowRevision (422); a missing header returns ErrRowRevisionRequired (428).
func FetchIfMatch(r *http.Request) (string, error) {
	raw := strings.TrimSpace(r.Header.Get("If-Match"))
	if raw == "" {
		return "", repo.NewError(repo.ErrRowRevisionRequired, "If-Match header is required", map[string]any{"header": "If-Match"})
	}
	if raw == "*" || strings.HasPrefix(raw, "W/") || strings.HasPrefix(raw, "w/") {
		return "", repo.NewError(repo.ErrInvalidRowRevision, "If-Match must be a strong revision ETag", map[string]any{"header": "If-Match"})
	}
	if strings.Contains(raw, ",") {
		return "", repo.NewError(repo.ErrInvalidRowRevision, "If-Match must contain a single strong ETag", map[string]any{"header": "If-Match"})
	}
	token := strings.TrimSpace(raw)
	if len(token) >= 2 && token[0] == '"' && token[len(token)-1] == '"' {
		token = token[1 : len(token)-1]
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return "", repo.NewError(repo.ErrInvalidRowRevision, "If-Match ETag is empty", map[string]any{"header": "If-Match"})
	}
	return token, nil
}

// RequireIfMatch wraps an http.Handler so requests without a valid strong
// If-Match header are rejected before reaching the handler (428 / 422).
func RequireIfMatch(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := FetchIfMatch(r); err != nil {
			WriteError(w, err)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// WriteETag formats a revision token as a strong HTTP ETag header.
func WriteETag(w http.ResponseWriter, revision string) {
	if revision == "" {
		return
	}
	w.Header().Set("ETag", `"`+revision+`"`)
}

// WriteCone writes a cone JSON payload alongside its strong ETag header.
func WriteCone(w http.ResponseWriter, status int, cone *repo.Cone) {
	if cone == nil {
		WriteError(w, repo.NewError(repo.ErrRecordNotFound, "cone not found", nil))
		return
	}
	WriteETag(w, cone.RowRevision())
	writeJSON(w, status, map[string]any{
		"data":                    cone.Data(),
		"row_revision":            cone.RowRevision(),
		"updatable_relationships": cone.UpdatableRelationships(),
	})
}

// WriteRows writes a read-only rows payload without setting an ETag.
func WriteRows(w http.ResponseWriter, status int, rows []map[string]any) {
	if rows == nil {
		rows = []map[string]any{}
	}
	writeJSON(w, status, map[string]any{"data": rows})
}

// WritePreview writes a dry-run write.Preview response.
func WritePreview(w http.ResponseWriter, preview write.Preview) {
	writeJSON(w, http.StatusOK, map[string]any{"preview": preview})
}

// WriteError maps any Selecto or Repo refusal to its canonical HTTP status and
// JSON error envelope.
func WriteError(w http.ResponseWriter, err error) {
	status := repo.HTTPStatus(err)
	code := repo.EffectiveCodeOf(err)
	if code == "" {
		code = "internal_error"
	}
	body := map[string]any{
		"error": map[string]any{
			"code":    string(code),
			"message": err.Error(),
		},
	}
	if re, ok := err.(*repo.Error); ok && len(re.Details) > 0 {
		body["error"].(map[string]any)["details"] = re.Details
	}
	// Also when a session's transaction returns the core error itself, the client
	// learns that the write may have been saved.
	var core *write.Error
	if code == fault.ErrTransactionOutcomeUnknown && errors.As(err, &core) {
		body["error"].(map[string]any)["message"] = core.Message
		body["error"].(map[string]any)["details"] = core.Details
	}
	writeJSON(w, status, body)
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
