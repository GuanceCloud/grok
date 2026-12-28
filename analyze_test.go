package grok

import (
	"fmt"
	"regexp"
	"regexp/syntax"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func expectedMaxBitState(numInst int) int {
	if numInst < 1 {
		numInst = 1
	}
	return (256 * 1024) / numInst
}

func TestRiskLevelString(t *testing.T) {
	assert.Equal(t, "low", RiskLow.String())
	assert.Equal(t, "medium", RiskMedium.String())
	assert.Equal(t, "high", RiskHigh.String())
	assert.Equal(t, "critical", RiskCritical.String())
	assert.Equal(t, "unknown", RiskLevel(99).String())
}

func TestAnalyzePatternAnchoring(t *testing.T) {
	cases := []struct {
		name      string
		pattern   string
		wantStart bool
		wantEnd   bool
	}{
		{name: "empty pattern", pattern: ``, wantStart: false, wantEnd: false},
		{name: "literal unanchored", pattern: `hello`, wantStart: false, wantEnd: false},
		{name: "caret start", pattern: `^hello`, wantStart: true, wantEnd: false},
		{name: "backslash A start", pattern: `\Ahello`, wantStart: true, wantEnd: false},
		{name: "dollar end", pattern: `hello$`, wantStart: false, wantEnd: true},
		{name: "backslash z end", pattern: `hello\z`, wantStart: false, wantEnd: true},
		{name: "full caret dollar", pattern: `^hello$`, wantStart: true, wantEnd: true},
		{name: "full A z", pattern: `\Ahello\z`, wantStart: true, wantEnd: true},
		{name: "only start and end", pattern: `^$`, wantStart: true, wantEnd: true},
		{name: "only start", pattern: `^`, wantStart: true, wantEnd: false},
		{name: "only end", pattern: `$`, wantStart: false, wantEnd: true},

		// Alternation anchoring
		{name: "alt partial start anchor", pattern: `^a|b`, wantStart: false, wantEnd: false},
		{name: "alt all branches start anchored", pattern: `^a|^b`, wantStart: true, wantEnd: false},
		{name: "alt three branches all start anchored", pattern: `^a|\Ab|^c`, wantStart: true, wantEnd: false},
		{name: "alt grouped start anchor", pattern: `^(?:a|b)`, wantStart: true, wantEnd: false},
		{name: "alt nested anchored branches", pattern: `^a|(?:^b|^c)`, wantStart: true, wantEnd: false},
		{name: "alt empty branch breaks start anchor", pattern: `^a|`, wantStart: false, wantEnd: false},
		{name: "alt partial end anchor", pattern: `a$|b`, wantStart: false, wantEnd: false},
		{name: "alt all branches end anchored", pattern: `a$|b$`, wantStart: false, wantEnd: true},
		{name: "alt grouped end anchor", pattern: `(?:a|b)$`, wantStart: false, wantEnd: true},
		{name: "alt full anchored branches", pattern: `^a$|^b$`, wantStart: true, wantEnd: true},

		// Multiline (?m) anchors match line boundaries, NOT start/end of text
		{name: "multiline caret is not start anchored", pattern: `(?m)^a`, wantStart: false, wantEnd: false},
		{name: "multiline scoped caret is not start anchored", pattern: `(?m:^a)`, wantStart: false, wantEnd: false},
		{name: "multiline dollar is not end anchored", pattern: `(?m)a$`, wantStart: false, wantEnd: false},
		{name: "multiline A is still start anchored", pattern: `(?m)\Aa`, wantStart: true, wantEnd: false},
		{name: "multiline z is still end anchored", pattern: `(?m)a\z`, wantStart: false, wantEnd: true},
		{name: "caret before multiline flag stays text start", pattern: `^(?m)a`, wantStart: true, wantEnd: false},
		{name: "alt mixing text and multiline anchor", pattern: `^a|^b|(?m)^c`, wantStart: false, wantEnd: false},
		{name: "dotall with caret dollar", pattern: `(?s)^a.*b$`, wantStart: true, wantEnd: true},

		// Captures, zero-width prefixes/suffixes, and quantifiers
		{name: "capture wrapped anchors", pattern: `(?P<all>^foo$)`, wantStart: true, wantEnd: true},
		{name: "anchors inside edge captures", pattern: `(?P<a>^foo)(?P<b>bar$)`, wantStart: true, wantEnd: true},
		{name: "empty group before start anchor", pattern: `(?:)^foo`, wantStart: true, wantEnd: false},
		{name: "empty capture before start anchor", pattern: `(?P<empty>)^foo`, wantStart: true, wantEnd: false},
		{name: "word boundary before start anchor", pattern: `\b^foo`, wantStart: true, wantEnd: false},
		{name: "star before start anchor not anchored", pattern: `a*^foo`, wantStart: false, wantEnd: false},
		{name: "optional start anchor not anchored", pattern: `(?:^foo)?`, wantStart: false, wantEnd: false},
		{name: "star start anchor not anchored", pattern: `(?:^foo)*`, wantStart: false, wantEnd: false},
		{name: "plus start anchor is anchored", pattern: `(?:^foo)+`, wantStart: true, wantEnd: false},
		{name: "plus end anchor is anchored", pattern: `(?:foo$)+`, wantStart: false, wantEnd: true},
		{name: "counted repeat min 1 start anchor", pattern: `(?:^foo){1,3}`, wantStart: true, wantEnd: false},
		{name: "counted repeat min 0 start anchor", pattern: `(?:^foo){0,3}`, wantStart: false, wantEnd: false},
		{name: "counted repeat min 1 end anchor", pattern: `(?:foo$){1,3}`, wantStart: false, wantEnd: true},
		{name: "counted repeat exact 2 end anchor", pattern: `(?:foo$){2}`, wantStart: false, wantEnd: true},
		{name: "counted repeat min 0 end anchor", pattern: `(?:foo$){0,3}`, wantStart: false, wantEnd: false},
		{name: "optional start-anchored prefix before start anchor", pattern: `(?:^a)?^b`, wantStart: true, wantEnd: false},
		{name: "star start-anchored prefix before start anchor", pattern: `(?:^a)*^b`, wantStart: true, wantEnd: false},
		{name: "captured optional start-anchored prefix before start anchor", pattern: `(?P<p>^a)?^b`, wantStart: true, wantEnd: false},
		{name: "alt start-anchored or empty prefix before start anchor", pattern: `(?:^a|)^b`, wantStart: true, wantEnd: false},
		{name: "alt unanchored prefix before start anchor not anchored", pattern: `(?:^a|x)^b`, wantStart: false, wantEnd: false},
		{name: "optional end-anchored suffix after end anchor", pattern: `a$(?:b$)?`, wantStart: false, wantEnd: true},
		{name: "star end-anchored suffix after end anchor", pattern: `a$(?:b$)*`, wantStart: false, wantEnd: true},
		{name: "captured optional end-anchored suffix after end anchor", pattern: `a$(?P<s>b$)?`, wantStart: false, wantEnd: true},
		{name: "alt end-anchored or empty suffix after end anchor", pattern: `a$(?:b$|)`, wantStart: false, wantEnd: true},
		{name: "optional unanchored suffix after end anchor not anchored", pattern: `a$(?:b)?`, wantStart: false, wantEnd: false},
		{name: "counted repeat min 1 both anchors", pattern: `(?:^foo$){1,3}`, wantStart: true, wantEnd: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stats, err := AnalyzePattern(tc.pattern)
			require.NoError(t, err)
			assert.Equal(t, tc.wantStart, stats.AnchoredStart, "pattern=%q", tc.pattern)
			assert.Equal(t, tc.wantEnd, stats.AnchoredEnd, "pattern=%q", tc.pattern)
			assert.Equal(t, len(tc.pattern), stats.DenormalizedBytes)
			assert.Equal(t, expectedMaxBitState(stats.NumInst), stats.MaxBitStateInputBytes)
		})
	}
}

