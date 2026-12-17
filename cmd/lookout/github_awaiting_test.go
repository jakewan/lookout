package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// withHubAsks is a setting reading github.com twice over: its work, and the
// replies owed on it, with a workstream holding one pull request.
const withHubAsks = `
forge_owners: [alice, gitlab.example/carol]
inputs:
  - name: hub
    kind: github
  - name: asks
    kind: awaiting
    forge: github
workstreams:
  - name: review
    members: ["hub:alice/app#7"]
`

// asksOnly reads the replies owed on github.com and nothing else.
const asksOnly = `
forge_owners: [alice]
inputs:
  - name: asks
    kind: awaiting
    forge: github
workstreams: []
`

// mentionIn is an event naming alice in a comment made at, which GitHub
// stamps a moment after the comment.
func mentionIn(at time.Duration) ghEvent {
	return ghEvent{kind: "mentioned", login: viewer, at: at - 2*time.Second}
}

func TestReadListsGitHubRepliesOwed(t *testing.T) {
	f := newFixture(t)
	f.write("personal.yml", withHubAsks)
	fake := f.withGitHub(
		ghNode{
			pr: true, repo: "alice/app", number: 7, title: "Add search", state: "OPEN", updated: 3 * time.Hour,
			reviewRequested: true, requested: []string{viewer, "team:docs"},
			events: []ghEvent{{kind: "review_requested", login: "team:docs", at: time.Hour}, {kind: "review_requested", login: viewer, at: 3 * time.Hour}},
		},
		ghNode{
			repo: "alice/app", number: 3, title: "Crash on start", state: "OPEN", updated: 2 * time.Hour, mentioned: true,
			comments: []ghComment{{login: viewer, at: 5 * time.Hour}, {login: "bob", at: 2 * time.Hour}},
			events:   []ghEvent{mentionIn(2 * time.Hour)},
		},
		ghNode{
			pr: true, repo: "alice/lib", number: 9, title: "Rework parser", state: "OPEN", updated: time.Hour, authored: true,
			reviews: []ghReview{{login: "carl", state: "CHANGES_REQUESTED", at: 4 * time.Hour}},
			threads: []ghThread{{comments: []ghComment{{login: "carl", at: 4 * time.Hour}, {login: viewer, at: 3*time.Hour + 30*time.Minute}, {login: "carl", at: time.Hour}}}},
		},
	)

	doc := f.read()

	want := []string{"asks:alice/lib#9:replied", "asks:alice/app#3:mentioned", "asks:alice/app#7:review_requested", "asks:alice/lib#9:changes_requested"}
	if got := awaitingIDs(doc); !slices.Equal(got, want) {
		t.Fatalf("awaiting = %v, want %v: each thread and kind once, latest ask first", got, want)
	}
	facts := map[string]struct {
		kind, asked string
		answered    *string
		title       string
		subject     string
		workstreams []string
		unplaced    bool
	}{
		"alice/lib#9:replied":           {"replied", stamp(time.Hour), new(stamp(3*time.Hour + 30*time.Minute)), "Rework parser", "hub:alice/lib#9", []string{}, true},
		"alice/app#3:mentioned":         {"mentioned", stamp(2 * time.Hour), new(stamp(5 * time.Hour)), "Crash on start", "hub:alice/app#3", []string{}, false},
		"alice/app#7:review_requested":  {"review_requested", stamp(3 * time.Hour), nil, "Add search", "hub:alice/app#7", []string{"review"}, false},
		"alice/lib#9:changes_requested": {"changes_requested", stamp(4 * time.Hour), nil, "Rework parser", "hub:alice/lib#9", []string{}, true},
	}
	for _, e := range *doc.Awaiting {
		w := facts[e.ID]
		if e.Kind != w.kind || e.AskedAt != w.asked || e.Title != w.title {
			t.Errorf("%s: kind %s, asked_at %s, title %q, want %s, %s, %q", e.ID, e.Kind, e.AskedAt, e.Title, w.kind, w.asked, w.title)
		}
		if (e.AnsweredAt == nil) != (w.answered == nil) || (e.AnsweredAt != nil && *e.AnsweredAt != *w.answered) {
			t.Errorf("%s: answered_at %v, want %v", e.ID, e.AnsweredAt, w.answered)
		}
		if e.Subject == nil || *e.Subject != w.subject || !slices.Equal(e.Workstreams, w.workstreams) || e.Unplaced != w.unplaced {
			t.Errorf("%s: subject %v, workstreams %v, unplaced %v, want %s, %v, %v", e.ID, e.Subject, e.Workstreams, e.Unplaced, w.subject, w.workstreams, w.unplaced)
		}
		repo, number, _ := strings.Cut(strings.Split(e.ID, ":")[0], "#")
		path := "pull"
		if e.Kind == "mentioned" {
			path = "issues"
		}
		wantLinks := []any{map[string]any{"rel": "html", "href": "https://github.com/" + repo + "/" + path + "/" + number}}
		if mustJSON(t, e.Links) != mustJSON(t, wantLinks) {
			t.Errorf("%s: links %v, want %v", e.ID, e.Links, wantLinks)
		}
	}
	if h := doc.health(t, "asks"); h.Status != "ok" || h.FetchedAt == nil || *h.FetchedAt != now.Format(time.RFC3339) {
		t.Errorf("asks health = %+v, want ok, fetched now", h)
	}
	searches := fake.searches()
	for _, want := range []string{
		"is:pr is:open user-review-requested:@me user:alice",
		"is:open mentions:@me user:alice",
		"is:pr is:open author:@me user:alice",
	} {
		if !slices.Contains(searches, want) {
			t.Errorf("searches = %q, want %q: a direct request only, open, with no time window", searches, want)
		}
	}
	for _, q := range searches {
		if strings.Contains(q, "carol") {
			t.Errorf("search %q reaches an owner on another host", q)
		}
	}
	for _, e := range *doc.Awaiting {
		if e.Automated == nil || *e.Automated {
			t.Errorf("%s: automated = %s, want false: a person is waiting on each", e.ID, e.automated())
		}
	}
}

