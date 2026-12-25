package grok

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestMatcherSetValidation(t *testing.T) {
	m, err := CompilePattern(`^foo(?P<num>\d+)bar$`, PatternStorage{defalutDenormalizedPatterns})
	if err != nil {
		t.Fatal(err)
	}

	_, err = NewMatcherSet([]MatcherSetPattern{{ID: "", Matcher: m}})
	assert.Error(t, err)

	_, err = NewMatcherSet([]MatcherSetPattern{{ID: "a", Matcher: nil}})
	assert.Error(t, err)

	_, err = NewMatcherSet([]MatcherSetPattern{
		{ID: "dup", Matcher: m},
		{ID: "dup", Matcher: m},
	})
	assert.Error(t, err)

	empty, err := NewMatcherSet(nil)
	if err != nil {
		t.Fatal(err)
	}
	assert.Equal(t, 0, empty.MatchCount())
	assert.Empty(t, empty.CandidateIDs("anything"))
	_, _, err = empty.RunFirst("anything", true)
	assert.ErrorIs(t, err, ErrMismatch)
	_, _, err = empty.RunFirstTo("anything", true, nil)
	assert.ErrorIs(t, err, ErrMismatch)

	var nilSet *MatcherSet
	assert.Equal(t, 0, nilSet.MatchCount())
	assert.Nil(t, nilSet.CandidateIDs("anything"))
	_, _, err = nilSet.RunFirst("anything", true)
	assert.ErrorIs(t, err, ErrMismatch)
}

func TestMatcherSetCandidateIDsReturnsAllInOrder(t *testing.T) {
	ms := newTestMatcherSet(t,
		testMatcherSetPattern{ID: "first", Pattern: `^foo.*bar$`},
		testMatcherSetPattern{ID: "second", Pattern: `^zip.*zap$`},
		testMatcherSetPattern{ID: "third", Pattern: `%{WORD:word}`},
	)

	assert.Equal(t, []string{"first", "second", "third"}, ms.CandidateIDs("fooxbar"))
	assert.Equal(t, []string{"first", "second", "third"}, ms.CandidateIDs("unmatched"))
}

func TestMatcherSetRunFirstUsesInOrderConfirmation(t *testing.T) {
	ms := newTestMatcherSet(t,
		testMatcherSetPattern{ID: "miss", Pattern: `^foo\d+baz$`},
		testMatcherSetPattern{ID: "hit", Pattern: `^foo(?P<num>\d+)bar$`},
		testMatcherSetPattern{ID: "later", Pattern: `^foo(?P<num>\d+)bar$`},
	)

	id, ret, err := ms.RunFirst("foo42bar", true)
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, "hit", id)
	assert.Equal(t, []string{"42"}, ret)

	_, _, err = ms.RunFirst("bar42foo", true)
	assert.ErrorIs(t, err, ErrMismatch)
}

func TestMatcherSetRunFirstToReusesBuffer(t *testing.T) {
	ms := newTestMatcherSet(t,
		testMatcherSetPattern{ID: "miss", Pattern: `^foo\d+baz$`},
		testMatcherSetPattern{ID: "hit", Pattern: `^foo(?P<num>\d+)bar$`},
	)

	assert.Equal(t, 1, ms.MatchCount())
	buf := make([]string, 0, ms.MatchCount())
	id, ret, err := ms.RunFirstTo("foo42bar", true, buf)
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, "hit", id)
	assert.Equal(t, []string{"42"}, ret)
	if len(ret) > 0 && &ret[0] != &buf[:1][0] {
		t.Fatal("expected RunFirstTo to reuse caller buffer")
	}
}

func TestMatcherSetPropagatesNotCompiledError(t *testing.T) {
	ms, err := NewMatcherSet([]MatcherSetPattern{
		{ID: "broken", Matcher: &GrokRegexp{}},
	})
	if err != nil {
		t.Fatal(err)
	}

	_, _, err = ms.RunFirst("hello", true)
	assert.ErrorIs(t, err, ErrNotCompiled)
}

type testMatcherSetPattern struct {
	ID      string
	Pattern string
}

func newTestMatcherSet(t testing.TB, patterns ...testMatcherSetPattern) *MatcherSet {
	t.Helper()

	items := make([]MatcherSetPattern, 0, len(patterns))
	for _, pattern := range patterns {
		matcher, err := CompilePattern(pattern.Pattern, PatternStorage{defalutDenormalizedPatterns})
		if err != nil {
			t.Fatalf("compile %q: %v", pattern.ID, err)
		}
		items = append(items, MatcherSetPattern{
			ID:      pattern.ID,
			Matcher: matcher,
		})
	}

	ms, err := NewMatcherSet(items)
	if err != nil {
		t.Fatal(err)
	}
	return ms
}