func TestAnalyzePatternWildcardsAndNesting(t *testing.T) {
	cases := []struct {
		name          string
		pattern       string
		wantWildcards int
		wantMinRisk   RiskLevel
		wantWarning   bool
	}{
		{name: "no wildcards", pattern: `^[a-z0-9_]+$`, wantWildcards: 0, wantMinRisk: RiskLow},
		{name: "delimited negated class not wildcard", pattern: `"[^"]*"`, wantWildcards: 0, wantMinRisk: RiskLow},
		{name: "notspace not wildcard", pattern: `\S+ \w+ \s*`, wantWildcards: 0, wantMinRisk: RiskLow},
		{name: "bounded dot repeat not wildcard", pattern: `.{1,5}`, wantWildcards: 0, wantMinRisk: RiskLow},
		{name: "zero dot repeat not wildcard", pattern: `.{0}`, wantWildcards: 0, wantMinRisk: RiskLow},
		{name: "zero wildcard repeat not wildcard", pattern: `(?:.*){0}`, wantWildcards: 0, wantMinRisk: RiskLow},
		{name: "greedy dot star", pattern: `.*`, wantWildcards: 1, wantMinRisk: RiskLow},
		{name: "lazy dot star", pattern: `.*?`, wantWildcards: 1, wantMinRisk: RiskLow},
		{name: "dot plus", pattern: `.+`, wantWildcards: 1, wantMinRisk: RiskLow},
		{name: "dotall star", pattern: `(?s).*`, wantWildcards: 1, wantMinRisk: RiskLow},
		{name: "sS star", pattern: `[\s\S]*`, wantWildcards: 1, wantMinRisk: RiskLow},
		{name: "dD plus", pattern: `[\d\D]+`, wantWildcards: 1, wantMinRisk: RiskLow},
		{name: "wW star", pattern: `[\w\W]*`, wantWildcards: 1, wantMinRisk: RiskLow},
		{name: "not newline star", pattern: `[^\n]*`, wantWildcards: 1, wantMinRisk: RiskLow},
		{name: "unbounded dot repeat {1,}", pattern: `.{1,}`, wantWildcards: 1, wantMinRisk: RiskLow},
		{name: "unbounded dot repeat {3,}", pattern: `.{3,}`, wantWildcards: 1, wantMinRisk: RiskLow},
		{name: "captured dot star", pattern: `(.)*`, wantWildcards: 1, wantMinRisk: RiskLow},
		{name: "counted repeat of wildcard", pattern: `(?:.*){3}`, wantWildcards: 3, wantMinRisk: RiskHigh, wantWarning: true},
		{name: "three wildcards anchored", pattern: `^.*? .*? .*$`, wantWildcards: 3, wantMinRisk: RiskMedium, wantWarning: true},
		{name: "three wildcards unanchored", pattern: `.*? .*? .*`, wantWildcards: 3, wantMinRisk: RiskHigh, wantWarning: true},
		{name: "six wildcards anchored", pattern: `^.*a.*b.*c.*d.*e.*$`, wantWildcards: 6, wantMinRisk: RiskHigh, wantWarning: true},
		{name: "twelve wildcards unanchored", pattern: strings.Repeat(`.*? `, 12), wantWildcards: 12, wantMinRisk: RiskCritical, wantWarning: true},

		// Nested wildcards
		{name: "nested star inside plus", pattern: `(?:.*)+`, wantWildcards: 1, wantMinRisk: RiskHigh, wantWarning: true},
		{name: "nested captured star inside star", pattern: `(.*)*`, wantWildcards: 1, wantMinRisk: RiskHigh, wantWarning: true},
		{name: "nested captured star inside plus", pattern: `(.*)+`, wantWildcards: 1, wantMinRisk: RiskHigh, wantWarning: true},
		{name: "nested star inside star collapsed by simplify", pattern: `(?:.*)*`, wantWildcards: 1, wantMinRisk: RiskHigh, wantWarning: true},
		{name: "nested wildcard with prefix in plus", pattern: `(?:a.*)+`, wantWildcards: 1, wantMinRisk: RiskHigh, wantWarning: true},
		{name: "nested wildcard alternation in plus", pattern: `(?:.*|.+)+`, wantWildcards: 2, wantMinRisk: RiskHigh, wantWarning: true},
		{name: "nested dot and dot-star alt in plus", pattern: `(?:.|.*)+`, wantWildcards: 2, wantMinRisk: RiskHigh, wantWarning: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stats, err := AnalyzePattern(tc.pattern)
			require.NoError(t, err)
			assert.Equal(t, tc.wantWildcards, stats.WildcardCount, "pattern=%q", tc.pattern)
			assert.GreaterOrEqual(t, stats.Risk, tc.wantMinRisk, "pattern=%q risk=%s", tc.pattern, stats.Risk)
			if tc.wantWarning {
				assert.NotEmpty(t, stats.Warnings, "pattern=%q expected warning", tc.pattern)
				assert.NotEmpty(t, stats.Suggestions, "pattern=%q expected suggestion", tc.pattern)
			}
		})
	}
}

