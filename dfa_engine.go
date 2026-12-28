package grok

import (
	"os"
	"regexp"
	"regexp/syntax"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"
)

type execRoute uint8

const (
	routeStdlibFallback execRoute = iota
	routePrefilterReject
	routeLazyDFABacktrack
)

func (r execRoute) String() string {
	switch r {
	case routeStdlibFallback:
		return "stdlib_fallback"
	case routePrefilterReject:
		return "prefilter_reject"
	case routeLazyDFABacktrack:
		return "lazy_dfa_backtrack"
	default:
		return "unknown"
	}
}

const (
	maxBacktrackBits         = 512 * 1024 * 8 // 512 KiB visited bitset cap per call
	maxBacktrackStackFrames  = 16384          // ~384 KiB hard stack cap per call -> btFallback
	maxPooledBacktrackFrames = 4096           // ~96 KiB max btStack retained in sync.Pool
	maxPooledBacktrackWords  = 8192           // 64 KiB max btVisited retained in sync.Pool
)

// Global process-wide Kill-Switch (0 = enabled, 1 = disabled -> stdlib regexp).
var dfaEngineDisabled uint32

func init() {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("GUANCE_GROK_DISABLE_DFA"))) {
	case "1", "true", "yes", "on":
		atomic.StoreUint32(&dfaEngineDisabled, 1)
	}
}

// SetDFAEngineEnabled toggles the Lazy DFA execution engine process-wide.
// When disabled (or when GUANCE_GROK_DISABLE_DFA=1/true at startup), all
// GrokRegexp calls execute directly through Go's stdlib regexp.Regexp.
func SetDFAEngineEnabled(enabled bool) {
	if enabled {
		atomic.StoreUint32(&dfaEngineDisabled, 0)
	} else {
		atomic.StoreUint32(&dfaEngineDisabled, 1)
	}
}

// DFAEngineEnabled reports whether the Lazy DFA execution engine is currently enabled.
func DFAEngineEnabled() bool {
	return atomic.LoadUint32(&dfaEngineDisabled) == 0
}

type btFrame struct {
	pc  uint32
	pos int
	arg bool
}

type btStatus uint8

const (
	btNoMatch btStatus = iota
	btMatch
	btFallback
)

// engineScratch is pooled per compiled dfaEngine via sync.Pool so concurrent goroutines
// incur zero mutex contention and zero steady-state heap allocations.
type engineScratch struct {
	caps      []int
	capsBuf   [16]int
	fwdCache  lazyDFACache
	revCache  lazyDFACache
	btVisited []uint64
	btStack   []btFrame
}

// dfaEngine orchestrates the lean 3-tier engine:
// 1) Sound SIMD literal prefilter,
// 2) Forward + Reverse Lazy DFA + Windowed Pooled Backtracker,
// 3) Hard-limit fallback to Go stdlib regexp (invalid UTF-8, DFA thrash, backtrack cap).
type dfaEngine struct {
	nfa    *byteNFA
	numCap int

	revOnce sync.Once
	rev     *revNFA

	scratchPool sync.Pool
}

func compileDFAEngine(denormalized string, numCap int) *dfaEngine {
	nfa, err := compileByteNFA(denormalized, numCap)
	if err != nil || nfa == nil {
		return nil
	}

	eng := &dfaEngine{
		nfa:    nfa,
		numCap: nfa.numCap,
	}

	eng.scratchPool.New = func() any {
		sc := &engineScratch{}
		if eng.numCap <= len(sc.capsBuf) {
			sc.caps = sc.capsBuf[:eng.numCap]
		} else {
			sc.caps = make([]int, eng.numCap)
		}
		return sc
	}

	return eng
}

func (e *dfaEngine) getScratch() *engineScratch {
	return e.scratchPool.Get().(*engineScratch)
}

func (e *dfaEngine) putScratch(sc *engineScratch) {
	if cap(sc.btStack) > maxPooledBacktrackFrames {
		sc.btStack = nil
	} else {
		sc.btStack = sc.btStack[:0]
	}
	if cap(sc.btVisited) > maxPooledBacktrackWords {
		sc.btVisited = nil
	}
	sc.fwdCache.trimIfOversized()
	sc.revCache.trimIfOversized()
	e.scratchPool.Put(sc)
}

