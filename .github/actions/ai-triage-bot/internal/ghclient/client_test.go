package ghclient

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestTruncate(t *testing.T) {
	if got := truncate("short", 10); got != "short" {
		t.Errorf("short string must pass through, got %q", got)
	}
	got := truncate("0123456789abc", 10)
	if !strings.HasPrefix(got, "0123456789") || !strings.Contains(got, "truncated") {
		t.Errorf("long string must be truncated, got %q", got)
	}
}

func TestCheckBudget(t *testing.T) {
	c := New("t", 2)
	if err := c.checkBudget(); err != nil {
		t.Fatalf("first call must pass: %v", err)
	}
	if err := c.checkBudget(); err != nil {
		t.Fatalf("second call must pass: %v", err)
	}
	if err := c.checkBudget(); !errors.Is(err, ErrCallBudgetExceeded) {
		t.Errorf("third call must exceed budget, got %v", err)
	}

	unlimited := New("t", 0)
	if err := unlimited.checkBudget(); err != nil {
		t.Errorf("zero budget must disable the breaker: %v", err)
	}
}

func TestDoHappyPath(t *testing.T) {
	var gotPath, gotAuth, gotAccept string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotAccept = r.Header.Get("Accept")
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"login":"alice","id":1}`))
	}))
	defer srv.Close()

	c := New("secret-token", 10)
	c.baseURL = srv.URL

	var out struct {
		Login string `json:"login"`
		ID    int    `json:"id"`
	}
	if err := c.do(context.Background(), "GET", "/user", nil, &out); err != nil {
		t.Fatalf("do: %v", err)
	}
	if out.Login != "alice" || out.ID != 1 {
		t.Errorf("unexpected decode: %+v", out)
	}
	if gotPath != "/user" || gotAuth != "Bearer secret-token" || !strings.Contains(gotAccept, "application/vnd.github") {
		t.Errorf("request not shaped as expected: path=%q auth=%q accept=%q", gotPath, gotAuth, gotAccept)
	}
}

func TestDoErrorStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
		w.Write([]byte(`boom`))
	}))
	defer srv.Close()

	c := New("t", 10)
	c.baseURL = srv.URL
	if err := c.do(context.Background(), "GET", "/x", nil, nil); err == nil {
		t.Error("HTTP 500 must be an error")
	}
}

func TestDoGraphQLErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"errors":[{"message":"Viewer not authorized to delete"}]}`))
	}))
	defer srv.Close()

	c := New("t", 10)
	c.baseURL = srv.URL
	err := c.doGraphQL(context.Background(), "query", nil, nil)
	if err == nil || !strings.Contains(err.Error(), "Viewer not authorized to delete") {
		t.Errorf("GraphQL error envelope must surface, got %v", err)
	}
}

func TestBudgetBlocksNetwork(t *testing.T) {
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.WriteHeader(200)
	}))
	defer srv.Close()

	c := New("t", 1)
	c.baseURL = srv.URL
	if err := c.do(context.Background(), "GET", "/one", nil, nil); err != nil {
		t.Fatalf("first call must pass: %v", err)
	}
	err := c.do(context.Background(), "GET", "/two", nil, nil)
	if !errors.Is(err, ErrCallBudgetExceeded) {
		t.Errorf("expected budget error, got %v", err)
	}
	if requests != 1 {
		t.Errorf("second call must not reach the network, got %d requests", requests)
	}
}