func TestAnalyzePatternBuiltinHighNumInst(t *testing.T) {
	store := PatternStorage{CopyDenormalizedDefalutPatterns()}

	t.Run("IPV6 slimmed NumInst", func(t *testing.T) {
		gp, err := DenormalizePattern("%{IPV6:ip}", store)
		require.NoError(t, err)

		stats, err := gp.Analyze()
		require.NoError(t, err)

		assert.Equal(t, len(gp.Denormalized()), stats.DenormalizedBytes)
		assert.Greater(t, stats.NumInst, 500)
		assert.LessOrEqual(t, stats.NumInst, 650)
		assert.Equal(t, 1, stats.NumCaptureGroups)
		assert.Equal(t, 1, stats.NamedCaptures)
		assert.False(t, stats.AnchoredStart)
		assert.False(t, stats.AnchoredEnd)
		assert.Equal(t, expectedMaxBitState(stats.NumInst), stats.MaxBitStateInputBytes)
		assert.Equal(t, RiskMedium, stats.Risk)
		assert.NotEmpty(t, stats.Warnings)
		assert.NotEmpty(t, stats.Suggestions)

		// Anchoring reduces risk vs unanchored high-NumInst pattern.
		unanchHigh, err := DenormalizePattern("%{COMMONAPACHELOG}", store)
		require.NoError(t, err)
		unanchStats, err := unanchHigh.Analyze()
		require.NoError(t, err)

		anchoredHigh, err := DenormalizePattern("^%{COMMONAPACHELOG}$", store)
		require.NoError(t, err)
		anchoredStats, err := anchoredHigh.Analyze()
		require.NoError(t, err)
		assert.True(t, anchoredStats.AnchoredStart)
		assert.True(t, anchoredStats.AnchoredEnd)
		assert.Less(t, anchoredStats.Risk, unanchStats.Risk)
	})

	t.Run("COMMONAPACHELOG high NumInst and Stats parity", func(t *testing.T) {
		gp, err := DenormalizePattern("%{COMMONAPACHELOG}", store)
		require.NoError(t, err)
		gpStats, err := gp.Analyze()
		require.NoError(t, err)

		g, err := CompilePattern("%{COMMONAPACHELOG}", store)
		require.NoError(t, err)
		gStats := g.Stats()

		assert.Equal(t, gpStats, gStats)
		assert.Greater(t, gStats.NumInst, 1000)
		assert.Equal(t, g.MatchCount(), gStats.NamedCaptures)
		assert.Equal(t, gStats.NamedCaptures, gStats.NumCaptureGroups)
		assert.False(t, gStats.AnchoredStart)
		assert.Equal(t, expectedMaxBitState(gStats.NumInst), gStats.MaxBitStateInputBytes)
		assert.GreaterOrEqual(t, gStats.Risk, RiskHigh)
		assert.NotEmpty(t, gStats.Warnings)
		assert.NotEmpty(t, gStats.Suggestions)
	})

	t.Run("HTTPD_ERRORLOG and synthetic critical NumInst", func(t *testing.T) {
		g, err := CompilePattern("%{HTTPD_ERRORLOG}", store)
		require.NoError(t, err)
		stats := g.Stats()
		assert.Greater(t, stats.NumInst, 1500)
		assert.GreaterOrEqual(t, stats.Risk, RiskHigh)
		assert.Equal(t, expectedMaxBitState(stats.NumInst), stats.MaxBitStateInputBytes)

		// Synthetic 2500..4999 inst pattern -> RiskCritical unanchored, RiskHigh anchored.
		critParts := make([]string, 240)
		for i := range critParts {
			critParts[i] = fmt.Sprintf("c%d_crit_%03d_tok", i%10, i)
		}
		critExpr := strings.Join(critParts, "|")
		critStats, err := AnalyzePattern(critExpr)
		require.NoError(t, err)
		assert.GreaterOrEqual(t, critStats.NumInst, 2500)
		assert.Less(t, critStats.NumInst, 5000)
		assert.Equal(t, RiskCritical, critStats.Risk)
	})

	t.Run("simple WORD pattern is low risk", func(t *testing.T) {
		g, err := CompilePattern("^%{WORD:key}=%{INT:val:int}$", store)
		require.NoError(t, err)
		stats := g.Stats()
		assert.Equal(t, RiskLow, stats.Risk)
		assert.True(t, stats.AnchoredStart)
		assert.True(t, stats.AnchoredEnd)
		assert.Equal(t, 2, stats.NumCaptureGroups)
		assert.Equal(t, 2, stats.NamedCaptures)
		assert.Equal(t, 0, stats.WildcardCount)
		assert.Empty(t, stats.Warnings)
		assert.Empty(t, stats.Suggestions)
	})
}