func (e *dfaEngine) memBytes() int {
	if e == nil || e.nfa == nil {
		return 0
	}
	return e.nfa.memBytes()
}

func (e *dfaEngine) getRevNFA() *revNFA {
	e.revOnce.Do(func() {
		e.rev = buildReverseNFA(e.nfa)
	})
	return e.rev
}

func indexLiteral(s, lit string, from int) int {
	if from > len(s) {
		return -1
	}
	if len(lit) == 1 {
		idx := strings.IndexByte(s[from:], lit[0])
		if idx < 0 {
			return -1
		}
		return from + idx
	}
	idx := strings.Index(s[from:], lit)
	if idx < 0 {
		return -1
	}
	return from + idx
}

// matchString checks if the pattern matches content (boolean only, stops on first match).
// Returns (matched, fallbackReason), where fallbackReason == FallbackNone indicates
// execution completed on the Lazy DFA path without falling back to stdlib regexp.
func (e *dfaEngine) matchString(content string, fallbackRe *regexp.Regexp) (bool, FallbackReason) {
	nfa := e.nfa
	if req := nfa.requiredLiteral; len(req) > 0 {
		if indexLiteral(content, req, 0) < 0 {
			return false, FallbackNone
		}
	}

	startPos := 0
	if pref := nfa.literalPrefix; len(pref) > 0 {
		if nfa.isAnchoredStart {
			if !strings.HasPrefix(content, pref) {
				return false, FallbackNone
			}
		} else {
			pos := indexLiteral(content, pref, 0)
			if pos < 0 {
				return false, FallbackNone
			}
			startPos = pos
		}
	}

	sc := e.getScratch()
	_, _, fst := sc.fwdCache.searchForward(nfa, content, startPos, nfa.isAnchoredStart, true)
	e.putScratch(sc)
	if fst == dfaFallbackThrash {
		return fallbackRe.MatchString(content), FallbackDFAThrash
	}
	if fst == dfaFallbackUTF8 {
		return fallbackRe.MatchString(content), FallbackInvalidUTF8
	}
	return fst == dfaMatch, FallbackNone
}

// findSubmatchInto fills sc.caps[0:e.numCap] on match.
// Returns (matched, fallbackReason, route), where fallbackReason == FallbackNone
// means execution completed on the Lazy DFA path without needing stdlib fallback.
func (e *dfaEngine) findSubmatchInto(sc *engineScratch, content string) (bool, FallbackReason, execRoute) {
	nfa := e.nfa

	// 1. Sound SIMD literal prefilter (required substring + optional literal prefix).
	if req := nfa.requiredLiteral; len(req) > 0 {
		if indexLiteral(content, req, 0) < 0 {
			return false, FallbackNone, routePrefilterReject
		}
	}

	startPos := 0
	if pref := nfa.literalPrefix; len(pref) > 0 {
		if nfa.isAnchoredStart {
			if !strings.HasPrefix(content, pref) {
				return false, FallbackNone, routePrefilterReject
			}
		} else {
			pos := indexLiteral(content, pref, 0)
			if pos < 0 {
				return false, FallbackNone, routePrefilterReject
			}
			startPos = pos
		}
	}

	// 2. Forward Lazy DFA locates exact Leftmost-First match end (and proves whether start == startPos).
	end, matchedOrigin, fst := sc.fwdCache.searchForward(nfa, content, startPos, nfa.isAnchoredStart, false)
	if fst == dfaFallbackThrash {
		return false, FallbackDFAThrash, routeStdlibFallback
	}
	if fst == dfaFallbackUTF8 {
		return false, FallbackInvalidUTF8, routeStdlibFallback
	}
	if fst == dfaNoMatch {
		return false, FallbackNone, routeLazyDFABacktrack
	}

	// 3. Reverse Lazy DFA locates exact match start (skipped whenever anchored or matchedOrigin == true).
	start := startPos
	if !matchedOrigin {
		rev := e.getRevNFA()
		var rst dfaStatus
		start, rst = sc.revCache.searchReverse(rev, content, end)
		if rst == dfaFallbackThrash {
			return false, FallbackDFAThrash, routeStdlibFallback
		}
		if rst == dfaFallbackUTF8 {
			return false, FallbackInvalidUTF8, routeStdlibFallback
		}
		if rst != dfaMatch {
			return false, FallbackDFAThrash, routeStdlibFallback
		}
	}

	// 4. Full-match-only patterns need no subcapture extraction.
	if e.numCap <= 2 {
		sc.caps[0] = start
		sc.caps[1] = end
		return true, FallbackNone, routeLazyDFABacktrack
	}

	// 5. Windowed Pooled Backtracker extracts exact captures strictly inside [start, end].
	if runBacktrack(nfa, sc, content, start, end, true) == btMatch {
		return true, FallbackNone, routeLazyDFABacktrack
	}
	return false, FallbackBacktrackCap, routeStdlibFallback
}

