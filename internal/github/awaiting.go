package github

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jakewan/lookout/internal/config"
	"github.com/jakewan/lookout/internal/health"
	"github.com/jakewan/lookout/internal/readout"
)

// The kinds of reply owed this reader reports, as awaiting.v1 names them.
const (
	kindReviewRequested  = "review_requested"
	kindMentioned        = "mentioned"
	kindChangesRequested = "changes_requested"
	kindReplied          = "replied"
)

// The bounds of one detail query. Every connection but the two lists read
// from their start, reviewRequests and latestOpinionatedReviews, is read from
// its latest end, so a bound cuts off only what is oldest. Where what a bound
// cuts off could hide an ask, the input is degraded as truncated, naming the
// thread: an event beyond eventsBound, a review thread beyond threadsBound, or
// a list longer than it reads. Comments and reviews beyond theirs can hide
// only an answer, so an ask shows waiting rather than going missing.
const (
	requestsBound = 100
	// assigneesBound reads every assignee a pull request can have: GitHub's
	// documentation of assignees caps them at 10. Were the cap raised, a list
	// longer than this would leave an ask unmarked rather than hidden.
	assigneesBound      = 10
	reviewersBound      = 100
	reviewsBound        = 50
	threadsBound        = 50
	threadCommentsBound = 20
	commentsBound       = 50
	eventsBound         = 50
	// detailChunk is how many threads one detail query asks for.
	// TestDetailChunkStaysWithinTheResponseBound checks it is within what
	// github.com's nodes(ids:) accepts, and that a full chunk at every bound
	// stays under maxResponse.
	detailChunk = 25
	// recordBytes bounds one record a detail query returns, as JSON: an
	// author's type and login, a time, and a review's state, or an event's
	// type and time with a reviewer's type and login and a requester's type.
	recordBytes = 256
)

// mentionLag is how long before GitHub's event naming the user a comment can
// have been written and still be the one that named them. On public threads
// GitHub stamped the event a second or two after the comment; were the lag
// longer, a mention would be dated by its event and its asker left unknown,
// so a bot's mention would count as an ask. A mention added by editing a
// comment is stamped when the edit was made, so no comment lies close enough
// to it. On public pull requests GitHub recorded no event for a mention in a
// review or a review comment, and its mentions search did not find a pull
// request mentioning someone only there, so such a mention goes unread; were
// GitHub to record one, it would be read and dated as a comment's is.
const mentionLag = time.Minute

// threadFields selects, for a pull request or an issue alike, what keeps an
// ask the search reported when its detail cannot be read.
const threadFields = `__typename
... on PullRequest { id number title url updatedAt repository { nameWithOwner owner { login } } }
... on Issue { id number title url updatedAt repository { nameWithOwner owner { login } } }`

var threadSearch = searchQuery(threadFields, pageSize)

// detailQuery reads what tells each thread's asks from its answers. A reaction
// is never asked for: it is not an answer.
var detailQuery = `query($ids: [ID!]!) {
nodes(ids: $ids) {
__typename
... on PullRequest { id number title url state createdAt lastEditedAt updatedAt repository { nameWithOwner owner { login } } author { __typename login }
assignees(first: ` + strconv.Itoa(assigneesBound) + `) { totalCount nodes { login } }
reviewRequests(first: ` + strconv.Itoa(requestsBound) + `) { totalCount nodes { requestedReviewer { __typename ... on User { login } } } }
reviews(last: ` + strconv.Itoa(reviewsBound) + `) { nodes { author { __typename login } state submittedAt } }
latestOpinionatedReviews(first: ` + strconv.Itoa(reviewersBound) + `) { totalCount nodes { author { __typename login } state submittedAt } }
reviewThreads(last: ` + strconv.Itoa(threadsBound) + `) { totalCount nodes { isResolved comments(last: ` + strconv.Itoa(threadCommentsBound) + `) { totalCount nodes { author { __typename login } createdAt } } } }
comments(last: ` + strconv.Itoa(commentsBound) + `) { totalCount nodes { author { __typename login } createdAt lastEditedAt } }
timelineItems(last: ` + strconv.Itoa(eventsBound) + `, itemTypes: [REVIEW_REQUESTED_EVENT, MENTIONED_EVENT]) { totalCount nodes { __typename ... on ReviewRequestedEvent { createdAt requestedBy: actor { __typename } requestedReviewer { __typename ... on User { login } } } ... on MentionedEvent { createdAt actor { login } } } }
}
... on Issue { id number title url state createdAt lastEditedAt updatedAt repository { nameWithOwner owner { login } } author { __typename login }
comments(last: ` + strconv.Itoa(commentsBound) + `) { totalCount nodes { author { __typename login } createdAt lastEditedAt } }
timelineItems(last: ` + strconv.Itoa(eventsBound) + `, itemTypes: [MENTIONED_EVENT]) { totalCount nodes { __typename ... on MentionedEvent { createdAt actor { login } } } }
}
}
}`

