package grok

import (
	"fmt"
	"regexp/syntax"
	"unicode"
)

const (
	// bitStateMaxVectorBits matches Go stdlib regexp's maxBacktrackVector
	// (256 KiB bits). Inputs longer than bitStateMaxVectorBits / max(NumInst, 1)
	// exceed the bitState bit vector budget and run on the full PikeVM.
	bitStateMaxVectorBits = 256 * 1024

	// bitStateMaxProgInst matches Go stdlib regexp's maxBacktrackProg limit (500).
	// Programs above this instruction count disable bitState completely and run
	// on the full PikeVM regardless of input size.
	bitStateMaxProgInst = 500

	// Compile-time NFA complexity risk thresholds.
	//
	//   - NumInst > 500:    exceeds Go stdlib regexp's bitState program cap (RiskMedium)
	//   - NumInst >= 1000:  large NFA; unanchored patterns incur heavy PikeVM scans (RiskHigh unanchored, RiskMedium anchored)
	//   - NumInst >= 2500:  very large NFA (RiskCritical unanchored, RiskHigh anchored)
	//   - NumInst >= 5000:  extreme NFA size (RiskCritical even when anchored)
	//   - WildcardCount >= 3:  multiple unbounded wildcards (RiskMedium anchored, RiskHigh unanchored)
	//   - WildcardCount >= 6:  heavy wildcard ambiguity (RiskHigh)
	//   - WildcardCount >= 12: extreme wildcard ambiguity (RiskCritical unanchored, RiskHigh anchored)
	//   - Nested unbounded wildcard (e.g. (?:.*)+, (.*)*, (?:a.*)+): at least RiskHigh
	numInstMediumThreshold           = 500
	numInstHighThreshold             = 1000
	numInstCriticalThreshold         = 2500
	numInstAnchoredCriticalThreshold = 5000

	wildcardMediumThreshold   = 3
	wildcardHighThreshold     = 6
	wildcardCriticalThreshold = 12
)

// RiskLevel classifies the compile-time NFA execution cost risk of a pattern.
type RiskLevel uint8

const (
	RiskLow RiskLevel = iota
	RiskMedium
	RiskHigh
	RiskCritical
)

// String returns the lowercase name of the risk level.
func (r RiskLevel) String() string {
	switch r {
	case RiskLow:
		return "low"
	case RiskMedium:
		return "medium"
	case RiskHigh:
		return "high"
	case RiskCritical:
		return "critical"
	default:
		return "unknown"
	}
}

// PatternStats summarizes compile-time NFA complexity metrics and static risk
// diagnostics for a denormalized regular expression.
type PatternStats struct {
	DenormalizedBytes     int
	NumInst               int
	NumCaptureGroups      int
	NamedCaptures         int
	AnchoredStart         bool
	AnchoredEnd           bool
	WildcardCount         int
	MaxBitStateInputBytes int
	Risk                  RiskLevel
	Warnings              []string
	Suggestions           []string
}

// AnalyzePattern parses and compiles denormalized using Go's regexp/syntax
// engine (Perl mode, matching regexp.Compile) and returns static NFA complexity
// statistics, risk classification, warnings, and actionable suggestions.
func AnalyzePattern(denormalized string) (PatternStats, error) {
	rawRe, err := syntax.Parse(denormalized, syntax.Perl)
	if err != nil {
		return PatternStats{}, err
	}

	numCaps := rawRe.MaxCap()
	namedCaps := 0
	for _, name := range rawRe.CapNames() {
		if name != "" {
			namedCaps++
		}
	}

	simplified := rawRe.Simplify()
	prog, err := syntax.Compile(simplified)
	if err != nil {
		return PatternStats{}, err
	}

	numInst := len(prog.Inst)
	denom := numInst
	if denom < 1 {
		denom = 1
	}

	a := newASTAnalyzer()
	anchoredStart := a.isAnchoredStart(simplified)
	anchoredEnd := a.isAnchoredEnd(simplified)
	wildcardCount := a.countWildcards(simplified)
	_, nestedWildcard := a.detectNestedWildcard(rawRe)

	stats := PatternStats{
		DenormalizedBytes:     len(denormalized),
		NumInst:               numInst,
		NumCaptureGroups:      numCaps,
		NamedCaptures:         namedCaps,
		AnchoredStart:         anchoredStart,
		AnchoredEnd:           anchoredEnd,
		WildcardCount:         wildcardCount,
		MaxBitStateInputBytes: bitStateMaxVectorBits / denom,
		Risk:                  RiskLow,
	}

	evaluatePatternRisk(&stats, nestedWildcard)
	return stats, nil
}