// backtrackBitsFit computes (winLen+1)*numVis <= maxBits without signed int overflow (safe on 32-bit).
func backtrackBitsFit(winLen, numVis, maxBits int) (int, bool) {
	if winLen < 0 {
		return 0, false
	}
	if numVis <= 0 {
		return 0, true
	}
	if winLen > maxBits/numVis-1 {
		return 0, false
	}
	return (winLen + 1) * numVis, true
}

// --- Windowed Pooled Bounded Backtracker ---

func emptyContextAt(input string, pos int) syntax.EmptyOp {
	op := syntax.EmptyNoWordBoundary
	var boundary byte
	if pos == 0 {
		op |= syntax.EmptyBeginText | syntax.EmptyBeginLine
	} else {
		prev := input[pos-1]
		if prev == '\n' {
			op |= syntax.EmptyBeginLine
		} else if isWordByte(prev) {
			boundary = 1
		}
	}
	if pos == len(input) {
		op |= syntax.EmptyEndText | syntax.EmptyEndLine
	} else {
		next := input[pos]
		if next == '\n' {
			op |= syntax.EmptyEndLine
		} else if isWordByte(next) {
			boundary ^= 1
		}
	}
	if boundary != 0 {
		op ^= syntax.EmptyWordBoundary | syntax.EmptyNoWordBoundary
	}
	return op
}