// thread is a pull request or issue as the searches and the detail query
// return it; the connections are present only in a detail answer.
type thread struct {
	Typename string `json:"__typename"`
	ID       string `json:"id"`
	Number   int    `json:"number"`
	Title    string `json:"title"`
	URL      string `json:"url"`
	// State is present only in a detail answer: the searches ask for open
	// threads, and one may close before its detail is read.
	State     string `json:"state"`
	CreatedAt string `json:"createdAt"`
	// LastEditedAt is when its description was last edited, which is when a
	// mention edited into it is stamped.
	LastEditedAt string     `json:"lastEditedAt"`
	UpdatedAt    string     `json:"updatedAt"`
	Repository   repository `json:"repository"`
	Author       *actor     `json:"author"`
	// Assignees is present only on a pull request's detail answer.
	Assignees *struct {
		TotalCount int      `json:"totalCount"`
		Nodes      []*actor `json:"nodes"`
	} `json:"assignees"`
	// ReviewRequests lists who is asked to review now. GitHub's documentation
	// of requested reviewers says one who submits a review is no longer
	// requested; were it otherwise, a review given would keep waiting.
	ReviewRequests *struct {
		TotalCount int `json:"totalCount"`
		Nodes      []struct {
			RequestedReviewer *actor `json:"requestedReviewer"`
		} `json:"nodes"`
	} `json:"reviewRequests"`
	Reviews *struct {
		Nodes []review `json:"nodes"`
	} `json:"reviews"`
	// LatestOpinionatedReviews is each reviewer's latest review that approved,
	// asked for changes or was dismissed. It leaves out a COMMENTED review,
	// which every reply in a review thread is, as GitHub's own review decision
	// does.
	LatestOpinionatedReviews *struct {
		TotalCount int      `json:"totalCount"`
		Nodes      []review `json:"nodes"`
	} `json:"latestOpinionatedReviews"`
	ReviewThreads *struct {
		TotalCount int `json:"totalCount"`
		Nodes      []struct {
			IsResolved bool `json:"isResolved"`
			Comments   struct {
				TotalCount int       `json:"totalCount"`
				Nodes      []comment `json:"nodes"`
			} `json:"comments"`
		} `json:"nodes"`
	} `json:"reviewThreads"`
	Comments *struct {
		TotalCount int       `json:"totalCount"`
		Nodes      []comment `json:"nodes"`
	} `json:"comments"`
	// TimelineItems' totalCount counts only the event kinds asked for.
	TimelineItems *struct {
		TotalCount int `json:"totalCount"`
		Nodes      []struct {
			Typename  string `json:"__typename"`
			CreatedAt string `json:"createdAt"`
			Actor     *actor `json:"actor"`
			// RequestedBy is who asked for a review, read as its type alone,
			// which is all that tells automation from a person.
			RequestedBy       *actor `json:"requestedBy"`
			RequestedReviewer *actor `json:"requestedReviewer"`
		} `json:"nodes"`
	} `json:"timelineItems"`
}

// actor is a comment's or review's author, a requested reviewer, or the user
// an event names. A team requested to review has no login.
type actor struct {
	Typename string `json:"__typename"`
	Login    string `json:"login"`
}

type review struct {
	Author      *actor `json:"author"`
	State       string `json:"state"`
	SubmittedAt string `json:"submittedAt"`
}

type comment struct {
	Author       *actor `json:"author"`
	CreatedAt    string `json:"createdAt"`
	LastEditedAt string `json:"lastEditedAt"`
}

func (t thread) itemID() string { return itemID(t.Repository.NameWithOwner, t.Number) }

// word is one thing someone wrote in a thread, and when.
type word struct {
	who *actor
	at  time.Time
}

// is reports whether a is the user named login. GitHub compares logins without
// regard to case.
func (a *actor) is(login string) bool { return a != nil && strings.EqualFold(a.Login, login) }

// asks reports whether what a wrote can be an ask of login: never one by a bot
// or by the user themselves. A deleted account's words are kept, since what
// they asked may still wait.
func (a *actor) asks(login string) bool { return !a.is(login) && (a == nil || a.Typename != "Bot") }

// parseTime reads a GitHub timestamp, or gives the zero time where it does not
// parse, which every rule here then treats as absent.
func parseTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}
	}
	return t.UTC()
}

