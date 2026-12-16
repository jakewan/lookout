package github

import "testing"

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
	perThread := requestsBound + reviewsBound + reviewersBound + threadsBound*(1+threadCommentsBound) + commentsBound + eventsBound
	// A thread's own fields, its id, title, url and repository, are given room
	// apart from its records.
	const threadBytes = 4096
	if worst := detailChunk * (perThread*recordBytes + threadBytes); worst > maxResponse {
		t.Errorf("a full detail query can return %d bytes, more than maxResponse, %d", worst, maxResponse)
	}
}