// Analyze analyzes the denormalized regular expression of g.
// It returns ErrNotCompiled if g is nil.
func (g *GrokPattern) Analyze() (PatternStats, error) {
	if g == nil {
		return PatternStats{}, ErrNotCompiled
	}
	return AnalyzePattern(g.denormalized)
}

// Stats returns the compile-time NFA complexity analysis for g.
// Results are computed lazily once per compiled pattern and cached without
// adding overhead to runtime matching hot paths.
// It returns a zero PatternStats if g is nil.
func (g *GrokRegexp) Stats() PatternStats {
	if g == nil {
		return PatternStats{}
	}
	if g.meta != nil {
		return g.meta.getStats()
	}
	if g.grokPattern != nil {
		if stats, err := AnalyzePattern(g.grokPattern.denormalized); err == nil {
			return stats
		}
	}
	if g.re != nil {
		if stats, err := AnalyzePattern(g.re.String()); err == nil {
			return stats
		}
	}
	return PatternStats{}
}

func (m *compiledRegexpMeta) getStats() PatternStats {
	m.statsOnce.Do(func() {
		if stats, err := AnalyzePattern(m.denormalized); err == nil {
			m.stats = stats
		}
	})
	return clonePatternStats(m.stats)
}

func clonePatternStats(s PatternStats) PatternStats {
	if len(s.Warnings) > 0 {
		w := make([]string, len(s.Warnings))
		copy(w, s.Warnings)
		s.Warnings = w
	}
	if len(s.Suggestions) > 0 {
		sg := make([]string, len(s.Suggestions))
		copy(sg, s.Suggestions)
		s.Suggestions = sg
	}
	return s
}

