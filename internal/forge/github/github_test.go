package github

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/owainlewis/machinist/internal/fakegh"
	"github.com/owainlewis/machinist/internal/forge"
	"github.com/owainlewis/machinist/internal/ghclient"
)

func TestMergeStateTranslatesMergeStateStatus(t *testing.T) {
	for status, want := range map[string]forge.MergeState{
		"DIRTY":     forge.MergeConflict,
		"BEHIND":    forge.MergeBehind,
		"UNKNOWN":   forge.MergeUnknown,
		"CLEAN":     forge.MergeReady,
		"BLOCKED":   forge.MergeReady,
		"UNSTABLE":  forge.MergeReady,
		"HAS_HOOKS": forge.MergeReady,
		"DRAFT":     forge.MergeReady,
	} {
		if got := MergeState(status); got != want {
			t.Errorf("MergeState(%q) = %q, want %q", status, got, want)
		}
	}
}

func TestChecksTranslateBuckets(t *testing.T) {
	github := fakegh.Install(t, "bot")
	github.SetChecks([]map[string]string{
		{"name": "test", "bucket": "pass", "link": "https://ci/1"},
		{"name": "lint", "bucket": "fail"},
		{"name": "e2e", "bucket": "cancel"},
		{"name": "docs", "bucket": "skipping"},
		{"name": "build", "bucket": "pending"},
	})
	checks, err := New(ghclient.New()).Checks(t.Context(), "owner/repo", 7)
	if err != nil {
		t.Fatal(err)
	}
	want := []forge.Check{
		{Name: "test", State: forge.CheckPass, Link: "https://ci/1"},
		{Name: "lint", State: forge.CheckFail},
		{Name: "e2e", State: forge.CheckFail},
		{Name: "docs", State: forge.CheckSkipped},
		{Name: "build", State: forge.CheckPending},
	}
	if !slices.Equal(checks, want) {
		t.Fatalf("checks = %+v, want %+v", checks, want)
	}
}

func TestFindPRAndIssue(t *testing.T) {
	github := fakegh.Install(t, "bot")
	repositories := New(ghclient.New())
	github.SetBranchPR("machinist/t_1", 4, "MERGED", false)
	found, err := repositories.FindPR(t.Context(), "owner/repo", "machinist/t_1")
	if err != nil || found == nil || found.Number != 4 || found.State != forge.PRMerged {
		t.Fatalf("found = %+v, err = %v", found, err)
	}
	if found, err = repositories.FindPR(t.Context(), "owner/repo", "machinist/none"); err != nil || found != nil {
		t.Fatalf("branch with no pull request: found = %+v, err = %v", found, err)
	}

	github.SetIssue(3, "Fix it", "Details")
	issue, err := repositories.Issue(t.Context(), "owner/repo", 3)
	if err != nil || issue != (forge.Issue{Title: "Fix it", Body: "Details"}) {
		t.Fatalf("issue = %+v, err = %v", issue, err)
	}
	github.SetIssuePR(5)
	if issue, err = repositories.Issue(t.Context(), "owner/repo", 5); err != nil || !issue.PullRequest {
		t.Fatalf("pull request listed as an issue = %+v, err = %v", issue, err)
	}
	github.RemoveIssue(6)
	if _, err = repositories.Issue(t.Context(), "owner/repo", 6); !forge.IsNotFound(err) {
		t.Fatalf("missing issue err = %v, want not found", err)
	}
}

