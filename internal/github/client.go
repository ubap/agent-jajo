package github

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"pr-agy-bot/internal/domain"
	"pr-agy-bot/internal/queue"
)

const apiVersion = "2022-11-28"

var nextLinkRE = regexp.MustCompile(`<([^>]+)>;\s*rel="next"`)

// ETagStore abstracts ETag persistence (implemented by *queue.Store).
type ETagStore interface {
	GetETag(ctx context.Context, endpoint string) (queue.ETagEntry, bool, error)
	SaveETag(ctx context.Context, entry queue.ETagEntry) error
}

// Client is a minimal GitHub REST API client with ETag caching and pagination.
type Client struct {
	owner         string
	repo          string
	tokenProvider TokenProvider
	baseURL       string
	etagStore     ETagStore
	httpClient    *http.Client
	logger        *slog.Logger
}

// NewClient constructs a GitHub REST client using a static PAT.
func NewClient(owner, repo, token, baseURL string, etagStore ETagStore, httpClient *http.Client, logger *slog.Logger) *Client {
	return NewClientWithTokenProvider(owner, repo, NewStaticTokenProvider(token), baseURL, etagStore, httpClient, logger)
}

// NewClientWithTokenProvider constructs a GitHub REST client backed by any TokenProvider
// (e.g. a static PAT or a refreshing GitHub App installation token provider).
func NewClientWithTokenProvider(owner, repo string, tokenProvider TokenProvider, baseURL string, etagStore ETagStore, httpClient *http.Client, logger *slog.Logger) *Client {
	if baseURL == "" {
		baseURL = "https://api.github.com"
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Client{
		owner:         owner,
		repo:          repo,
		tokenProvider: tokenProvider,
		baseURL:       strings.TrimRight(baseURL, "/"),
		etagStore:     etagStore,
		httpClient:    httpClient,
		logger:        logger,
	}
}

func (c *Client) FullRepo() string {
	return c.owner + "/" + c.repo
}

// User represents a GitHub user object.
type User struct {
	Login string `json:"login"`
}

// GitRef represents a PR base/head reference.
type GitRef struct {
	Ref string `json:"ref"`
	SHA string `json:"sha"`
}

// PullRequest represents a GitHub pull request.
type PullRequest struct {
	Number  int    `json:"number"`
	State   string `json:"state"`
	Title   string `json:"title"`
	Body    string `json:"body"`
	HTMLURL string `json:"html_url"`
	Base    GitRef `json:"base"`
	Head    GitRef `json:"head"`
}

// ReviewComment represents an inline pull request review comment.
type ReviewComment struct {
	ID           int64     `json:"id"`
	InReplyToID  *int64    `json:"in_reply_to_id"`
	User         User      `json:"user"`
	Body         string    `json:"body"`
	CommitID     string    `json:"commit_id"`
	Path         string    `json:"path"`
	Position     *int      `json:"position"`
	Line         *int      `json:"line"`
	OriginalLine *int      `json:"original_line"`
	DiffHunk     string    `json:"diff_hunk"`
	CreatedAt    time.Time `json:"created_at"`
}

// IssueComment represents a top-level PR/issue conversation comment.
type IssueComment struct {
	ID        int64     `json:"id"`
	User      User      `json:"user"`
	Body      string    `json:"body"`
	CreatedAt time.Time `json:"created_at"`
}

// PRReview represents a pull request review summary submitted via "Submit review".
type PRReview struct {
	ID          int64     `json:"id"`
	NodeID      string    `json:"node_id"`
	User        User      `json:"user"`
	Body        string    `json:"body"`
	State       string    `json:"state"`
	CommitID    string    `json:"commit_id"`
	SubmittedAt time.Time `json:"submitted_at"`
}

// PRCommit represents a commit entry in a pull request.
type PRCommit struct {
	SHA    string `json:"sha"`
	Commit struct {
		Message string `json:"message"`
		Author  struct {
			Name string `json:"name"`
		} `json:"author"`
	} `json:"commit"`
	Author *User `json:"author"`
}

// CommitComment represents a comment posted directly on a commit.
type CommitComment struct {
	ID        int64     `json:"id"`
	User      User      `json:"user"`
	Body      string    `json:"body"`
	CommitID  string    `json:"commit_id"`
	Path      string    `json:"path"`
	Position  *int      `json:"position"`
	Line      *int      `json:"line"`
	CreatedAt time.Time `json:"created_at"`
}

// APIError represents a non-2xx HTTP error response from GitHub.
type APIError struct {
	StatusCode int
	Method     string
	URL        string
	Body       string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("github API %s %s returned %d: %s", e.Method, e.URL, e.StatusCode, e.Body)
}

func (c *Client) ListOpenPRs(ctx context.Context, useETag bool) ([]PullRequest, bool, error) {
	path := fmt.Sprintf("/repos/%s/%s/pulls?state=open&per_page=100", url.PathEscape(c.owner), url.PathEscape(c.repo))
	return getPaginatedJSON[PullRequest](ctx, c, path, useETag)
}

func (c *Client) GetPR(ctx context.Context, prNumber int, useETag bool) (PullRequest, bool, error) {
	path := fmt.Sprintf("/repos/%s/%s/pulls/%d", url.PathEscape(c.owner), url.PathEscape(c.repo), prNumber)
	return getJSON[PullRequest](ctx, c, path, useETag)
}

func (c *Client) ListPRReviewComments(ctx context.Context, prNumber int, useETag bool) ([]ReviewComment, bool, error) {
	path := fmt.Sprintf("/repos/%s/%s/pulls/%d/comments?per_page=100", url.PathEscape(c.owner), url.PathEscape(c.repo), prNumber)
	return getPaginatedJSON[ReviewComment](ctx, c, path, useETag)
}

func (c *Client) ListIssueComments(ctx context.Context, prNumber int, useETag bool) ([]IssueComment, bool, error) {
	path := fmt.Sprintf("/repos/%s/%s/issues/%d/comments?per_page=100", url.PathEscape(c.owner), url.PathEscape(c.repo), prNumber)
	return getPaginatedJSON[IssueComment](ctx, c, path, useETag)
}

func (c *Client) ListPRReviews(ctx context.Context, prNumber int, useETag bool) ([]PRReview, bool, error) {
	path := fmt.Sprintf("/repos/%s/%s/pulls/%d/reviews?per_page=100", url.PathEscape(c.owner), url.PathEscape(c.repo), prNumber)
	return getPaginatedJSON[PRReview](ctx, c, path, useETag)
}

func (c *Client) GetPRReview(ctx context.Context, prNumber int, reviewID int64) (PRReview, error) {
	path := fmt.Sprintf("/repos/%s/%s/pulls/%d/reviews/%d", url.PathEscape(c.owner), url.PathEscape(c.repo), prNumber, reviewID)
	rev, _, err := getJSON[PRReview](ctx, c, path, false)
	return rev, err
}

func (c *Client) ListPRCommits(ctx context.Context, prNumber int, useETag bool) ([]PRCommit, bool, error) {
	path := fmt.Sprintf("/repos/%s/%s/pulls/%d/commits?per_page=100", url.PathEscape(c.owner), url.PathEscape(c.repo), prNumber)
	return getPaginatedJSON[PRCommit](ctx, c, path, useETag)
}

func (c *Client) ListCommitComments(ctx context.Context, sha string, useETag bool) ([]CommitComment, bool, error) {
	path := fmt.Sprintf("/repos/%s/%s/commits/%s/comments?per_page=100", url.PathEscape(c.owner), url.PathEscape(c.repo), url.PathEscape(sha))
	return getPaginatedJSON[CommitComment](ctx, c, path, useETag)
}

func (c *Client) ReplyToPRReviewComment(ctx context.Context, prNumber int, rootCommentID int64, body string) error {
	path := fmt.Sprintf("/repos/%s/%s/pulls/%d/comments/%d/replies",
		url.PathEscape(c.owner), url.PathEscape(c.repo), prNumber, rootCommentID)
	return c.postJSON(ctx, path, map[string]string{"body": body})
}

func (c *Client) CreateIssueComment(ctx context.Context, prNumber int, body string) error {
	path := fmt.Sprintf("/repos/%s/%s/issues/%d/comments",
		url.PathEscape(c.owner), url.PathEscape(c.repo), prNumber)
	return c.postJSON(ctx, path, map[string]string{"body": body})
}

func (c *Client) CreateCommitComment(ctx context.Context, sha, body, filePath string, position *int) error {
	endpoint := fmt.Sprintf("/repos/%s/%s/commits/%s/comments",
		url.PathEscape(c.owner), url.PathEscape(c.repo), url.PathEscape(sha))
	payload := map[string]any{"body": body}
	if filePath != "" {
		payload["path"] = filePath
	}
	if position != nil {
		payload["position"] = *position
	}
	return c.postJSON(ctx, endpoint, payload)
}

func (c *Client) AddReaction(ctx context.Context, eventType domain.EventType, commentID int64, content string) error {
	var path string
	switch eventType {
	case domain.EventTypeIssueComment:
		path = fmt.Sprintf("/repos/%s/%s/issues/comments/%d/reactions",
			url.PathEscape(c.owner), url.PathEscape(c.repo), commentID)
	case domain.EventTypePRReviewComment:
		path = fmt.Sprintf("/repos/%s/%s/pulls/comments/%d/reactions",
			url.PathEscape(c.owner), url.PathEscape(c.repo), commentID)
	case domain.EventTypeCommitComment:
		path = fmt.Sprintf("/repos/%s/%s/comments/%d/reactions",
			url.PathEscape(c.owner), url.PathEscape(c.repo), commentID)
	case domain.EventTypePRReview:
		// GitHub REST API does not support reactions on pull request reviews.
		return nil
	default:
		return fmt.Errorf("unsupported event type for reaction: %s", eventType)
	}
	return c.postJSON(ctx, path, map[string]string{"content": content})
}

// AddReactionByNodeID adds a reaction via GitHub's GraphQL API (used for pull_request_review,
// which has no REST reactions endpoint).
func (c *Client) AddReactionByNodeID(ctx context.Context, nodeID, content string) error {
	if strings.TrimSpace(nodeID) == "" {
		return fmt.Errorf("node_id must not be empty")
	}
	payload := map[string]any{
		"query": `mutation($subjectId: ID!, $content: ReactionContent!) { addReaction(input: {subjectId: $subjectId, content: $content}) { reaction { content } } }`,
		"variables": map[string]string{
			"subjectId": nodeID,
			"content":   graphqlReactionContent(content),
		},
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	fullURL := c.baseURL + "/graphql"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, fullURL, bytes.NewReader(data))
	if err != nil {
		return err
	}
	if err := c.setHeaders(ctx, req); err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	c.logRateLimit(resp, fullURL)

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &APIError{
			StatusCode: resp.StatusCode,
			Method:     http.MethodPost,
			URL:        fullURL,
			Body:       strings.TrimSpace(string(raw)),
		}
	}
	var gqlResp struct {
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(raw, &gqlResp); err != nil {
		return fmt.Errorf("decode graphql response: %w", err)
	}
	if len(gqlResp.Errors) > 0 {
		msgs := make([]string, 0, len(gqlResp.Errors))
		for _, e := range gqlResp.Errors {
			msgs = append(msgs, e.Message)
		}
		return fmt.Errorf("github graphql addReaction failed: %s", strings.Join(msgs, "; "))
	}
	return nil
}

func graphqlReactionContent(content string) string {
	switch strings.ToLower(strings.TrimSpace(content)) {
	case "eyes":
		return "EYES"
	case "+1":
		return "THUMBS_UP"
	case "-1":
		return "THUMBS_DOWN"
	case "laugh":
		return "LAUGH"
	case "confused":
		return "CONFUSED"
	case "heart":
		return "HEART"
	case "hooray":
		return "HOORAY"
	case "rocket":
		return "ROCKET"
	default:
		return strings.ToUpper(strings.TrimSpace(content))
	}
}

func (c *Client) setHeaders(ctx context.Context, req *http.Request) error {
	tok, err := c.tokenProvider.Token(ctx)
	if err != nil {
		return fmt.Errorf("obtain github token: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", apiVersion)
	req.Header.Set("User-Agent", "pr-agy-bot")
	return nil
}

func (c *Client) logRateLimit(resp *http.Response, rawURL string) {
	remStr := resp.Header.Get("X-RateLimit-Remaining")
	if remStr == "" {
		return
	}
	rem, err := strconv.Atoi(remStr)
	if err == nil && rem < 50 {
		c.logger.Warn("github rate limit low",
			"remaining", rem,
			"reset", resp.Header.Get("X-RateLimit-Reset"),
			"url", rawURL,
		)
	}
}

func (c *Client) postJSON(ctx context.Context, path string, payload any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	fullURL := c.baseURL + path
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, fullURL, bytes.NewReader(data))
	if err != nil {
		return err
	}
	if err := c.setHeaders(ctx, req); err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	c.logRateLimit(resp, fullURL)

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return &APIError{
			StatusCode: resp.StatusCode,
			Method:     http.MethodPost,
			URL:        fullURL,
			Body:       strings.TrimSpace(string(body)),
		}
	}
	return nil
}

