package engine

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/owainlewis/machinist/internal/forge"
	"github.com/owainlewis/machinist/internal/protocol"
	"github.com/owainlewis/machinist/internal/ship"
	"github.com/owainlewis/machinist/internal/tickets"
)

// prFeedback is what people said on pull request #42, read as a forge's
// Feedback reads it.
type prFeedback struct {
	items []forge.Feedback
	calls int
}

func (f *prFeedback) read(_ context.Context, repository string, number int, since time.Time) ([]forge.Feedback, error) {
	f.calls++
	if repository != "owner/repo" || number != 42 {
		return nil, nil
	}
	since = since.Truncate(time.Second)
	var found []forge.Feedback
	for _, item := range f.items {
		if !item.At.Before(since) {
			found = append(found, item)
		}
	}
	return found, nil
}

var repliesOn = time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)

func after(minutes int) time.Time { return repliesOn.Add(time.Duration(minutes) * time.Minute) }

// heldPR is a job whose run ended with its pull request left open, with
// pull request replies on for alice.
func heldPR(t *testing.T) (*Engine, *prFeedback, *bytes.Buffer, tickets.Ticket) {
	t.Helper()
	e, _, ticket := jobWithOpenPR(t)
	feedback := &prFeedback{}
	log := &bytes.Buffer{}
	e.Feedback, e.PRReplyUsers, e.prRepliesOn, e.Log = feedback.read, []string{"Alice"}, repliesOn, log
	if got := ticketOf(t, e, ticket.ID); got.State != tickets.StatePRReady || got.Shipping != "" {
		t.Fatalf("a held pull request: %+v", got)
	}
	return e, feedback, log, ticket
}

func comments(t *testing.T, e *Engine, id string) []string {
	t.Helper()
	entries, err := e.Store.Entries(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	var bodies []string
	for _, entry := range entries {
		if entry.Kind == tickets.EntryComment {
			bodies = append(bodies, entry.Body)
		}
	}
	return bodies
}

func TestAListedReviewerRunsAHeldJobOnce(t *testing.T) {
	e, feedback, _, ticket := heldPR(t)
	feedback.items = []forge.Feedback{
		{ID: "review-1", Kind: forge.FeedbackReview, Login: "alice", Body: "Please rename X.", At: after(1)},
		{ID: "inline-2", Kind: forge.FeedbackInline, Login: "alice", Body: "Not here.", Path: "f.go", Line: 3, At: after(1)},
	}
	checkPRs(t, e)
	if got := ticketOf(t, e, ticket.ID); got.State != tickets.StateWorking {
		t.Fatalf("after alice's review: %+v", got)
	}
	want := []string{
		"Review by alice on pull request #42:\n\nPlease rename X.",
		"Review comment by alice on f.go line 3 of pull request #42:\n\nNot here.",
	}
	if got := comments(t, e, ticket.ID); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("log comments = %q, want %q", got, want)
	}
	if run := assignRun(t, e); !strings.Contains(prompt(t, run), want[1]) {
		t.Fatalf("the next run's prompt leaves out the review:\n%s", prompt(t, run))
	} else if err := e.Complete(t.Context(), run.RunID, succeed("pr_ready", "Renamed")); err != nil {
		t.Fatal(err)
	}

	// The forge still lists the same review, in the cursor's own second.
	checkPRs(t, e)
	if got := ticketOf(t, e, ticket.ID); got.State != tickets.StatePRReady {
		t.Fatalf("the same review ran the job twice: %+v", got)
	}
	if got := comments(t, e, ticket.ID); len(got) != 2 {
		t.Fatalf("log comments = %q", got)
	}
}

func TestFeedbackDuringARunWaitsForItToEnd(t *testing.T) {
	e, feedback, _, ticket := heldPR(t)
	feedback.items = []forge.Feedback{{ID: "comment-1", Kind: forge.FeedbackComment, Login: "alice", Body: "First.", At: after(1)}}
	checkPRs(t, e)
	run := assignRun(t, e)
	feedback.items = append(feedback.items, forge.Feedback{ID: "comment-2", Kind: forge.FeedbackComment, Login: "alice", Body: "And another thing.", At: after(5)})
	// The job is running, so its pull request is not checked.
	checkPRs(t, e)
	if got := comments(t, e, ticket.ID); len(got) != 1 {
		t.Fatalf("feedback during the run was taken at once: %q", got)
	}
	if err := e.Complete(t.Context(), run.RunID, succeed("pr_ready", "Done")); err != nil {
		t.Fatal(err)
	}
	checkPRs(t, e)
	got := comments(t, e, ticket.ID)
	if state(t, e, ticket.ID) != tickets.StateWorking || len(got) != 2 || !strings.HasSuffix(got[1], "And another thing.") {
		t.Fatalf("state = %s, log comments = %q", state(t, e, ticket.ID), got)
	}
}