func TestAnalyzePatternCapturesHugeAndErrors(t *testing.T) {
	t.Run("mixed anonymous, named, and duplicate captures", func(t *testing.T) {
		pat := `(foo)(?P<a>bar)(baz)(?P<a>qux)`
		stats, err := AnalyzePattern(pat)
		require.NoError(t, err)
		assert.Equal(t, 4, stats.NumCaptureGroups)
		assert.Equal(t, 2, stats.NamedCaptures)

		// Verify exact parity with regexp/syntax compiled prog.Inst length.
		re, err := syntax.Parse(pat, syntax.Perl)
		require.NoError(t, err)
		prog, err := syntax.Compile(re.Simplify())
		require.NoError(t, err)
		assert.Equal(t, len(prog.Inst), stats.NumInst)
		assert.Equal(t, expectedMaxBitState(len(prog.Inst)), stats.MaxBitStateInputBytes)
	})

	t.Run("huge valid pattern", func(t *testing.T) {
		parts := make([]string, 600)
		for i := range parts {
			parts[i] = fmt.Sprintf("p%04d_payload_%04d", i, i)
		}
		huge := strings.Join(parts, "|")
		stats, err := AnalyzePattern(huge)
		require.NoError(t, err)
		assert.Equal(t, len(huge), stats.DenormalizedBytes)
		assert.Greater(t, stats.NumInst, 5000)
		assert.Equal(t, expectedMaxBitState(stats.NumInst), stats.MaxBitStateInputBytes)
		assert.Equal(t, RiskCritical, stats.Risk)
		assert.NotEmpty(t, stats.Warnings)
		assert.NotEmpty(t, stats.Suggestions)

		// Even when anchored, an extreme NFA (>5000 inst) remains critical.
		anchoredHuge := "^(?:" + huge + ")$"
		anchoredStats, err := AnalyzePattern(anchoredHuge)
		require.NoError(t, err)
		assert.True(t, anchoredStats.AnchoredStart)
		assert.True(t, anchoredStats.AnchoredEnd)
		assert.Equal(t, RiskCritical, anchoredStats.Risk)
	})

	t.Run("medium NumInst (501..999) and anchored critical tiers", func(t *testing.T) {
		medParts := make([]string, 120)
		for i := range medParts {
			medParts[i] = fmt.Sprintf("m%03d_val", i)
		}
		medStats, err := AnalyzePattern(strings.Join(medParts, "|"))
		require.NoError(t, err)
		assert.Greater(t, medStats.NumInst, 500)
		assert.Less(t, medStats.NumInst, 1000)
		assert.Equal(t, RiskMedium, medStats.Risk)
		assert.NotEmpty(t, medStats.Warnings)

		// Anchored 2500..4999 inst pattern -> RiskHigh.
		critParts := make([]string, 240)
		for i := range critParts {
			critParts[i] = fmt.Sprintf("c%d_crit_%03d_tok", i%10, i)
		}
		anchoredErrStats, err := AnalyzePattern("^(?:" + strings.Join(critParts, "|") + ")$")
		require.NoError(t, err)
		assert.True(t, anchoredErrStats.AnchoredStart)
		assert.GreaterOrEqual(t, anchoredErrStats.NumInst, 2500)
		assert.Less(t, anchoredErrStats.NumInst, 5000)
		assert.Equal(t, RiskHigh, anchoredErrStats.Risk)

		// Anchored 12 wildcards -> RiskHigh (vs RiskCritical unanchored).
		anchoredWild := "^" + strings.Repeat(".*? ", 12) + "$"
		anchoredWildStats, err := AnalyzePattern(anchoredWild)
		require.NoError(t, err)
		assert.Equal(t, 12, anchoredWildStats.WildcardCount)
		assert.Equal(t, RiskHigh, anchoredWildStats.Risk)
	})

	t.Run("invalid regex returns error", func(t *testing.T) {
		for _, bad := range []string{`[unclosed`, `(?P<bad`, `*invalid`, `(abc`, `a{5,2}`} {
			stats, err := AnalyzePattern(bad)
			assert.Error(t, err, "expected error for %q", bad)
			assert.Equal(t, PatternStats{}, stats)
		}
	})

	t.Run("nil receivers and manual GrokRegexp", func(t *testing.T) {
		var nilP *GrokPattern
		stats, err := nilP.Analyze()
		assert.ErrorIs(t, err, ErrNotCompiled)
		assert.Equal(t, PatternStats{}, stats)

		var nilG *GrokRegexp
		assert.Equal(t, PatternStats{}, nilG.Stats())

		var emptyG GrokRegexp
		assert.Equal(t, PatternStats{}, emptyG.Stats())

		// Fallback when meta is nil but re is set.
		manualG := &GrokRegexp{re: regexp.MustCompile(`^(?P<x>\w+)$`)}
		manualStats := manualG.Stats()
		assert.True(t, manualStats.AnchoredStart)
		assert.True(t, manualStats.AnchoredEnd)
		assert.Equal(t, 1, manualStats.NamedCaptures)
		assert.Greater(t, manualStats.NumInst, 0)

		// Empty pattern GrokPattern and GrokRegexp.
		emptyGP, err := DenormalizePattern("", nil)
		require.NoError(t, err)
		emptyStats, err := emptyGP.Analyze()
		require.NoError(t, err)
		assert.Equal(t, 0, emptyStats.DenormalizedBytes)
		assert.Greater(t, emptyStats.NumInst, 0)
		assert.Equal(t, expectedMaxBitState(emptyStats.NumInst), emptyStats.MaxBitStateInputBytes)
		assert.Equal(t, RiskLow, emptyStats.Risk)

		emptyCompiled, err := CompilePattern("", nil)
		require.NoError(t, err)
		assert.Equal(t, emptyStats, emptyCompiled.Stats())
	})
}