// runBacktrack extracts exact Leftmost-First capture slots within [start, end],
// preserving exact lookaround context against full input, using pooled scratch with zero allocs.
// When requireExactEnd is true, only matches ending at pos == end are accepted.
func runBacktrack(nfa *byteNFA, sc *engineScratch, input string, start, end int, requireExactEnd bool) btStatus {
	winLen := end - start
	numVis := nfa.numBTVis
	var visited []uint64
	ensureVisited := func() bool {
		if visited != nil || numVis <= 0 {
			return true
		}
		totalBits, ok := backtrackBitsFit(winLen, numVis, maxBacktrackBits)
		if !ok {
			return false
		}
		words := (totalBits + 63) >> 6
		if cap(sc.btVisited) < words {
			sc.btVisited = make([]uint64, words)
		} else {
			sc.btVisited = sc.btVisited[:words]
			for i := range sc.btVisited {
				sc.btVisited[i] = 0
			}
		}
		visited = sc.btVisited
		return true
	}

	insts := nfa.insts
	asciiSets := nfa.asciiSets
	invPC := nfa.invEntryPC
	numCap := nfa.numCap
	caps := sc.caps[:numCap]
	for i := 0; i < numCap; i++ {
		caps[i] = -1
	}
	caps[0] = start

	stack := sc.btStack[:0]
	pc := nfa.anchoredStart
	pos := start
	arg := false
	samePosSteps := 0
	var inst *nfaInst
	goto CheckAndLoop

NextFrame:
	if len(stack) == 0 {
		sc.btStack = stack[:0]
		return btNoMatch
	}
	{
		top := len(stack) - 1
		fr := stack[top]
		stack = stack[:top]
		pc = fr.pc
		pos = fr.pos
		arg = fr.arg
		samePosSteps = 0
		inst = &insts[pc]
		goto Skip
	}

CheckAndLoop:
	inst = &insts[pc]
CheckInst:
	if visited != nil {
		if vid := inst.visID; vid >= 0 {
			bit := uint((pos-start)*numVis + int(vid))
			w := bit >> 6
			m := uint64(1) << (bit & 63)
			if visited[w]&m != 0 {
				goto NextFrame
			}
			visited[w] |= m
		}
	} else if numVis > 0 {
		samePosSteps++
		if samePosSteps > 32 {
			if !ensureVisited() {
				sc.btStack = stack[:0]
				return btFallback
			}
			if vid := inst.visID; vid >= 0 {
				bit := uint((pos-start)*numVis + int(vid))
				visited[bit>>6] |= uint64(1) << (bit & 63)
			}
		}
	}
Skip:
	switch inst.op {
	case nfaFail:
		goto NextFrame
	case nfaFallback:
		sc.btStack = stack[:0]
		return btFallback
	case nfaNop:
		pc = inst.out
		goto CheckAndLoop
	case nfaAlt:
		if arg {
			arg = false
			pc = inst.arg
			goto CheckAndLoop
		}
		if invPC != 0 && inst.arg == invPC {
			if pos >= end {
				goto NextFrame
			}
			if b := input[pos]; b < 0x80 {
				sub := &insts[inst.out]
				if sub.op == nfaSparse && sub.asciiID != 0 {
					bm := &asciiSets[sub.asciiID]
					if bm[b>>6]&(uint64(1)<<(b&63)) == 0 {
						goto NextFrame
					}
					pos++
					samePosSteps = 0
					pc = sub.out
					goto CheckAndLoop
				}
				pc = inst.out
				inst = sub
				if inst.visID < 0 {
					goto Skip
				}
				goto CheckAndLoop
			} else if r, sz := utf8.DecodeRuneInString(input[pos:end]); r != utf8.RuneError || sz > 1 {
				// Valid multi-byte UTF-8 rune inside [pos, end]: invPC can never match here,
				// so avoid pushing dead invPC frames on CJK/UTF-8 text.
				pc = inst.out
				goto CheckAndLoop
			}
		} else if flags := inst.lo; flags != 0 || inst.hi != 0 {
			if flags&altSelfLoop != 0 && requireExactEnd && pos < end {
				safeBM := &asciiSets[inst.edgeOff]
				if visited == nil || inst.visID < 0 {
					startLoopPos := pos
					for pos < end {
						b := input[pos]
						if b >= 0x80 || safeBM[b>>6]&(uint64(1)<<(b&63)) == 0 {
							break
						}
						pos++
					}
					if pos > startLoopPos {
						samePosSteps = 0
					}
				} else {
					bit := uint((pos-start)*numVis + int(inst.visID))
					for pos < end {
						b := input[pos]
						if b >= 0x80 || safeBM[b>>6]&(uint64(1)<<(b&63)) == 0 {
							break
						}
						pos++
						bit += uint(numVis)
						w := bit >> 6
						m := uint64(1) << (bit & 63)
						if visited[w]&m != 0 {
							goto NextFrame
						}
						visited[w] |= m
					}
				}
			}
			outCan := true
			argCan := true
			if pos >= end {
				if flags&altOutNoEmpty != 0 {
					outCan = false
				}
				if flags&altArgNoEmpty != 0 {
					argCan = false
				}
			} else {
				b := input[pos]
				hiFlags := inst.hi
				if requireExactEnd || flags&altOutNoEmpty != 0 {
					if flags&altOutNoBytes != 0 {
						outCan = false
					} else if b < 0x80 {
						if flags&altOutASCII != 0 && (inst.asciiID == 0 || asciiSets[inst.asciiID][b>>6]&(uint64(1)<<(b&63)) == 0) {
							outCan = false
						}
					} else if hiFlags&altOutNoNonASCII != 0 {
						outCan = false
					}
				}
				if requireExactEnd || flags&altArgNoEmpty != 0 {
					if flags&altArgNoBytes != 0 {
						argCan = false
					} else if b < 0x80 {
						if flags&altArgASCII != 0 && (inst.edgeLen == 0 || asciiSets[inst.edgeLen][b>>6]&(uint64(1)<<(b&63)) == 0) {
							argCan = false
						}
					} else if hiFlags&altArgNoNonASCII != 0 {
						argCan = false
					}
				}
			}
			if !outCan {
				if !argCan {
					goto NextFrame
				}
				pc = inst.arg
				goto CheckAndLoop
			}
			if !argCan {
				pc = inst.out
				goto CheckAndLoop
			}
		}
		if visited == nil && numVis > 0 {
			if !ensureVisited() {
				sc.btStack = stack[:0]
				return btFallback
			}
			if vid := inst.visID; vid >= 0 {
				bit := uint((pos-start)*numVis + int(vid))
				visited[bit>>6] |= uint64(1) << (bit & 63)
			}
		}
		if len(stack) >= maxBacktrackStackFrames {
			sc.btStack = stack[:0]
			return btFallback
		}
		stack = append(stack, btFrame{pc: pc, pos: pos, arg: true})
		pc = inst.out
		goto CheckAndLoop
	case nfaCapture:
		if arg {
			caps[inst.arg] = pos
			goto NextFrame
		}
		for {
			if int(inst.arg) < numCap {
				// Only push an undo frame when an open nfaAlt exists on the stack;
				// with len(stack) == 0, no backtrack can ever unwind past this capture.
				if len(stack) > 0 {
					if len(stack) >= maxBacktrackStackFrames {
						sc.btStack = stack[:0]
						return btFallback
					}
					stack = append(stack, btFrame{pc: pc, pos: caps[inst.arg], arg: true})
				}
				caps[inst.arg] = pos
			}
			pc = inst.out
			inst = &insts[pc]
			if inst.op != nfaCapture || inst.visID >= 0 {
				if visited != nil && inst.visID < 0 {
					goto Skip
				}
				goto CheckInst
			}
		}
	case nfaEmpty:
		req := syntax.EmptyOp(inst.arg)
		if emptyContextAt(input, pos)&req != req {
			goto NextFrame
		}
		pc = inst.out
		goto CheckAndLoop
	case nfaByte:
		for {
			if pos >= end {
				goto NextFrame
			}
			b := input[pos]
			if b < inst.lo || b > inst.hi {
				goto NextFrame
			}
			pos++
			samePosSteps = 0
			pc = inst.out
			inst = &insts[pc]
			if inst.op != nfaByte {
				if inst.visID < 0 {
					goto Skip
				}
				goto CheckInst
			}
			if inst.visID >= 0 {
				goto CheckInst
			}
		}
	case nfaSparse:
		if pos >= end {
			goto NextFrame
		}
		b := input[pos]
		if b < 0x80 && inst.asciiID != 0 {
			bm := &asciiSets[inst.asciiID]
			if bm[b>>6]&(uint64(1)<<(b&63)) == 0 {
				goto NextFrame
			}
			pos++
			samePosSteps = 0
			pc = inst.out
			goto CheckAndLoop
		}
		target, ok := nfa.matchByte(inst, b)
		if !ok {
			goto NextFrame
		}
		pos++
		samePosSteps = 0
		pc = target
		goto CheckAndLoop
	case nfaMatch:
		if requireExactEnd && pos != end {
			goto NextFrame
		}
		caps[1] = pos
		sc.btStack = stack[:0]
		return btMatch
	}

	sc.btStack = stack[:0]
	return btNoMatch
}

// findSubmatchIndexWithRoute is an internal helper for differential parity testing
// and route attribution reporting.
func (g *GrokRegexp) findSubmatchIndexWithRoute(content string) ([]int, execRoute) {
	if g == nil || g.re == nil {
		return nil, routeStdlibFallback
	}
	if eng, _ := g.activeEngine(); eng != nil {
		sc := eng.getScratch()
		matched, fb, route := eng.findSubmatchInto(sc, content)
		if fb == FallbackNone {
			if !matched {
				eng.putScratch(sc)
				return nil, route
			}
			out := make([]int, eng.numCap)
			copy(out, sc.caps[:eng.numCap])
			eng.putScratch(sc)
			return out, route
		}
		eng.putScratch(sc)
	}
	return g.re.FindStringSubmatchIndex(content), routeStdlibFallback
}