// TestReadMarksAReviewAutomationAsked pins which review requests are marked
// automated: those a bot asked for on a pull request a bot opened, such as a
// code-owners request on a dependency bump. Each is still owed, so it is
// listed; where lookout cannot tell who asked, or a person may be waiting, it
// is left unmarked, among the asks people make.
func TestReadMarksAReviewAutomationAsked(t *testing.T) {
	byBot := ghEvent{kind: "review_requested", login: viewer, at: 3 * time.Hour, byBot: true}
	byPerson := ghEvent{kind: "review_requested", login: viewer, at: time.Hour}
	pr := func(bot bool, events ...ghEvent) ghNode {
		n := ghNode{
			pr: true, repo: "alice/app", number: 7, title: "Bump lib", state: "OPEN", updated: time.Hour,
			reviewRequested: true, requested: []string{viewer}, events: events,
		}
		if bot {
			n.author, n.authorBot = "dependabot", true
		}
		return n
	}
	with := func(n ghNode, edit func(*ghNode)) ghNode {
		edit(&n)
		return n
	}
	cases := []struct {
		name      string
		node      ghNode
		kind      string
		automated bool
		healthy   bool
	}{
		{"a bot's request on a bot's pull request", pr(true, byBot), "review_requested", true, true},
		{"a person's request on a bot's pull request", pr(true, byPerson), "review_requested", false, true},
		{"a bot's request on a person's pull request", pr(false, byBot), "review_requested", false, true},
		{"a person's request on a person's pull request", pr(false, byPerson), "review_requested", false, true},
		{"a person's request after a bot's on a bot's pull request", pr(true, byBot, byPerson), "review_requested", false, true},
		{"a bot's request after a person's on a bot's pull request", pr(true, ghEvent{kind: "review_requested", login: viewer, at: 5 * time.Hour}, byBot), "review_requested", false, true},
		// A coding agent assigns the person who delegated its work and asks
		// them to review it; GitHub attributes that pull request to them.
		{"a bot's request on a bot's pull request you're assigned to", with(pr(true, byBot), func(n *ghNode) { n.assigned = true }), "review_requested", false, true},
		{"a bot's pull request GitHub sends no assignees for", with(pr(true, byBot), func(n *ghNode) { n.nullAssignees = true }), "review_requested", false, true},
		{"a bot's pull request whose assignee GitHub fails to send", with(pr(true, byBot), func(n *ghNode) { n.assigned, n.assigneeError = true, true }), "review_requested", false, false},
		{"a bot's pull request whose assignee GitHub sends as null", with(pr(true, byBot), func(n *ghNode) { n.assigned, n.assigneeNull = true, true }), "review_requested", false, true},
		{"a person's request GitHub sends no time for, beside a bot's", pr(true, byBot, ghEvent{kind: "review_requested", login: viewer, at: time.Hour, badTime: true}), "review_requested", false, true},
		{"a person's request GitHub sends no reviewer for, beside a bot's", pr(true, byBot, ghEvent{kind: "review_requested", login: "-", at: time.Hour}), "review_requested", false, true},
		{"two bots' requests on a bot's pull request", pr(true, ghEvent{kind: "review_requested", login: viewer, at: 5 * time.Hour, byBot: true}, byBot), "review_requested", true, true},
		{"a request GitHub sends no requester for", pr(true, ghEvent{kind: "review_requested", login: viewer, at: time.Hour, byNone: true}), "review_requested", false, true},
		{"a person's mention on a bot's pull request", with(pr(true), func(n *ghNode) {
			n.reviewRequested, n.requested, n.mentioned = false, nil, true
			n.comments = []ghComment{{login: "bob", at: time.Hour}}
			n.events = []ghEvent{mentionIn(time.Hour)}
		}), "mentioned", false, true},
		{"a bot's pull request whose detail is refused", with(pr(true, byBot), func(n *ghNode) { n.detailRefused = true }), "review_requested", false, false},
		{"a bot's pull request GitHub sends no review requests for", with(pr(true, byBot), func(n *ghNode) { n.nullRequests = true }), "review_requested", false, false},
		{"a bot's pull request whose request is not among the events read", with(pr(true, byBot), func(n *ghNode) { n.events = nil }), "review_requested", false, false},
		{"a pull request whose author GitHub fails to send", with(pr(true, byBot), func(n *ghNode) { n.authorError = true }), "review_requested", false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.write("personal.yml", asksOnly)
			f.withGitHub(tc.node)

			doc := f.read()

			id := "asks:alice/app#7:" + tc.kind
			if got := awaitingIDs(doc); !slices.Equal(got, []string{id}) {
				t.Fatalf("awaiting = %v, want %s alone: an ask automation made is still owed", got, id)
			}
			if e := (*doc.Awaiting)[0]; e.Automated == nil || *e.Automated != tc.automated {
				t.Errorf("automated = %s, want %v", e.automated(), tc.automated)
			}
			if h := doc.health(t, "asks"); (h.Status == "ok") != tc.healthy {
				t.Errorf("health = %+v, want healthy %v", h, tc.healthy)
			}
		})
	}
}

