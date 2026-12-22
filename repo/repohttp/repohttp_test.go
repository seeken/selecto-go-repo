package repohttp

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/seeken/selecto-go-repo/repo"
)

func TestFetchIfMatchValidation(t *testing.T) {
	cases := []struct {
		name      string
		header    string
		wantToken string
		wantCode  int
	}{
		{"missing", "", "", http.StatusPreconditionRequired},
		{"wildcard", "*", "", http.StatusUnprocessableEntity},
		{"weak", `W/"sr1_abc"`, "", http.StatusUnprocessableEntity},
		{"weak_lower", `w/"sr1_abc"`, "", http.StatusUnprocessableEntity},
		{"multiple", `"sr1_a", "sr1_b"`, "", http.StatusUnprocessableEntity},
		{"empty_quotes", `""`, "", http.StatusUnprocessableEntity},
		{"strong_quoted", `"sr1_valid_123"`, "sr1_valid_123", http.StatusOK},
		{"strong_bare", `sr1_valid_456`, "sr1_valid_456", http.StatusOK},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPut, "/cones/1", nil)
			if tc.header != "" {
				req.Header.Set("If-Match", tc.header)
			}
			tok, err := FetchIfMatch(req)
			if tc.wantCode == http.StatusOK {
				if err != nil || tok != tc.wantToken {
					t.Fatalf("got (%q, %v), want (%q, nil)", tok, err, tc.wantToken)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected error with status %d, got token %q", tc.wantCode, tok)
			}
			if got := repo.HTTPStatus(err); got != tc.wantCode {
				t.Fatalf("status=%d, want %d (err=%v)", got, tc.wantCode, err)
			}
		})
	}
}

func TestRequireIfMatchMiddleware(t *testing.T) {
	called := false
	h := RequireIfMatch(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		WriteETag(w, "sr1_next")
		w.WriteHeader(http.StatusOK)
	}))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPatch, "/cones/1", nil))
	if called || rec.Code != http.StatusPreconditionRequired {
		t.Fatalf("expected 428 before handler, got called=%v status=%d", called, rec.Code)
	}

	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPatch, "/cones/1", nil)
	req2.Header.Set("If-Match", `"sr1_ok"`)
	h.ServeHTTP(rec2, req2)
	if !called || rec2.Code != http.StatusOK || rec2.Header().Get("ETag") != `"sr1_next"` {
		t.Fatalf("unexpected middleware pass: called=%v status=%d etag=%q", called, rec2.Code, rec2.Header().Get("ETag"))
	}
}

func TestWriteRowsAndWriteError(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteRows(rec, http.StatusOK, []map[string]any{{"id": 1, "name": "Meals"}})
	if rec.Code != http.StatusOK || rec.Header().Get("ETag") != "" {
		t.Fatalf("unexpected WriteRows response: status=%d etag=%q", rec.Code, rec.Header().Get("ETag"))
	}

	statusCases := []struct {
		err  error
		want int
	}{
		{repo.NewError(repo.ErrMissingTenant, "missing tenant", nil), http.StatusForbidden},
		{repo.NewError(repo.ErrRecordNotFound, "not found", nil), http.StatusNotFound},
		{repo.NewError(repo.ErrChildOmitted, "omitted", nil), http.StatusConflict},
		{repo.NewError(repo.ErrStaleRevision, "stale", nil), http.StatusPreconditionFailed},
		{repo.NewError(repo.ErrIdentityChange, "pk change", nil), http.StatusUnprocessableEntity},
		{repo.NewError(repo.ErrRowRevisionRequired, "missing rev", nil), http.StatusPreconditionRequired},
		{errors.New("boom"), http.StatusInternalServerError},
	}
	for _, tc := range statusCases {
		w := httptest.NewRecorder()
		WriteError(w, tc.err)
		if w.Code != tc.want {
			t.Fatalf("err=%v got status %d want %d", tc.err, w.Code, tc.want)
		}
		var payload map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
			t.Fatalf("invalid json error body: %v", err)
		}
		if _, ok := payload["error"]; !ok {
			t.Fatalf("missing error envelope: %v", payload)
		}
	}
}