func evaluatePatternRisk(stats *PatternStats, nestedWildcard bool) {
	bumpRisk := func(r RiskLevel) {
		if r > stats.Risk {
			stats.Risk = r
		}
	}
	addWarning := func(msg string) {
		for _, existing := range stats.Warnings {
			if existing == msg {
				return
			}
		}
		stats.Warnings = append(stats.Warnings, msg)
	}
	addSuggestion := func(msg string) {
		for _, existing := range stats.Suggestions {
			if existing == msg {
				return
			}
		}
		stats.Suggestions = append(stats.Suggestions, msg)
	}

	switch {
	case stats.NumInst >= numInstAnchoredCriticalThreshold:
		bumpRisk(RiskCritical)
		addWarning(fmt.Sprintf("very large NFA (%d instructions; exceeds %d-instruction bitState limit and falls back to PikeVM)", stats.NumInst, bitStateMaxProgInst))
		addSuggestion("simplify or split heavy sub-patterns (such as IPV6/IPORHOST or large alternations) to reduce NFA instruction count")
	case stats.NumInst >= numInstCriticalThreshold:
		if stats.AnchoredStart {
			bumpRisk(RiskHigh)
		} else {
			bumpRisk(RiskCritical)
		}
		addWarning(fmt.Sprintf("very large NFA (%d instructions; exceeds %d-instruction bitState limit and falls back to PikeVM)", stats.NumInst, bitStateMaxProgInst))
		addSuggestion("simplify or split heavy sub-patterns (such as IPV6/IPORHOST or large alternations) to reduce NFA instruction count")
	case stats.NumInst >= numInstHighThreshold:
		if stats.AnchoredStart {
			bumpRisk(RiskMedium)
		} else {
			bumpRisk(RiskHigh)
		}
		addWarning(fmt.Sprintf("large NFA (%d instructions; exceeds %d-instruction bitState limit and falls back to PikeVM)", stats.NumInst, bitStateMaxProgInst))
		addSuggestion("simplify heavy sub-patterns (such as IPV6/IPORHOST) or narrow character classes to shrink the NFA")
	case stats.NumInst > numInstMediumThreshold:
		bumpRisk(RiskMedium)
		addWarning(fmt.Sprintf("NFA exceeds %d-instruction bitState limit (%d instructions); stdlib regexp uses PikeVM", bitStateMaxProgInst, stats.NumInst))
		addSuggestion("reduce NFA size below 500 instructions or anchor the pattern to limit PikeVM scanning")
	}

	switch {
	case stats.WildcardCount >= wildcardCriticalThreshold:
		if stats.AnchoredStart {
			bumpRisk(RiskHigh)
		} else {
			bumpRisk(RiskCritical)
		}
		addWarning(fmt.Sprintf("pattern contains %d unbounded wildcards, creating high matching ambiguity", stats.WildcardCount))
		addSuggestion("replace broad wildcards (.* / .*? / .+) with delimited character classes such as [^ ]+ or [^\"]*")
	case stats.WildcardCount >= wildcardHighThreshold:
		bumpRisk(RiskHigh)
		addWarning(fmt.Sprintf("pattern contains %d unbounded wildcards, increasing state exploration cost", stats.WildcardCount))
		addSuggestion("replace broad wildcards (.* / .*? / .+) with delimited character classes such as [^ ]+ or [^\"]*")
	case stats.WildcardCount >= wildcardMediumThreshold:
		if stats.AnchoredStart {
			bumpRisk(RiskMedium)
		} else {
			bumpRisk(RiskHigh)
		}
		addWarning(fmt.Sprintf("pattern contains %d unbounded wildcards", stats.WildcardCount))
		addSuggestion("replace broad wildcards (.* / .*? / .+) with delimited character classes such as [^ ]+ or [^\"]*")
	}

	if nestedWildcard {
		bumpRisk(RiskHigh)
		addWarning("nested unbounded repetition around a wildcard can cause redundant NFA state exploration")
		addSuggestion("remove redundant outer quantifiers around wildcards or replace with a delimited character class")
	}

	if !stats.AnchoredStart && stats.DenormalizedBytes > 0 {
		if stats.NumInst >= numInstHighThreshold {
			addWarning("unanchored pattern with high NFA instruction count causes full-input PikeVM scans on mismatch")
			addSuggestion(`anchor the pattern with ^ or \A when matching from the start of the input`)
		} else if stats.WildcardCount >= wildcardMediumThreshold {
			addWarning("unanchored pattern with multiple unbounded wildcards scans heavily on non-matching inputs")
			addSuggestion(`anchor the pattern with ^ or \A when matching from the start of the input`)
		}
	}
}

type nestedWildcardResult struct {
	hasWildcard bool
	nested      bool
}

type astAnalyzer struct {
	zeroWidth         map[*syntax.Regexp]bool
	anchoredStart     map[*syntax.Regexp]bool
	anchoredEnd       map[*syntax.Regexp]bool
	anchoredStartOrZW map[*syntax.Regexp]bool
	anchoredEndOrZW   map[*syntax.Regexp]bool
	wildcards         map[*syntax.Regexp]int
	nested            map[*syntax.Regexp]nestedWildcardResult
}

func newASTAnalyzer() *astAnalyzer {
	return &astAnalyzer{
		zeroWidth:         make(map[*syntax.Regexp]bool),
		anchoredStart:     make(map[*syntax.Regexp]bool),
		anchoredEnd:       make(map[*syntax.Regexp]bool),
		anchoredStartOrZW: make(map[*syntax.Regexp]bool),
		anchoredEndOrZW:   make(map[*syntax.Regexp]bool),
		wildcards:         make(map[*syntax.Regexp]int),
		nested:            make(map[*syntax.Regexp]nestedWildcardResult),
	}
}

func (a *astAnalyzer) isZeroWidth(re *syntax.Regexp) bool {
	if re == nil {
		return true
	}
	if v, ok := a.zeroWidth[re]; ok {
		return v
	}

	var res bool
	switch re.Op {
	case syntax.OpEmptyMatch,
		syntax.OpBeginLine, syntax.OpEndLine,
		syntax.OpBeginText, syntax.OpEndText,
		syntax.OpWordBoundary, syntax.OpNoWordBoundary:
		res = true
	case syntax.OpCapture, syntax.OpStar, syntax.OpPlus, syntax.OpQuest:
		res = len(re.Sub) == 1 && a.isZeroWidth(re.Sub[0])
	case syntax.OpConcat:
		res = true
		for _, sub := range re.Sub {
			if !a.isZeroWidth(sub) {
				res = false
				break
			}
		}
	case syntax.OpAlternate:
		if len(re.Sub) > 0 {
			res = true
			for _, sub := range re.Sub {
				if !a.isZeroWidth(sub) {
					res = false
					break
				}
			}
		}
	default:
		res = false
	}

	a.zeroWidth[re] = res
	return res
}

