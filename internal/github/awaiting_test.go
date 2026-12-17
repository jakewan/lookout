package github

import (
	"strings"
	"testing"
)

// maxLogin is the longest login GitHub allows.
const maxLogin = 39

// TestEveryRecordFitsRecordBytes pins that the largest record of each kind the
// detail query reads fits recordBytes, which the response bound below assumes.
// Each is built at its widest: GitHub's longest actor type, a login at the
// longest GitHub allows, and a time with fractional seconds.
func TestEveryRecordFitsRecordBytes(t *testing.T) {
	const (
		// EnterpriseUserAccount is the longest type that implements Actor.
		typ   = `"EnterpriseUserAccount"`
		stamp = `"2026-12-17T01:28:00.123456Z"`
	)
	login := `"` + strings.Repeat("x", maxLogin) + `"`
	who := `{"__typename":` + typ + `,"login":` + login + `}`
	records := map[string]string{
		"review":         `{"author":` + who + `,"state":"CHANGES_REQUESTED","submittedAt":` + stamp + `},`,
		"comment":        `{"author":` + who + `,"createdAt":` + stamp + `,"lastEditedAt":` + stamp + `},`,
		"review request": `{"requestedReviewer":` + who + `},`,
		"assignee":       `{"login":` + login + `},`,
		"requested event": `{"__typename":"ReviewRequestedEvent","createdAt":` + stamp +
			`,"requestedBy":{"__typename":` + typ + `},"requestedReviewer":` + who + `},`,
		"mentioned event": `{"__typename":"MentionedEvent","createdAt":` + stamp + `,"actor":{"login":` + login + `}},`,
	}
	for kind, record := range records {
		if n := len(record); n > recordBytes {
			t.Errorf("a %s record takes %d bytes, more than recordBytes, %d", kind, n, recordBytes)
		}
	}
}

// TestDetailChunkStaysWithinTheResponseBound pins that a detail query filled at
// every bound cannot pass maxResponse, which would fail the read on every run,
// since the same threads would be asked for again; and that it asks for no
// more ids than GitHub's nodes(ids:) takes.
func TestDetailChunkStaysWithinTheResponseBound(t *testing.T) {
	// github.com refuses a nodes(ids:) query for more ids than this ("You may
	// not provide more than 100 node ids"), as asking it for one more showed.
	const maxIDs = 100
	if detailChunk > maxIDs {
		t.Errorf("detailChunk = %d, more than the %d ids nodes(ids:) takes", detailChunk, maxIDs)
	}
	perThread := assigneesBound + requestsBound + reviewsBound + reviewersBound + threadsBound*(1+threadCommentsBound) + commentsBound + eventsBound
	// A thread's own fields, its id, title, url and repository, are given room
	// apart from its records.
	const threadBytes = 4096
	if worst := detailChunk * (perThread*recordBytes + threadBytes); worst > maxResponse {
		t.Errorf("a full detail query can return %d bytes, more than maxResponse, %d", worst, maxResponse)
	}
}
