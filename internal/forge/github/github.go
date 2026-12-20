// Package github is the GitHub forge. It translates what the gh command
// reports, such as mergeStateStatus and check buckets, into forge's types.
package github

import (
	"context"
	"strconv"
	"time"

	"github.com/owainlewis/machinist/internal/forge"
	"github.com/owainlewis/machinist/internal/ghclient"
)

// Forge is GitHub, reached through the gh command.
type Forge struct{ client *ghclient.Client }

var _ forge.Forge = Forge{}

// New returns the GitHub forge that works through client.
func New(client *ghclient.Client) Forge { return Forge{client: client} }

func (f Forge) FindPR(ctx context.Context, repository, branch string) (*forge.PRRef, error) {
	found, err := f.client.FindPR(ctx, repository, branch)
	if err != nil || found == nil {
		return nil, err
	}
	return &forge.PRRef{
		Number:    found.Number,
		State:     forge.PRState(found.State),
		MergedAt:  found.MergedAt,
		ClosedAt:  found.ClosedAt,
		CreatedAt: found.CreatedAt,
		UpdatedAt: found.UpdatedAt,
		MergeSHA:  found.MergeSHA,
	}, nil
}

func (f Forge) PullRequest(ctx context.Context, repository string, number int) (forge.PullRequest, error) {
	found, err := f.client.PullRequest(ctx, repository, number)
	if err != nil {
		return forge.PullRequest{}, err
	}
	return forge.PullRequest{
		Number:     found.Number,
		URL:        found.URL,
		State:      forge.PRState(found.State),
		MergeState: MergeState(found.MergeStateStatus),
		Head:       found.HeadRefOid,
	}, nil
}

// MergeState translates GitHub's mergeStateStatus. BLOCKED, UNSTABLE,
// HAS_HOOKS, CLEAN and DRAFT are all ready: a merge either lands or GitHub
// says why not.
func MergeState(status string) forge.MergeState {
	switch status {
	case "DIRTY":
		return forge.MergeConflict
	case "BEHIND":
		return forge.MergeBehind
	case "UNKNOWN":
		return forge.MergeUnknown
	}
	return forge.MergeReady
}

func (f Forge) Checks(ctx context.Context, repository string, number int) ([]forge.Check, error) {
	found, err := f.client.Checks(ctx, repository, number)
	if err != nil {
		return nil, err
	}
	checks := make([]forge.Check, len(found))
	for i, check := range found {
		checks[i] = forge.Check{Name: check.Name, State: CheckState(check.Bucket), Link: check.Link}
	}
	return checks, nil
}

// CheckState translates gh's check bucket. A cancelled check failed.
func CheckState(bucket string) forge.CheckState {
	switch bucket {
	case "pass":
		return forge.CheckPass
	case "fail", "cancel":
		return forge.CheckFail
	case "pending":
		return forge.CheckPending
	}
	return forge.CheckSkipped
}

func (f Forge) Merge(ctx context.Context, repository string, number int, head string) (string, error) {
	return f.client.MergePR(ctx, repository, number, head)
}

func (f Forge) UpdateBranch(ctx context.Context, repository string, number int) error {
	return f.client.UpdateBranch(ctx, repository, number)
}

func (f Forge) Reviews(ctx context.Context, repository string, number int) ([]forge.Review, error) {
	found, err := f.client.Reviews(ctx, repository, number)
	if err != nil {
		return nil, err
	}
	reviews := make([]forge.Review, len(found))
	for i, review := range found {
		reviews[i] = forge.Review(review)
	}
	return reviews, nil
}

func (f Forge) Issue(ctx context.Context, repository string, number int) (forge.Issue, error) {
	found, err := f.client.Issue(ctx, repository, number)
	if err != nil {
		return forge.Issue{}, err
	}
	return forge.Issue{Title: found.Title, Body: found.Body, PullRequest: found.IsPR()}, nil
}

func (f Forge) PostComment(ctx context.Context, repository string, number int, body string) error {
	return f.client.PostComment(ctx, repository, number, body)
}

func (f Forge) RepositoryAccess(ctx context.Context, repository string) (forge.Access, error) {
	found, err := f.client.RepositoryAccess(ctx, repository)
	return forge.Access(found), err
}