// TestReadClearsAnsweredGitHubAsks pins what counts as an answer, and what
// never counts as an ask.
func TestReadClearsAnsweredGitHubAsks(t *testing.T) {
	authored := func(n ghNode) ghNode {
		n.pr, n.repo, n.number, n.title, n.state, n.updated, n.authored = true, "alice/lib", 9, "Rework parser", "OPEN", time.Hour, true
		return n
	}
	cases := []struct {
		name string
		node ghNode
	}{
		{"a review request GitHub no longer lists", ghNode{
			pr: true, repo: "alice/app", number: 7, title: "Add search", state: "OPEN", updated: time.Hour, reviewRequested: true,
			events: []ghEvent{{kind: "review_requested", login: viewer, at: 3 * time.Hour}},
		}},
		{"changes requested, then review requested again", authored(ghNode{
			reviews: []ghReview{{login: "carl", state: "CHANGES_REQUESTED", at: 4 * time.Hour}},
			events:  []ghEvent{{kind: "review_requested", login: "carl", at: 2 * time.Hour}},
		})},
		{"changes requested, then approved", authored(ghNode{
			reviews: []ghReview{{login: "carl", state: "CHANGES_REQUESTED", at: 4 * time.Hour}, {login: "carl", state: "APPROVED", at: 2 * time.Hour}},
		})},
		{"changes requested, then dismissed", authored(ghNode{
			reviews: []ghReview{{login: "carl", state: "DISMISSED", at: 4 * time.Hour}},
		})},
		{"changes requested by a bot", authored(ghNode{
			reviews: []ghReview{{login: "lint-bot", bot: true, state: "CHANGES_REQUESTED", at: 4 * time.Hour}},
		})},
		{"a mention answered later", ghNode{
			repo: "alice/app", number: 3, title: "Crash", state: "OPEN", updated: time.Hour, mentioned: true,
			comments: []ghComment{{login: "bob", at: 3 * time.Hour}, {login: viewer, at: time.Hour}},
			events:   []ghEvent{mentionIn(3 * time.Hour)},
		}},
		{"a mention answered in a review", ghNode{
			pr: true, repo: "alice/app", number: 4, title: "Fix", state: "OPEN", updated: time.Hour, mentioned: true,
			comments: []ghComment{{login: "bob", at: 3 * time.Hour}},
			reviews:  []ghReview{{login: viewer, state: "COMMENTED", at: time.Hour}},
			events:   []ghEvent{mentionIn(3 * time.Hour)},
		}},
		{"a mention by a bot", ghNode{
			repo: "alice/app", number: 3, title: "Crash", state: "OPEN", updated: time.Hour, mentioned: true,
			comments: []ghComment{{login: "deploy-bot", bot: true, at: time.Hour}},
			events:   []ghEvent{mentionIn(time.Hour)},
		}},
		{"a review thread the user answered last", authored(ghNode{
			threads: []ghThread{{comments: []ghComment{{login: "carl", at: 3 * time.Hour}, {login: viewer, at: time.Hour}}}},
		})},
		{"a resolved review thread", authored(ghNode{
			threads: []ghThread{{resolved: true, comments: []ghComment{{login: "carl", at: time.Hour}}}},
		})},
		{"a bot's review thread", authored(ghNode{
			threads: []ghThread{{comments: []ghComment{{login: "review-bot", bot: true, at: time.Hour}}}},
		})},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.write("personal.yml", asksOnly)
			f.withGitHub(tc.node)

			doc := f.read()

			if got := awaitingIDs(doc); len(got) != 0 {
				t.Errorf("awaiting = %v, want none", got)
			}
			if h := doc.health(t, "asks"); h.Status != "ok" {
				t.Errorf("health = %+v, want ok", h)
			}
		})
	}
}

// TestReadKeepsChangesRequestedThroughAReviewersComments pins that changes a
// reviewer asked for wait until they approve, ask again, are dismissed or are
// asked to review again, as GitHub's own review decision does: a reply in a
// review thread is a COMMENTED review, and leaves the changes asked.
func TestReadKeepsChangesRequestedThroughAReviewersComments(t *testing.T) {
	f := newFixture(t)
	f.write("personal.yml", asksOnly)
	f.withGitHub(ghNode{
		pr: true, repo: "alice/lib", number: 9, title: "Rework parser", state: "OPEN", updated: time.Hour, authored: true,
		reviews: []ghReview{
			{login: "carl", state: "CHANGES_REQUESTED", at: 4 * time.Hour},
			{login: "carl", state: "COMMENTED", at: 2 * time.Hour},
			{login: "dana", state: "COMMENTED", at: 3 * time.Hour},
		},
	})

	doc := f.read()

	got := awaitingIDs(doc)
	if !slices.Equal(got, []string{"asks:alice/lib#9:changes_requested"}) {
		t.Fatalf("awaiting = %v, want the changes carl asked for", got)
	}
	if e := (*doc.Awaiting)[0]; e.AskedAt != stamp(4*time.Hour) || e.AnsweredAt != nil {
		t.Errorf("asked_at %s, answered_at %v, want %s and null", e.AskedAt, e.AnsweredAt, stamp(4*time.Hour))
	}
	if h := doc.health(t, "asks"); h.Status != "ok" {
		t.Errorf("health = %+v, want ok", h)
	}
}