func TestGrokRegexpStatsMutationIsolationAndConcurrency(t *testing.T) {
	store := PatternStorage{CopyDenormalizedDefalutPatterns()}

	// Compile fresh unique pattern so statsOnce starts unexecuted.
	pat := `%{COMMONAPACHELOG} unique_stats_test_marker`
	g1, err := CompilePattern(pat, store)
	require.NoError(t, err)
	g2, err := CompilePattern(pat, store)
	require.NoError(t, err)

	want, err := AnalyzePattern(g1.grokPattern.Denormalized())
	require.NoError(t, err)
	require.NotEmpty(t, want.Warnings)
	require.NotEmpty(t, want.Suggestions)

	const goroutines = 32
	var wg sync.WaitGroup
	wg.Add(goroutines)
	for i := 0; i < goroutines; i++ {
		i := i
		go func() {
			defer wg.Done()
			target := g1
			if i%2 == 1 {
				target = g2
			}
			for j := 0; j < 20; j++ {
				s := target.Stats()
				assert.Equal(t, want, s)
				// Mutate returned slices aggressively to verify defensive copy isolation.
				if len(s.Warnings) > 0 {
					s.Warnings[0] = "corrupted_warning"
				}
				if len(s.Suggestions) > 0 {
					s.Suggestions[0] = "corrupted_suggestion"
				}
			}
		}()
	}
	wg.Wait()

	assert.Equal(t, want, g1.Stats())
	assert.Equal(t, want, g2.Stats())
}
