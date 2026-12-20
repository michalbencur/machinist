package sources

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/owainlewis/machinist/internal/forge"
	"github.com/owainlewis/machinist/internal/forge/gitea"
)

// GiteaAPI is what GiteaIssues needs from a Gitea server. *gitea.Forge has
// it.
type GiteaAPI interface {
	LabeledIssues(ctx context.Context, repository, label string, since time.Time) ([]gitea.TrackedIssue, error)
	IssueByNumber(ctx context.Context, repository string, number int) (gitea.TrackedIssue, error)
	LabelAdder(ctx context.Context, repository string, number int, label string) (string, time.Time, error)
	IssueComments(ctx context.Context, repository string, since, until time.Time) ([]gitea.IssueComment, error)
	SetIssueOpen(ctx context.Context, repository string, number int, open bool) error
	AddLabel(ctx context.Context, repository string, number int, label forge.Label) error
	RemoveLabel(ctx context.Context, repository string, number int, name string) error
	PostComment(ctx context.Context, repository string, number int, body string) error
}

var _ GiteaAPI = (*gitea.Forge)(nil)

// giteaLabelColor is the color of a label Machinist has to create.
const giteaLabelColor = "5319e7"

// GiteaIssues watches open Gitea issues carrying Label across Repositories,
// the same way GitHubIssues watches GitHub's: the timeline says who added the
// label, people's comments are replies, and Machinist writes its progress
// back. It implements Tracker.
type GiteaIssues struct {
	API GiteaAPI
	// Repositories are the owner/name repositories to watch.
	Repositories []string
	// Label is the trigger label name. Defaults to "machinist".
	Label string
	// InProgressLabel, when non-empty, is added on Start and removed on
	// Return, Fail and Finish.
	InProgressLabel string
}

var _ Tracker = (*GiteaIssues)(nil)

func (g *GiteaIssues) Name() string { return "gitea" }

func (g *GiteaIssues) label() string {
	if label := strings.TrimSpace(g.Label); label != "" {
		return label
	}
	return defaultGitHubLabel
}

// Assignments lists open issues carrying the label that were updated after
// since, oldest first, each with who added the label. An issue whose
// adder cannot be known has no Actor, so it starts nothing.
func (g *GiteaIssues) Assignments(ctx context.Context, since time.Time) ([]Assignment, error) {
	label := g.label()
	var assignments []Assignment
	for _, repo := range g.Repositories {
		if err := validateGitHubRepo(repo); err != nil {
			return nil, err
		}
		issues, err := g.API.LabeledIssues(ctx, repo, label, since)
		if err != nil {
			return nil, giteaError(err)
		}
		for _, issue := range issues {
			if !hasLabel(issue.Labels, label) {
				continue
			}
			actor, givenAt, err := g.API.LabelAdder(ctx, repo, issue.Number, label)
			if err != nil {
				return nil, giteaError(err)
			}
			ref := formatGitHubIssue(repo, issue.Number)
			assignments = append(assignments, Assignment{
				Key:        "gitea:" + ref,
				Issue:      ref,
				Identifier: ref,
				Title:      issue.Title,
				Body:       issue.Body,
				URL:        issue.URL,
				Repo:       repo,
				Labels:     issue.Labels,
				Actor:      actor,
				GivenAt:    givenAt,
				UpdatedAt:  issue.UpdatedAt,
			})
		}
	}
	sort.SliceStable(assignments, func(a, b int) bool {
		return assignments[a].UpdatedAt.Before(assignments[b].UpdatedAt)
	})
	return assignments, nil
}

// Start reopens the issue if someone closed it, makes sure it carries the
// trigger label and the in-progress label, and says Machinist is on it.
func (g *GiteaIssues) Start(ctx context.Context, issue string) error {
	repo, number, err := parseGitHubIssue(issue)
	if err != nil {
		return err
	}
	current, err := g.API.IssueByNumber(ctx, repo, number)
	if err != nil {
		return giteaError(err)
	}
	if !current.Open {
		if err := g.API.SetIssueOpen(ctx, repo, number, true); err != nil {
			return giteaError(err)
		}
	}
	wanted := []string{g.label()}
	if inProgress := strings.TrimSpace(g.InProgressLabel); inProgress != "" {
		wanted = append(wanted, inProgress)
	}
	for _, name := range wanted {
		if hasLabel(current.Labels, name) {
			continue
		}
		if err := g.API.AddLabel(ctx, repo, number, forge.Label{Name: name, Color: giteaLabelColor}); err != nil {
			return giteaError(err)
		}
	}
	return g.Comment(ctx, issue, githubStartComment)
}

