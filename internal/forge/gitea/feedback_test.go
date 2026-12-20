package gitea

import (
	"slices"
	"testing"
	"time"

	"github.com/owainlewis/machinist/internal/forge"
)

func TestFeedbackKeepsWhatAReviewerAsked(t *testing.T) {
	fake, client := newFakeGitea(t)
	base := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	at := func(minutes int) time.Time { return base.Add(time.Duration(minutes) * time.Minute) }
	stamp := func(minutes int) string { return at(minutes).Format(time.RFC3339) }
	user := func(login string) map[string]string { return map[string]string{"login": login} }
	fake.Pulls = []*fakePull{{Number: 7, Head: "machinist/t_1", State: "open", Comments: []fakeComment{
		{ID: 10, User: "alice", Body: "before the window", At: at(-1)},
		{ID: 11, User: "alice", Body: "rename X", At: at(0)},
		{ID: 12, User: "bob", Body: "  ", At: at(1)},
		{ID: 13, User: "alice", Body: forge.Mark("Machinist's verdict"), At: at(2)},
	}}}
	fake.Reviews = []map[string]any{
		{"id": 1, "user": user("alice"), "state": "REQUEST_CHANGES", "body": "please split it", "comments_count": 1, "submitted_at": stamp(5)},
		{"id": 2, "user": user("carol"), "state": "APPROVED", "body": "lgtm", "comments_count": 1, "submitted_at": stamp(6)},
		{"id": 3, "user": user("bob"), "state": "COMMENT", "body": "", "comments_count": 1, "submitted_at": stamp(7)},
		{"id": 4, "user": user("dave"), "state": "REQUEST_CHANGES", "body": "dismissed", "dismissed": true, "comments_count": 1, "submitted_at": stamp(8)},
		{"id": 5, "user": user("erin"), "state": "PENDING", "body": "draft", "comments_count": 0},
		{"id": 6, "user": user("alice"), "state": "COMMENT", "body": "an older review", "comments_count": 1, "submitted_at": stamp(-30)},
		{"id": 8, "user": user("frank"), "state": "REQUEST_REVIEW", "body": "", "comments_count": 0, "submitted_at": stamp(9)},
		{"id": 9, "user": nil, "state": "COMMENT", "body": "from a deleted account", "comments_count": 1, "submitted_at": stamp(11)},
	}
	fake.ReviewComments = map[string][]map[string]any{
		// Drafted before the review was submitted, so it counts from then.
		"1": {{"id": 20, "user": user("alice"), "body": "inline on b", "path": "f.go", "position": 2, "created_at": stamp(4)}},
		// Gitea hangs a reply in a thread from the review that opened it, so
		// alice's later reply counts though carol approved.
		"2": {
			{"id": 21, "user": user("carol"), "body": "nit", "path": "f.go", "position": 3, "created_at": stamp(6)},
			{"id": 24, "user": user("alice"), "body": "fix the nit too", "path": "f.go", "position": 3, "created_at": stamp(12)},
		},
		"4": {
			{"id": 25, "user": user("dave"), "body": "dismissed inline", "path": "f.go", "position": 1, "created_at": stamp(8)},
			{"id": 26, "user": user("alice"), "body": forge.Mark("a marked reply"), "path": "f.go", "position": 1, "created_at": stamp(13)},
		},
		"9": {{"id": 27, "user": user("bob"), "body": "reply to a deleted account", "path": "f.go", "position": 5, "created_at": stamp(14)}},
		// A line on the old side of the diff.
		"3": {{"id": 22, "user": user("bob"), "body": "why remove this?", "path": "g.go", "position": 0, "original_position": 9, "created_at": stamp(7)}},
		// A reply, after the window opened, on a review from before it.
		"6": {{"id": 23, "user": user("alice"), "body": "still wrong", "path": "f.go", "position": 4, "created_at": stamp(10)}},
	}

	// Gitea keeps whole seconds, so since counts from its own.
	feedback, err := client.Feedback(t.Context(), "owner/repo", 7, at(0).Add(700*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	want := []forge.Feedback{
		{ID: "comment-11", Kind: forge.FeedbackComment, Login: "alice", Body: "rename X", At: at(0)},
		{ID: "review-1", Kind: forge.FeedbackReview, Login: "alice", Body: "please split it", At: at(5)},
		{ID: "inline-20", Kind: forge.FeedbackInline, Login: "alice", Body: "inline on b", Path: "f.go", Line: 2, At: at(5)},
		{ID: "inline-22", Kind: forge.FeedbackInline, Login: "bob", Body: "why remove this?", Path: "g.go", Line: 9, At: at(7)},
		{ID: "inline-23", Kind: forge.FeedbackInline, Login: "alice", Body: "still wrong", Path: "f.go", Line: 4, At: at(10)},
		{ID: "inline-24", Kind: forge.FeedbackInline, Login: "alice", Body: "fix the nit too", Path: "f.go", Line: 3, At: at(12)},
		{ID: "inline-27", Kind: forge.FeedbackInline, Login: "bob", Body: "reply to a deleted account", Path: "f.go", Line: 5, At: at(14)},
	}
	if !slices.EqualFunc(feedback, want, sameFeedback) {
		t.Fatalf("Feedback =\n%+v\nwant\n%+v", feedback, want)
	}
}

func TestFeedbackFailsOnAnUnreadableReview(t *testing.T) {
	fake, client := newFakeGitea(t)
	fake.Pulls = []*fakePull{{Number: 7, Head: "machinist/t_1", State: "open"}}
	fake.Reviews = []map[string]any{{"id": 1, "user": map[string]string{"login": "alice"}, "state": "COMMENT", "body": "see inline", "comments_count": 1, "submitted_at": "2026-12-20T09:00:00Z"}}
	fake.Fail["GET /pulls/7/reviews/1/comments"] = 500
	if feedback, err := client.Feedback(t.Context(), "owner/repo", 7, time.Time{}); err == nil {
		t.Fatalf("Feedback = %+v; want the error, not part of the feedback", feedback)
	}
}

func sameFeedback(a, b forge.Feedback) bool {
	return a.ID == b.ID && a.Kind == b.Kind && a.Login == b.Login && a.Body == b.Body && a.Path == b.Path && a.Line == b.Line && a.At.Equal(b.At)
}
