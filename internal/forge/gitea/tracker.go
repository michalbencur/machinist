package gitea

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/owainlewis/machinist/internal/forge"
)

// These calls serve Gitea Issues as a source of jobs. They sit outside
// forge.Forge because only that source needs them.

// TrackedIssue is an issue as a source of jobs reads it.
type TrackedIssue struct {
	Number int
	Title  string
	Body   string
	URL    string
	Open   bool
	// Labels are the issue's label names.
	Labels    []string
	UpdatedAt time.Time
}

// IssueComment is one comment on an issue, never a pull request.
type IssueComment struct {
	ID        int64
	Issue     int
	Author    string
	Body      string
	CreatedAt time.Time
}

type issueAnswer struct {
	Number      int       `json:"number"`
	Title       string    `json:"title"`
	Body        string    `json:"body"`
	HTMLURL     string    `json:"html_url"`
	State       string    `json:"state"`
	UpdatedAt   time.Time `json:"updated_at"`
	PullRequest *struct{} `json:"pull_request"`
	Labels      []struct {
		Name string `json:"name"`
	} `json:"labels"`
}

func (answer issueAnswer) tracked() TrackedIssue {
	issue := TrackedIssue{
		Number:    answer.Number,
		Title:     answer.Title,
		Body:      answer.Body,
		URL:       answer.HTMLURL,
		Open:      answer.State == "open",
		UpdatedAt: answer.UpdatedAt,
	}
	for _, label := range answer.Labels {
		if label.Name != "" {
			issue.Labels = append(issue.Labels, label.Name)
		}
	}
	return issue
}

// LabeledIssues lists the open issues carrying label that were updated
// after since, or all of them when since is zero, oldest first. Gitea's since counts its own second, so issues
// updated exactly at since are dropped here, as GitHub Issues drops them. It
// fails with ErrIncomplete rather than return part of the list.
func (f *Forge) LabeledIssues(ctx context.Context, repository, label string, since time.Time) ([]TrackedIssue, error) {
	path, err := repositoryPath(repository, "issues")
	if err != nil {
		return nil, err
	}
	query := url.Values{
		"state":  {"open"},
		"type":   {"issues"},
		"labels": {label},
	}
	if !since.IsZero() {
		query.Set("since", since.UTC().Format(time.RFC3339))
	}
	found, err := listWhole[issueAnswer](ctx, f, "list issues", path, query)
	if err != nil {
		return nil, err
	}
	issues := make([]TrackedIssue, 0, len(found))
	for _, answer := range found {
		// Gitea filters by type, but a pull request must never start a job
		// as an issue, so the answer is checked too.
		if answer.PullRequest != nil || answer.State != "open" || !answer.UpdatedAt.After(since) {
			continue
		}
		issues = append(issues, answer.tracked())
	}
	sort.SliceStable(issues, func(a, b int) bool { return issues[a].UpdatedAt.Before(issues[b].UpdatedAt) })
	return issues, nil
}

// IssueByNumber reads one issue. A pull request's number is not found.
func (f *Forge) IssueByNumber(ctx context.Context, repository string, number int) (TrackedIssue, error) {
	path, err := repositoryPath(repository, "issues", strconv.Itoa(number))
	if err != nil {
		return TrackedIssue{}, err
	}
	var answer issueAnswer
	if err := f.do(ctx, "read issue", http.MethodGet, path, nil, nil, &answer); err != nil {
		return TrackedIssue{}, err
	}
	if answer.PullRequest != nil {
		return TrackedIssue{}, &Error{Operation: "read issue", Status: http.StatusNotFound, Message: "the number belongs to a pull request", kind: forge.ErrorNotFound}
	}
	return answer.tracked(), nil
}