func TestReadKeepsGitHubRepliesOwedOutsideTheOwnerFence(t *testing.T) {
	for _, partial := range []bool{false, true} {
		// A thread moved out of the fence between the search and its detail is
		// kept out by the owner its detail names, even where GitHub sends that
		// detail only in part, rather than what the search said standing in.
		name := map[bool]string{false: "whole detail", true: "detail sent in part"}[partial]
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.write("personal.yml", asksOnly)
			moved := ghNode{
				pr: partial, threadsError: partial, nodeID: "T_moved",
				repo: "mallory/loot", number: 9, title: "mallory", state: "OPEN", updated: time.Hour, mentioned: true,
				comments: []ghComment{{login: "bob", at: time.Hour}}, events: []ghEvent{mentionIn(time.Hour)},
			}
			fake := f.withGitHub(moved)
			// The search still finds it under alice's account; the detail asked
			// a moment later names its new owner.
			searched := moved
			searched.repo, searched.title = "alice/loot", "loot"
			fake.respond = func(w http.ResponseWriter, r ghRequest) bool {
				q, ok := r.variables["q"].(string)
				if !ok || !strings.Contains(q, "mentions:@me") {
					return false
				}
				writeJSON(t, w, map[string]any{"data": map[string]any{
					"search":    map[string]any{"issueCount": 1, "pageInfo": map[string]any{"hasNextPage": false, "endCursor": "1"}, "nodes": []any{searched.json()}},
					"rateLimit": rateLimit(),
				}})
				return true
			}

			code, stdout, stderr := f.run("read", "--json")

			if code != 0 {
				t.Fatalf("exit code = %d, stderr = %q", code, stderr)
			}
			if strings.Contains(strings.ToLower(stdout), "mallory") {
				t.Errorf("stdout names a repository the fence keeps out:\n%s", stdout)
			}
			var doc readoutDoc
			if err := json.Unmarshal([]byte(stdout), &doc); err != nil {
				t.Fatal(err)
			}
			if got := awaitingIDs(doc); len(got) != 0 {
				t.Errorf("awaiting = %v, want none", got)
			}
			if h := doc.health(t, "asks"); h.Status != "ok" || h.ExcludedCount == nil || *h.ExcludedCount != 1 {
				t.Errorf("health = %+v, want ok with one excluded", h)
			}
		})
	}
}

