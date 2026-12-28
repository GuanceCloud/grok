// Package grok parses grok patterns in Go using the standard library regexp engine.
package grok

import (
	"errors"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

// SubMatchName maps named capture fields to their regexp submatch indexes.
type SubMatchName struct {
	name []string

	subexpIndex []int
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
)

func (p RunPath) String() string {
	switch p {
	case RunPathRegexp:
		return "regexp"
	case RunPathFastPath:
		return "fast_path"
	case RunPathFallback:
		return "fallback"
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

type stringBuffer struct {
	Values []string
}

type anyBuffer struct {
	Values []any
}

type stringBufferPool struct {
	size int
	pool sync.Pool
}

type anyBufferPool struct {
	size int
	pool sync.Pool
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

func (g *GrokRegexp) newStringBufferPool() *stringBufferPool {
	return newStringBufferPool(g.matchCount())
}

func (g *GrokRegexp) newAnyBufferPool() *anyBufferPool {
	return newAnyBufferPool(g.matchCount())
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

func (g *GrokRegexp) activeEngine() *dfaEngine {
	if g == nil || g.engine == nil || !DFAEngineEnabled() {
		return nil
	}
	return g.engine
}

func (g *GrokRegexp) matchStringOnly(content string) bool {
	if eng := g.activeEngine(); eng != nil {
		return eng.matchString(content, g.re)
	}
	return g.re.MatchString(content)
}

func (g *GrokRegexp) runToWithMeta(content string, trimSpace bool, dst []string, meta *RunMeta) ([]string, error) {
	g.initRunMeta(meta)
	if g == nil || g.re == nil {
		return nil, ErrNotCompiled
	}

	if len(g.subMatchNames.name) == 0 {
		if !g.matchStringOnly(content) {
			return nil, ErrMismatch
		}
		return ensureStringBuffer(dst, 0), nil
	}

	if eng := g.activeEngine(); eng != nil {
		sc := eng.getScratch()
		matched, fallback, _ := eng.findSubmatchInto(sc, content)
		if !fallback {
			if !matched {
				eng.putScratch(sc)
				return nil, ErrMismatch
			}
			caps := sc.caps
			if g.subMatchNames.subexpCount*2 != len(caps) {
				eng.putScratch(sc)
				return nil, ErrMismatch
			}
			result := ensureStringBuffer(dst, len(g.subMatchNames.name))
			for i := range g.subMatchNames.name {
				result[i] = extractMatch(content, caps, g.subMatchNames.subexpIndex[i], trimSpace)
			}
			eng.putScratch(sc)
			return result, nil
		}
		eng.putScratch(sc)
	}

	match, err := g.matchIndexes(content)
	if err != nil {
		return nil, err
	}

	result := ensureStringBuffer(dst, len(g.subMatchNames.name))

	for i := range g.subMatchNames.name {
		result[i] = extractMatch(content, match, g.subMatchNames.subexpIndex[i], trimSpace)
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
		if !g.matchStringOnly(content) {
			return nil, ErrMismatch
		}
		return ensureAnyBuffer(dst, 0), nil
	}

	if eng := g.activeEngine(); eng != nil {
		sc := eng.getScratch()
		matched, fallback, _ := eng.findSubmatchInto(sc, content)
		if !fallback {
			if !matched {
				eng.putScratch(sc)
				return nil, ErrMismatch
			}
			caps := sc.caps
			if g.subMatchNames.subexpCount*2 != len(caps) {
				eng.putScratch(sc)
				return nil, ErrMismatch
			}
			castDst := ensureAnyBuffer(dst, len(g.subMatchNames.name))
			for i := range g.subMatchNames.name {
				raw := extractMatch(content, caps, g.subMatchNames.subexpIndex[i], trimSpace)
				castDst[i], _ = castValue(raw, g.valueKinds[i])
			}
			eng.putScratch(sc)
			return castDst, nil
		}
		eng.putScratch(sc)
	}

	match, err := g.matchIndexes(content)
	if err != nil {
		return nil, err
	}

	castDst := ensureAnyBuffer(dst, len(g.subMatchNames.name))

	for i := range g.subMatchNames.name {
		raw := extractMatch(content, match, g.subMatchNames.subexpIndex[i], trimSpace)
		castDst[i], _ = castValue(raw, g.valueKinds[i])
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
		if !g.matchStringOnly(content) {
			return ErrMismatch
		}
		return nil
	}

	if eng := g.activeEngine(); eng != nil {
		sc := eng.getScratch()
		matched, fallback, _ := eng.findSubmatchInto(sc, content)
		if !fallback {
			if !matched {
				eng.putScratch(sc)
				return ErrMismatch
			}
			defer eng.putScratch(sc)
			caps := sc.caps
			if g.subMatchNames.subexpCount*2 != len(caps) {
				return ErrMismatch
			}
			for i, name := range g.subMatchNames.name {
				raw := extractMatch(content, caps, g.subMatchNames.subexpIndex[i], trimSpace)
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
		eng.putScratch(sc)
	}

	match, err := g.matchIndexes(content)
	if err != nil {
		return err
	}

	for i, name := range g.subMatchNames.name {
		raw := extractMatch(content, match, g.subMatchNames.subexpIndex[i], trimSpace)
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

// DisableFastPath is a deprecated no-op retained for API compatibility.
// GrokRegexp always executes via Go's standard regexp engine.
func (g *GrokRegexp) DisableFastPath() {}

// FastPathDisabled is deprecated and retained for API compatibility.
// It always returns true because GrokRegexp always uses Go's standard regexp engine.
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

func newStringBufferPool(size int) *stringBufferPool {
	p := &stringBufferPool{size: size}
	p.pool.New = func() any {
		return &stringBuffer{Values: make([]string, 0, size)}
	}
	return p
}

func (p *stringBufferPool) get() *stringBuffer {
	return p.pool.Get().(*stringBuffer)
}

func (p *stringBufferPool) run(g *GrokRegexp, content string, trimSpace bool) (*stringBuffer, error) {
	buf := p.get()
	ret, err := g.runTo(content, trimSpace, buf.Values)
	if err != nil {
		p.put(buf)
		return nil, err
	}

	buf.Values = ret
	return buf, nil
}

func (p *stringBufferPool) put(buf *stringBuffer) {
	if buf == nil {
		return
	}

	buf.Values = clearStringBuffer(buf.Values, p.size)[:0]
	p.pool.Put(buf)
}

func newAnyBufferPool(size int) *anyBufferPool {
	p := &anyBufferPool{size: size}
	p.pool.New = func() any {
		return &anyBuffer{Values: make([]any, 0, size)}
	}
	return p
}

func (p *anyBufferPool) get() *anyBuffer {
	return p.pool.Get().(*anyBuffer)
}

func (p *anyBufferPool) run(g *GrokRegexp, content string, trimSpace bool) (*anyBuffer, error) {
	buf := p.get()
	ret, err := g.runWithTypeInfoTo(content, trimSpace, buf.Values)
	if err != nil {
		p.put(buf)
		return nil, err
	}

	buf.Values = ret
	return buf, nil
}

func (p *anyBufferPool) put(buf *anyBuffer) {
	if buf == nil {
		return
	}

	buf.Values = clearAnyBuffer(buf.Values, p.size)[:0]
	p.pool.Put(buf)
}

func clearStringBuffer(dst []string, size int) []string {
	if cap(dst) < size {
		return make([]string, size)
	}

	dst = dst[:size]
	for i := range dst {
		dst[i] = ""
	}
	return dst
}

func clearAnyBuffer(dst []any, size int) []any {
	if cap(dst) < size {
		return make([]any, size)
	}

	dst = dst[:size]
	for i := range dst {
		dst[i] = nil
	}
	return dst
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