func TestCommitKeepsParentsAndFiles(t *testing.T) {
	github := fakegh.Install(t, "bot")
	const sha = "0123456789abcdef0123456789abcdef01234567"
	github.SetCommit(sha, map[string]any{
		"sha":     sha,
		"parents": []map[string]any{{"sha": "ABCDEF0123456789ABCDEF0123456789ABCDEF01"}},
		"files": []map[string]any{{
			"filename": "new.go", "previous_filename": "old.go", "status": "renamed",
			"additions": 2, "deletions": 1, "changes": 3, "patch": "@@ -1 +1,2 @@",
		}},
	})
	commit, err := New(ghclient.New()).Commit(t.Context(), "owner/repo", sha)
	if err != nil {
		t.Fatal(err)
	}
	want := forge.CommitFile{Filename: "new.go", PreviousFilename: "old.go", Status: "renamed", Additions: 2, Deletions: 1, Changes: 3, Patch: "@@ -1 +1,2 @@"}
	if commit.SHA != sha || len(commit.Parents) != 1 || commit.Parents[0].SHA != "abcdef0123456789abcdef0123456789abcdef01" || len(commit.Files) != 1 || commit.Files[0] != want {
		t.Fatalf("commit = %+v", commit)
	}
}

func TestGHErrorsClassify(t *testing.T) {
	for name, tc := range map[string]struct {
		err    *ghclient.Error
		want   forge.ErrorKind
		answer string
	}{
		"not found":   {&ghclient.Error{Kind: ghclient.ErrorCommand, Detail: "gh: Not Found (HTTP 404)"}, forge.ErrorNotFound, "gh: Not Found (HTTP 404)"},
		"refused":     {&ghclient.Error{Kind: ghclient.ErrorCommand, Detail: "gh: Validation Failed (HTTP 422)"}, forge.ErrorRefused, "gh: Validation Failed (HTTP 422)"},
		"rate limit":  {&ghclient.Error{Kind: ghclient.ErrorRateLimit, Detail: "API rate limit exceeded (HTTP 403)"}, forge.ErrorRateLimit, "API rate limit exceeded (HTTP 403)"},
		"auth":        {&ghclient.Error{Kind: ghclient.ErrorAuth, Detail: "Bad credentials (HTTP 401)"}, forge.ErrorTransient, "Bad credentials (HTTP 401)"},
		"timeout":     {&ghclient.Error{Kind: ghclient.ErrorTimeout, Detail: "signal: killed"}, forge.ErrorTransient, "signal: killed"},
		"server":      {&ghclient.Error{Kind: ghclient.ErrorCommand, Detail: "gh: Bad Gateway (HTTP 502)"}, forge.ErrorTransient, "gh: Bad Gateway (HTTP 502)"},
		"other":       {&ghclient.Error{Kind: ghclient.ErrorCommand, Detail: "Required review is missing"}, forge.ErrorFailed, "Required review is missing"},
		"malformed":   {&ghclient.Error{Kind: ghclient.ErrorMalformed, Detail: "unexpected end of JSON input"}, forge.ErrorFailed, "unexpected end of JSON input"},
		"no response": {&ghclient.Error{Kind: ghclient.ErrorCommand, Operation: "merge pull request"}, forge.ErrorFailed, "gh merge pull request failed (command)"},
	} {
		t.Run(name, func(t *testing.T) {
			if got := forge.Classify(tc.err); got != tc.want {
				t.Fatalf("Classify = %q, want %q", got, tc.want)
			}
			if got := forge.Answer(tc.err); got != tc.answer {
				t.Fatalf("Answer = %q, want %q", got, tc.answer)
			}
		})
	}
}