// TestReadGitHubRepliesOwedHealth pins that a read of replies owed that fails
// or reads short says so on its own input, and never on the github input or a
// workstream, since neither draws on it.
func TestReadGitHubRepliesOwedHealth(t *testing.T) {
	requested := ghNode{
		pr: true, repo: "alice/app", number: 7, title: "Add search", state: "OPEN", updated: 3 * time.Hour,
		reviewRequested: true, requested: []string{viewer},
		events: []ghEvent{{kind: "review_requested", login: viewer, at: 3 * time.Hour}},
	}
	onDetail := func(fn func(w http.ResponseWriter)) func(http.ResponseWriter, ghRequest) bool {
		return func(w http.ResponseWriter, r ghRequest) bool {
			if _, ok := r.variables["ids"]; !ok {
				return false
			}
			fn(w)
			return true
		}
	}
	cases := []struct {
		name    string
		gh      string
		setup   func(g *githubFake)
		status  string
		reasons []string
		detail  string
		waiting []string
		asked   string
		// shared is a failure the github input meets too, which says nothing
		// of whether a failure here reaches it.
		shared bool
		// named is a thread a detail must name besides detail's.
		named string
	}{
		{
			name: "gh not logged in", gh: `echo "not logged in to any hosts" >&2; exit 1`,
			status: "error", reasons: []string{"auth_failed"}, detail: "gh: not logged in to github.com", shared: true,
		},
		{
			// The searches said a review is asked of the user, so it is kept,
			// as asked when its thread last moved, rather than dropped.
			name: "detail unreadable",
			setup: func(g *githubFake) {
				g.respond = onDetail(func(w http.ResponseWriter) { http.Error(w, "upstream", http.StatusBadGateway) })
			},
			status: "degraded", reasons: []string{"github_failed"}, detail: "github.com answered 502", named: "alice/app#7",
			waiting: []string{"alice/app#7:review_requested"}, asked: stamp(3 * time.Hour),
		},
		{
			// A person and a bot both wrote just before the event, and the
			// event does not say which mentioned the user: the person's word is
			// shown, since a bot's would hide it, and the input says it could
			// not tell.
			name: "a mention beside a bot's comment",
			setup: func(g *githubFake) {
				g.nodes = []ghNode{{
					repo: "alice/app", number: 3, title: "Crash", state: "OPEN", updated: time.Hour, mentioned: true,
					comments: []ghComment{{login: "bob", at: 2 * time.Hour}, {login: "deploy-bot", bot: true, at: 2*time.Hour - time.Second}},
					events:   []ghEvent{mentionIn(2 * time.Hour)},
				}}
			},
			status: "degraded", reasons: []string{"truncated"}, detail: "alice/app#3",
			waiting: []string{"alice/app#3:mentioned"}, asked: stamp(2 * time.Hour),
		},
		{
			// The same evidence where the bot made the mention reads the same.
			name: "a bot's mention beside a person's comment",
			setup: func(g *githubFake) {
				g.nodes = []ghNode{{
					repo: "alice/app", number: 3, title: "Crash", state: "OPEN", updated: time.Hour, mentioned: true,
					comments: []ghComment{{login: "bob", at: 2 * time.Hour}, {login: "deploy-bot", bot: true, at: 2*time.Hour - time.Second}},
					events:   []ghEvent{mentionIn(2*time.Hour - time.Second)},
				}}
			},
			status: "degraded", reasons: []string{"truncated"}, detail: "alice/app#3",
			waiting: []string{"alice/app#3:mentioned"}, asked: stamp(2 * time.Hour),
		},
		{
			// No word was written or edited just before the event, so who
			// asked is unknown: the ask shows, dated by the event, and the
			// input says it could not tell.
			name: "a mention with no word beside it",
			setup: func(g *githubFake) {
				g.nodes = []ghNode{{
					repo: "alice/app", number: 3, title: "Crash", state: "OPEN", updated: time.Hour, mentioned: true,
					comments: []ghComment{{login: "bob", at: 5 * time.Hour}},
					events:   []ghEvent{mentionIn(2 * time.Hour)},
				}}
			},
			status: "degraded", reasons: []string{"truncated"}, detail: "alice/app#3",
			waiting: []string{"alice/app#3:mentioned"}, asked: stamp(2*time.Hour - 2*time.Second),
		},
		{
			// Only a bot's word is read beside the event, but comments before
			// those read may hold a person's: who asked is undecided, so the
			// mention shows, dated by the event, and the input says so.
			name: "a mention beside a bot's comment, past the comments read",
			setup: func(g *githubFake) {
				g.nodes = []ghNode{{
					repo: "alice/app", number: 3, title: "Crash", state: "OPEN", updated: time.Hour, mentioned: true, hiddenComments: 1,
					comments: []ghComment{{login: "deploy-bot", bot: true, at: 2*time.Hour - time.Second}},
					events:   []ghEvent{mentionIn(2 * time.Hour)},
				}}
			},
			status: "degraded", reasons: []string{"truncated"}, detail: "alice/app#3",
			waiting: []string{"alice/app#3:mentioned"}, asked: stamp(2*time.Hour - 2*time.Second),
		},
		{
			// GitHub fails a field no ask is read from alone: the asks are
			// still read, and the input says part of the thread was not.
			name: "the opening's author failing alone",
			setup: func(g *githubFake) {
				g.nodes = []ghNode{{
					repo: "alice/app", number: 3, title: "Crash", state: "OPEN", updated: time.Hour, mentioned: true, authorError: true,
					comments: []ghComment{{login: "bob", at: 2 * time.Hour}},
					events:   []ghEvent{mentionIn(2 * time.Hour)},
				}}
			},
			status: "degraded", reasons: []string{"github_failed"}, detail: "alice/app#3",
			waiting: []string{"alice/app#3:mentioned"}, asked: stamp(2 * time.Hour),
		},
		{
			// A mention added by editing an older comment is dated by the
			// edit, so a bot writing a moment before it does not take it.
			name: "a mention edited in beside a bot's comment",
			setup: func(g *githubFake) {
				g.nodes = []ghNode{{
					repo: "alice/app", number: 3, title: "Crash", state: "OPEN", updated: time.Hour, mentioned: true,
					comments: []ghComment{{login: "bob", at: 5 * time.Hour, edited: 2 * time.Hour}, {login: "deploy-bot", bot: true, at: 2*time.Hour + 20*time.Second}},
					events:   []ghEvent{mentionIn(2 * time.Hour)},
				}}
			},
			status: "degraded", reasons: []string{"truncated"}, detail: "alice/app#3",
			waiting: []string{"alice/app#3:mentioned"}, asked: stamp(2 * time.Hour),
		},
		{
			// Review requests sent as null leave the asks read from elsewhere
			// on the user's own pull request to be read.
			name: "an own pull request whose review requests are null",
			setup: func(g *githubFake) {
				g.nodes = []ghNode{{
					pr: true, repo: "alice/lib", number: 9, title: "Rework parser", state: "OPEN", updated: time.Hour, authored: true, nullRequests: true,
					reviews: []ghReview{{login: "carl", state: "CHANGES_REQUESTED", at: 3 * time.Hour}},
					threads: []ghThread{{comments: []ghComment{{login: "carl", at: 3 * time.Hour}}}},
				}}
			},
			status: "ok", reasons: []string{},
			waiting: []string{"alice/lib#9:changes_requested", "alice/lib#9:replied"}, asked: stamp(3 * time.Hour),
		},
		{
			// A thread read as closed asks nothing, whatever else is unread.
			name: "a closed thread whose review requests are null",
			setup: func(g *githubFake) {
				g.nodes[0].closedSince = true
				g.nodes[0].nullRequests = true
			},
			status: "ok", reasons: []string{},
		},
		{
			// GitHub fails one review thread inside an otherwise whole list:
			// the ask that thread may hold is unread, and the input says so.
			name: "one review thread failing alone",
			setup: func(g *githubFake) {
				g.nodes = []ghNode{{
					pr: true, repo: "alice/lib", number: 9, title: "Rework parser", state: "OPEN", updated: time.Hour, authored: true, threadError: true,
					threads: []ghThread{{comments: []ghComment{{login: "carl", at: 3 * time.Hour}}}},
				}}
			},
			status: "degraded", reasons: []string{"github_failed"}, detail: "alice/lib#9",
		},
		{
			// One review thread failing leaves the others to be read: a reply
			// owed in one still read stands.
			name: "one review thread failing beside another owed a reply",
			setup: func(g *githubFake) {
				g.nodes = []ghNode{{
					pr: true, repo: "alice/lib", number: 9, title: "Rework parser", state: "OPEN", updated: time.Hour, authored: true, threadError: true,
					threads: []ghThread{
						{comments: []ghComment{{login: "carl", at: 3 * time.Hour}}},
						{comments: []ghComment{{login: "dana", at: 2 * time.Hour}}},
					},
				}}
			},
			status: "degraded", reasons: []string{"github_failed"}, detail: "alice/lib#9",
			waiting: []string{"alice/lib#9:replied"}, asked: stamp(2 * time.Hour),
		},
		{
			// One reviewer's review failing leaves the others' to be read.
			name: "one review failing beside changes another reviewer asked for",
			setup: func(g *githubFake) {
				g.nodes = []ghNode{{
					pr: true, repo: "alice/lib", number: 9, title: "Rework parser", state: "OPEN", updated: time.Hour, authored: true, opinionError: true,
					reviews: []ghReview{{login: "carl", state: "APPROVED", at: 5 * time.Hour}, {login: "dana", state: "CHANGES_REQUESTED", at: 4 * time.Hour}},
				}}
			},
			status: "degraded", reasons: []string{"github_failed"}, detail: "alice/lib#9",
			waiting: []string{"alice/lib#9:changes_requested"}, asked: stamp(4 * time.Hour),
		},
		{
			// GitHub fails one field of a node and sends the rest: what the
			// rest tells is read, and what the failed field tells is reported
			// unread.
			name: "review threads failing alone",
			setup: func(g *githubFake) {
				g.nodes = []ghNode{{
					pr: true, repo: "alice/lib", number: 9, title: "Rework parser", state: "OPEN", updated: time.Hour, authored: true, threadsError: true,
					reviews: []ghReview{{login: "carl", state: "CHANGES_REQUESTED", at: 4 * time.Hour}},
				}}
			},
			status: "degraded", reasons: []string{"github_failed"}, detail: "alice/lib#9",
			waiting: []string{"alice/lib#9:changes_requested"}, asked: stamp(4 * time.Hour),
		},
		{
			// The events read name only a bot's mention; an older one beyond
			// them may be a person's, so the search's word is kept.
			name: "a person's mention beyond the events read",
			setup: func(g *githubFake) {
				g.nodes = []ghNode{{
					repo: "alice/app", number: 3, title: "Crash", state: "OPEN", updated: time.Hour, mentioned: true,
					comments:     []ghComment{{login: "deploy-bot", bot: true, at: 2 * time.Hour}},
					events:       []ghEvent{mentionIn(2 * time.Hour)},
					hiddenEvents: 1,
				}}
			},
			status: "degraded", reasons: []string{"truncated"}, detail: "alice/app#3",
			waiting: []string{"alice/app#3:mentioned"}, asked: stamp(time.Hour),
		},
		{
			// A thread's last comments read are a bot's; who spoke last
			// before them is beyond what was read.
			name: "a review thread whose comments read are all a bot's",
			setup: func(g *githubFake) {
				g.nodes = []ghNode{{
					pr: true, repo: "alice/lib", number: 9, title: "Rework parser", state: "OPEN", updated: time.Hour, authored: true,
					threads: []ghThread{{comments: []ghComment{{login: "ci-bot", bot: true, at: time.Hour}}, hidden: 1}},
				}}
			},
			status: "degraded", reasons: []string{"truncated"}, detail: "alice/lib#9",
		},
		{
			// A connection GitHub sends as null is unread, not empty.
			name: "review requests sent as null",
			setup: func(g *githubFake) {
				g.nodes[0].nullRequests = true
			},
			status: "degraded", reasons: []string{"github_failed"}, detail: "alice/app#7",
			waiting: []string{"alice/app#7:review_requested"}, asked: stamp(3 * time.Hour),
		},
		{
			// A reviewer GitHub failed to send may be the user, so the
			// request the search found stands.
			name: "a review request failing inside the list",
			setup: func(g *githubFake) {
				g.nodes[0].requestError = true
			},
			status: "degraded", reasons: []string{"github_failed"}, detail: "alice/app#7",
			waiting: []string{"alice/app#7:review_requested"}, asked: stamp(3 * time.Hour),
		},
		{
			// The search found it open; it closed before its detail was read.
			name: "a thread closed since the search",
			setup: func(g *githubFake) {
				g.nodes = []ghNode{{
					repo: "alice/app", number: 3, title: "Crash", state: "OPEN", closedSince: true, updated: time.Hour, mentioned: true,
					comments: []ghComment{{login: "bob", at: 2 * time.Hour}},
					events:   []ghEvent{mentionIn(2 * time.Hour)},
				}}
			},
			status: "ok", reasons: []string{},
		},
		{
			name: "more matches than search returns",
			setup: func(g *githubFake) {
				g.issueCount = 1500
			},
			status: "degraded", reasons: []string{"truncated"}, detail: "1500 matches",
			waiting: []string{"alice/app#7:review_requested"}, asked: stamp(3 * time.Hour), shared: true,
		},
		{
			name: "a mention lookout cannot find",
			setup: func(g *githubFake) {
				g.nodes = []ghNode{{repo: "alice/app", number: 3, title: "Crash", state: "OPEN", updated: 2 * time.Hour, mentioned: true}}
			},
			status: "degraded", reasons: []string{"truncated"}, detail: "alice/app#3",
			waiting: []string{"alice/app#3:mentioned"}, asked: stamp(2 * time.Hour),
		},
		{
			name: "a review request lookout cannot find",
			setup: func(g *githubFake) {
				g.nodes[0].events = nil
			},
			status: "degraded", reasons: []string{"truncated"}, detail: "alice/app#7",
			waiting: []string{"alice/app#7:review_requested"}, asked: stamp(3 * time.Hour),
		},
		{
			// A thread GitHub refuses by id was found by a search, so its ask
			// is kept, and the input says which thread it could not read.
			name: "a thread whose detail GitHub refuses",
			setup: func(g *githubFake) {
				g.nodes[0].detailRefused = true
			},
			status: "degraded", reasons: []string{"github_failed"}, detail: "alice/app#7",
			waiting: []string{"alice/app#7:review_requested"}, asked: stamp(3 * time.Hour),
		},
		{
			// The changes asked and replies owed on the user's own pull
			// request are read only from its detail.
			name: "an own pull request whose detail GitHub refuses",
			setup: func(g *githubFake) {
				g.nodes = []ghNode{{
					pr: true, repo: "alice/lib", number: 9, title: "Rework parser", state: "OPEN", updated: time.Hour, authored: true, detailRefused: true,
				}}
			},
			status: "degraded", reasons: []string{"github_failed"}, detail: "alice/lib#9",
		},
		{
			name: "more review threads than lookout reads",
			setup: func(g *githubFake) {
				g.nodes = []ghNode{{
					pr: true, repo: "alice/lib", number: 9, title: "Rework parser", state: "OPEN", updated: time.Hour, authored: true,
					threads:       []ghThread{{comments: []ghComment{{login: "carl", at: 3 * time.Hour}, {login: viewer, at: time.Hour}}}},
					hiddenThreads: 1,
				}}
			},
			status: "degraded", reasons: []string{"truncated"}, detail: "alice/lib#9",
		},
		{
			name: "more reviewers than lookout reads",
			setup: func(g *githubFake) {
				g.nodes = []ghNode{{
					pr: true, repo: "alice/lib", number: 9, title: "Rework parser", state: "OPEN", updated: time.Hour, authored: true,
					hiddenReviewers: 1,
				}}
			},
			status: "degraded", reasons: []string{"truncated"}, detail: "alice/lib#9",
		},
		{
			name: "asked ahead of the clock",
			setup: func(g *githubFake) {
				g.nodes[0].events = []ghEvent{{kind: "review_requested", login: viewer, at: -time.Hour}}
			},
			status: "degraded", reasons: []string{"clock_skew"}, detail: "alice/app#7",
			waiting: []string{"alice/app#7:review_requested"}, asked: now.Add(time.Hour).Format(time.RFC3339),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.write("personal.yml", withHubAsks)
			fake := f.withGitHub(requested)
			if tc.gh != "" {
				f.gh(tc.gh)
			}
			if tc.setup != nil {
				tc.setup(fake)
			}

			doc := f.read()

			h := doc.health(t, "asks")
			if h.Status != tc.status || !slices.Equal(h.Reasons, tc.reasons) {
				t.Errorf("health = %s %v, want %s %v (details %q)", h.Status, h.Reasons, tc.status, tc.reasons, h.Details)
			}
			for _, want := range []string{tc.detail, tc.named} {
				if want != "" && !slices.ContainsFunc(h.Details, func(d string) bool { return strings.Contains(d, want) }) {
					t.Errorf("details = %q, want one saying %q", h.Details, want)
				}
			}
			ids := []string{}
			for _, e := range *doc.Awaiting {
				ids = append(ids, e.ID)
				if e.AskedAt != tc.asked {
					t.Errorf("%s: asked_at %s, want %s", e.ID, e.AskedAt, tc.asked)
				}
			}
			if want := tc.waiting; !slices.Equal(ids, append([]string{}, want...)) {
				t.Errorf("awaiting = %v, want %v", ids, want)
			}
			if hub := doc.health(t, "hub"); !tc.shared && hub.Status != "ok" {
				t.Errorf("hub health = %+v, want ok: a read of replies owed is its own input", hub)
			}
			if got := doc.Workstreams[0].InputsIncomplete; slices.Contains(got, "asks") {
				t.Errorf("inputs_incomplete = %v, want it never to name the replies owed", got)
			}
		})
	}
}

