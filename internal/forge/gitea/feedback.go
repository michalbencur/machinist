package gitea

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/owainlewis/machinist/internal/forge"
)

// giteaUser is the author of a comment or review. Gitea leaves it out for a
// deleted account.
type giteaUser struct {
	Login string `json:"login"`
}

// Feedback reads a pull request's conversation comments, its reviews and
// their inline comments. Gitea cannot hide a comment, so none is left out
// for that. A deleted account's feedback comes from Gitea's "Ghost" user.
func (f *Forge) Feedback(ctx context.Context, repository string, number int, since time.Time) ([]forge.Feedback, error) {
	since = since.UTC().Truncate(time.Second)
	comments, err := f.conversation(ctx, repository, number, since)
	if err != nil {
		return nil, err
	}
	reviews, err := f.reviewFeedback(ctx, repository, number, since)
	if err != nil {
		return nil, err
	}
	return forge.SortFeedback(append(comments, reviews...)), nil
}

// conversation reads the comments on a pull request's conversation. Gitea's
// since matches a comment's last edit, so a comment edited after since but
// left before it is dropped here.
func (f *Forge) conversation(ctx context.Context, repository string, number int, since time.Time) ([]forge.Feedback, error) {
	path, err := repositoryPath(repository, "issues", strconv.Itoa(number), "comments")
	if err != nil {
		return nil, err
	}
	query := url.Values{}
	if !since.IsZero() {
		query.Set("since", since.Format(time.RFC3339))
	}
	found, err := listWhole[struct {
		ID        int64      `json:"id"`
		User      *giteaUser `json:"user"`
		Body      string     `json:"body"`
		CreatedAt time.Time  `json:"created_at"`
	}](ctx, f, "read comments", path, query)
	if err != nil {
		return nil, err
	}
	var feedback []forge.Feedback
	for _, comment := range found {
		if comment.User == nil || !forge.Said(comment.Body) || comment.CreatedAt.Before(since) {
			continue
		}
		feedback = append(feedback, forge.Feedback{
			ID:    "comment-" + strconv.FormatInt(comment.ID, 10),
			Kind:  forge.FeedbackComment,
			Login: comment.User.Login,
			Body:  comment.Body,
			At:    comment.CreatedAt,
		})
	}
	return feedback, nil
}

// reviewFeedback reads the reviews that request changes or comment, and the
// inline comments of each. Gitea hangs a reply in an inline thread from the
// review that opened the thread, so the comments of every submitted review
// are read, whenever it was submitted and whatever it decided, and a reply
// left after an approving or dismissed review still counts.
func (f *Forge) reviewFeedback(ctx context.Context, repository string, number int, since time.Time) ([]forge.Feedback, error) {
	path, err := repositoryPath(repository, "pulls", strconv.Itoa(number), "reviews")
	if err != nil {
		return nil, err
	}
	reviews, err := listWhole[struct {
		ID            int64      `json:"id"`
		User          *giteaUser `json:"user"`
		State         string     `json:"state"`
		Body          string     `json:"body"`
		Dismissed     bool       `json:"dismissed"`
		CommentsCount int        `json:"comments_count"`
		SubmittedAt   *time.Time `json:"submitted_at"`
	}](ctx, f, "list reviews", path, nil)
	if err != nil {
		return nil, err
	}
	var feedback []forge.Feedback
	for _, review := range reviews {
		if review.State == "PENDING" || review.State == "REQUEST_REVIEW" || review.SubmittedAt == nil {
			continue
		}
		counts := (review.State == "REQUEST_CHANGES" || review.State == "COMMENT") && !review.Dismissed && review.User != nil
		submitted := *review.SubmittedAt
		if counts && forge.Said(review.Body) && !submitted.Before(since) {
			feedback = append(feedback, forge.Feedback{
				ID:    "review-" + strconv.FormatInt(review.ID, 10),
				Kind:  forge.FeedbackReview,
				Login: review.User.Login,
				Body:  review.Body,
				At:    submitted,
			})
		}
		if review.CommentsCount == 0 {
			continue
		}
		inline, err := f.inlineFeedback(ctx, repository, number, review.ID, counts, submitted, since)
		if err != nil {
			return nil, err
		}
		feedback = append(feedback, inline...)
	}
	return feedback, nil
}

// inlineFeedback reads one review's comments on lines of the diff. Those
// submitted with the review count only when the review does, and replies
// left after it always count. Gitea puts a line on the new side in position
// and one on the old side in original_position.
func (f *Forge) inlineFeedback(ctx context.Context, repository string, number int, review int64, counts bool, submitted, since time.Time) ([]forge.Feedback, error) {
	path, err := repositoryPath(repository, "pulls", strconv.Itoa(number), "reviews", strconv.FormatInt(review, 10), "comments")
	if err != nil {
		return nil, err
	}
	var found []struct {
		ID               int64      `json:"id"`
		User             *giteaUser `json:"user"`
		Body             string     `json:"body"`
		Path             string     `json:"path"`
		Position         int        `json:"position"`
		OriginalPosition int        `json:"original_position"`
		CreatedAt        time.Time  `json:"created_at"`
	}
	if err := f.do(ctx, "read review comments", http.MethodGet, path, nil, nil, &found); err != nil {
		return nil, err
	}
	var feedback []forge.Feedback
	for _, comment := range found {
		reply := comment.CreatedAt.After(submitted)
		at := laterOf(comment.CreatedAt, submitted)
		if !counts && !reply || comment.User == nil || !forge.Said(comment.Body) || at.Before(since) {
			continue
		}
		line := comment.Position
		if line == 0 {
			line = comment.OriginalPosition
		}
		feedback = append(feedback, forge.Feedback{
			ID:    "inline-" + strconv.FormatInt(comment.ID, 10),
			Kind:  forge.FeedbackInline,
			Login: comment.User.Login,
			Body:  comment.Body,
			Path:  comment.Path,
			Line:  line,
			At:    at,
		})
	}
	return feedback, nil
}

func laterOf(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
