package github

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRepoVisibility(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		status int
		body   string
		want   Visibility
		err    error
		anyErr bool
	}{
		{"public", 200, `{"private":false}`, VisibilityPublic, nil, false},
		{"private", 200, `{"private":true}`, VisibilityPrivate, nil, false},
		{"unauthorized", 401, ``, VisibilityUnknown, ErrAuth, true},
		{"not found", 404, ``, VisibilityUnknown, ErrNotFound, true},
		{"server error", 500, ``, VisibilityUnknown, nil, true},
		{"missing field", 200, `{}`, VisibilityUnknown, nil, true},
		{"bad json", 200, `nope`, VisibilityUnknown, nil, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer tok" || r.URL.Path != "/repos/o/r" {
					t.Errorf("bad request: %s %s", r.URL.Path, r.Header.Get("Authorization"))
				}

				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer srv.Close()

			got, err := RepoVisibility(context.Background(), srv.Client(), srv.URL, "tok", "o", "r")
			if got != tt.want || (err != nil) != tt.anyErr || (tt.err != nil && !errors.Is(err, tt.err)) {
				t.Fatalf("got %v, %v", got, err)
			}
		})
	}
}
