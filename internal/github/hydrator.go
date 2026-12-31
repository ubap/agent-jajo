package github

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"pr-agy-bot/internal/domain"
)

const (
	maxHydratedCommits  = 50
	maxRecentComments   = 10
)

// Hydrator fetches full PR/thread context from GitHub for a queued CommentEvent.
type Hydrator struct {
	client *Client
}

// NewHydrator creates a Hydrator backed by the GitHub REST client.
func NewHydrator(client *Client) *Hydrator {
	return &Hydrator{client: client}
}

// Hydrate fetches fresh PR metadata, commits, thread history, and checks whether a reply
// marker for ev already exists on GitHub.
func (h *Hydrator) Hydrate(ctx context.Context, ev domain.CommentEvent) (domain.HydratedContext, error) {
	hc := domain.HydratedContext{
		Event:       ev,
		CheckoutSHA: ev.CommitSHA,
		Path:        ev.Path,
		Line:        ev.Line,
		Position:    ev.Position,
	}

	if ev.PRNumber > 0 {
		pr, _, err := h.client.GetPR(ctx, ev.PRNumber, false)
		if err != nil {
			return hc, fmt.Errorf("hydrate PR #%d: %w", ev.PRNumber, err)
		}
		hc.PR = &domain.PRInfo{
			Number:  pr.Number,
			Title:   pr.Title,
			Body:    pr.Body,
			BaseRef: pr.Base.Ref,
			HeadRef: pr.Head.Ref,
			HeadSHA: pr.Head.SHA,
			State:   pr.State,
			HTMLURL: pr.HTMLURL,
		}
		if hc.CheckoutSHA == "" {
			hc.CheckoutSHA = pr.Head.SHA
		}

		commits, _, err := h.client.ListPRCommits(ctx, ev.PRNumber, false)
		if err == nil {
			if len(commits) > maxHydratedCommits {
				commits = commits[len(commits)-maxHydratedCommits:]
			}
			hc.Commits = make([]domain.CommitInfo, 0, len(commits))
			for _, cm := range commits {
				author := cm.Commit.Author.Name
				if cm.Author != nil && cm.Author.Login != "" {
					author = cm.Author.Login
				}
				msg := strings.TrimSpace(strings.Split(cm.Commit.Message, "\n")[0])
				hc.Commits = append(hc.Commits, domain.CommitInfo{
					SHA:     cm.SHA,
					Message: msg,
					Author:  author,
				})
			}
		}
	}

	targetMarker := domain.MarkerKey(ev.Type, ev.CommentID)

	switch ev.Type {
	case domain.EventTypePRReviewComment:
		comments, _, err := h.client.ListPRReviewComments(ctx, ev.PRNumber, false)
		if err != nil {
			return hc, fmt.Errorf("hydrate review comments for PR #%d: %w", ev.PRNumber, err)
		}
		rootID := ev.RootID
		if rootID == 0 {
			rootID = ev.CommentID
		}
		var thread []ReviewComment
		for _, c := range comments {
			for _, mk := range domain.ExtractReplyMarkers(c.Body) {
				if mk == targetMarker {
					hc.AlreadyReplied = true
				}
			}
			cRoot := c.ID
			if c.InReplyToID != nil && *c.InReplyToID > 0 {
				cRoot = *c.InReplyToID
			}
			if cRoot == rootID {
				thread = append(thread, c)
			}
		}
		sort.Slice(thread, func(i, j int) bool {
			if !thread[i].CreatedAt.Equal(thread[j].CreatedAt) {
				return thread[i].CreatedAt.Before(thread[j].CreatedAt)
			}
			return thread[i].ID < thread[j].ID
		})
		for _, c := range thread {
			isBot := domain.IsBotComment(c.Body)
			if isBot && c.ID != ev.CommentID {
				hc.ThreadHasBotReply = true
			}
			line := c.Line
			if line == nil {
				line = c.OriginalLine
			}
			hc.ThreadComments = append(hc.ThreadComments, domain.ThreadComment{
				ID:        c.ID,
				Author:    c.User.Login,
				Body:      c.Body,
				CreatedAt: c.CreatedAt,
				Path:      c.Path,
				Line:      line,
				DiffHunk:  c.DiffHunk,
				IsBot:     isBot,
			})
			if c.ID == ev.CommentID {
				if c.CommitID != "" {
					hc.CheckoutSHA = c.CommitID
				}
				hc.Path = c.Path
				hc.Line = line
				hc.Position = c.Position
				hc.DiffHunk = c.DiffHunk
				hc.Event.Body = c.Body
				hc.Event.Author = c.User.Login
			}
		}
		if hc.CheckoutSHA == "" && hc.PR != nil {
			hc.CheckoutSHA = hc.PR.HeadSHA
		}

	case domain.EventTypeIssueComment, domain.EventTypePRReview:
		if ev.Type == domain.EventTypePRReview {
			if rev, revErr := h.client.GetPRReview(ctx, ev.PRNumber, ev.CommentID); revErr == nil {
				hc.ReviewNodeID = rev.NodeID
			}
		}
		comments, _, err := h.client.ListIssueComments(ctx, ev.PRNumber, false)
		if err != nil {
			return hc, fmt.Errorf("hydrate issue comments for PR #%d: %w", ev.PRNumber, err)
		}
		for _, c := range comments {
			for _, mk := range domain.ExtractReplyMarkers(c.Body) {
				if mk == targetMarker {
					hc.AlreadyReplied = true
				}
			}
		}
		sort.Slice(comments, func(i, j int) bool {
			if !comments[i].CreatedAt.Equal(comments[j].CreatedAt) {
				return comments[i].CreatedAt.Before(comments[j].CreatedAt)
			}
			return comments[i].ID < comments[j].ID
		})
		start := 0
		if len(comments) > maxRecentComments {
			start = len(comments) - maxRecentComments
		}
		for _, c := range comments[start:] {
			hc.RecentComments = append(hc.RecentComments, domain.ThreadComment{
				ID:        c.ID,
				Author:    c.User.Login,
				Body:      c.Body,
				CreatedAt: c.CreatedAt,
				IsBot:     domain.IsBotComment(c.Body),
			})
		}
		if hc.PR != nil && hc.PR.HeadSHA != "" {
			hc.CheckoutSHA = hc.PR.HeadSHA
		}

	case domain.EventTypeCommitComment:
		if ev.CommitSHA == "" {
			return hc, fmt.Errorf("commit comment %d missing commit_sha", ev.CommentID)
		}
		comments, _, err := h.client.ListCommitComments(ctx, ev.CommitSHA, false)
		if err != nil {
			return hc, fmt.Errorf("hydrate commit comments for %s: %w", ev.CommitSHA, err)
		}
		for _, c := range comments {
			for _, mk := range domain.ExtractReplyMarkers(c.Body) {
				if mk == targetMarker {
					hc.AlreadyReplied = true
				}
			}
			if c.ID == ev.CommentID {
				hc.Path = c.Path
				hc.Position = c.Position
				hc.Line = c.Line
				hc.Event.Body = c.Body
				hc.Event.Author = c.User.Login
			}
		}
		sort.Slice(comments, func(i, j int) bool {
			if !comments[i].CreatedAt.Equal(comments[j].CreatedAt) {
				return comments[i].CreatedAt.Before(comments[j].CreatedAt)
			}
			return comments[i].ID < comments[j].ID
		})
		if hc.Path != "" && hc.Position != nil {
			for _, c := range comments {
				if c.Path == hc.Path && c.Position != nil && *c.Position == *hc.Position {
					isBot := domain.IsBotComment(c.Body)
					if isBot && c.ID != ev.CommentID {
						hc.ThreadHasBotReply = true
					}
					hc.ThreadComments = append(hc.ThreadComments, domain.ThreadComment{
						ID:        c.ID,
						Author:    c.User.Login,
						Body:      c.Body,
						CreatedAt: c.CreatedAt,
						Path:      c.Path,
						Line:      c.Line,
						IsBot:     isBot,
					})
				}
			}
		}
		start := 0
		if len(comments) > maxRecentComments {
			start = len(comments) - maxRecentComments
		}
		for _, c := range comments[start:] {
			hc.RecentComments = append(hc.RecentComments, domain.ThreadComment{
				ID:        c.ID,
				Author:    c.User.Login,
				Body:      c.Body,
				CreatedAt: c.CreatedAt,
				Path:      c.Path,
				Line:      c.Line,
				IsBot:     domain.IsBotComment(c.Body),
			})
		}
		hc.CheckoutSHA = ev.CommitSHA
	}

	return hc, nil
}
