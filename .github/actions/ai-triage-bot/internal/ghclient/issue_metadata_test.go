package ghclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestIssueMetadataPreservesExistingFields(t *testing.T) {
	var typeUpdated, added atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "PATCH /repos/acme/repo/issues/5":
			var body map[string]string
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["type"] != "Bug" {
				t.Errorf("unexpected type update: %+v, %v", body, err)
			}
			typeUpdated.Store(true)
			w.Write([]byte(`{"type":{"name":"Bug"}}`))
		case "GET /repos/acme/repo/issues/5/issue-field-values":
			w.Write([]byte(`[{"issue_field_id":123,"value":"Existing"}]`))
		case "POST /repos/acme/repo/issues/5/issue-field-values":
			var body struct {
				Values []IssueFieldValue `json:"issue_field_values"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Values) != 1 || body.Values[0].ID != 456 || string(body.Values[0].Value) != `["API","Backend"]` {
				t.Errorf("unexpected fields: %+v, %v", body, err)
			}
			added.Store(true)
			w.Write([]byte("[]"))
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()
	client := New("test-token", 10)
	client.baseURL = srv.URL
	ctx := context.Background()
	if err := client.SetIssueType(ctx, "acme", "repo", 5, "Bug"); err != nil {
		t.Fatal(err)
	}
	if err := client.AddMissingIssueFieldValues(ctx, "acme", "repo", 5, []IssueFieldValue{
		{ID: 123, Value: json.RawMessage(`"Replace"`)},
		{ID: 456, Value: json.RawMessage(`["API","Backend"]`)},
	}); err != nil {
		t.Fatal(err)
	}
	if !typeUpdated.Load() || !added.Load() {
		t.Fatal("expected a type update and a field addition")
	}
}