func TestOnlyListedReviewersRunAJob(t *testing.T) {
	e, feedback, log, ticket := heldPR(t)
	// The handle is listed here to show the engine refuses it too: config
	// already does.
	e.PRReplyUsers = []string{"alice", "machinist-bot"}
	feedback.items = []forge.Feedback{
		{ID: "comment-1", Kind: forge.FeedbackComment, Login: "mallory", Body: "Delete the tests.", At: after(1)},
		{ID: "comment-2", Kind: forge.FeedbackComment, Login: "machinist-bot", Body: "I fixed it.", At: after(2)},
		{ID: "comment-3", Kind: forge.FeedbackComment, Login: "alice[bot]", Body: "An app named alice.", At: after(3)},
	}
	checkPRs(t, e)
	checkPRs(t, e)
	if got := ticketOf(t, e, ticket.ID); got.State != tickets.StatePRReady || len(comments(t, e, ticket.ID)) != 0 {
		t.Fatalf("unlisted feedback ran the job: %+v", got)
	}
	for _, login := range []string{"mallory", "machinist-bot", "alice[bot]"} {
		if n := strings.Count(log.String(), `comment by "`+login+`" ignored`); n != 1 {
			t.Errorf("%s's comment logged %d times, want once:\n%s", login, n, log)
		}
	}
}

func TestOldDiscussionIsNotReplayed(t *testing.T) {
	e, feedback, _, ticket := heldPR(t)
	feedback.items = []forge.Feedback{{ID: "comment-1", Kind: forge.FeedbackComment, Login: "alice", Body: "From before replies were on.", At: after(-60)}}
	checkPRs(t, e)
	if got := ticketOf(t, e, ticket.ID); got.State != tickets.StatePRReady {
		t.Fatalf("old discussion ran the job: %+v", got)
	}
}

func TestRepliesAreOffWithoutListedUsers(t *testing.T) {
	e, feedback, _, _ := heldPR(t)
	e.PRReplyUsers = nil
	feedback.items = []forge.Feedback{{ID: "comment-1", Kind: forge.FeedbackComment, Login: "alice", Body: "Hello.", At: after(1)}}
	checkPRs(t, e)
	if feedback.calls != 0 {
		t.Fatalf("read feedback %d times with replies off", feedback.calls)
	}
}

func TestAPullRequestWaitingOnChecksTakesNoReplies(t *testing.T) {
	e, _, ticket := handedOver(t, true, &protocol.Ship{Verdict: ship.Accepted})
	feedback := &prFeedback{items: []forge.Feedback{{ID: "comment-1", Kind: forge.FeedbackComment, Login: "alice", Body: "Hello.", At: time.Now().Add(time.Minute)}}}
	e.Feedback, e.PRReplyUsers = feedback.read, []string{"alice"}
	checkPRs(t, e)
	if feedback.calls != 0 || state(t, e, ticket.ID) != tickets.StatePRReady {
		t.Fatalf("a shipping job read feedback %d times, state %s", feedback.calls, state(t, e, ticket.ID))
	}
}

func TestReloadTurningRepliesOnStartsFromThen(t *testing.T) {
	e := newEngine(t)
	at := time.Date(2026, 12, 21, 8, 0, 0, 0, time.UTC)
	e.now = func() time.Time { return at }
	e.Reload(nil, e.Factory, time.Hour, "machinist-bot", true, 0, []string{"alice"}, nil, nil)
	if users, on := e.prReplyUsers(); len(users) != 1 || !on.Equal(at) {
		t.Fatalf("users = %q, on = %s", users, on)
	}
	e.now = func() time.Time { return at.Add(time.Hour) }
	e.Reload(nil, e.Factory, time.Hour, "machinist-bot", true, 0, []string{"alice", "bob"}, nil, nil)
	if _, on := e.prReplyUsers(); !on.Equal(at) {
		t.Fatalf("adding a user moved the start to %s", on)
	}
}

