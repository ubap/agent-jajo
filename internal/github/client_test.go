package github

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"pr-agy-bot/internal/domain"
	"pr-agy-bot/internal/queue"
)

func TestClientETagAnd304Caching(t *testing.T) {
	ctx := context.Background()
	store, err := queue.Open(":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = store.Close() }()

	calls := 0
	var gotIfNoneMatch string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		gotIfNoneMatch = r.Header.Get("If-None-Match")
		if calls == 1 {
			w.Header().Set("ETag", `"etag-v1"`)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"number":20,"title":"Test"}]`))
			return
		}
		if gotIfNoneMatch != `"etag-v1"` {
			t.Errorf("expected If-None-Match=%q, got %q", `"etag-v1"`, gotIfNoneMatch)
		}
		w.WriteHeader(http.StatusNotModified)
	}))
	defer srv.Close()

	client := NewClient("ubap", "go-shop", "secret-token", srv.URL, store, srv.Client(), slog.New(slog.NewTextHandler(io.Discard, nil)))

	prs, notMod, err := client.ListOpenPRs(ctx, true)
	if err != nil || notMod || len(prs) != 1 || prs[0].Number != 20 {
		t.Fatalf("first ListOpenPRs = (%+v, notMod=%v, err=%v)", prs, notMod, err)
	}

	prs2, notMod2, err := client.ListOpenPRs(ctx, true)
	if err != nil || !notMod2 || len(prs2) != 1 || prs2[0].Number != 20 {
		t.Fatalf("second ListOpenPRs = (%+v, notMod=%v, err=%v)", prs2, notMod2, err)
	}
}

func TestClientPagination(t *testing.T) {
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("page") == "2" {
			_, _ = w.Write([]byte(`[{"id":2,"body":"second"}]`))
			return
		}
		w.Header().Set("Link", `<`+srvURL+`/repos/ubap/go-shop/issues/20/comments?per_page=100&page=2>; rel="next"`)
		_, _ = w.Write([]byte(`[{"id":1,"body":"first"}]`))
	}))
	defer srv.Close()
	srvURL = srv.URL

	client := NewClient("ubap", "go-shop", "tok", srv.URL, nil, srv.Client(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	comments, notMod, err := client.ListIssueComments(context.Background(), 20, false)
	if err != nil || notMod || len(comments) != 2 {
		t.Fatalf("ListIssueComments = (%+v, notMod=%v, err=%v)", comments, notMod, err)
	}
	if comments[0].ID != 1 || comments[1].ID != 2 {
		t.Fatalf("unexpected comments order: %+v", comments)
	}
}

func TestClientPublishAndReactionEndpoints(t *testing.T) {
	type recorded struct {
		method string
		path   string
		body   map[string]any
	}
	var reqs []recorded
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		reqs = append(reqs, recorded{method: r.Method, path: r.URL.Path, body: body})
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()

	client := NewClient("ubap", "go-shop", "tok", srv.URL, nil, srv.Client(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx := context.Background()

	pos := 12
	if err := client.ReplyToPRReviewComment(ctx, 20, 100, "inline reply"); err != nil {
		t.Fatalf("ReplyToPRReviewComment: %v", err)
	}
	if err := client.CreateIssueComment(ctx, 20, "issue reply"); err != nil {
		t.Fatalf("CreateIssueComment: %v", err)
	}
	if err := client.CreateCommitComment(ctx, "deadbeef", "commit reply", "main.go", &pos); err != nil {
		t.Fatalf("CreateCommitComment: %v", err)
	}
	if err := client.AddReaction(ctx, domain.EventTypeIssueComment, 50, "eyes"); err != nil {
		t.Fatalf("AddReaction issue: %v", err)
	}
	if err := client.AddReaction(ctx, domain.EventTypePRReviewComment, 51, "eyes"); err != nil {
		t.Fatalf("AddReaction review comment: %v", err)
	}
	if err := client.AddReaction(ctx, domain.EventTypeCommitComment, 52, "eyes"); err != nil {
		t.Fatalf("AddReaction commit comment: %v", err)
	}
	if err := client.AddReaction(ctx, domain.EventTypePRReview, 53, "eyes"); err != nil {
		t.Fatalf("AddReaction review (should be no-op): %v", err)
	}

	expectedPaths := []string{
		"/repos/ubap/go-shop/pulls/20/comments/100/replies",
		"/repos/ubap/go-shop/issues/20/comments",
		"/repos/ubap/go-shop/commits/deadbeef/comments",
		"/repos/ubap/go-shop/issues/comments/50/reactions",
		"/repos/ubap/go-shop/pulls/comments/51/reactions",
		"/repos/ubap/go-shop/comments/52/reactions",
	}
	if len(reqs) != len(expectedPaths) {
		t.Fatalf("expected %d requests, got %d: %+v", len(expectedPaths), len(reqs), reqs)
	}
	for i, want := range expectedPaths {
		if reqs[i].method != http.MethodPost || !strings.EqualFold(reqs[i].path, want) {
			t.Errorf("req[%d] = %s %s, want POST %s", i, reqs[i].method, reqs[i].path, want)
		}
	}
	if reqs[2].body["path"] != "main.go" || reqs[2].body["position"] != float64(12) {
		t.Errorf("commit comment missing path/position: %+v", reqs[2].body)
	}
}

func TestClientAddReactionByNodeIDGraphQL(t *testing.T) {
	returnErr := false
	var gotPath string
	var gotVars map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		var payload struct {
			Query     string            `json:"query"`
			Variables map[string]string `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&payload)
		gotVars = payload.Variables
		w.Header().Set("Content-Type", "application/json")
		if returnErr {
			_, _ = w.Write([]byte(`{"errors":[{"message":"permission denied"}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":{"addReaction":{"reaction":{"content":"EYES"}}}}`))
	}))
	defer srv.Close()

	client := NewClient("ubap", "go-shop", "tok", srv.URL, nil, srv.Client(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := client.AddReactionByNodeID(context.Background(), "PRR_kwDO123", "eyes"); err != nil {
		t.Fatalf("AddReactionByNodeID unexpected error: %v", err)
	}
	if gotPath != "/graphql" {
		t.Fatalf("path = %q, want /graphql", gotPath)
	}
	if gotVars["subjectId"] != "PRR_kwDO123" || gotVars["content"] != "EYES" {
		t.Fatalf("unexpected variables: %+v", gotVars)
	}

	returnErr = true
	err := client.AddReactionByNodeID(context.Background(), "PRR_kwDO123", "eyes")
	if err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("expected GraphQL error, got %v", err)
	}
}