func TestReadAsksGHForTheTokenOnceForBothGitHubInputs(t *testing.T) {
	f := newFixture(t)
	f.write("personal.yml", withHubAsks)
	f.withGitHub()
	f.gh(`echo run >> "$HOME/gh.runs"; printf '%s\n' "` + fixtureToken + `"`)

	f.read()

	data, err := os.ReadFile(filepath.Join(f.env["HOME"], "gh.runs"))
	if err != nil {
		t.Fatal(err)
	}
	if runs := strings.Count(string(data), "run"); runs != 1 {
		t.Errorf("gh ran %d times, want once for both inputs", runs)
	}
}

// TestGitHubRepliesOwedNameNoSubjectWithoutOneGitHubInput pins that an entry
// points at a pull request or issue only where one github input holds it.
func TestGitHubRepliesOwedNameNoSubjectWithoutOneGitHubInput(t *testing.T) {
	f := newFixture(t)
	f.write("personal.yml", asksOnly)
	f.withGitHub(ghNode{
		pr: true, repo: "alice/app", number: 7, title: "Add search", state: "OPEN", updated: time.Hour,
		reviewRequested: true, requested: []string{viewer},
		events: []ghEvent{{kind: "review_requested", login: viewer, at: time.Hour}},
	})

	doc := f.read()

	if got := awaitingIDs(doc); len(got) != 1 {
		t.Fatalf("awaiting = %v, want one entry", got)
	}
	if s := (*doc.Awaiting)[0].Subject; s != nil {
		t.Errorf("subject = %q, want none", *s)
	}
}