func TestFeedbackKeepsWhatAReviewerAsked(t *testing.T) {
	github := fakegh.Install(t, "bot")
	github.SetBranchPR("machinist/t_1", 7, "OPEN", false)
	base := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	at := func(minutes int) time.Time { return base.Add(time.Duration(minutes) * time.Minute) }
	stamp := func(minutes int) string { return at(minutes).Format(time.RFC3339) }
	user := func(login string) map[string]string { return map[string]string{"login": login} }
	node := func(id int) string { return fmt.Sprintf("IC_%d", id) }
	github.SetIssueComments(7,
		map[string]any{"id": 1, "node_id": node(1), "user": user("alice"), "body": "before the window", "created_at": stamp(-1)},
		map[string]any{"id": 2, "node_id": node(2), "user": user("alice"), "body": "rename X", "created_at": stamp(0)},
		map[string]any{"id": 3, "node_id": node(3), "user": user("bob"), "body": "off-topic", "created_at": stamp(1)},
		map[string]any{"id": 4, "node_id": node(4), "user": nil, "body": "no author", "created_at": stamp(2)},
		map[string]any{"id": 5, "node_id": node(5), "user": user("alice[bot]"), "body": "an app named alice", "created_at": stamp(3)},
		map[string]any{"id": 6, "node_id": node(6), "user": user("alice"), "body": forge.Mark("Machinist's verdict"), "created_at": stamp(4)},
	)
	// gh pr view names the app alice, and alone says what is hidden.
	github.SetPRComments(7,
		map[string]any{"id": node(3), "body": "off-topic", "isMinimized": true},
		map[string]any{"id": node(5), "body": "an app named alice", "author": user("alice")},
	)
	github.SetReviews(7,
		map[string]any{"id": 1, "user": user("alice"), "state": "CHANGES_REQUESTED", "body": "please split it", "submitted_at": stamp(5)},
		map[string]any{"id": 2, "user": user("carol"), "state": "APPROVED", "body": "lgtm", "submitted_at": stamp(6)},
		map[string]any{"id": 3, "user": user("bob"), "state": "COMMENTED", "body": "", "submitted_at": stamp(7)},
		map[string]any{"id": 4, "user": user("dave"), "state": "DISMISSED", "body": "dismissed", "submitted_at": stamp(8)},
		map[string]any{"id": 5, "user": user("erin"), "state": "PENDING", "body": "draft"},
	)
	github.SetReviewComments(7,
		// Drafted before the review was submitted, so it counts from then.
		map[string]any{"id": 20, "pull_request_review_id": 1, "user": user("alice"), "body": "inline on b", "path": "f.go", "line": 2, "created_at": stamp(4)},
		map[string]any{"id": 21, "pull_request_review_id": 2, "user": user("carol"), "body": "nit", "path": "f.go", "line": 3, "created_at": stamp(6)},
		// Outdated, so GitHub gives only where it was.
		map[string]any{"id": 22, "pull_request_review_id": 3, "user": user("bob"), "body": "why remove this?", "path": "g.go", "line": nil, "original_line": 9, "created_at": stamp(7)},
		map[string]any{"id": 23, "pull_request_review_id": 5, "user": user("erin"), "body": "pending", "path": "f.go", "line": 1, "created_at": stamp(9)},
	)

	// GitHub keeps whole seconds, so since counts from its own.
	feedback, err := New(ghclient.New()).Feedback(t.Context(), "owner/repo", 7, at(0).Add(700*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	want := []forge.Feedback{
		{ID: "comment-2", Kind: forge.FeedbackComment, Login: "alice", Body: "rename X", At: at(0)},
		{ID: "comment-5", Kind: forge.FeedbackComment, Login: "alice[bot]", Body: "an app named alice", At: at(3)},
		{ID: "review-1", Kind: forge.FeedbackReview, Login: "alice", Body: "please split it", At: at(5)},
		{ID: "inline-20", Kind: forge.FeedbackInline, Login: "alice", Body: "inline on b", Path: "f.go", Line: 2, At: at(5)},
		{ID: "inline-22", Kind: forge.FeedbackInline, Login: "bob", Body: "why remove this?", Path: "g.go", Line: 9, At: at(7)},
	}
	if !slices.EqualFunc(feedback, want, func(a, b forge.Feedback) bool {
		return a.ID == b.ID && a.Kind == b.Kind && a.Login == b.Login && a.Body == b.Body && a.Path == b.Path && a.Line == b.Line && a.At.Equal(b.At)
	}) {
		t.Fatalf("Feedback =\n%+v\nwant\n%+v", feedback, want)
	}
}
