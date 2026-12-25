package grok

import "fmt"

// MatcherSetPattern binds a stable caller-supplied ID to a compiled matcher.
type MatcherSetPattern struct {
	ID      string
	Matcher *GrokRegexp
}

// MatcherSet holds multiple compiled matchers and evaluates them in order.
type MatcherSet struct {
	entries       []matcherSetEntry
	maxMatchCount int
}

type matcherSetEntry struct {
	id      string
	matcher *GrokRegexp
}

// NewMatcherSet builds a MatcherSet from compiled matchers.
func NewMatcherSet(patterns []MatcherSetPattern) (*MatcherSet, error) {
	ms := &MatcherSet{
		entries: make([]matcherSetEntry, len(patterns)),
	}

	seenIDs := make(map[string]struct{}, len(patterns))
	for i, pattern := range patterns {
		if pattern.ID == "" {
			return nil, fmt.Errorf("matcher set pattern %d has empty ID", i)
		}
		if pattern.Matcher == nil {
			return nil, fmt.Errorf("matcher set pattern %q is nil", pattern.ID)
		}
		if _, exists := seenIDs[pattern.ID]; exists {
			return nil, fmt.Errorf("matcher set pattern %q is duplicated", pattern.ID)
		}
		seenIDs[pattern.ID] = struct{}{}

		ms.entries[i] = matcherSetEntry{
			id:      pattern.ID,
			matcher: pattern.Matcher,
		}
		if count := pattern.Matcher.matchCount(); count > ms.maxMatchCount {
			ms.maxMatchCount = count
		}
	}

	return ms, nil
}

// MatchCount returns the largest named-capture count across all matchers in the
// set. Callers can use it to size reusable buffers passed to RunFirstTo.
func (ms *MatcherSet) MatchCount() int {
	if ms == nil {
		return 0
	}
	return ms.maxMatchCount
}

// CandidateIDs returns all matcher IDs in evaluation order.
func (ms *MatcherSet) CandidateIDs(content string) []string {
	if ms == nil {
		return nil
	}
	out := make([]string, len(ms.entries))
	for i, entry := range ms.entries {
		out[i] = entry.id
	}
	return out
}

// RunFirst returns the first in-order matcher that matches the content.
func (ms *MatcherSet) RunFirst(content string, trimSpace bool) (string, []string, error) {
	idx, ret, err := ms.runFirstIndexTo(content, trimSpace, nil)
	if err != nil {
		return "", nil, err
	}
	return ms.entries[idx].id, ret, nil
}

// RunFirstTo returns the first in-order matcher that matches the content,
// reusing dst when its capacity is large enough for the matched pattern.
func (ms *MatcherSet) RunFirstTo(content string, trimSpace bool, dst []string) (string, []string, error) {
	idx, ret, err := ms.runFirstIndexTo(content, trimSpace, dst)
	if err != nil {
		return "", nil, err
	}
	return ms.entries[idx].id, ret, nil
}

func (ms *MatcherSet) runFirstIndex(content string, trimSpace bool) (int, []string, error) {
	return ms.runFirstIndexTo(content, trimSpace, nil)
}

func (ms *MatcherSet) runFirstIndexTo(content string, trimSpace bool, dst []string) (int, []string, error) {
	if ms == nil || len(ms.entries) == 0 {
		return -1, nil, ErrMismatch
	}
	for i, entry := range ms.entries {
		ret, err := entry.matcher.runTo(content, trimSpace, dst)
		if err == nil {
			return i, ret, nil
		}
		if err == ErrMismatch {
			continue
		}
		return -1, nil, err
	}
	return -1, nil, ErrMismatch
}