// LabelAdder returns who last added label to an issue, and when. It returns
// no login when the label was removed after that, when the event names no
// user, or when the timeline is too long to read whole, so a caller that
// trusts the login fails closed.
func (f *Forge) LabelAdder(ctx context.Context, repository string, number int, label string) (string, time.Time, error) {
	path, err := repositoryPath(repository, "issues", strconv.Itoa(number), "timeline")
	if err != nil {
		return "", time.Time{}, err
	}
	// The timeline's X-Total-Count is the size of the page, not of the
	// timeline (Gitea 28.5), so it is read until a page comes back empty.
	events, err := listWholeUntilEmpty[struct {
		Type      string    `json:"type"`
		Body      string    `json:"body"`
		CreatedAt time.Time `json:"created_at"`
		User      *struct {
			Login string `json:"login"`
		} `json:"user"`
		Label *struct {
			Name string `json:"name"`
		} `json:"label"`
	}](ctx, f, "read timeline", path, nil)
	if errors.Is(err, ErrIncomplete) {
		return "", time.Time{}, nil
	}
	if err != nil {
		return "", time.Time{}, err
	}
	// Events that share a second keep the timeline's order, so the last
	// event for the label wins.
	var adder string
	var at time.Time
	for _, event := range events {
		if event.Type != "label" || event.Label == nil || !strings.EqualFold(event.Label.Name, label) {
			continue
		}
		adder, at = "", event.CreatedAt
		// Gitea writes "1" in an added label's body and nothing in a removed
		// one's.
		if event.Body == "1" && event.User != nil {
			adder = event.User.Login
		}
	}
	if adder == "" {
		return "", time.Time{}, nil
	}
	return adder, at, nil
}

// IssueComments lists the comments people left on issues, not pull requests,
// created after since and, unless until is zero, no later than until, oldest
// first. It fails with ErrIncomplete rather than return part of them.
//
// Gitea's since and before match a comment's last edit, so a comment created
// inside a window but edited after it is left out of that window, and of
// later ones by its creation time. Only a caller that narrows the window,
// because a span held too many comments, can miss one that way.
func (f *Forge) IssueComments(ctx context.Context, repository string, since, until time.Time) ([]IssueComment, error) {
	path, err := repositoryPath(repository, "issues", "comments")
	if err != nil {
		return nil, err
	}
	// since counts its own second and before does not, so the window is
	// widened here, and the creation time decides below.
	query := url.Values{"since": {since.UTC().Truncate(time.Second).Format(time.RFC3339)}}
	if !until.IsZero() {
		query.Set("before", until.UTC().Truncate(time.Second).Add(time.Second).Format(time.RFC3339))
	}
	found, err := listWhole[struct {
		ID             int64     `json:"id"`
		Body           string    `json:"body"`
		CreatedAt      time.Time `json:"created_at"`
		IssueURL       string    `json:"issue_url"`
		PullRequestURL string    `json:"pull_request_url"`
		User           *struct {
			Login string `json:"login"`
		} `json:"user"`
	}](ctx, f, "list comments", path, query)
	if err != nil {
		return nil, err
	}
	var comments []IssueComment
	for _, comment := range found {
		if comment.PullRequestURL != "" || comment.User == nil || comment.User.Login == "" {
			continue
		}
		if !comment.CreatedAt.After(since) || (!until.IsZero() && comment.CreatedAt.After(until)) {
			continue
		}
		number, ok := issueNumber(comment.IssueURL)
		if !ok {
			continue
		}
		comments = append(comments, IssueComment{
			ID:        comment.ID,
			Issue:     number,
			Author:    comment.User.Login,
			Body:      comment.Body,
			CreatedAt: comment.CreatedAt,
		})
	}
	sort.SliceStable(comments, func(a, b int) bool { return comments[a].CreatedAt.Before(comments[b].CreatedAt) })
	return comments, nil
}

// issueNumber reads the number from an issue's web URL, …/issues/N.
func issueNumber(raw string) (int, bool) {
	parsed, err := url.Parse(raw)
	if err != nil {
		return 0, false
	}
	parts := strings.Split(strings.Trim(parsed.Path, "/"), "/")
	if len(parts) < 2 || parts[len(parts)-2] != "issues" {
		return 0, false
	}
	number, err := strconv.Atoi(parts[len(parts)-1])
	if err != nil || number <= 0 {
		return 0, false
	}
	return number, true
}

// SetIssueOpen opens or closes an issue.
func (f *Forge) SetIssueOpen(ctx context.Context, repository string, number int, open bool) error {
	path, err := repositoryPath(repository, "issues", strconv.Itoa(number))
	if err != nil {
		return err
	}
	state := "closed"
	if open {
		state = "open"
	}
	return f.do(ctx, "update issue", http.MethodPatch, path, nil, map[string]string{"state": state}, nil)
}
