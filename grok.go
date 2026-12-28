// Package grok parses grok patterns in Go using a pure-Go 3-tier Lazy DFA
// regex engine with full Go standard library regexp compatibility and fallback.
package grok

import (
	"errors"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// SubMatchName maps named capture fields to their regexp submatch indexes.
type SubMatchName struct {
	name []string

	subexpIndex []int
	dupIndices  [][]int // non-nil only when pattern has duplicate capture names; maps slot -> all subexp indexes for that name
	subexpCount int
}

// GrokRegexp is a compiled grok pattern backed by Go's regexp.Regexp.
type GrokRegexp struct {
	grokPattern   *GrokPattern
	re            *regexp.Regexp
	engine        *dfaEngine
	meta          *compiledRegexpMeta
	subMatchNames SubMatchName
	nameIndex     map[string]int
	valueKinds    []ValueKind
	patternHash   uint64
}

type RunPath uint8

const (
	RunPathRegexp RunPath = iota + 1
	RunPathFastPath
	RunPathFallback
	RunPathLazyDFA
)

func (p RunPath) String() string {
	switch p {
	case RunPathRegexp:
		return "regexp"
	case RunPathFastPath:
		return "fast_path"
	case RunPathFallback:
		return "fallback"
	case RunPathLazyDFA:
		return "lazy_dfa"
	default:
		return ""
	}
}

type FallbackReason uint8

const (
	FallbackNone FallbackReason = iota
	FallbackCompileRisk
	FallbackBudgetExceeded
	FallbackFastPathDisabled
	FallbackFastPathMismatch
	FallbackDFADisabled
	FallbackInvalidUTF8
	FallbackDFAThrash
	FallbackBacktrackCap
)

func (r FallbackReason) String() string {
	switch r {
	case FallbackNone:
		return "none"
	case FallbackCompileRisk:
		return "compile_risk"
	case FallbackBudgetExceeded:
		return "budget_exceeded"
	case FallbackFastPathDisabled:
		return "fast_path_disabled"
	case FallbackFastPathMismatch:
		return "fast_path_mismatch"
	case FallbackDFADisabled:
		return "dfa_disabled"
	case FallbackInvalidUTF8:
		return "invalid_utf8"
	case FallbackDFAThrash:
		return "dfa_thrash"
	case FallbackBacktrackCap:
		return "backtrack_cap"
	default:
		return ""
	}
}

type RunMeta struct {
	Path           RunPath
	FallbackReason FallbackReason
	PatternHash    uint64
	WorkUnits      int
}

// ValueKind identifies the declared cast type of a named capture slot.
type ValueKind uint8

const (
	ValueKindRaw ValueKind = iota
	ValueKindInt
	ValueKindFloat
	ValueKindBool
)

func (k ValueKind) String() string {
	switch k {
	case ValueKindRaw:
		return "raw"
	case ValueKindInt:
		return "int"
	case ValueKindFloat:
		return "float"
	case ValueKindBool:
		return "bool"
	default:
		return ""
	}
}

var ErrNotCompiled = errors.New("not compiled")
var ErrMismatch = errors.New("mismatch")

func (g *GrokRegexp) GetValByName(k string, val []string) (string, bool) {
	if g == nil || len(val) != len(g.subMatchNames.name) {
		return "", false
	}
	if i, ok := g.nameIndex[k]; ok {
		return val[i], true
	}
	return "", false
}

// MatchNames returns a defensive copy of the compiled named-capture list.
// Callers on hot paths that want to avoid allocations can index via MatchCount
// and MatchName.
func (g *GrokRegexp) MatchNames() []string {
	if g == nil {
		return nil
	}
	if len(g.subMatchNames.name) == 0 {
		return []string{}
	}
	out := make([]string, len(g.subMatchNames.name))
	copy(out, g.subMatchNames.name)
	return out
}

func (g *GrokRegexp) matchCount() int {
	if g == nil {
		return 0
	}
	return len(g.subMatchNames.name)
}

func (g *GrokRegexp) GetValAnyByName(k string, val []any) (any, bool) {
	if g == nil || len(val) != len(g.subMatchNames.name) {
		return "", false
	}
	if i, ok := g.nameIndex[k]; ok {
		return val[i], true
	}
	return "", false
}

func (g *GrokRegexp) GetValCastByName(k string, val []string) (any, bool) {
	if g == nil || len(val) != len(g.subMatchNames.name) {
		return nil, false
	}
	i, ok := g.nameIndex[k]
	if !ok {
		return nil, false
	}

	return castValue(val[i], g.valueKinds[i])
}

func (g *GrokRegexp) Run(content string, trimSpace bool) ([]string, error) {
	return g.runToWithMeta(content, trimSpace, nil, nil)
}

func (g *GrokRegexp) runTo(content string, trimSpace bool, dst []string) ([]string, error) {
	return g.runToWithMeta(content, trimSpace, dst, nil)
}

func (g *GrokRegexp) RunWithMeta(content string, trimSpace bool, meta *RunMeta) ([]string, error) {
	return g.runToWithMeta(content, trimSpace, nil, meta)
}

func (g *GrokRegexp) activeEngine() (*dfaEngine, FallbackReason) {
	if g == nil {
		return nil, FallbackNone
	}
	if !DFAEngineEnabled() {
		return nil, FallbackDFADisabled
	}
	if g.engine == nil {
		return nil, FallbackCompileRisk
	}
	return g.engine, FallbackNone
}

func (g *GrokRegexp) setRunMeta(meta *RunMeta, path RunPath, reason FallbackReason) {
	if meta == nil {
		return
	}
	meta.Path = path
	meta.FallbackReason = reason
}

func (g *GrokRegexp) matchStringOnly(content string, meta *RunMeta) bool {
	eng, reason := g.activeEngine()
	if eng != nil {
		matched, fb := eng.matchString(content, g.re)
		if fb == FallbackNone {
			g.setRunMeta(meta, RunPathLazyDFA, FallbackNone)
		} else {
			g.setRunMeta(meta, RunPathFallback, fb)
		}
		return matched
	}
	g.setRunMeta(meta, RunPathFallback, reason)
	return g.re.MatchString(content)
}

// acquireMatchCaps executes the Lazy DFA engine (falling back to g.re on hard limits
// or Kill-Switch) and returns the capture index slice. If sc != nil, the caller must
// return it via eng.putScratch(sc) once captures have been read.
func (g *GrokRegexp) acquireMatchCaps(content string, meta *RunMeta) ([]int, *dfaEngine, *engineScratch, error) {
	eng, reason := g.activeEngine()
	if eng != nil {
		sc := eng.getScratch()
		matched, fb, _ := eng.findSubmatchInto(sc, content)
		if fb == FallbackNone {
			g.setRunMeta(meta, RunPathLazyDFA, FallbackNone)
			if !matched || g.subMatchNames.subexpCount*2 != len(sc.caps) {
				eng.putScratch(sc)
				return nil, nil, nil, ErrMismatch
			}
			return sc.caps, eng, sc, nil
		}
		eng.putScratch(sc)
		reason = fb
	}

	g.setRunMeta(meta, RunPathFallback, reason)
	match, err := g.matchIndexes(content)
	if err != nil {
		return nil, nil, nil, err
	}
	return match, nil, nil, nil
}

func (g *GrokRegexp) runToWithMeta(content string, trimSpace bool, dst []string, meta *RunMeta) ([]string, error) {
	g.initRunMeta(meta)
	if g == nil || g.re == nil {
		return nil, ErrNotCompiled
	}

	if len(g.subMatchNames.name) == 0 {
		if !g.matchStringOnly(content, meta) {
			return nil, ErrMismatch
		}
		return ensureStringBuffer(dst, 0), nil
	}

	caps, eng, sc, err := g.acquireMatchCaps(content, meta)
	if err != nil {
		return nil, err
	}

	result := ensureStringBuffer(dst, len(g.subMatchNames.name))
	for i := range g.subMatchNames.name {
		result[i] = g.extractSlot(content, caps, i, trimSpace)
	}
	if sc != nil {
		eng.putScratch(sc)
	}
	return result, nil
}

func (g *GrokRegexp) WithTypeInfo() bool {
	return g != nil && g.grokPattern != nil && len(g.grokPattern.varbType) > 0
}

func (g *GrokRegexp) RunWithTypeInfo(content string, trimSpace bool) ([]any, error) {
	return g.runWithTypeInfoToWithMeta(content, trimSpace, nil, nil)
}

func (g *GrokRegexp) runWithTypeInfoTo(content string, trimSpace bool, dst []any) ([]any, error) {
	return g.runWithTypeInfoToWithMeta(content, trimSpace, dst, nil)
}

func (g *GrokRegexp) RunWithTypeInfoWithMeta(content string, trimSpace bool, meta *RunMeta) ([]any, error) {
	return g.runWithTypeInfoToWithMeta(content, trimSpace, nil, meta)
}

func (g *GrokRegexp) runWithTypeInfoToWithMeta(content string, trimSpace bool, dst []any, meta *RunMeta) ([]any, error) {
	g.initRunMeta(meta)
	if g == nil || g.re == nil {
		return nil, ErrNotCompiled
	}

	if len(g.subMatchNames.name) == 0 {
		if !g.matchStringOnly(content, meta) {
			return nil, ErrMismatch
		}
		return ensureAnyBuffer(dst, 0), nil
	}

	caps, eng, sc, err := g.acquireMatchCaps(content, meta)
	if err != nil {
		return nil, err
	}

	castDst := ensureAnyBuffer(dst, len(g.subMatchNames.name))
	for i := range g.subMatchNames.name {
		raw := g.extractSlot(content, caps, i, trimSpace)
		castDst[i], _ = castValue(raw, g.valueKinds[i])
	}
	if sc != nil {
		eng.putScratch(sc)
	}
	return castDst, nil
}

func (g *GrokRegexp) runEachWithMeta(
	content string,
	trimSpace bool,
	meta *RunMeta,
	fn func(idx int, name string, raw string, kind ValueKind) bool,
) error {
	g.initRunMeta(meta)
	if g == nil || g.re == nil {
		return ErrNotCompiled
	}

	if len(g.subMatchNames.name) == 0 || fn == nil {
		if !g.matchStringOnly(content, meta) {
			return ErrMismatch
		}
		return nil
	}

	caps, eng, sc, err := g.acquireMatchCaps(content, meta)
	if err != nil {
		return err
	}
	if sc != nil {
		defer eng.putScratch(sc)
	}

	for i, name := range g.subMatchNames.name {
		raw := g.extractSlot(content, caps, i, trimSpace)
		kind := ValueKindRaw
		if i < len(g.valueKinds) {
			kind = g.valueKinds[i]
		}
		if !fn(i, name, raw, kind) {
			return nil
		}
	}

	return nil
}

func (g *GrokRegexp) PatternHash() uint64 {
	if g == nil {
		return 0
	}
	return g.patternHash
}

// DisableFastPath is a deprecated no-op retained for legacy API compatibility.
// To disable the Lazy DFA engine process-wide, use SetDFAEngineEnabled(false).
func (g *GrokRegexp) DisableFastPath() {}

// FastPathDisabled is deprecated and retained for legacy API compatibility.
// The legacy pattern-specific fastpath has been removed.
func (g *GrokRegexp) FastPathDisabled() bool {
	return true
}

func (g *GrokRegexp) initRunMeta(meta *RunMeta) {
	if meta == nil {
		return
	}
	var patternHash uint64
	if g != nil {
		patternHash = g.patternHash
	}
	*meta = RunMeta{
		Path:           RunPathRegexp,
		FallbackReason: FallbackNone,
		PatternHash:    patternHash,
		WorkUnits:      0,
	}
}

func (g *GrokRegexp) matchIndexes(content string) ([]int, error) {
	if g == nil || g.re == nil {
		return nil, ErrNotCompiled
	}

	match := g.re.FindStringSubmatchIndex(content)
	if len(match) == 0 {
		return nil, ErrMismatch
	}
	if g.subMatchNames.subexpCount*2 != len(match) {
		return nil, ErrMismatch
	}

	return match, nil
}

func (g *GrokRegexp) extractSlot(content string, match []int, slot int, trimSpace bool) string {
	if len(g.subMatchNames.dupIndices) > 0 {
		if dups := g.subMatchNames.dupIndices[slot]; len(dups) > 1 {
			// When multiple alternation/sequential groups share a capture name
			// (e.g. HTTPD_ERRORLOG or (?:%{IPV4:ip}|\[%{IPV6:ip}\])), pick the
			// rightmost participating (matched) subexpression instead of letting
			// an unmatched branch overwrite a matched branch with "".
			for j := len(dups) - 1; j >= 0; j-- {
				idx := dups[j]
				if match[2*idx] >= 0 && match[2*idx+1] >= 0 {
					return extractMatch(content, match, idx, trimSpace)
				}
			}
			return ""
		}
	}
	return extractMatch(content, match, g.subMatchNames.subexpIndex[slot], trimSpace)
}

func extractMatch(content string, match []int, idx int, trimSpace bool) string {
	left := match[2*idx]
	right := match[2*idx+1]
	if left == -1 || right == -1 {
		return ""
	}

	if trimSpace {
		return trimMatch(content[left:right])
	}
	return content[left:right]
}

func ensureStringBuffer(dst []string, size int) []string {
	if cap(dst) < size {
		return make([]string, size)
	}
	return dst[:size]
}

func ensureAnyBuffer(dst []any, size int) []any {
	if cap(dst) < size {
		return make([]any, size)
	}
	return dst[:size]
}

func trimMatch(s string) string {
	if len(s) == 0 {
		return s
	}

	if !isASCIISpace(s[0]) && !isASCIISpace(s[len(s)-1]) {
		if s[0] < utf8.RuneSelf && s[len(s)-1] < utf8.RuneSelf {
			return s
		}

		first, _ := utf8.DecodeRuneInString(s)
		last, _ := utf8.DecodeLastRuneInString(s)
		if !unicode.IsSpace(first) && !unicode.IsSpace(last) {
			return s
		}
	}

	return strings.TrimSpace(s)
}

func isASCIISpace(b byte) bool {
	switch b {
	case ' ', '\t', '\n', '\r', '\f', '\v':
		return true
	default:
		return false
	}
}

// ParseInt parses raw into int64 with the exact same semantics as
// RunWithTypeInfo and GetValCastByName (strconv.ParseInt(raw, 0, 64), ignoring
// parse errors).
func ParseInt(raw string) int64 {
	v, _ := strconv.ParseInt(raw, 0, 64)
	return v
}

// ParseFloat parses raw into float64 with the exact same semantics as
// RunWithTypeInfo and GetValCastByName (strconv.ParseFloat(raw, 64), ignoring
// parse errors).
func ParseFloat(raw string) float64 {
	v, _ := strconv.ParseFloat(raw, 64)
	return v
}

// ParseBool parses raw into bool with the exact same semantics as
// RunWithTypeInfo and GetValCastByName (strconv.ParseBool(raw), ignoring parse
// errors).
func ParseBool(raw string) bool {
	v, _ := strconv.ParseBool(raw)
	return v
}

func castValue(raw string, kind ValueKind) (any, bool) {
	switch kind {
	case ValueKindInt:
		return ParseInt(raw), true
	case ValueKindFloat:
		return ParseFloat(raw), true
	case ValueKindBool:
		return ParseBool(raw), true
	case ValueKindRaw:
		return raw, true
	default:
		return nil, false
	}
}