func (a *astAnalyzer) isAnchoredStart(re *syntax.Regexp) bool {
	if re == nil {
		return false
	}
	if v, ok := a.anchoredStart[re]; ok {
		return v
	}

	var res bool
	switch re.Op {
	case syntax.OpBeginText:
		res = true
	case syntax.OpCapture, syntax.OpPlus:
		res = len(re.Sub) == 1 && a.isAnchoredStart(re.Sub[0])
	case syntax.OpAlternate:
		if len(re.Sub) > 0 {
			res = true
			for _, sub := range re.Sub {
				if !a.isAnchoredStart(sub) {
					res = false
					break
				}
			}
		}
	case syntax.OpConcat:
		for _, sub := range re.Sub {
			if a.isAnchoredStart(sub) {
				res = true
				break
			}
			if !a.isAnchoredStartOrZeroWidth(sub) {
				break
			}
		}
	default:
		res = false
	}

	a.anchoredStart[re] = res
	return res
}

// isAnchoredStartOrZeroWidth reports whether every match of re is either
// zero-width or begins with OpBeginText. Such an element before a
// start-anchored element in an OpConcat preserves overall start anchoring.
func (a *astAnalyzer) isAnchoredStartOrZeroWidth(re *syntax.Regexp) bool {
	if re == nil {
		return true
	}
	if v, ok := a.anchoredStartOrZW[re]; ok {
		return v
	}

	var res bool
	if a.isZeroWidth(re) || a.isAnchoredStart(re) {
		res = true
	} else {
		switch re.Op {
		case syntax.OpCapture, syntax.OpQuest, syntax.OpStar, syntax.OpPlus:
			res = len(re.Sub) == 1 && a.isAnchoredStartOrZeroWidth(re.Sub[0])
		case syntax.OpAlternate:
			if len(re.Sub) > 0 {
				res = true
				for _, sub := range re.Sub {
					if !a.isAnchoredStartOrZeroWidth(sub) {
						res = false
						break
					}
				}
			}
		case syntax.OpConcat:
			res = true
			for _, sub := range re.Sub {
				if a.isAnchoredStart(sub) {
					break
				}
				if !a.isAnchoredStartOrZeroWidth(sub) {
					res = false
					break
				}
			}
		default:
			res = false
		}
	}

	a.anchoredStartOrZW[re] = res
	return res
}

func (a *astAnalyzer) isAnchoredEnd(re *syntax.Regexp) bool {
	if re == nil {
		return false
	}
	if v, ok := a.anchoredEnd[re]; ok {
		return v
	}

	var res bool
	switch re.Op {
	case syntax.OpEndText:
		res = true
	case syntax.OpCapture, syntax.OpPlus:
		res = len(re.Sub) == 1 && a.isAnchoredEnd(re.Sub[0])
	case syntax.OpAlternate:
		if len(re.Sub) > 0 {
			res = true
			for _, sub := range re.Sub {
				if !a.isAnchoredEnd(sub) {
					res = false
					break
				}
			}
		}
	case syntax.OpConcat:
		for i := len(re.Sub) - 1; i >= 0; i-- {
			sub := re.Sub[i]
			if a.isAnchoredEnd(sub) {
				res = true
				break
			}
			if !a.isAnchoredEndOrZeroWidth(sub) {
				break
			}
		}
	default:
		res = false
	}

	a.anchoredEnd[re] = res
	return res
}