// ReadAwaiting reports the replies owed in's user on github.com, within the
// owner fence: reviews requested of them directly, threads mentioning them, and
// changes requested or a reviewer's last word on their own open pull requests.
// It reports when each standing ask was made and last answered, and leaves
// whether it still waits to internal/readout; a thread asking nothing of the
// user, such as a review request withdrawn or changes since approved, is left
// out.
// subject is the github input whose items each entry's thread is named in, or
// empty where the setting has none or more than one.
func (r *Reader) ReadAwaiting(ctx context.Context, in config.Input, sc readout.Scope, subject string, now time.Time) readout.Reading {
	out := readout.Reading{Health: health.New(in.Name), Items: make([]readout.Item, 0), Awaiting: make([]readout.Awaiting, 0)}
	detail := func(line string) {
		if !slices.Contains(out.Health.Details, line) {
			out.Health.Details = append(out.Health.Details, line)
		}
	}
	if ctx.Err() != nil {
		return out
	}
	owners := make([]string, 0, len(sc.Owners))
	for _, o := range sc.Owners {
		if o.Host == host {
			owners = append(owners, o.Name)
		}
	}
	token, problem := r.credential(ctx)
	if problem != "" {
		out.Health.Lower(health.Error, health.AuthFailed)
		detail(problem)
		return out
	}
	login, f := r.viewer(ctx, token)
	if f != nil {
		out.Health.Lower(health.Error, f.reason)
		detail(f.detail)
		return out
	}

	// asked is each thread a search found, by global id, with the kinds the
	// search that found it may owe; own is a pull request the user opened,
	// whose kinds only its detail can tell.
	type found struct {
		thread thread
		kinds  []string
		own    bool
	}
	asked := map[string]*found{}
	fenced := map[string]bool{}
	var failures []failure
	readAny, stopped := false, false
	for _, o := range owners {
		for _, s := range []struct {
			q, kind, label string
		}{
			{"is:pr is:open user-review-requested:@me user:" + o, kindReviewRequested, "review request search of " + o},
			{"is:open mentions:@me user:" + o, kindMentioned, "mention search of " + o},
			{"is:pr is:open author:@me user:" + o, "", "own pull request search of " + o},
		} {
			if stopped {
				break
			}
			threads, read, short, sf := searchAll[thread](ctx, r, token, threadSearch, s.q, s.label)
			if sf != nil {
				failures = append(failures, *sf)
				stopped = sf.stops()
			}
			readAny = readAny || read
			if short != "" {
				out.Health.Lower(health.Degraded, health.Truncated)
				detail(short)
			}
			for _, t := range threads {
				if !slices.Contains(owners, strings.ToLower(t.Repository.Owner.Login)) {
					fenced[t.itemID()] = true
					continue
				}
				if t.ID == "" {
					failures = append(failures, failure{health.GitHubFailed, s.label + ": github.com sent a match without the fields lookout reads"})
					continue
				}
				a := asked[t.ID]
				if a == nil {
					a = &found{thread: t}
					asked[t.ID] = a
				}
				if s.kind == "" {
					a.own = true
				} else if !slices.Contains(a.kinds, s.kind) {
					a.kinds = append(a.kinds, s.kind)
				}
			}
		}
	}

	ids := make([]string, 0, len(asked))
	for id := range asked {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	detailed := map[string]thread{}
	// refused is each thread GitHub answered by id with an error or nothing,
	// as an organization's access policy can, while the rest of its chunk read.
	refused := map[string]bool{}
	// partial is each thread GitHub sent with one of its fields failed.
	partial := map[string]bool{}
	for chunk := range slices.Chunk(ids, detailChunk) {
		if stopped {
			break
		}
		threads, unsent, spoiled, df := r.details(ctx, token, chunk)
		for _, id := range unsent {
			refused[id] = true
		}
		for _, id := range spoiled {
			partial[id] = true
		}
		if df != nil {
			failures = append(failures, *df)
			stopped = df.stops()
			continue
		}
		maps.Copy(detailed, threads)
	}

	status := health.Degraded
	if !readAny {
		status = health.Error
	}
	for _, f := range failures {
		out.Health.Lower(status, f.reason)
		detail(f.detail)
	}
	if readAny {
		at := now.UTC()
		out.Health.FetchedAt = &at
	}

	horizon := now.Add(health.ClockTolerance)
	add := func(t thread, kind string, askedAt time.Time, answeredAt *time.Time, byAutomation bool) {
		id := t.itemID()
		a := readout.Awaiting{ID: id + ":" + kind, Title: t.Title, Kind: kind, AskedAt: askedAt, AnsweredAt: answeredAt, Automated: byAutomation}
		if subject != "" {
			a.Subject = subject + ":" + id
		}
		links := make([]link, 0, 1)
		// Only a github.com page is linked, so an answer from elsewhere cannot
		// point a renderer at another site.
		if strings.HasPrefix(t.URL, "https://"+host+"/") {
			links = append(links, link{Rel: "html", Href: t.URL})
		}
		typ := "issue"
		if t.Typename == "PullRequest" {
			typ = "pull_request"
		}
		var err error
		if a.Links, err = json.Marshal(links); err == nil {
			a.Attrs, err = json.Marshal(attrs{Type: typ, Repo: t.Repository.NameWithOwner, Number: t.Number})
		}
		if err != nil {
			out.Health.Lower(health.Degraded, health.GitHubFailed)
			detail(id + ": lookout could not encode it")
			return
		}
		if askedAt.After(horizon) || (answeredAt != nil && answeredAt.After(horizon)) {
			out.Health.Lower(health.Degraded, health.ClockSkew)
			detail(a.ID + ": dated ahead of this machine's clock")
		}
		out.Awaiting = append(out.Awaiting, a)
	}
	// keep reports an ask the search found that its detail cannot place, as
	// asked when its thread last moved, so it shows rather than drops, and
	// lowers the input by reason, naming the thread, where why says why.
	keep := func(t thread, kind, reason, why string) {
		updated := parseTime(t.UpdatedAt)
		if updated.IsZero() {
			out.Health.Lower(health.Degraded, health.GitHubFailed)
			detail(t.itemID() + ": github.com sent it without the fields lookout reads")
			return
		}
		if why != "" {
			out.Health.Lower(health.Degraded, reason)
			detail(t.itemID() + ": " + why)
		}
		add(t, kind, updated, nil, false)
	}
	// unread reports what a thread's detail lacks to tell whether it is owed.
	unread := func(t thread, what string) {
		out.Health.Lower(health.Degraded, health.GitHubFailed)
		detail(t.itemID() + ": github.com sent no " + what + ", so whether you owe it a reply is unread")
	}

	for _, id := range ids {
		a := asked[id]
		t, ok := detailed[id]
		if !ok {
			// Every thread left unread is named, since its own pull request's
			// asks are read only from its detail; a chunk's failure has lowered
			// the status already, a thread refused alone lowers it here.
			if refused[id] {
				out.Health.Lower(health.Degraded, health.GitHubFailed)
			}
			detail(a.thread.itemID() + ": lookout could not read its detail, so what it asks of you may be missing")
			for _, kind := range a.kinds {
				keep(a.thread, kind, "", "")
			}
			continue
		}
		// Who owns the thread, and whether it is open, are read before
		// anything its detail lacks is reported: a thread moved out of the
		// fence, or closed since the search, asks nothing, however much of it
		// is unread.
		if !slices.Contains(owners, strings.ToLower(t.Repository.Owner.Login)) {
			fenced[t.itemID()] = true
			continue
		}
		if t.State != "OPEN" {
			continue
		}
		if partial[id] {
			out.Health.Lower(health.Degraded, health.GitHubFailed)
			detail(t.itemID() + ": github.com failed part of its detail")
		}
		pr := t.Typename == "PullRequest"
		for _, kind := range a.kinds {
			switch kind {
			case kindReviewRequested:
				if t.ReviewRequests == nil || t.TimelineItems == nil {
					keep(t, kind, health.GitHubFailed, "github.com sent no review requests or events of it, so the review asked of you is dated when it last moved")
					continue
				}
				at, byBots, listed, located := reviewRequest(t, login)
				switch {
				case !listed:
				case !located:
					keep(t, kind, health.Truncated, "github.com lists a review asked of you that lookout could not find in what it reads of the thread")
				default:
					add(t, kind, at, nil, automated(t, login, byBots))
				}
			case kindMentioned:
				if t.Comments == nil || t.TimelineItems == nil || (pr && (t.Reviews == nil || t.ReviewThreads == nil)) {
					keep(t, kind, health.GitHubFailed, "github.com sent no comments, reviews or events of it, so the mention of you is dated when it last moved")
					continue
				}
				at, answered, mentioned, located, uncertain := mention(t, login)
				switch {
				case !located:
					keep(t, kind, health.Truncated, "github.com lists a mention of you that lookout could not find in what it reads of the thread")
				case mentioned:
					if uncertain {
						out.Health.Lower(health.Degraded, health.Truncated)
						detail(t.itemID() + ": lookout could not tell who mentioned you, so a bot's mention may show as a person's")
					}
					add(t, kind, at, answered, false)
				}
			}
		}
		if a.own && pr {
			if c := t.LatestOpinionatedReviews; c == nil || t.TimelineItems == nil {
				unread(t, "reviews or review requests")
			} else {
				if c.TotalCount > len(c.Nodes) {
					out.Health.Lower(health.Degraded, health.Truncated)
					detail(t.itemID() + ": more reviewers than the " + strconv.Itoa(reviewersBound) + " lookout reads")
				}
				if at, answered, ok := changesRequested(t, login); ok {
					add(t, kindChangesRequested, at, answered, false)
				}
			}
			if c := t.ReviewThreads; c == nil {
				unread(t, "review threads")
			} else {
				if c.TotalCount > len(c.Nodes) {
					out.Health.Lower(health.Degraded, health.Truncated)
					detail(t.itemID() + ": more review threads than the latest " + strconv.Itoa(threadsBound) + " lookout reads")
				}
				at, answered, ok, undecided := replied(t, login)
				if undecided {
					out.Health.Lower(health.Degraded, health.Truncated)
					detail(t.itemID() + ": a review thread whose latest " + strconv.Itoa(threadCommentsBound) + " comments are a bot's, so who spoke last before them is unread")
				}
				if ok {
					add(t, kindReplied, at, answered, false)
				}
			}
		}
	}

	out.Health.ExcludedCount = len(fenced)
	out.Health.RecordCount = len(out.Awaiting)
	return out
}

// viewer asks github.com whose token this is, once per invocation, so the
// user's own words can be told from the asks made of them.
func (r *Reader) viewer(ctx context.Context, token string) (string, *failure) {
	if r.loginAsked {
		return r.login, r.loginErr
	}
	var data struct {
		Viewer *struct {
			Login string `json:"login"`
		} `json:"viewer"`
	}
	errs, f := r.query(ctx, token, "query { viewer { login } }", nil, &data)
	switch {
	case f != nil:
	case len(errs) > 0:
		f = errs[0].failure()
	case data.Viewer == nil || data.Viewer.Login == "":
		f = unreadable()
	}
	// An interrupted run reads nothing more, so its failure is not kept for
	// another input to repeat.
	if ctx.Err() == nil {
		r.loginAsked, r.loginErr = true, f
		if f == nil {
			r.login = data.Viewer.Login
		}
	}
	if f != nil {
		return "", f
	}
	return data.Viewer.Login, nil
}

// details reads each thread in ids by global id. unsent is each id GitHub
// answered with nothing, which the caller reports and keeps what the search
// said of; one deleted, or hidden from the token, since the search is
// answered so. partial is each id sent with an error inside it: GitHub sends
// the field it failed as null and the rest of the node, whose owner and state
// still hold.
func (r *Reader) details(ctx context.Context, token string, ids []string) (read map[string]thread, unsent, partial []string, f *failure) {
	var data struct {
		Nodes []*thread `json:"nodes"`
	}
	errs, f := r.query(ctx, token, detailQuery, map[string]any{"ids": ids}, &data)
	if f != nil {
		return nil, nil, nil, f
	}
	if len(data.Nodes) != len(ids) {
		return nil, nil, nil, unreadable()
	}
	spoiled := map[int][]failedAt{}
	for _, e := range errs {
		i, ok := nodeIndex(e)
		if !ok || i < 0 || i >= len(ids) {
			return nil, nil, nil, e.failure()
		}
		at := failedAt{element: -1}
		if len(e.Path) > 2 {
			at.field, _ = e.Path[2].(string)
		}
		if len(e.Path) > 4 && e.Path[3] == "nodes" {
			if k, isIndex := e.Path[4].(float64); isIndex {
				at.element = int(k)
			}
		}
		spoiled[i] = append(spoiled[i], at)
	}
	read = make(map[string]thread, len(ids))
	for i, t := range data.Nodes {
		if t == nil {
			unsent = append(unsent, ids[i])
			continue
		}
		if failed, ok := spoiled[i]; ok {
			partial = append(partial, ids[i])
			t.unread(failed)
		}
		read[ids[i]] = *t
	}
	return read, unsent, partial, nil
}

// failedAt is where an error fell inside a node: the field, and the element
// of its list where the path names one, or -1.
type failedAt struct {
	field   string
	element int
}

// unread sets aside what GitHub failed to send, so no rule reads it as sent: a
// failed element arrives as an empty slot, which would read as a reviewer who
// is not the user or a review thread with nothing in it. In a list whose
// elements each stand alone, a review thread or a review, only the failed
// element is set aside, and the rest still tell what they ask. A list that
// stands behind an ask the search found, review requests, comments or events,
// is unread whole wherever it fails, since any element of it may hold that
// ask or its answer; so is a pull request's list of assignees, any of whom may
// be the user.
func (t *thread) unread(failed []failedAt) {
	drop := map[string]map[int]bool{}
	for _, f := range failed {
		switch f.field {
		case "reviewRequests":
			t.ReviewRequests = nil
		case "assignees":
			t.Assignees = nil
		case "comments":
			t.Comments = nil
		case "timelineItems":
			t.TimelineItems = nil
		case "reviewThreads", "latestOpinionatedReviews", "reviews":
			if f.element < 0 {
				switch f.field {
				case "reviewThreads":
					t.ReviewThreads = nil
				case "latestOpinionatedReviews":
					t.LatestOpinionatedReviews = nil
				case "reviews":
					t.Reviews = nil
				}
				continue
			}
			if drop[f.field] == nil {
				drop[f.field] = map[int]bool{}
			}
			drop[f.field][f.element] = true
		}
	}
	// A dropped element leaves the count too, so a list cut by the bound
	// still reads as cut and one that was whole does not.
	if c := t.ReviewThreads; c != nil && drop["reviewThreads"] != nil {
		c.Nodes, c.TotalCount = without(c.Nodes, drop["reviewThreads"], c.TotalCount)
	}
	if c := t.LatestOpinionatedReviews; c != nil && drop["latestOpinionatedReviews"] != nil {
		c.Nodes, c.TotalCount = without(c.Nodes, drop["latestOpinionatedReviews"], c.TotalCount)
	}
	if c := t.Reviews; c != nil && drop["reviews"] != nil {
		c.Nodes, _ = without(c.Nodes, drop["reviews"], 0)
	}
}

// without is nodes less the elements at the indexes in drop, and total less
// as many.
func without[T any](nodes []T, drop map[int]bool, total int) ([]T, int) {
	kept := make([]T, 0, len(nodes))
	for k, n := range nodes {
		if drop[k] {
			total--
			continue
		}
		kept = append(kept, n)
	}
	return kept, total
}

// nodeIndex is the index of the node an error names in a nodes(ids:) answer,
// from its path, ["nodes", i, ...] (GitHub's GraphQL reports field errors by
// path).
func nodeIndex(e gqlError) (int, bool) {
	if len(e.Path) < 2 || e.Path[0] != "nodes" {
		return 0, false
	}
	i, ok := e.Path[1].(float64)
	return int(i), ok
}

// reviewRequest reports when the latest direct request for login's review was
// made: listed says GitHub still asks it of them, located that the request was
// found among the events read, and byBots that every request read that may be
// for them was a bot's. A request read off a team never counts. One whose
// reviewer is unread may be for the user, and one whose time is unread still
// says who asked, so either is weighed for byBots though neither dates the
// request.
func reviewRequest(t thread, login string) (at time.Time, byBots, listed, located bool) {
	if t.ReviewRequests != nil {
		listed = slices.ContainsFunc(t.ReviewRequests.Nodes, func(n struct {
			RequestedReviewer *actor `json:"requestedReviewer"`
		}) bool {
			return n.RequestedReviewer != nil && n.RequestedReviewer.Typename == "User" && n.RequestedReviewer.is(login)
		})
		// A list longer than what was read may hold the user further on.
		if !listed && t.ReviewRequests.TotalCount > len(t.ReviewRequests.Nodes) {
			return time.Time{}, false, true, false
		}
	}
	if !listed {
		return time.Time{}, false, false, false
	}
	byBots = true
	if t.TimelineItems != nil {
		for _, n := range t.TimelineItems.Nodes {
			if n.Typename != "ReviewRequestedEvent" || (n.RequestedReviewer != nil && !n.RequestedReviewer.is(login)) {
				continue
			}
			if n.RequestedBy == nil || n.RequestedBy.Typename != "Bot" {
				byBots = false
			}
		}
	}
	for _, e := range timeline(t) {
		if e.Typename == "ReviewRequestedEvent" && e.RequestedReviewer.is(login) && e.at.After(at) {
			at = e.at
		}
	}
	return at, byBots, true, !at.IsZero()
}

// automated reports whether a review requested of login on the pull request t
// is one lookout can tell no person is waiting on: automation opened the pull
// request, every request for login's review read was automation's, and login
// is not among its assignees, as when a code-owners rule names a reviewer for
// a dependency bot's pull request. GitHub recorded such requests with the bot
// that opened the pull request as the one who asked, as public Dependabot pull
// requests showed; where it records a person instead, as it may when a person
// marks a bot's draft ready for review, the request shows among the asks
// people make rather than going missing.
//
// A coding agent's pull request is a bot's too, but GitHub's documentation of
// its agents attributes one a person delegated to that person, and the agent
// asks that person to review it; on public agent pull requests it also
// assigned them, which is all the API shows of the attribution. So an
// assignment keeps the request unmarked, as it does a bot's pull request a
// repository assigns to the user. Any person's request may be waiting on that
// person, and a bot's request on a person's pull request on its author, so
// neither is marked; nor is one whose author, requesters or assignees are
// unread.
func automated(t thread, login string, byBots bool) bool {
	if t.Author == nil || t.Author.Typename != "Bot" || !byBots || t.Assignees == nil {
		return false
	}
	if t.Assignees.TotalCount > len(t.Assignees.Nodes) {
		return false
	}
	// An assignee whose login is unread may be the user.
	return !slices.ContainsFunc(t.Assignees.Nodes, func(a *actor) bool { return a == nil || a.Login == "" || a.is(login) })
}

// mention reports the latest mention of login someone may be waiting on, and
// the user's latest word in the thread. A mention made by a bot, or by the user,
// asks nothing, so an earlier one is looked for; mentioned is false where none
// asks anything. located is false where GitHub's search reports a mention that
// none of the events read records.
func mention(t thread, login string) (at time.Time, answered *time.Time, mentioned, located, uncertain bool) {
	answered = latestBy(allWords(t), login)
	// Only a description or a comment can be the mention: GitHub records no
	// event for one in a review or a review comment. Each is stamped when it
	// was written and when it was last edited, since a mention edited in is
	// stamped by the edit.
	sources := make([]word, 0)
	put := func(a *actor, times ...string) {
		for _, s := range times {
			if at := parseTime(s); !at.IsZero() {
				sources = append(sources, word{a, at})
			}
		}
	}
	put(t.Author, t.CreatedAt, t.LastEditedAt)
	for _, c := range t.Comments.Nodes {
		put(c.Author, c.CreatedAt, c.LastEditedAt)
	}
	events := timeline(t)
	slices.SortFunc(events, func(a, b event) int { return b.at.Compare(a.at) })
	for _, e := range events {
		if e.Typename != "MentionedEvent" || !e.Actor.is(login) {
			continue
		}
		located = true
		// The mention is a word written or edited up to the event, within the
		// lag GitHub stamps it with. Which one the event links is not sent.
		// Where only words that ask nothing lie there, a bot's or the user's,
		// the mention asks nothing. Where a word that can ask lies beside one
		// that cannot, timing cannot tell them apart, so the latest that can
		// ask is taken, which shows an ask rather than hides one, and the
		// caller says it could not tell. Where none lies there, who asked is
		// unknown and the event's own time is the ask.
		var by *word
		other := false
		for i := range sources {
			w := &sources[i]
			if w.at.After(e.at) || w.at.Before(e.at.Add(-mentionLag)) {
				continue
			}
			if !w.who.asks(login) {
				other = true
				continue
			}
			if by == nil || w.at.After(by.at) {
				by = w
			}
		}
		switch {
		case by != nil:
			return by.at, answered, true, true, other
		case !other, t.Comments.TotalCount > len(t.Comments.Nodes):
			// Nothing read lies there, or only words that cannot ask do while
			// comments before those read may hold the one that did: who asked
			// is undecided.
			return e.at, answered, true, true, true
		}
	}
	// A mention asking something may lie beyond the events read.
	if c := t.TimelineItems; c.TotalCount > len(c.Nodes) {
		located = false
	}
	return time.Time{}, nil, false, located, false
}

// changesRequested reports the changes asked on the user's pull request by
// each reviewer whose latest opinionated review asked for them. A reviewer is answered
// once their review is requested again since: at is the latest unanswered ask,
// and answered the latest request again before it, or, where every reviewer
// is answered, the latest request again.
func changesRequested(t thread, login string) (at time.Time, answered *time.Time, ok bool) {
	if t.LatestOpinionatedReviews == nil {
		return time.Time{}, nil, false
	}
	latest := map[string]word{}
	state := map[string]string{}
	for _, r := range t.LatestOpinionatedReviews.Nodes {
		submitted := parseTime(r.SubmittedAt)
		// A deleted reviewer cannot be asked again, so their review is left
		// out rather than kept waiting forever.
		if submitted.IsZero() || r.State == "PENDING" || r.Author == nil || !r.Author.asks(login) {
			continue
		}
		who := strings.ToLower(r.Author.Login)
		if prev, seen := latest[who]; !seen || submitted.After(prev.at) {
			latest[who], state[who] = word{r.Author, submitted}, r.State
		}
	}
	events := timeline(t)
	var open, closed []time.Time
	var again []time.Time
	for who, w := range latest {
		if state[who] != "CHANGES_REQUESTED" {
			continue
		}
		var re time.Time
		for _, e := range events {
			if e.Typename == "ReviewRequestedEvent" && e.RequestedReviewer.is(who) && e.at.After(w.at) && e.at.After(re) {
				re = e.at
			}
		}
		if re.IsZero() {
			open = append(open, w.at)
			continue
		}
		closed = append(closed, w.at)
		again = append(again, re)
	}
	if len(open) == 0 && len(closed) == 0 {
		return time.Time{}, nil, false
	}
	if len(open) > 0 {
		at = slices.MaxFunc(open, time.Time.Compare)
		again = slices.DeleteFunc(again, func(re time.Time) bool { return !re.Before(at) })
	} else {
		at = slices.MaxFunc(closed, time.Time.Compare)
	}
	if len(again) > 0 {
		re := slices.MaxFunc(again, time.Time.Compare)
		answered = &re
	}
	return at, answered, true
}

// replied reports the unresolved review threads on the user's pull request
// that someone else has spoken in. A thread waits while someone else has the
// last word, a bot's words aside: at is the latest such word, and answered the
// user's latest word in the threads that wait. Where none waits, at is the
// latest word anyone else wrote and answered the user's latest.
func replied(t thread, login string) (at time.Time, answered *time.Time, ok, undecided bool) {
	if t.ReviewThreads == nil {
		return time.Time{}, nil, false, false
	}
	var waitAsk, waitAnswer, allAsk, allAnswer time.Time
	for _, th := range t.ReviewThreads.Nodes {
		if th.IsResolved {
			continue
		}
		var last *word
		var mine, theirs time.Time
		for _, c := range th.Comments.Nodes {
			created := parseTime(c.CreatedAt)
			if created.IsZero() || (c.Author != nil && c.Author.Typename == "Bot") {
				continue
			}
			w := word{c.Author, created}
			if last == nil || created.After(last.at) {
				last = &w
			}
			if c.Author.is(login) {
				mine = later(mine, created)
			} else {
				theirs = later(theirs, created)
			}
		}
		// The comments read are a thread's latest, so a person's word among
		// them is its latest; where none is and more were left unread, who
		// spoke last is unknown.
		if last == nil && th.Comments.TotalCount > len(th.Comments.Nodes) {
			undecided = true
		}
		if theirs.IsZero() {
			continue
		}
		allAsk, allAnswer = later(allAsk, theirs), later(allAnswer, mine)
		if !last.who.is(login) {
			waitAsk, waitAnswer = later(waitAsk, last.at), later(waitAnswer, mine)
		}
	}
	switch {
	case !waitAsk.IsZero():
		return waitAsk, timePtr(waitAnswer), true, undecided
	case !allAsk.IsZero():
		return allAsk, timePtr(allAnswer), true, undecided
	}
	return time.Time{}, nil, false, undecided
}

// event is one timeline event with its time read.
type event struct {
	Typename          string
	Actor             *actor
	RequestedBy       *actor
	RequestedReviewer *actor
	at                time.Time
}

func timeline(t thread) []event {
	if t.TimelineItems == nil {
		return nil
	}
	out := make([]event, 0, len(t.TimelineItems.Nodes))
	for _, n := range t.TimelineItems.Nodes {
		if at := parseTime(n.CreatedAt); !at.IsZero() {
			out = append(out, event{n.Typename, n.Actor, n.RequestedBy, n.RequestedReviewer, at})
		}
	}
	return out
}

// allWords is everything written in the thread that was read: its opening,
// its comments, its reviews and its review threads' comments.
func allWords(t thread) []word {
	var out []word
	put := func(a *actor, s string) {
		if at := parseTime(s); !at.IsZero() {
			out = append(out, word{a, at})
		}
	}
	put(t.Author, t.CreatedAt)
	if t.Comments != nil {
		for _, c := range t.Comments.Nodes {
			put(c.Author, c.CreatedAt)
		}
	}
	if t.Reviews != nil {
		for _, r := range t.Reviews.Nodes {
			if r.State != "PENDING" {
				put(r.Author, r.SubmittedAt)
			}
		}
	}
	if t.ReviewThreads != nil {
		for _, th := range t.ReviewThreads.Nodes {
			for _, c := range th.Comments.Nodes {
				put(c.Author, c.CreatedAt)
			}
		}
	}
	return out
}

// latestBy is login's latest word, or nil for none.
func latestBy(words []word, login string) *time.Time {
	var at time.Time
	for _, w := range words {
		if w.who.is(login) {
			at = later(at, w.at)
		}
	}
	return timePtr(at)
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// timePtr is t, or nil for the zero time.
func timePtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}
