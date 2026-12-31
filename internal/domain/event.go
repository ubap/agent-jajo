package domain

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// EventType identifies the GitHub comment surface that triggered a job.
type EventType string

const (
	EventTypePRReviewComment EventType = "pull_request_review_comment"
	EventTypeIssueComment    EventType = "issue_comment"
	EventTypePRReview        EventType = "pull_request_review"
	EventTypeCommitComment   EventType = "commit_comment"
)

// BotMarkerPrefix is included in every reply posted by pr-agy-bot to prevent loops.
const BotMarkerPrefix = "<!-- agy-bot reply-to:"

var replyMarkerRE = regexp.MustCompile(`<!--\s*agy-bot\s+reply-to:([a-z_]+):(\d+)\s*-->`)

// CommentEvent is the minimal source-agnostic event emitted by both PollerSource
// and WebhookSource into the SQLite queue.
type CommentEvent struct {
	EventKey  string    `json:"event_key"`
	Repo      string    `json:"repo"`
	Type      EventType `json:"type"`
	PRNumber  int       `json:"pr_number"`
	CommentID int64     `json:"comment_id"`
	RootID    int64     `json:"root_id"`
	CommitSHA string    `json:"commit_sha"`
	Author    string    `json:"author"`
	Body      string    `json:"body"`
	Path      string    `json:"path,omitempty"`
	Position  *int      `json:"position,omitempty"`
	Line      *int      `json:"line,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// MakeEventKey returns the canonical deduplication key for a comment event.
func MakeEventKey(repo string, eventType EventType, commentID int64) string {
	return fmt.Sprintf("%s:%s:%d", strings.ToLower(strings.TrimSpace(repo)), eventType, commentID)
}

// MarkerKey returns "<type>:<comment_id>" for matching reply markers.
func MarkerKey(eventType EventType, commentID int64) string {
	return fmt.Sprintf("%s:%d", eventType, commentID)
}

// ReplyMarker returns the HTML comment marker embedded in bot replies.
func ReplyMarker(eventType EventType, commentID int64) string {
	return fmt.Sprintf("<!-- agy-bot reply-to:%s:%d -->", eventType, commentID)
}

// FormatReplyBody appends the attribution footer and idempotency marker to a response.
func FormatReplyBody(response, model string, eventType EventType, commentID int64) string {
	trimmed := strings.TrimSpace(response)
	if model == "" {
		model = "unknown"
	}
	return fmt.Sprintf("%s\n\n<sub>🤖 Antigravity (%s)</sub>\n%s",
		trimmed, model, ReplyMarker(eventType, commentID))
}

// IsBotComment reports whether the comment body contains the bot's reply marker.
func IsBotComment(body string) bool {
	return strings.Contains(body, BotMarkerPrefix)
}

// ExtractReplyMarkers extracts all "<type>:<comment_id>" marker keys found in body.
func ExtractReplyMarkers(body string) []string {
	matches := replyMarkerRE.FindAllStringSubmatch(body, -1)
	if len(matches) == 0 {
		return nil
	}
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		if len(m) == 3 {
			out = append(out, m[1]+":"+m[2])
		}
	}
	return out
}

// MatchTrigger checks whether body contains fastTrigger or trigger as a standalone token
// (case-insensitive). fastTrigger is checked first so "@gemini-fast" does not match "@gemini".
func MatchTrigger(body, trigger, fastTrigger string) (matched bool, isFast bool) {
	if ft := strings.TrimSpace(fastTrigger); ft != "" && containsTriggerToken(body, ft) {
		return true, true
	}
	if t := strings.TrimSpace(trigger); t != "" && containsTriggerToken(body, t) {
		return true, false
	}
	return false, false
}

func containsTriggerToken(body, token string) bool {
	lowerBody := strings.ToLower(body)
	lowerTok := strings.ToLower(token)
	start := 0
	for {
		idx := strings.Index(lowerBody[start:], lowerTok)
		if idx < 0 {
			return false
		}
		absStart := start + idx
		absEnd := absStart + len(lowerTok)

		leftOK := absStart == 0 || !isIdentChar(lowerBody[absStart-1])
		rightOK := absEnd == len(lowerBody) || !isTriggerTrailingChar(lowerBody[absEnd])
		if leftOK && rightOK {
			return true
		}
		start = absStart + len(lowerTok)
	}
}

func isIdentChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

func isTriggerTrailingChar(b byte) bool {
	return isIdentChar(b) || b == '-'
}

// EventSource produces normalized CommentEvents for the SQLite queue.
type EventSource interface {
	Name() string
	Run(ctx context.Context, emit func(CommentEvent) error) error
}

// PRInfo holds pull request metadata hydrated by the worker.
type PRInfo struct {
	Number  int
	Title   string
	Body    string
	BaseRef string
	HeadRef string
	HeadSHA string
	State   string
	HTMLURL string
}

// CommitInfo holds minimal commit summary data for the prompt.
type CommitInfo struct {
	SHA     string
	Message string
	Author  string
}

// ThreadComment represents a comment in a PR review thread or recent conversation.
type ThreadComment struct {
	ID        int64
	Author    string
	Body      string
	CreatedAt time.Time
	Path      string
	Line      *int
	DiffHunk  string
	IsBot     bool
}

// HydratedContext contains all context gathered by the worker before invoking agy.
type HydratedContext struct {
	Event          CommentEvent
	PR             *PRInfo
	Commits        []CommitInfo
	CheckoutSHA    string
	DiffHunk       string
	Path           string
	Line           *int
	Position       *int
	CommitStat     string
	ThreadComments    []ThreadComment
	RecentComments    []ThreadComment
	ReviewNodeID      string
	ThreadHasBotReply bool
	AlreadyReplied    bool
}
