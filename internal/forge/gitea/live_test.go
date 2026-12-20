package gitea

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/owainlewis/machinist/internal/forge"
	"github.com/owainlewis/machinist/internal/forge/forgetest"
)

// TestContractOnARealGitea runs the forge contract against a Gitea server
// when MACHINIST_TEST_GITEA_URL, _TOKEN, _REPO and _BRANCH name one: a
// repository with a pushed branch that differs from the default branch and
// has no pull request. It merges that branch.
func TestContractOnARealGitea(t *testing.T) {
	address, token := os.Getenv("MACHINIST_TEST_GITEA_URL"), os.Getenv("MACHINIST_TEST_GITEA_TOKEN")
	repository, branch := os.Getenv("MACHINIST_TEST_GITEA_REPO"), os.Getenv("MACHINIST_TEST_GITEA_BRANCH")
	if address == "" || token == "" || repository == "" || branch == "" {
		t.Skip("set MACHINIST_TEST_GITEA_URL, _TOKEN, _REPO and _BRANCH to run against a real Gitea")
	}
	site, err := forge.NewSite(forge.KindGitea, address)
	if err != nil {
		t.Fatal(err)
	}
	client, err := New(site, token, nil)
	if err != nil {
		t.Fatal(err)
	}
	forgetest.Contract(t, client, repository, branch)
}

// TestTrackerOnARealGitea runs the issue calls against a Gitea server when
// MACHINIST_TEST_GITEA_URL, _TOKEN and _REPO name one. It opens an issue,
// labels and comments on it as the token's user, and closes it.
func TestTrackerOnARealGitea(t *testing.T) {
	address, token, repository := os.Getenv("MACHINIST_TEST_GITEA_URL"), os.Getenv("MACHINIST_TEST_GITEA_TOKEN"), os.Getenv("MACHINIST_TEST_GITEA_REPO")
	if address == "" || token == "" || repository == "" {
		t.Skip("set MACHINIST_TEST_GITEA_URL, _TOKEN and _REPO to run against a real Gitea")
	}
	site, err := forge.NewSite(forge.KindGitea, address)
	if err != nil {
		t.Fatal(err)
	}
	client, err := New(site, token, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	var me struct {
		Login string `json:"login"`
	}
	if err := client.do(ctx, "read user", http.MethodGet, "/user", nil, nil, &me); err != nil {
		t.Fatal(err)
	}
	path, err := repositoryPath(repository, "issues")
	if err != nil {
		t.Fatal(err)
	}
	var created struct {
		Number int `json:"number"`
	}
	label := "machinist-live-test"
	if err := client.do(ctx, "open issue", http.MethodPost, path, nil, map[string]string{"title": "Machinist tracker test", "body": "Opened by TestTrackerOnARealGitea."}, &created); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.SetIssueOpen(context.Background(), repository, created.Number, false) })
	// Gitea keeps whole seconds, so the issue's update is at or after since.
	since := time.Now().Add(-time.Second)

	if err := client.AddLabel(ctx, repository, created.Number, forge.Label{Name: label, Color: "5319e7"}); err != nil {
		t.Fatal(err)
	}
	issues, err := client.LabeledIssues(ctx, repository, label, since)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(issues, func(issue TrackedIssue) bool { return issue.Number == created.Number && issue.Open }) {
		t.Fatalf("labeled issues = %+v, want #%d", issues, created.Number)
	}
	adder, _, err := client.LabelAdder(ctx, repository, created.Number, label)
	if err != nil || adder != me.Login {
		t.Fatalf("label adder = %q, %v; want %q", adder, err, me.Login)
	}

	if err := client.PostComment(ctx, repository, created.Number, "a reply"); err != nil {
		t.Fatal(err)
	}
	comments, err := client.IssueComments(ctx, repository, since, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(comments, func(comment IssueComment) bool {
		return comment.Issue == created.Number && comment.Author == me.Login && comment.Body == "a reply"
	}) {
		t.Fatalf("comments = %+v, want the reply on #%d", comments, created.Number)
	}

	// Push the removal past the timeline's first page, whose X-Total-Count
	// counts only that page.
	for i := range pageSize + 5 {
		if err := client.PostComment(ctx, repository, created.Number, fmt.Sprintf("filler %d", i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := client.RemoveLabel(ctx, repository, created.Number, label); err != nil {
		t.Fatal(err)
	}
	if adder, _, err := client.LabelAdder(ctx, repository, created.Number, label); err != nil || adder != "" {
		t.Fatalf("label adder after removal = %q, %v; want none", adder, err)
	}
	if err := client.SetIssueOpen(ctx, repository, created.Number, false); err != nil {
		t.Fatal(err)
	}
	if issue, err := client.IssueByNumber(ctx, repository, created.Number); err != nil || issue.Open {
		t.Fatalf("issue after closing = %+v, %v", issue, err)
	}
}