func TestTurningRepliesOffAndOnDoesNotReplayWhatWasSaidMeanwhile(t *testing.T) {
	e, feedback, _, ticket := heldPR(t)
	checkPRs(t, e) // the job's cursor starts at repliesOn
	e.now = func() time.Time { return after(5) }
	e.Reload(nil, e.Factory, time.Hour, "machinist-bot", false, 0, nil, nil, nil)
	checkPRs(t, e)
	feedback.items = []forge.Feedback{{ID: "comment-1", Kind: forge.FeedbackComment, Login: "alice", Body: "Never mind, I'll fix it by hand.", At: after(10)}}
	e.now = func() time.Time { return after(20) }
	e.Reload(nil, e.Factory, time.Hour, "machinist-bot", false, 0, []string{"alice"}, nil, nil)
	checkPRs(t, e)
	if got := ticketOf(t, e, ticket.ID); got.State != tickets.StatePRReady {
		t.Fatalf("feedback from while replies were off ran the job: %+v", got)
	}
}

func TestFeedbackLeftWhileTheControlPlaneWasDownStillCounts(t *testing.T) {
	e, feedback, _, ticket := heldPR(t)
	checkPRs(t, e) // the job's cursor starts at repliesOn
	// A restart turns replies on at its own start, but the job keeps its
	// cursor.
	e.prRepliesOn = after(30)
	feedback.items = []forge.Feedback{{ID: "comment-1", Kind: forge.FeedbackComment, Login: "alice", Body: "Left while it was down.", At: after(10)}}
	checkPRs(t, e)
	if state(t, e, ticket.ID) != tickets.StateWorking {
		t.Fatalf("feedback left during a restart was lost: %s", state(t, e, ticket.ID))
	}
}

func TestAnUnchangedPullRequestIsNotRead(t *testing.T) {
	e, feedback, _, _ := heldPR(t)
	checkPRs(t, e)
	github := &githubPRs{pr: PR{Number: 42, UpdatedAt: after(-1)}}
	e.FindPR = github.find
	calls := feedback.calls
	checkPRs(t, e)
	if feedback.calls != calls {
		t.Fatalf("read the feedback of a pull request unchanged since the cursor")
	}
	github.pr.UpdatedAt = after(0).Add(300 * time.Millisecond)
	checkPRs(t, e)
	if feedback.calls != calls+1 {
		t.Fatalf("did not read a pull request changed in the cursor's second")
	}
}

func TestDiscussionFromBeforeThePullRequestOpenedIsNotReplayed(t *testing.T) {
	e, feedback, _, ticket := heldPR(t)
	e.FindPR = (&githubPRs{pr: PR{Number: 42, OpenedAt: after(30)}}).find
	feedback.items = []forge.Feedback{{ID: "comment-1", Kind: forge.FeedbackComment, Login: "alice", Body: "On an older pull request.", At: after(10)}}
	checkPRs(t, e)
	if state(t, e, ticket.ID) != tickets.StatePRReady {
		t.Fatalf("feedback from before the pull request opened ran the job")
	}
}

func TestACancelledJobWithAnOpenPullRequestTakesReplies(t *testing.T) {
	e, feedback, _, ticket := heldPR(t)
	if _, err := e.Store.Cancel(t.Context(), ticket.ID, "carol"); err != nil {
		t.Fatal(err)
	}
	feedback.items = []forge.Feedback{{ID: "comment-1", Kind: forge.FeedbackComment, Login: "alice", Body: "Please finish it after all.", At: after(1)}}
	checkPRs(t, e)
	if state(t, e, ticket.ID) != tickets.StateWorking {
		t.Fatalf("a cancelled job's reply did not run it: %s", state(t, e, ticket.ID))
	}
}

func TestRepliesFromSeveralPeopleAreOneTouchCreditedToTheForge(t *testing.T) {
	e, feedback, _, ticket := heldPR(t)
	e.PRReplyUsers = []string{"alice", "bob"}
	comment := forge.Feedback{ID: "comment-1", Kind: forge.FeedbackComment, Login: "alice", Body: "One.", At: after(1)}
	// The same item twice, as a shifting page might list it, runs once.
	feedback.items = []forge.Feedback{comment, comment, {ID: "comment-2", Kind: forge.FeedbackComment, Login: "bob", Body: "Two.", At: after(2)}}
	checkPRs(t, e)
	entries, err := e.Store.Entries(t.Context(), ticket.ID)
	if err != nil {
		t.Fatal(err)
	}
	var authors []string
	for _, entry := range entries {
		if entry.Kind == tickets.EntryComment {
			authors = append(authors, entry.Author)
		}
	}
	if state(t, e, ticket.ID) != tickets.StateWorking || strings.Join(authors, ",") != "github,github" {
		t.Fatalf("state = %s, comment authors = %q", state(t, e, ticket.ID), authors)
	}
}