func (c *Client) getRawWithETag(ctx context.Context, fullURL string, useETag bool) (body []byte, nextURL string, notModified bool, err error) {
	var cached queue.ETagEntry
	var hasCache bool
	if useETag && c.etagStore != nil {
		cached, hasCache, err = c.etagStore.GetETag(ctx, fullURL)
		if err != nil {
			c.logger.Warn("failed reading etag cache", "url", fullURL, "error", err)
			hasCache = false
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fullURL, nil)
	if err != nil {
		return nil, "", false, err
	}
	if err := c.setHeaders(ctx, req); err != nil {
		return nil, "", false, err
	}
	if hasCache && cached.ETag != "" {
		req.Header.Set("If-None-Match", cached.ETag)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, "", false, err
	}
	defer func() { _ = resp.Body.Close() }()
	c.logRateLimit(resp, fullURL)

	if resp.StatusCode == http.StatusNotModified && hasCache {
		return cached.Body, cached.NextURL, true, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, "", false, &APIError{
			StatusCode: resp.StatusCode,
			Method:     http.MethodGet,
			URL:        fullURL,
			Body:       strings.TrimSpace(string(errBody)),
		}
	}

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, "", false, err
	}
	nextURL = parseNextLink(resp.Header.Get("Link"))

	if etag := resp.Header.Get("ETag"); useETag && c.etagStore != nil && etag != "" {
		if saveErr := c.etagStore.SaveETag(ctx, queue.ETagEntry{
			Endpoint: fullURL,
			ETag:     etag,
			Body:     raw,
			NextURL:  nextURL,
		}); saveErr != nil {
			c.logger.Warn("failed saving etag cache", "url", fullURL, "error", saveErr)
		}
	}

	return raw, nextURL, false, nil
}

