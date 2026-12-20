package gitea

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/owainlewis/machinist/internal/forge"
)

// trackerServer answers the issue calls with what Gitea 28.5 sent, and
// records each request's path and query.
func trackerServer(t *testing.T, routes map[string]func(w http.ResponseWriter, r *http.Request)) (*Forge, *[]string) {
	t.Helper()
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "token "+fakeToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		requests = append(requests, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery)
		route, ok := routes[r.Method+" "+r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"message":"no route"}`)
			return
		}
		route(w, r)
	}))
	t.Cleanup(server.Close)
	site, err := forge.NewSite(forge.KindGitea, server.URL)
	if err != nil {
		t.Fatal(err)
	}
	client, err := New(site, fakeToken, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	return client, &requests
}

func answerJSON(body string) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, body) }
}

func TestLabeledIssuesAsksForOpenLabeledIssuesSince(t *testing.T) {
	client, requests := trackerServer(t, map[string]func(http.ResponseWriter, *http.Request){
		"GET /api/v1/repos/owner/repo/issues": answerJSON(`[
			{"number":3,"title":"Newer","body":"b","html_url":"https://git.example.com/owner/repo/issues/3","state":"open","updated_at":"2026-12-20T05:43:15Z","labels":[{"name":"machinist"}]},
			{"number":2,"title":"A pull request","state":"open","updated_at":"2026-12-20T05:43:14Z","pull_request":{"merged":false},"labels":[{"name":"machinist"}]},
			{"number":1,"title":"Older","body":"please","html_url":"https://git.example.com/owner/repo/issues/1","state":"open","updated_at":"2026-12-20T05:43:13Z","labels":[{"name":"machinist"},{"name":"pipeline:fast"}]}
		]`),
	})
	since := time.Date(2026, 12, 20, 5, 43, 12, 0, time.UTC)
	issues, err := client.LabeledIssues(t.Context(), "owner/repo", "machinist", since)
	if err != nil {
		t.Fatal(err)
	}
	if len(issues) != 2 || issues[0].Number != 1 || issues[1].Number != 3 {
		t.Fatalf("issues = %+v, want 1 then 3, with the pull request left out", issues)
	}
	if got := issues[0]; got.Title != "Older" || got.Body != "please" || !got.Open || strings.Join(got.Labels, ",") != "machinist,pipeline:fast" {
		t.Fatalf("issue = %+v", got)
	}
	request := (*requests)[0]
	for _, want := range []string{"state=open", "type=issues", "labels=machinist", "since=2026-12-20T05%3A43%3A12Z"} {
		if !strings.Contains(request, want) {
			t.Fatalf("request %q lacks %q", request, want)
		}
	}
	// An issue updated at since was handled by the poll that set it.
	issues, err = client.LabeledIssues(t.Context(), "owner/repo", "machinist", since.Add(time.Second))
	if err != nil || len(issues) != 1 || issues[0].Number != 3 {
		t.Fatalf("issues after 05:43:13 = %+v, %v; want only 3", issues, err)
	}
}

func TestLabeledIssuesRefusesToReadPartOfALongList(t *testing.T) {
	page := "[" + strings.TrimSuffix(strings.Repeat(`{"number":1,"state":"open","updated_at":"2026-12-20T05:43:13Z"},`, pageSize), ",") + "]"
	client, _ := trackerServer(t, map[string]func(http.ResponseWriter, *http.Request){
		"GET /api/v1/repos/owner/repo/issues": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("X-Total-Count", strconv.Itoa(pageSize*(maxPages+1)))
			_, _ = io.WriteString(w, page)
		},
	})
	if _, err := client.LabeledIssues(t.Context(), "owner/repo", "machinist", time.Time{}); !errors.Is(err, ErrIncomplete) {
		t.Fatalf("error = %v, want ErrIncomplete", err)
	}
}

func TestLabelAdderReadsTheLastLabelEvent(t *testing.T) {
	timeline := ""
	client, _ := trackerServer(t, map[string]func(http.ResponseWriter, *http.Request){
		"GET /api/v1/repos/owner/repo/issues/1/timeline": func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("page") != "1" {
				_, _ = io.WriteString(w, "[]")
				return
			}
			_, _ = io.WriteString(w, timeline)
		},
	})
	for _, test := range []struct {
		name, timeline, want string
	}{
		{"added", `[{"type":"label","body":"1","user":{"login":"owner"},"label":{"name":"machinist"},"created_at":"2026-12-20T05:42:56Z"}]`, "owner"},
		{"removed after", `[{"type":"label","body":"1","user":{"login":"owner"},"label":{"name":"machinist"},"created_at":"2026-12-20T05:42:56Z"},
			{"type":"label","body":"","user":{"login":"owner"},"label":{"name":"machinist"},"created_at":"2026-12-20T05:42:57Z"}]`, ""},
		// Events in one second keep the timeline's order.
		{"re-added in the same second", `[{"type":"label","body":"","user":{"login":"owner"},"label":{"name":"machinist"},"created_at":"2026-12-20T05:42:57Z"},
			{"type":"label","body":"1","user":{"login":"bot"},"label":{"name":"Machinist"},"created_at":"2026-12-20T05:42:57Z"}]`, "bot"},
		{"another label", `[{"type":"label","body":"1","user":{"login":"owner"},"label":{"name":"bug"},"created_at":"2026-12-20T05:42:56Z"},
			{"type":"comment","body":"1","user":{"login":"owner"},"created_at":"2026-12-20T05:42:56Z"}]`, ""},
		{"no user", `[{"type":"label","body":"1","label":{"name":"machinist"},"created_at":"2026-12-20T05:42:56Z"}]`, ""},
	} {
		timeline = test.timeline
		adder, at, err := client.LabelAdder(t.Context(), "owner/repo", 1, "machinist")
		if err != nil {
			t.Fatalf("%s: %v", test.name, err)
		}
		if adder != test.want || (adder != "" && at.IsZero()) {
			t.Fatalf("%s: adder %q at %v, want %q", test.name, adder, at, test.want)
		}
	}
}

// Gitea 28.5 sets a timeline's X-Total-Count to the size of each page, so
// a long timeline must be read past the first page whatever the header says.
func TestLabelAdderReadsPastThePageCount(t *testing.T) {
	event := func(login, body string) string {
		return `{"type":"label","body":"` + body + `","user":{"login":"` + login + `"},"label":{"name":"machinist"},"created_at":"2026-12-20T05:42:56Z"}`
	}
	comment := `{"type":"comment","body":"x","user":{"login":"owner"},"created_at":"2026-12-20T05:42:56Z"}`
	pages := map[string][]string{
		"1": append([]string{event("owner", "1")}, slices.Repeat([]string{comment}, pageSize-1)...),
		"2": {event("owner", ""), event("mallory", "1")},
	}
	endless := false
	client, _ := trackerServer(t, map[string]func(http.ResponseWriter, *http.Request){
		"GET /api/v1/repos/owner/repo/issues/1/timeline": func(w http.ResponseWriter, r *http.Request) {
			items := pages[r.URL.Query().Get("page")]
			if endless {
				items = pages["1"]
			}
			w.Header().Set("X-Total-Count", strconv.Itoa(len(items)))
			_, _ = io.WriteString(w, "["+strings.Join(items, ",")+"]")
		},
	})
	adder, _, err := client.LabelAdder(t.Context(), "owner/repo", 1, "machinist")
	if err != nil || adder != "mallory" {
		t.Fatalf("adder = %q, %v; want mallory, who re-added the label on page 2", adder, err)
	}
	// A timeline longer than the client reads names nobody.
	endless = true
	adder, _, err = client.LabelAdder(t.Context(), "owner/repo", 1, "machinist")
	if err != nil || adder != "" {
		t.Fatalf("endless timeline: adder = %q, %v; want none", adder, err)
	}
}

func TestIssueCommentsKeepsIssueCommentsInTheWindow(t *testing.T) {
	client, requests := trackerServer(t, map[string]func(http.ResponseWriter, *http.Request){
		"GET /api/v1/repos/owner/repo/issues/comments": answerJSON(`[
			{"id":4,"user":{"login":"owner"},"body":"owner reply on issue","issue_url":"https://git.example.com/owner/repo/issues/1","pull_request_url":"","created_at":"2026-12-20T05:43:13Z"},
			{"id":5,"user":{"login":"bot"},"body":"bot status\n\n<!-- machinist -->","issue_url":"https://git.example.com/owner/repo/issues/1","pull_request_url":"","created_at":"2026-12-20T05:43:14Z"},
			{"id":7,"user":{"login":"owner"},"body":"on a pull request","issue_url":"","pull_request_url":"https://git.example.com/owner/repo/pulls/2","created_at":"2026-12-20T05:43:14Z"},
			{"id":8,"user":{"login":"owner"},"body":"too late","issue_url":"https://git.example.com/owner/repo/issues/1","pull_request_url":"","created_at":"2026-12-20T05:43:20Z"},
			{"id":3,"user":{"login":"owner"},"body":"edited, but older than since","issue_url":"https://git.example.com/owner/repo/issues/1","pull_request_url":"","created_at":"2026-12-20T05:40:00Z"}
		]`),
	})
	since := time.Date(2026, 12, 20, 5, 43, 12, 0, time.UTC)
	until := time.Date(2026, 12, 20, 5, 43, 15, 0, time.UTC)
	comments, err := client.IssueComments(t.Context(), "owner/repo", since, until)
	if err != nil {
		t.Fatal(err)
	}
	// The client keeps Machinist's own marked comment (5); the tracker drops
	// it.
	if len(comments) != 2 || comments[0].ID != 4 || comments[1].ID != 5 {
		t.Fatalf("comments = %+v, want 4 and 5", comments)
	}
	if got := comments[0]; got.Issue != 1 || got.Author != "owner" || got.Body != "owner reply on issue" {
		t.Fatalf("comment = %+v", got)
	}
	if request := (*requests)[0]; !strings.Contains(request, "since=2026-12-20T05%3A43%3A12Z") || !strings.Contains(request, "before=2026-12-20T05%3A43%3A16Z") {
		t.Fatalf("request = %q", request)
	}
}

func TestIssueByNumberAndSetIssueOpen(t *testing.T) {
	var patched string
	client, _ := trackerServer(t, map[string]func(http.ResponseWriter, *http.Request){
		"GET /api/v1/repos/owner/repo/issues/1": answerJSON(`{"number":1,"title":"T","state":"closed","labels":[{"name":"machinist"}],"updated_at":"2026-12-20T05:43:13Z"}`),
		"GET /api/v1/repos/owner/repo/issues/2": answerJSON(`{"number":2,"state":"open","pull_request":{"merged":false}}`),
		"PATCH /api/v1/repos/owner/repo/issues/1": func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			patched = string(body)
			_, _ = io.WriteString(w, `{}`)
		},
	})
	issue, err := client.IssueByNumber(t.Context(), "owner/repo", 1)
	if err != nil || issue.Open || issue.Title != "T" {
		t.Fatalf("issue = %+v, %v", issue, err)
	}
	if _, err := client.IssueByNumber(t.Context(), "owner/repo", 2); !forge.IsNotFound(err) {
		t.Fatalf("a pull request's number: error = %v, want not found", err)
	}
	if _, err := client.IssueByNumber(t.Context(), "owner/repo", 3); !forge.IsNotFound(err) {
		t.Fatalf("a missing issue: error = %v, want not found", err)
	}
	if err := client.SetIssueOpen(t.Context(), "owner/repo", 1, false); err != nil || patched != `{"state":"closed"}` {
		t.Fatalf("patched %q, %v", patched, err)
	}
}
