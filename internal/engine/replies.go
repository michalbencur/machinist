package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/owainlewis/machinist/internal/forge"
	"github.com/owainlewis/machinist/internal/tickets"
)

// FeedbackReader reads what people said on a pull request at or after
// since, as forge.Forge's Feedback does.
type FeedbackReader func(ctx context.Context, repository string, number int, since time.Time) ([]forge.Feedback, error)

// prRepliesCursor is the store's cursor source for pull request replies.
// Each job keeps its own cursor, under its ID.
const prRepliesCursor = "pr-replies"

// prReplyUsers is github.pr_reply_users, and when that list was last
// turned on.
func (e *Engine) prReplyUsers() ([]string, time.Time) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.PRReplyUsers, e.prRepliesOn
}

// forgetPRReplies drops every job's reply cursor once while
// github.pr_reply_users is empty, at startup or after a reload turned it
// off. Turned on again, each job starts from then, so what was said while
// it was off never runs a job.
func (e *Engine) forgetPRReplies(ctx context.Context) error {
	e.mu.RLock()
	done := len(e.PRReplyUsers) > 0 || e.prCursorsCleared
	e.mu.RUnlock()
	if done {
		return nil
	}
	if err := e.Store.DeleteCursors(ctx, prRepliesCursor); err != nil {
		return err
	}
	e.mu.Lock()
	if len(e.PRReplyUsers) == 0 {
		e.prCursorsCleared = true
	}
	e.mu.Unlock()
	return nil
}

// replyOnPR runs an ended job again when someone in github.pr_reply_users
// commented on or reviewed its open pull request since the job's cursor.
// A job still running keeps its cursor, so feedback left meanwhile goes into
// its next run.
//
// The cursor starts at the later of the pull request's opening and when
// pr_reply_users was turned on, so turning it on never replays old
// discussion. It then moves to the newest feedback read. Forges keep whole
// seconds, so feedback in the cursor's second is read again, and its key
// keeps it from running the job twice. A pull request that has not changed
// since the cursor's second is not read, which keeps the forge's API budget
// for pull requests that have.
func (e *Engine) replyOnPR(ctx context.Context, ticket tickets.Ticket, pr *PR) error {
	users, on := e.prReplyUsers()
	if len(users) == 0 || e.Feedback == nil || ticket.State == tickets.StateWorking || ticket.State == tickets.StateWaiting {
		return nil
	}
	since, found, err := e.Store.Cursor(ctx, prRepliesCursor, ticket.ID)
	if err != nil {
		return err
	}
	if !found {
		since = on
		if pr.OpenedAt.After(since) {
			since = pr.OpenedAt
		}
		if err := e.Store.SetCursor(ctx, prRepliesCursor, ticket.ID, since); err != nil {
			return err
		}
	}
	if !pr.UpdatedAt.IsZero() && pr.UpdatedAt.Before(since.Truncate(time.Second)) {
		return nil
	}
	feedback, err := e.Feedback(ctx, ticket.Repo, pr.Number, since)
	if err != nil {
		return fmt.Errorf("feedback: %w", err)
	}
	handle := e.handle()
	cursor := since
	var comments []tickets.Comment
	var authors []string
	seen := map[string]bool{}
	for _, item := range feedback {
		cursor = maxTime(cursor, item.At)
		key := prReplyKey(e.Site, ticket.Repo, pr.Number, item.ID)
		if seen[key] {
			continue
		}
		seen[key] = true
		if _, err := e.Store.TicketBySourceKey(ctx, key); err == nil {
			continue
		} else if !errors.Is(err, tickets.ErrNotFound) {
			return err
		}
		if !listed(users, item.Login) || strings.EqualFold(item.Login, handle) {
			if !e.prIgnored[key] {
				e.logf("machinist: job %s: pull request #%d: %s by %q ignored: not in github.pr_reply_users\n", ticket.ID, pr.Number, feedbackNoun(item.Kind), item.Login)
				if e.prIgnored == nil {
					e.prIgnored = map[string]bool{}
				}
				e.prIgnored[key] = true
			}
			continue
		}
		comments = append(comments, tickets.Comment{Body: replyBody(pr.Number, item), Key: key})
		if !slices.Contains(authors, item.Login) {
			authors = append(authors, item.Login)
		}
	}
	if len(comments) > 0 {
		// The log names each comment's author. A look with replies from
		// several people is one touch, credited to the forge.
		by := string(e.Site.Resolved().Kind)
		if len(authors) == 1 {
			by = authors[0]
		}
		_, err := e.Store.Reply(ctx, ticket.ID, by, comments)
		if errors.Is(err, tickets.ErrStillWorking) {
			// Another run of the job, or another job on its issue, is
			// active: the next look reads these again.
			if !e.prWaiting[ticket.ID] {
				e.logf("machinist: job %s: pull request #%d: replies from %s wait: the job or another job on its issue is running\n", ticket.ID, pr.Number, strings.Join(authors, ", "))
				if e.prWaiting == nil {
					e.prWaiting = map[string]bool{}
				}
				e.prWaiting[ticket.ID] = true
			}
			return nil
		}
		if err != nil {
			return err
		}
		delete(e.prWaiting, ticket.ID)
		e.logf("machinist: job %s: pull request #%d: %d %s from %s ran it again\n", ticket.ID, pr.Number, len(comments), plural(len(comments), "reply", "replies"), strings.Join(authors, ", "))
	}
	if cursor.After(since) {
		return e.Store.SetCursor(ctx, prRepliesCursor, ticket.ID, cursor)
	}
	return nil
}

// prReplyKey names one piece of feedback across every forge, repository and
// pull request, so it runs a job once.
func prReplyKey(site forge.Site, repository string, number int, id string) string {
	return fmt.Sprintf("pr-reply:%s:%s#%d:%s", site.Resolved().Kind, repository, number, id)
}

// replyBody is how a piece of feedback reads in the job's log, and so in its
// next run's prompt.
func replyBody(number int, item forge.Feedback) string {
	where := fmt.Sprintf("on pull request #%d", number)
	if item.Kind == forge.FeedbackInline && item.Path != "" {
		where = fmt.Sprintf("on %s of pull request #%d", item.Path, number)
		if item.Line > 0 {
			where = fmt.Sprintf("on %s line %d of pull request #%d", item.Path, item.Line, number)
		}
	}
	return fmt.Sprintf("%s by %s %s:\n\n%s", capitalize(feedbackNoun(item.Kind)), item.Login, where, strings.TrimSpace(item.Body))
}

func feedbackNoun(kind forge.FeedbackKind) string {
	switch kind {
	case forge.FeedbackReview:
		return "review"
	case forge.FeedbackInline:
		return "review comment"
	}
	return "comment"
}

func capitalize(text string) string {
	if text == "" {
		return text
	}
	return strings.ToUpper(text[:1]) + text[1:]
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// listed says whether login is in users, without case.
func listed(users []string, login string) bool {
	return slices.ContainsFunc(users, func(user string) bool { return strings.EqualFold(user, login) })
}

func maxTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}