func getJSON[T any](ctx context.Context, c *Client, path string, useETag bool) (T, bool, error) {
	var zero T
	fullURL := c.baseURL + path
	raw, _, notModified, err := c.getRawWithETag(ctx, fullURL, useETag)
	if err != nil {
		return zero, false, err
	}
	var out T
	if err := json.Unmarshal(raw, &out); err != nil {
		return zero, false, fmt.Errorf("decode %s: %w", fullURL, err)
	}
	return out, notModified, nil
}

func getPaginatedJSON[T any](ctx context.Context, c *Client, path string, useETag bool) ([]T, bool, error) {
	nextURL := c.baseURL + path
	var all []T
	allNotModified := true

	const maxPages = 50
	for page := 0; page < maxPages && nextURL != ""; page++ {
		raw, next, notMod, err := c.getRawWithETag(ctx, nextURL, useETag)
		if err != nil {
			return nil, false, err
		}
		if !notMod {
			allNotModified = false
		}
		var items []T
		if err := json.Unmarshal(raw, &items); err != nil {
			return nil, false, fmt.Errorf("decode page %s: %w", nextURL, err)
		}
		all = append(all, items...)
		nextURL = next
	}
	return all, allNotModified, nil
}

func parseNextLink(linkHeader string) string {
	if linkHeader == "" {
		return ""
	}
	m := nextLinkRE.FindStringSubmatch(linkHeader)
	if len(m) == 2 {
		return m[1]
	}
	return ""
}