// Replies returns comments people, not Machinist, left on open issues that
// carry the label, created after since and, unless until is zero, no later
// than until, oldest first.
func (g *GiteaIssues) Replies(ctx context.Context, since, until time.Time) ([]Reply, error) {
	label := g.label()
	var replies []Reply
	for _, repo := range g.Repositories {
		if err := validateGitHubRepo(repo); err != nil {
			return nil, err
		}
		comments, err := g.API.IssueComments(ctx, repo, since, until)
		if errors.Is(err, gitea.ErrIncomplete) {
			return nil, fmt.Errorf("gitea: replies in %s since %s: %w", repo, since.Format(time.RFC3339), ErrTooManyReplies)
		}
		if err != nil {
			return nil, giteaError(err)
		}
		// Each issue is read once, to keep only replies on issues that are
		// still open and still given to Machinist.
		assigned := map[int]bool{}
		for _, comment := range comments {
			if strings.TrimSpace(comment.Body) == "" || strings.Contains(comment.Body, githubCommentMarker) {
				continue
			}
			open, seen := assigned[comment.Issue]
			if !seen {
				issue, err := g.API.IssueByNumber(ctx, repo, comment.Issue)
				switch {
				case forge.IsNotFound(err):
				case err != nil:
					return nil, giteaError(err)
				default:
					open = issue.Open && hasLabel(issue.Labels, label)
				}
				assigned[comment.Issue] = open
			}
			if !open {
				continue
			}
			ref := formatGitHubIssue(repo, comment.Issue)
			replies = append(replies, Reply{
				Key:       "gitea:" + ref,
				ID:        strconv.FormatInt(comment.ID, 10),
				Issue:     ref,
				Author:    comment.Author,
				Body:      comment.Body,
				CreatedAt: comment.CreatedAt,
			})
		}
	}
	sort.SliceStable(replies, func(a, b int) bool {
		return replies[a].CreatedAt.Before(replies[b].CreatedAt)
	})
	return replies, nil
}

// Comment posts body on the issue, with the marker that keeps Machinist from
// reading its own comments as replies.
func (g *GiteaIssues) Comment(ctx context.Context, issue, body string) error {
	repo, number, err := parseGitHubIssue(issue)
	if err != nil {
		return err
	}
	return giteaError(g.API.PostComment(ctx, repo, number, markComment(body)))
}

// Return takes off the in-progress label and comments, because the job ended
// with no pull request.
func (g *GiteaIssues) Return(ctx context.Context, issue, comment string) error {
	if err := g.removeInProgress(ctx, issue); err != nil {
		return err
	}
	return g.Comment(ctx, issue, comment)
}

// Fail takes off the in-progress label and says why the job failed. The
// trigger label stays, so a reply can run the job again.
func (g *GiteaIssues) Fail(ctx context.Context, issue, reason string) error {
	if err := g.removeInProgress(ctx, issue); err != nil {
		return err
	}
	return g.Comment(ctx, issue, issueFailComment(reason))
}

// Finish takes off both labels, closes the issue and says why.
func (g *GiteaIssues) Finish(ctx context.Context, issue string) error {
	repo, number, err := parseGitHubIssue(issue)
	if err != nil {
		return err
	}
	if err := g.API.RemoveLabel(ctx, repo, number, g.label()); err != nil {
		return giteaError(err)
	}
	if err := g.removeInProgress(ctx, issue); err != nil {
		return err
	}
	if err := g.API.SetIssueOpen(ctx, repo, number, false); err != nil {
		return giteaError(err)
	}
	return g.Comment(ctx, issue, githubFinishComment)
}

// States reads whether each issue is open and still carries the label. A
// deleted issue is left out.
func (g *GiteaIssues) States(ctx context.Context, issues []string) (map[string]IssueState, error) {
	label := g.label()
	states := make(map[string]IssueState, len(issues))
	for _, ref := range issues {
		repo, number, err := parseGitHubIssue(ref)
		if err != nil {
			return nil, err
		}
		issue, err := g.API.IssueByNumber(ctx, repo, number)
		if forge.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, giteaError(err)
		}
		states[ref] = IssueState{Assigned: hasLabel(issue.Labels, label), Active: issue.Open}
	}
	return states, nil
}

func (g *GiteaIssues) removeInProgress(ctx context.Context, issue string) error {
	inProgress := strings.TrimSpace(g.InProgressLabel)
	if inProgress == "" {
		return nil
	}
	repo, number, err := parseGitHubIssue(issue)
	if err != nil {
		return err
	}
	return giteaError(g.API.RemoveLabel(ctx, repo, number, inProgress))
}

// hasLabel reports whether labels holds want, ignoring case as GitHub Issues
// does.
func hasLabel(labels []string, want string) bool {
	for _, label := range labels {
		if strings.EqualFold(label, want) {
			return true
		}
	}
	return false
}

// giteaError marks a rate limit so the poller backs off, as it does for
// every tracker.
func giteaError(err error) error {
	if err != nil && forge.IsRateLimit(err) {
		return fmt.Errorf("%w: %w", ErrRateLimited, err)
	}
	return err
}