func (f Forge) Commit(ctx context.Context, repository, sha string) (forge.Commit, error) {
	found, err := f.client.Commit(ctx, repository, sha)
	if err != nil {
		return forge.Commit{}, err
	}
	commit := forge.Commit{SHA: found.SHA, Parents: make([]forge.CommitParent, len(found.Parents)), Files: make([]forge.CommitFile, len(found.Files))}
	for i, parent := range found.Parents {
		commit.Parents[i] = forge.CommitParent{SHA: parent.SHA}
	}
	for i, file := range found.Files {
		commit.Files[i] = forge.CommitFile(file)
	}
	return commit, nil
}

func (f Forge) Comments(ctx context.Context, repository string, number int) ([]forge.Comment, error) {
	found, err := f.client.Comments(ctx, repository, number)
	if err != nil {
		return nil, err
	}
	comments := make([]forge.Comment, len(found))
	for i, comment := range found {
		comments[i] = forge.Comment{Body: comment.Body, Hidden: comment.IsMinimized}
	}
	return comments, nil
}

func (f Forge) Labels(ctx context.Context, repository string, number int) ([]string, error) {
	return f.client.Labels(ctx, repository, number)
}

func (f Forge) AddLabel(ctx context.Context, repository string, number int, label forge.Label) error {
	return f.client.AddLabel(ctx, repository, number, label.Name, label.Color, label.Description)
}

func (f Forge) RemoveLabel(ctx context.Context, repository string, number int, name string) error {
	return f.client.RemoveLabel(ctx, repository, number, name)
}

func (f Forge) OpenPR(ctx context.Context, repository string, pr forge.NewPR) (int, error) {
	return f.client.CreatePR(ctx, repository, pr.Head, pr.Base, pr.Title, pr.Body)
}

func (f Forge) EditPR(ctx context.Context, repository string, number int, title, body string) error {
	return f.client.EditPR(ctx, repository, number, title, body)
}

// Feedback reads a pull request's comments, reviews and inline comments
// from the REST API, which names an app as name[bot] so that it cannot pass
// for a person of the same name. Only gh pr view says which conversation
// comments someone hid, so it supplies that, matched by node ID. REST does
// not say which inline comments are hidden, so those count. A reply in an
// inline thread is a review of its own on GitHub. An inline comment whose
// review is not listed, because it is still pending, is left out. A deleted
// account's feedback comes from GitHub's "ghost" account.
func (f Forge) Feedback(ctx context.Context, repository string, number int, since time.Time) ([]forge.Feedback, error) {
	shown, err := f.client.Comments(ctx, repository, number)
	if err != nil {
		return nil, err
	}
	hidden := map[string]bool{}
	for _, comment := range shown {
		if comment.IsMinimized {
			hidden[comment.ID] = true
		}
	}
	comments, err := f.client.IssueComments(ctx, repository, number)
	if err != nil {
		return nil, err
	}
	reviews, err := f.client.ReviewDetails(ctx, repository, number)
	if err != nil {
		return nil, err
	}
	inline, err := f.client.ReviewComments(ctx, repository, number)
	if err != nil {
		return nil, err
	}
	since = since.Truncate(time.Second)
	var feedback []forge.Feedback
	keep := func(item forge.Feedback) {
		if item.Login != "" && forge.Said(item.Body) && !item.At.Before(since) {
			feedback = append(feedback, item)
		}
	}
	for _, comment := range comments {
		if hidden[comment.NodeID] {
			continue
		}
		keep(forge.Feedback{ID: "comment-" + strconv.FormatInt(comment.ID, 10), Kind: forge.FeedbackComment, Login: comment.Login, Body: comment.Body, At: comment.CreatedAt})
	}
	submitted := map[int64]time.Time{}
	for _, review := range reviews {
		if review.State != "CHANGES_REQUESTED" && review.State != "COMMENTED" {
			continue
		}
		submitted[review.ID] = review.SubmittedAt
		keep(forge.Feedback{ID: "review-" + strconv.FormatInt(review.ID, 10), Kind: forge.FeedbackReview, Login: review.Login, Body: review.Body, At: review.SubmittedAt})
	}
	for _, comment := range inline {
		at, ok := submitted[comment.Review]
		if !ok {
			continue
		}
		if comment.CreatedAt.After(at) {
			at = comment.CreatedAt
		}
		line := comment.Line
		if line == 0 {
			line = comment.OriginalLine
		}
		keep(forge.Feedback{ID: "inline-" + strconv.FormatInt(comment.ID, 10), Kind: forge.FeedbackInline, Login: comment.Login, Body: comment.Body, Path: comment.Path, Line: line, At: at})
	}
	return forge.SortFeedback(feedback), nil
}