// isAnchoredEndOrZeroWidth reports whether every match of re is either
// zero-width or ends with OpEndText. Such an element after an end-anchored
// element in an OpConcat (such as Simplify()'s right-nested expansion of
// x{1,3}) preserves overall end anchoring.
func (a *astAnalyzer) isAnchoredEndOrZeroWidth(re *syntax.Regexp) bool {
	if re == nil {
		return true
	}
	if v, ok := a.anchoredEndOrZW[re]; ok {
		return v
	}

	var res bool
	if a.isZeroWidth(re) || a.isAnchoredEnd(re) {
		res = true
	} else {
		switch re.Op {
		case syntax.OpCapture, syntax.OpQuest, syntax.OpStar, syntax.OpPlus:
			res = len(re.Sub) == 1 && a.isAnchoredEndOrZeroWidth(re.Sub[0])
		case syntax.OpAlternate:
			if len(re.Sub) > 0 {
				res = true
				for _, sub := range re.Sub {
					if !a.isAnchoredEndOrZeroWidth(sub) {
						res = false
						break
					}
				}
			}
		case syntax.OpConcat:
			res = true
			for i := len(re.Sub) - 1; i >= 0; i-- {
				sub := re.Sub[i]
				if a.isAnchoredEnd(sub) {
					break
				}
				if !a.isAnchoredEndOrZeroWidth(sub) {
					res = false
					break
				}
			}
		default:
			res = false
		}
	}

	a.anchoredEndOrZW[re] = res
	return res
}

func isWildcardChar(re *syntax.Regexp) bool {
	if re == nil {
		return false
	}
	switch re.Op {
	case syntax.OpAnyChar, syntax.OpAnyCharNotNL:
		return true
	case syntax.OpCharClass:
		// Full rune set: e.g. [\s\S], [\d\D], [\w\W], [\x00-\x{10ffff}]
		if len(re.Rune) == 2 && re.Rune[0] == 0 && re.Rune[1] == unicode.MaxRune {
			return true
		}
		// All runes except newline: e.g. [^\n]
		if len(re.Rune) == 4 &&
			re.Rune[0] == 0 && re.Rune[1] == '\n'-1 &&
			re.Rune[2] == '\n'+1 && re.Rune[3] == unicode.MaxRune {
			return true
		}
		return false
	case syntax.OpCapture:
		return len(re.Sub) == 1 && isWildcardChar(re.Sub[0])
	case syntax.OpAlternate:
		for _, sub := range re.Sub {
			if isWildcardChar(sub) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

func (a *astAnalyzer) countWildcards(re *syntax.Regexp) int {
	if re == nil {
		return 0
	}
	if v, ok := a.wildcards[re]; ok {
		return v
	}

	count := 0
	switch re.Op {
	case syntax.OpStar, syntax.OpPlus:
		if len(re.Sub) == 1 {
			subCount := a.countWildcards(re.Sub[0])
			if isWildcardChar(re.Sub[0]) {
				count = 1 + subCount
			} else {
				count = subCount
			}
		}
	default:
		for _, sub := range re.Sub {
			count += a.countWildcards(sub)
		}
	}

	a.wildcards[re] = count
	return count
}

func (a *astAnalyzer) detectNestedWildcard(re *syntax.Regexp) (bool, bool) {
	if re == nil {
		return false, false
	}
	if r, ok := a.nested[re]; ok {
		return r.hasWildcard, r.nested
	}

	var res nestedWildcardResult
	switch re.Op {
	case syntax.OpStar, syntax.OpPlus:
		if len(re.Sub) == 1 {
			subHas, subNested := a.detectNestedWildcard(re.Sub[0])
			if isWildcardChar(re.Sub[0]) {
				res.hasWildcard = true
				res.nested = subNested || subHas
			} else {
				res.hasWildcard = subHas
				res.nested = subNested || subHas
			}
		}
	case syntax.OpRepeat:
		if re.Max != 0 && len(re.Sub) == 1 {
			subHas, subNested := a.detectNestedWildcard(re.Sub[0])
			if re.Max == -1 && isWildcardChar(re.Sub[0]) {
				res.hasWildcard = true
				res.nested = subNested || subHas
			} else {
				res.hasWildcard = subHas
				res.nested = subNested || (re.Max == -1 && subHas)
			}
		}
	default:
		for _, sub := range re.Sub {
			subHas, subNested := a.detectNestedWildcard(sub)
			if subHas {
				res.hasWildcard = true
			}
			if subNested {
				res.nested = true
			}
		}
	}

	a.nested[re] = res
	return res.hasWildcard, res.nested
}