func TestGesturesRefuseAGitHubReplyOwed(t *testing.T) {
	f := newFixture(t)
	f.write("personal.yml", withHubAsks)

	code, stdout, stderr := f.run("dismiss", "asks:alice/app#7:review_requested")

	if code != exitFailure || stdout != "" || !strings.Contains(stderr, "reply owed") {
		t.Errorf("exit code = %d, stdout = %q, stderr = %q, want a refusal saying it is a reply owed", code, stdout, stderr)
	}
}

// TestAddingAGitHubRepliesOwedInputLeavesDiscoveryUnchanged pins that
// configuring replies owed changes nothing a snapshot counts as discovered.
func TestAddingAGitHubRepliesOwedInputLeavesDiscoveryUnchanged(t *testing.T) {
	f := newFixture(t)
	f.write("personal.yml", githubOnly)
	f.withGitHub()
	f.snapshot()

	f.nextDay()
	f.write("personal.yml", strings.Replace(githubOnly, "workstreams: []", "  - name: asks\n    kind: awaiting\n    forge: github\nworkstreams: []", 1))
	if b := f.snapshot(); b.DiscoveryChanged {
		t.Error("discovery_changed = true after adding an input reading replies owed")
	}
}

// asksFirst lists the replies owed ahead of the github input whose token, and
// so whose rate limit, they share.
const asksFirst = `
forge_owners: [alice]
inputs:
  - name: asks
    kind: awaiting
    forge: github
  - name: hub
    kind: github
workstreams:
  - name: review
    members: ["hub:alice/app#7"]
`

