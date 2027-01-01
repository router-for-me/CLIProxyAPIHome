package management

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPIHome/internal/cluster"
)

func newConfigV8ETagRouter(t *testing.T) *gin.Engine {
	t.Helper()
	db, cleanup := openManagementLogTestDB(t)
	t.Cleanup(cleanup)
	h := NewHandler(cluster.NewRepository(db), nil, "127.0.0.1", 0)
	router := gin.New()
	group := router.Group("/v8/management")
	for _, method := range []string{"GET", "PUT", "PATCH"} {
		group.Handle(method, "/config", h.ConfigV8)
		group.Handle(method, "/config/*path", h.ConfigV8)
	}
	group.DELETE("/config/*path", h.ConfigV8)
	group.GET("/config.yaml", h.ConfigV8)
	group.PUT("/config.yaml", h.ConfigV8)
	return router
}

func configV8Request(router http.Handler, method, path, body string, tags ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/v8/management"+path, strings.NewReader(body))
	for _, tag := range tags {
		req.Header.Add("If-Match", tag)
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

func TestConfigV8ETag(t *testing.T) {
	router := newConfigV8ETagRouter(t)
	request := func(status int, method, path, body string, tags ...string) *httptest.ResponseRecorder {
		t.Helper()
		rec := configV8Request(router, method, path, body, tags...)
		if rec.Code != status {
			t.Fatalf("%s %s: got %d, want %d", method, path, rec.Code, status)
		}
		return rec
	}
	const field = "/config/routing/retry/request-retry"
	// Legacy clients can still seed a setting without a precondition.
	seed := request(200, "PUT", field, "2")
	preview := request(200, "GET", "/config.yaml", "")
	tag := fmt.Sprintf(`"%x"`, sha256.Sum256(preview.Body.Bytes()))
	for _, rec := range []*httptest.ResponseRecorder{seed, preview, request(200, "GET", "/config", ""), request(200, "GET", field, "")} {
		if got := rec.Header().Get("ETag"); got != tag {
			t.Fatalf("ETag = %q, want %q for the full YAML snapshot", got, tag)
		}
	}
	if got := request(404, "GET", "/config/missing", "").Header().Get("ETag"); got != "" {
		t.Fatalf("missing path advertised ETag %q", got)
	}

	// A source edit can be saved against the version displayed by the editor.
	draft := strings.Replace(preview.Body.String(), "request-retry: 2", "request-retry: 3", 1)
	saved := request(200, "PUT", "/config.yaml", draft, tag)
	current := saved.Header().Get("ETag")
	if current == "" || current == tag || current != request(200, "GET", "/config.yaml", "").Header().Get("ETag") {
		t.Fatal("YAML PUT did not return the newly persisted version")
	}
	for _, edit := range []struct{ method, path, body string }{
		{"PUT", "/config.yaml", preview.Body.String()},
		{"PUT", "/config", "{}"},
		{"PATCH", "/config", `{"server":{"port":8319}}`},
		{"PUT", field, "4"},
		{"PATCH", "/config/routing", `{"retry":{"request-retry":4}}`},
		{"DELETE", field, ""},
	} {
		rejected := request(412, edit.method, edit.path, edit.body, tag)
		if rejected.Header().Get("ETag") != current || rejected.Body.String() != `{"error":"precondition_failed"}` {
			t.Fatalf("unexpected precondition failure for %s %s", edit.method, edit.path)
		}
	}
	for _, invalid := range []string{"", " \t", "W/" + current, strings.Trim(current, `"`), `"old,*,tag"`, `"old", *`} {
		request(412, "PUT", field, "5", invalid)
	}
	if got := request(200, "GET", field, "").Body.String(); got != "3" {
		t.Fatalf("a rejected write changed request-retry to %s", got)
	}

	// Provider writes can generate credential IDs. The response must identify
	// the reconciled database view, not the submitted JSON.
	provider := request(200, "PUT", "/config/api-keys/codex",
		`[{"base-url":"https://example.test","keys":[{"api-key":"fixture"}]}]`, `"old"`, "W/"+current+", "+current)
	next := provider.Header().Get("ETag")
	if got := request(200, "GET", "/config.yaml", "").Header().Get("ETag"); next == "" || next == current || next != got {
		t.Fatalf("provider write ETag = %q, previous = %q, readback = %q", next, current, got)
	}
	request(412, "PUT", "/config.yaml", draft, current)
	request(200, "DELETE", "/config/api-keys/codex", "", next)
	request(200, "PATCH", "/config", `{"server":{"port":8319}}`, "*")
}

func TestConfigV8ETagConcurrentWrites(t *testing.T) {
	router := newConfigV8ETagRouter(t)
	const field = "/config/routing/retry/request-retry"
	seed := configV8Request(router, "PUT", field, "2")
	tag := seed.Header().Get("ETag")
	if seed.Code != 200 || tag == "" {
		t.Fatal("missing initial version")
	}
	start := make(chan struct{})
	results := make(chan *httptest.ResponseRecorder, 2)
	for _, value := range []string{"3", "4"} {
		go func() {
			<-start
			results <- configV8Request(router, "PUT", field, value, tag)
		}()
	}
	close(start)
	winner, loser := <-results, <-results
	if winner.Code == 412 {
		winner, loser = loser, winner
	}
	if winner.Code != 200 || loser.Code != 412 {
		t.Fatalf("concurrent writes returned %d and %d, want 200 and 412", winner.Code, loser.Code)
	}
	got := winner.Header().Get("ETag")
	if got == "" || got == tag || got != loser.Header().Get("ETag") || got != configV8Request(router, "GET", field, "").Header().Get("ETag") {
		t.Fatal("concurrent writes disagreed about the committed version")
	}
}