func BenchmarkMatcherSetRunFirst(b *testing.B) {
	patterns := []testMatcherSetPattern{
		{ID: "apache", Pattern: `^\[%{TIMESTAMP_ISO8601:time}\] %{LOGLEVEL:level} %{GREEDYDATA:msg}$`},
		{ID: "nginx", Pattern: `^%{IPORHOST:client} - - \[%{HTTPDATE:time}\] "%{WORD:method} %{DATA:path} HTTP/%{NUMBER:ver}" %{INT:status} %{INT:bytes}$`},
		{ID: "es", Pattern: `^\[%{TIMESTAMP_ISO8601:time}\]\[%{LOGLEVEL:status}%{SPACE}\]\[%{NOTSPACE:name}%{SPACE}\]%{SPACE}(\[%{HOSTNAME:nodeId}\])?.*`},
		{ID: "consul", Pattern: `^%{MONTH} %{MONTHDAY} %{TIME} %{HOSTNAME:host} consul\[%{POSINT:pid}\]: %{GREEDYDATA:msg}$`},
		{ID: "target", Pattern: `^foo%{SPACE}%{WORD:name}%{SPACE}bar%{SPACE}%{INT:id}$`},
	}

	ms := newTestMatcherSet(b, patterns...)
	matchers := ms.entries
	line := "foo alice bar 42"

	b.Run("matcher_set", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			id, ret, err := ms.RunFirst(line, true)
			if err != nil {
				b.Fatal(err)
			}
			if id != "target" || len(ret) != 2 {
				b.Fatalf("unexpected result id=%q ret=%v", id, ret)
			}
		}
	})

	b.Run("matcher_set_reuse", func(b *testing.B) {
		buf := make([]string, 0, ms.MatchCount())
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			id, ret, err := ms.RunFirstTo(line, true, buf)
			if err != nil {
				b.Fatal(err)
			}
			if id != "target" || len(ret) != 2 {
				b.Fatalf("unexpected result id=%q ret=%v", id, ret)
			}
		}
	})

	b.Run("manual_loop", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			found := false
			for _, entry := range matchers {
				ret, err := entry.matcher.Run(line, true)
				if err == nil {
					if entry.id != "target" || len(ret) != 2 {
						b.Fatalf("unexpected result id=%q ret=%v", entry.id, ret)
					}
					found = true
					break
				}
				if err != ErrMismatch {
					b.Fatal(err)
				}
			}
			if !found {
				b.Fatal("expected match")
			}
		}
	})
}

func BenchmarkMatcherSetRunFirstLargeSet(b *testing.B) {
	patterns := make([]testMatcherSetPattern, 0, 65)
	for i := 0; i < 64; i++ {
		patterns = append(patterns, testMatcherSetPattern{
			ID:      fmt.Sprintf("decoy-%02d", i),
			Pattern: fmt.Sprintf(`^service=svc%02d level=%%{LOGLEVEL:level} msg=%%{GREEDYDATA:msg}$`, i),
		})
	}
	patterns = append(patterns, testMatcherSetPattern{
		ID:      "target",
		Pattern: `^service=checkout level=%{LOGLEVEL:level} trace=%{NOTSPACE:trace} msg=%{GREEDYDATA:msg}$`,
	})

	ms := newTestMatcherSet(b, patterns...)
	matchers := ms.entries
	line := "service=checkout level=INFO trace=req-42 msg=payment accepted"

	b.Run("matcher_set", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			id, ret, err := ms.RunFirst(line, true)
			if err != nil {
				b.Fatal(err)
			}
			if id != "target" || len(ret) != 3 {
				b.Fatalf("unexpected result id=%q ret=%v", id, ret)
			}
		}
	})

	b.Run("matcher_set_reuse", func(b *testing.B) {
		buf := make([]string, 0, ms.MatchCount())
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			id, ret, err := ms.RunFirstTo(line, true, buf)
			if err != nil {
				b.Fatal(err)
			}
			if id != "target" || len(ret) != 3 {
				b.Fatalf("unexpected result id=%q ret=%v", id, ret)
			}
		}
	})

	b.Run("manual_loop", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			found := false
			for _, entry := range matchers {
				ret, err := entry.matcher.Run(line, true)
				if err == nil {
					if entry.id != "target" || len(ret) != 3 {
						b.Fatalf("unexpected result id=%q ret=%v", entry.id, ret)
					}
					found = true
					break
				}
				if err != ErrMismatch {
					b.Fatal(err)
				}
			}
			if !found {
				b.Fatal("expected match")
			}
		}
	})
}