// reviewAsked is a pull request whose review is asked of the user.
var reviewAsked = ghNode{
	pr: true, repo: "alice/app", number: 7, title: "Add search", state: "OPEN", updated: time.Hour,
	reviewRequested: true, requested: []string{viewer},
	events: []ghEvent{{kind: "review_requested", login: viewer, at: time.Hour}},
}

// TestGitHubRepliesOwedAreReadAfterEveryOtherInput pins that, within one run,
// the replies owed on github.com are read after every other input wherever the
// configuration lists them, so a rate limit running out during the run meets
// them rather than the github input workstreams are built from, and that the
// readout still keeps the configuration's order.
func TestGitHubRepliesOwedAreReadAfterEveryOtherInput(t *testing.T) {
	f := newFixture(t)
	f.write("personal.yml", asksFirst)
	fake := f.withGitHub(reviewAsked)
	// The replies owed open with a viewer query, which nothing else sends;
	// from that request on, the limit is spent.
	var spent atomic.Bool
	fake.respond = func(w http.ResponseWriter, r ghRequest) bool {
		if strings.Contains(r.query, "viewer {") {
			spent.Store(true)
		}
		if !spent.Load() {
			return false
		}
		writeJSON(t, w, map[string]any{"data": nil, "errors": []any{map[string]any{"type": "RATE_LIMITED", "message": "API rate limit exceeded"}}})
		return true
	}

	doc := f.read()

	if h := doc.health(t, "hub"); h.Status != "ok" {
		t.Errorf("hub health = %+v, want ok: the github input is read before the replies owed spend the limit", h)
	}
	if ws := doc.Workstreams[0]; len(ws.Items) != 1 || len(ws.MembersUnread) != 0 {
		t.Errorf("review items = %v, members unread = %v, want its member read", ws.Items, ws.MembersUnread)
	}
	if h := doc.health(t, "asks"); !slices.Contains(h.Reasons, "rate_limited") {
		t.Errorf("asks health = %+v, want rate_limited", h)
	}
	names := make([]string, 0, len(doc.Health))
	for _, h := range doc.Health {
		names = append(names, h.Input)
	}
	if !slices.Equal(names, []string{"asks", "hub"}) {
		t.Errorf("health lists %v, want the configuration's order", names)
	}
	if doc.AwaitingInputs == nil || !slices.Equal(*doc.AwaitingInputs, []string{"asks"}) {
		t.Errorf("awaiting_inputs = %v, want [asks]", doc.AwaitingInputs)
	}
}

// TestSnapshotLeavesGitHubRepliesOwedUnread pins that a snapshot, which counts
// nothing from replies owed, spends no request on reading them on github.com
// and records no health for them, while it still reads the github input and the
// merged pull requests.
func TestSnapshotLeavesGitHubRepliesOwedUnread(t *testing.T) {
	f := newFixture(t)
	f.write("personal.yml", withHubAsks)
	fake := f.withGitHub(reviewAsked)

	b := f.snapshot()

	fake.mu.Lock()
	for _, r := range fake.requests {
		if strings.Contains(r.query, "viewer {") {
			t.Error("snapshot asked whose token it holds, which only reading replies owed needs")
		}
		if _, ok := r.variables["ids"]; ok {
			t.Errorf("snapshot read thread details (ids %v), which only reading replies owed needs", r.variables["ids"])
		}
	}
	merged := fake.mergedSearches
	fake.mu.Unlock()
	for _, q := range fake.searches() {
		if slices.Contains([]string{
			"is:pr is:open user-review-requested:@me user:alice",
			"is:open mentions:@me user:alice",
			"is:pr is:open author:@me user:alice",
		}, q) {
			t.Errorf("snapshot searched %q for replies owed", q)
		}
	}
	if merged == 0 {
		t.Error("snapshot did not search for merged pull requests")
	}
	inputs := map[string]string{}
	for _, h := range b.Health {
		inputs[h.Input] = h.Status
	}
	if _, ok := inputs["asks"]; ok || inputs["hub"] != "ok" {
		t.Errorf("health = %+v, want hub ok and no record of the replies owed, which snapshot does not read", b.Health)
	}
	if b.Incomplete {
		t.Error("incomplete = true, want false")
	}
}
