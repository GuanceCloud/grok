package grok

import (
	"regexp/syntax"
	"sort"
	"unicode"
	"unicode/utf8"
)

type nfaOp uint8

const (
	nfaFail nfaOp = iota
	nfaMatch
	nfaFallback
	nfaNop
	nfaAlt
	nfaCapture
	nfaEmpty
	nfaByte
	nfaSparse
)

// Per-branch static pruning flags stored in nfaInst.lo for nfaAlt instructions.
// All bits represent sound proven properties (0 = unanalyzed / no pruning).
const (
	altOutNoEmpty uint8 = 1 << 0 // out cannot reach nfaMatch or nfaFallback consuming 0 bytes
	altOutNoBytes uint8 = 1 << 1 // out cannot consume any byte (nor reach nfaFallback in 0 bytes)
	altOutASCII   uint8 = 1 << 2 // out ASCII first-byte superset is asciiSets[inst.asciiID] (0 = empty)
	altArgNoEmpty uint8 = 1 << 3 // arg cannot reach nfaMatch or nfaFallback consuming 0 bytes
	altArgNoBytes uint8 = 1 << 4 // arg cannot consume any byte (nor reach nfaFallback in 0 bytes)
	altArgASCII   uint8 = 1 << 5 // arg ASCII first-byte superset is asciiSets[inst.edgeLen] (0 = empty)
	altSelfLoop   uint8 = 1 << 6 // 1-byte ASCII self-loop back to pc; safe non-ambiguous bitmap is asciiSets[inst.edgeOff]
)

// Additional per-branch non-ASCII pruning flags stored in nfaInst.hi for nfaAlt instructions.
const (
	altOutNoNonASCII uint8 = 1 << 0 // out cannot start with any byte >= 0x80 (nor epsilon-reach nfaFallback)
	altArgNoNonASCII uint8 = 1 << 1 // arg cannot start with any byte >= 0x80 (nor epsilon-reach nfaFallback)
)

type byteRangeEdge struct {
	lo  uint8
	hi  uint8
	out uint32
}

type nfaInst struct {
	op      nfaOp
	lo      uint8  // lower byte for nfaByte; alt* pruning flags for nfaAlt
	hi      uint8  // upper byte for nfaByte
	out     uint32 // target for nfaByte/nfaAlt/nfaCapture/nfaEmpty/nfaNop, or ASCII target for nfaSparse when asciiID != 0
	arg     uint32
	edgeOff uint32 // into byteNFA.edges for nfaSparse
	edgeLen uint16 // edge count for nfaSparse; arg ASCII first-set ID for nfaAlt when altArgASCII is set
	asciiID uint16 // 1-based index into byteNFA.asciiSets for nfaSparse, or out ASCII first-set ID for nfaAlt when altOutASCII is set
	visID   int32  // backtracker visited ID (>= 0 iff distinct in-degree >= 2; -1 otherwise)
}

// byteNFA is a UTF-8 byte-level Thompson NFA compiled from Go's syntax.Prog.
type byteNFA struct {
	insts           []nfaInst
	edges           []byteRangeEdge
	asciiSets       [][2]uint64 // 1-indexed 128-bit ASCII bitmaps for nfaSparse instructions
	anchoredStart   uint32
	unanchoredStart uint32
	unanchoredLoop  uint32 // (?s:.) -> unanchoredStart (used to split origin vs later-start threads)
	matchPC         uint32
	fallbackPC      uint32
	invEntryPC      uint32 // entry to shared invalid-UTF-8 detector (0 if unused)
	numCap          int

	// Byte equivalence classes partitioning [0..255] plus eoiClass.
	byteClasses [256]uint8
	numClasses  int // number of byte classes (1..256)
	eoiClass    int // == numClasses
	stride      int // power of 2 >= numClasses+1
	strideShift uint
	classRep    []uint8 // representative byte for each byte class
	classIsWord []bool  // true iff byte class consists of ASCII word chars [0-9A-Za-z_]
	nlClass     uint8   // byte class containing '\n'
	hasNLClass  bool    // true iff '\n' was separated into its own class

	// Lookaround usage flags (from user pattern, excluding internal invalid-UTF-8 EOI check).
	hasBeginText    bool
	hasBeginLine    bool
	hasEndText      bool
	hasEndLine      bool
	hasWordBoundary bool

	// Static AST properties for prefiltering and anchoring.
	isAnchoredStart bool
	literalPrefix   string
	requiredLiteral string
	canPrefixRejump bool

	// Backtracker visited-state compression count (nodes with distinct in-degree >= 2).
	numBTVis int
}

// revNFA is the reversed anchored byteNFA used by the Reverse Lazy DFA.
type revNFA struct {
	nfa       *byteNFA
	startPC   uint32
	matchPC   uint32
	epsOff    []uint32 // CSR offsets into epsOut
	epsOut    []uint32
	emptyOff  []uint32 // CSR offsets into emptyEdges
	emptyEdge []revEmptyEdge
	byteOff   []uint32 // CSR offsets into byteEdges
	byteEdge  []byteRangeEdge
}

type revEmptyEdge struct {
	mask syntax.EmptyOp
	out  uint32
}

type runeInterval struct {
	lo rune
	hi rune
}

type utf8ByteSeq struct {
	n  uint8
	lo [4]uint8
	hi [4]uint8
}

type trieKey struct {
	hash uint64
	off  uint32
	len  uint16
}

// memBytes estimates the static heap footprint of the compiled byteNFA tables.
func (n *byteNFA) memBytes() int {
	if n == nil {
		return 0
	}
	return cap(n.insts)*24 + cap(n.edges)*8 + cap(n.asciiSets)*16 +
		cap(n.classRep) + cap(n.classIsWord) + len(n.literalPrefix) + len(n.requiredLiteral)
}

const maxByteNFAInsts = 16384

// compileByteNFA parses and compiles denormalized using Go's regexp/syntax.Perl
// into a UTF-8 byte-level Thompson NFA with minimal byte equivalence classes.
func compileByteNFA(denormalized string, numCap int) (*byteNFA, error) {
	rawRe, err := syntax.Parse(denormalized, syntax.Perl)
	if err != nil {
		return nil, err
	}
	re := rawRe.Simplify()
	prog, err := syntax.Compile(re)
	if err != nil {
		return nil, err
	}
	return compileByteNFAFromParsed(re, prog, numCap), nil
}

func compileByteNFAFromParsed(re *syntax.Regexp, prog *syntax.Prog, numCap int) *byteNFA {
	if len(prog.Inst) == 0 || len(prog.Inst) > maxByteNFAInsts {
		return nil
	}
	if prog.NumCap > numCap {
		numCap = prog.NumCap
	}

	prefix, reqLit := extractLiterals(re)
	b := &nfaBuilder{
		nfa: &byteNFA{
			insts:           make([]nfaInst, len(prog.Inst), len(prog.Inst)+32),
			anchoredStart:   uint32(prog.Start),
			numCap:          numCap,
			isAnchoredStart: newASTAnalyzer().isAnchoredStart(re),
			literalPrefix:   prefix,
			requiredLiteral: reqLit,
		},
		trieDedup: make(map[uint64][]trieKey),
	}

	// Find matchPC and compile each syntax.Inst into slot i.
	matchPC := ^uint32(0)
	for i := range prog.Inst {
		inst := &prog.Inst[i]
		switch inst.Op {
		case syntax.InstFail:
			b.nfa.insts[i] = nfaInst{op: nfaFail}
		case syntax.InstMatch:
			b.nfa.insts[i] = nfaInst{op: nfaMatch}
			matchPC = uint32(i)
		case syntax.InstNop:
			b.nfa.insts[i] = nfaInst{op: nfaNop, out: inst.Out}
		case syntax.InstAlt, syntax.InstAltMatch:
			b.nfa.insts[i] = nfaInst{op: nfaAlt, out: inst.Out, arg: inst.Arg}
		case syntax.InstCapture:
			b.nfa.insts[i] = nfaInst{op: nfaCapture, out: inst.Out, arg: inst.Arg}
		case syntax.InstEmptyWidth:
			mask := syntax.EmptyOp(inst.Arg)
			b.recordEmptyOp(mask)
			b.nfa.insts[i] = nfaInst{op: nfaEmpty, out: inst.Out, arg: inst.Arg}
		case syntax.InstRune1:
			b.compileRuneInst(uint32(i), inst, false)
		case syntax.InstRune:
			b.compileRuneInst(uint32(i), inst, true)
		case syntax.InstRuneAny:
			b.compileRuneRanges(uint32(i), []runeInterval{{0, unicode.MaxRune}}, true, inst.Out)
		case syntax.InstRuneAnyNotNL:
			b.compileRuneRanges(uint32(i), []runeInterval{{0, '\n' - 1}, {'\n' + 1, unicode.MaxRune}}, true, inst.Out)
		default:
			return nil
		}
		if len(b.nfa.insts) > maxByteNFAInsts {
			return nil
		}
	}

	if matchPC == ^uint32(0) {
		// Pattern can never match (e.g. OpNoMatch).
		b.nfa.matchPC = b.addInst(nfaInst{op: nfaMatch})
	} else {
		b.nfa.matchPC = matchPC
	}

	// Build unanchored UTF-8 codepoint prefix (?s:.)*? if not strictly anchored at start.
	if b.nfa.isAnchoredStart {
		b.nfa.unanchoredStart = b.nfa.anchoredStart
		b.nfa.unanchoredLoop = b.nfa.anchoredStart
	} else {
		unanch := b.addInst(nfaInst{op: nfaNop})
		anyChar := b.addInst(nfaInst{op: nfaNop})
		b.compileRuneRanges(anyChar, []runeInterval{{0, unicode.MaxRune}}, true, unanch)
		b.nfa.insts[unanch] = nfaInst{
			op:  nfaAlt,
			out: b.nfa.anchoredStart,
			arg: anyChar,
		}
		b.nfa.unanchoredStart = unanch
		b.nfa.unanchoredLoop = anyChar
	}

	if len(b.nfa.insts) > maxByteNFAInsts {
		return nil
	}

	// Short-circuit pure nfaNop chains so execution and closures skip them.
	b.collapseNops()

	// Forward DFA canonical idle-state mandatory literal-prefix re-jump eligibility:
	// strictly unanchored, >= 2-byte exact UTF-8 literal prefix, and no lookbehind
	// empty-width assertions so the canonical idle state is context-independent.
	b.nfa.canPrefixRejump = !b.nfa.isAnchoredStart &&
		len(b.nfa.literalPrefix) >= 2 &&
		!b.nfa.hasBeginText &&
		!b.nfa.hasBeginLine &&
		!b.nfa.hasWordBoundary

	// Build 128-bit ASCII fast-path bitmaps for nfaSparse instructions
	// and sound per-nfaAlt first-byte / empty pruning metadata for runBacktrack.
	asciiDedup := b.nfa.buildASCIISets()

	// Partition [0..255] into minimal byte equivalence classes.
	b.nfa.computeByteClasses()

	// Compute backtracker visited IDs and per-nfaAlt first-byte pruning metadata.
	reachable := b.nfa.anchoredReachable()
	b.nfa.computeBTVisIDs(reachable)
	b.nfa.buildAltFirstSets(reachable, asciiDedup)

	return b.nfa
}

type nfaBuilder struct {
	nfa        *byteNFA
	hasInvUTF8 bool
	trieDedup  map[uint64][]trieKey
	seqBuf     []utf8ByteSeq
}

func (b *nfaBuilder) addInst(inst nfaInst) uint32 {
	id := uint32(len(b.nfa.insts))
	b.nfa.insts = append(b.nfa.insts, inst)
	return id
}

func (b *nfaBuilder) recordEmptyOp(mask syntax.EmptyOp) {
	if mask&syntax.EmptyBeginText != 0 {
		b.nfa.hasBeginText = true
	}
	if mask&syntax.EmptyBeginLine != 0 {
		b.nfa.hasBeginLine = true
	}
	if mask&syntax.EmptyEndText != 0 {
		b.nfa.hasEndText = true
	}
	if mask&syntax.EmptyEndLine != 0 {
		b.nfa.hasEndLine = true
	}
	if mask&(syntax.EmptyWordBoundary|syntax.EmptyNoWordBoundary) != 0 {
		b.nfa.hasWordBoundary = true
	}
}

// ensureInvalidUTF8 builds the shared 8-state invalid-UTF-8 detector once on demand.
// Any invalid UTF-8 lead byte, illegal continuation byte, surrogate sequence, overlong
// encoding, >U+10FFFF encoding, or truncated multi-byte sequence at EOI reaches fallbackPC.
func (b *nfaBuilder) ensureInvalidUTF8() uint32 {
	if b.hasInvUTF8 {
		return b.nfa.invEntryPC
	}
	b.hasInvUTF8 = true

	fb := b.addInst(nfaInst{op: nfaFallback})
	b.nfa.fallbackPC = fb
	eoiFB := b.addInst(nfaInst{op: nfaEmpty, arg: uint32(syntax.EmptyEndText), out: fb})

	// Helper: creates a state that triggers fallback on EOI or on bytes outside [goodLo, goodHi].
	// If hasGoodOut is true, bytes in [goodLo, goodHi] advance to goodOut; otherwise they die (valid UTF-8 ended).
	makeTail := func(goodLo, goodHi uint8, goodOut uint32, hasGoodOut bool) uint32 {
		var edges []byteRangeEdge
		if goodLo > 0 {
			edges = append(edges, byteRangeEdge{lo: 0x00, hi: goodLo - 1, out: fb})
		}
		if hasGoodOut {
			edges = append(edges, byteRangeEdge{lo: goodLo, hi: goodHi, out: goodOut})
		}
		if goodHi < 0xFF {
			edges = append(edges, byteRangeEdge{lo: goodHi + 1, hi: 0xFF, out: fb})
		}
		sp := b.addSparse(edges)
		return b.addInst(nfaInst{op: nfaAlt, out: sp, arg: eoiFB})
	}

	invTail1 := makeTail(0x80, 0xBF, 0, false)
	invTail2 := makeTail(0x80, 0xBF, invTail1, true)
	invTail3 := makeTail(0x80, 0xBF, invTail2, true)
	invE0 := makeTail(0xA0, 0xBF, invTail1, true)
	invED := makeTail(0x80, 0x9F, invTail1, true)
	invF0 := makeTail(0x90, 0xBF, invTail2, true)
	invF4 := makeTail(0x80, 0x8F, invTail2, true)

	// inv0: ASCII 0x00..0x7F is always valid (no edge -> zero overhead on ASCII!).
	inv0 := b.addSparse([]byteRangeEdge{
		{lo: 0x80, hi: 0xC1, out: fb},
		{lo: 0xC2, hi: 0xDF, out: invTail1},
		{lo: 0xE0, hi: 0xE0, out: invE0},
		{lo: 0xE1, hi: 0xEC, out: invTail2},
		{lo: 0xED, hi: 0xED, out: invED},
		{lo: 0xEE, hi: 0xEF, out: invTail2},
		{lo: 0xF0, hi: 0xF0, out: invF0},
		{lo: 0xF1, hi: 0xF3, out: invTail3},
		{lo: 0xF4, hi: 0xF4, out: invF4},
		{lo: 0xF5, hi: 0xFF, out: fb},
	})
	b.nfa.invEntryPC = inv0
	return inv0
}

func (b *nfaBuilder) addSparse(edges []byteRangeEdge) uint32 {
	if len(edges) == 0 {
		return b.addInst(nfaInst{op: nfaFail})
	}
	if len(edges) == 1 {
		return b.addInst(nfaInst{op: nfaByte, lo: edges[0].lo, hi: edges[0].hi, out: edges[0].out})
	}
	off := uint32(len(b.nfa.edges))
	b.nfa.edges = append(b.nfa.edges, edges...)
	return b.addInst(nfaInst{op: nfaSparse, edgeOff: off, edgeLen: uint16(len(edges))})
}

func (b *nfaBuilder) compileRuneInst(slot uint32, inst *syntax.Inst, allowFold bool) {
	runes := inst.Rune
	if len(runes) == 0 {
		b.nfa.insts[slot] = nfaInst{op: nfaFail}
		return
	}

	var intervals []runeInterval
	if len(runes) == 1 {
		r0 := runes[0]
		intervals = append(intervals, runeInterval{r0, r0})
		if allowFold && syntax.Flags(inst.Arg)&syntax.FoldCase != 0 {
			for r1 := unicode.SimpleFold(r0); r1 != r0; r1 = unicode.SimpleFold(r1) {
				intervals = append(intervals, runeInterval{r1, r1})
			}
			sort.Slice(intervals, func(i, j int) bool { return intervals[i].lo < intervals[j].lo })
			intervals = mergeRuneIntervals(intervals)
		}
	} else {
		intervals = make([]runeInterval, 0, len(runes)/2)
		for j := 0; j+1 < len(runes); j += 2 {
			intervals = append(intervals, runeInterval{runes[j], runes[j+1]})
		}
	}

	matchesRuneErr := false
	for _, iv := range intervals {
		if iv.lo <= utf8.RuneError && utf8.RuneError <= iv.hi {
			matchesRuneErr = true
			break
		}
	}
	b.compileRuneRanges(slot, intervals, matchesRuneErr, inst.Out)
}

func mergeRuneIntervals(in []runeInterval) []runeInterval {
	if len(in) <= 1 {
		return in
	}
	out := in[:1]
	for _, iv := range in[1:] {
		last := &out[len(out)-1]
		if iv.lo <= last.hi+1 {
			if iv.hi > last.hi {
				last.hi = iv.hi
			}
		} else {
			out = append(out, iv)
		}
	}
	return out
}

func (b *nfaBuilder) compileRuneRanges(slot uint32, intervals []runeInterval, matchesRuneErr bool, target uint32) {
	b.seqBuf = b.seqBuf[:0]
	for _, iv := range intervals {
		appendUTF8ByteSeqs(iv.lo, iv.hi, &b.seqBuf)
	}

	if len(b.seqBuf) == 0 {
		if matchesRuneErr {
			inv := b.ensureInvalidUTF8()
			b.nfa.insts[slot] = nfaInst{op: nfaNop, out: inv}
		} else {
			b.nfa.insts[slot] = nfaInst{op: nfaFail}
		}
		return
	}

	edges := b.buildTrieEdges(b.seqBuf, 0, target)
	if !matchesRuneErr {
		b.writeEdgesToSlot(slot, edges)
		return
	}

	validPC := b.internTrieNode(edges)
	inv := b.ensureInvalidUTF8()
	b.nfa.insts[slot] = nfaInst{op: nfaAlt, out: validPC, arg: inv}
}

func (b *nfaBuilder) writeEdgesToSlot(slot uint32, edges []byteRangeEdge) {
	if len(edges) == 0 {
		b.nfa.insts[slot] = nfaInst{op: nfaFail}
		return
	}
	if len(edges) == 1 {
		b.nfa.insts[slot] = nfaInst{op: nfaByte, lo: edges[0].lo, hi: edges[0].hi, out: edges[0].out}
		return
	}
	off := uint32(len(b.nfa.edges))
	b.nfa.edges = append(b.nfa.edges, edges...)
	b.nfa.insts[slot] = nfaInst{op: nfaSparse, edgeOff: off, edgeLen: uint16(len(edges))}
}

// buildTrieEdges turns lexicographically ordered UTF-8 byte sequences into disjoint
// byteRangeEdges at depth d, sharing identical suffix subtrees via internTrieNode.
func (b *nfaBuilder) buildTrieEdges(seqs []utf8ByteSeq, depth uint8, target uint32) []byteRangeEdge {
	var edges []byteRangeEdge
	i := 0
	for i < len(seqs) {
		lo := seqs[i].lo[depth]
		hi := seqs[i].hi[depth]
		j := i + 1
		if depth+1 < seqs[i].n {
			for j < len(seqs) && seqs[j].n > depth+1 && seqs[j].lo[depth] == lo && seqs[j].hi[depth] == hi {
				j++
			}
			childEdges := b.buildTrieEdges(seqs[i:j], depth+1, target)
			childPC := b.internTrieNode(childEdges)
			edges = appendMergedEdge(edges, byteRangeEdge{lo: lo, hi: hi, out: childPC})
		} else {
			edges = appendMergedEdge(edges, byteRangeEdge{lo: lo, hi: hi, out: target})
		}
		i = j
	}
	return edges
}

func appendMergedEdge(edges []byteRangeEdge, e byteRangeEdge) []byteRangeEdge {
	if n := len(edges); n > 0 {
		prev := &edges[n-1]
		if prev.out == e.out && uint16(prev.hi)+1 == uint16(e.lo) {
			prev.hi = e.hi
			return edges
		}
	}
	return append(edges, e)
}

func (b *nfaBuilder) internTrieNode(edges []byteRangeEdge) uint32 {
	var h uint64 = 14695981039346656037
	for _, e := range edges {
		h ^= uint64(e.lo) | (uint64(e.hi) << 8) | (uint64(e.out) << 16)
		h *= 1099511628211
	}
	for _, k := range b.trieDedup[h] {
		if int(k.len) != len(edges) {
			continue
		}
		inst := &b.nfa.insts[k.off]
		if len(edges) == 1 {
			if inst.op == nfaByte && inst.lo == edges[0].lo && inst.hi == edges[0].hi && inst.out == edges[0].out {
				return k.off
			}
			continue
		}
		if inst.op == nfaSparse && int(inst.edgeLen) == len(edges) {
			existing := b.nfa.edges[inst.edgeOff : inst.edgeOff+uint32(inst.edgeLen)]
			same := true
			for idx := range edges {
				if existing[idx] != edges[idx] {
					same = false
					break
				}
			}
			if same {
				return k.off
			}
		}
	}
	pc := b.addSparse(edges)
	b.trieDedup[h] = append(b.trieDedup[h], trieKey{hash: h, off: pc, len: uint16(len(edges))})
	return pc
}

// appendUTF8ByteSeqs splits [lo, hi] (clipping out UTF-16 surrogates 0xD800..0xDFFF)
// into minimal disjoint Cartesian UTF-8 byte-range tuples in sorted order.
func appendUTF8ByteSeqs(lo, hi rune, out *[]utf8ByteSeq) {
	if lo < 0 {
		lo = 0
	}
	if hi > unicode.MaxRune {
		hi = unicode.MaxRune
	}
	if lo > hi {
		return
	}
	// Clip out surrogates 0xD800..0xDFFF.
	if lo <= 0xD7FF && hi >= 0xE000 {
		appendUTF8ScalarRange(lo, 0xD7FF, out)
		appendUTF8ScalarRange(0xE000, hi, out)
		return
	}
	if lo <= 0xD7FF && hi >= 0xD800 {
		hi = 0xD7FF
	} else if lo <= 0xDFFF && hi >= 0xE000 {
		lo = 0xE000
	} else if lo >= 0xD800 && hi <= 0xDFFF {
		return
	}
	appendUTF8ScalarRange(lo, hi, out)
}

var utf8LenBounds = [4][2]rune{
	{0x0000, 0x007F},
	{0x0080, 0x07FF},
	{0x0800, 0xFFFF},
	{0x10000, 0x10FFFF},
}

func appendUTF8ScalarRange(lo, hi rune, out *[]utf8ByteSeq) {
	for _, bound := range utf8LenBounds {
		a := lo
		if a < bound[0] {
			a = bound[0]
		}
		z := hi
		if z > bound[1] {
			z = bound[1]
		}
		if a <= z {
			splitSameLenUTF8(a, z, out)
		}
	}
}

func splitSameLenUTF8(start, end rune, out *[]utf8ByteSeq) {
	var sb, eb [4]byte
	n := utf8.EncodeRune(sb[:], start)
	_ = utf8.EncodeRune(eb[:], end)

	if n == 1 {
		var seq utf8ByteSeq
		seq.n = 1
		seq.lo[0] = sb[0]
		seq.hi[0] = eb[0]
		*out = append(*out, seq)
		return
	}

	// Check if [start, end] is already a single Cartesian product of byte ranges.
	diff := 0
	for diff < n && sb[diff] == eb[diff] {
		diff++
	}
	cartesian := true
	for j := diff + 1; j < n; j++ {
		if sb[j] != 0x80 || eb[j] != 0xBF {
			cartesian = false
			break
		}
	}
	if cartesian {
		var seq utf8ByteSeq
		seq.n = uint8(n)
		for j := 0; j < n; j++ {
			seq.lo[j] = sb[j]
			seq.hi[j] = eb[j]
		}
		*out = append(*out, seq)
		return
	}

	// Split at the smallest 6-bit alignment boundary that strictly divides [start, end].
	for k := 1; k < n; k++ {
		align := rune((1 << uint(6*k)) - 1)
		if start&align != 0 {
			split := start | align
			if split < end {
				splitSameLenUTF8(start, split, out)
				splitSameLenUTF8(split+1, end, out)
				return
			}
		}
		if end&align != align {
			split := (end & ^align) - 1
			if split >= start {
				splitSameLenUTF8(start, split, out)
				splitSameLenUTF8(split+1, end, out)
				return
			}
		}
	}
}

func (b *nfaBuilder) collapseNops() {
	insts := b.nfa.insts
	resolve := func(pc uint32) uint32 {
		// Guard against pathological self-loop nop cycles.
		steps := 0
		for insts[pc].op == nfaNop && steps < 64 {
			if insts[pc].out == pc {
				break
			}
			pc = insts[pc].out
			steps++
		}
		return pc
	}
	b.nfa.anchoredStart = resolve(b.nfa.anchoredStart)
	b.nfa.unanchoredStart = resolve(b.nfa.unanchoredStart)
	b.nfa.unanchoredLoop = resolve(b.nfa.unanchoredLoop)
	for i := range insts {
		switch insts[i].op {
		case nfaAlt:
			insts[i].out = resolve(insts[i].out)
			insts[i].arg = resolve(insts[i].arg)
		case nfaCapture, nfaEmpty, nfaByte, nfaNop:
			insts[i].out = resolve(insts[i].out)
		}
	}
	for i := range b.nfa.edges {
		b.nfa.edges[i].out = resolve(b.nfa.edges[i].out)
	}
}

func (n *byteNFA) buildASCIISets() map[[2]uint64]uint16 {
	n.asciiSets = [][2]uint64{{}} // index 0 unused
	dedup := make(map[[2]uint64]uint16, 16)

	for i := range n.insts {
		inst := &n.insts[i]
		if inst.op != nfaSparse || inst.edgeLen == 0 {
			continue
		}
		edges := n.edges[inst.edgeOff : inst.edgeOff+uint32(inst.edgeLen)]
		var bm [2]uint64
		hasASCII := false
		uniform := true
		var target uint32
		for _, e := range edges {
			if e.lo >= 0x80 {
				break
			}
			if e.hi >= 0x80 {
				uniform = false
				break
			}
			if !hasASCII {
				hasASCII = true
				target = e.out
			} else if e.out != target {
				uniform = false
				break
			}
			for b := int(e.lo); b <= int(e.hi); b++ {
				bm[b>>6] |= uint64(1) << uint(b&63)
			}
		}
		if !hasASCII || !uniform {
			continue
		}
		id, ok := dedup[bm]
		if !ok {
			if len(n.asciiSets) >= 65535 {
				continue
			}
			id = uint16(len(n.asciiSets))
			n.asciiSets = append(n.asciiSets, bm)
			dedup[bm] = id
		}
		inst.asciiID = id
		inst.out = target
	}
	return dedup
}

// buildAltFirstSets computes sound per-branch emptiness and ASCII first-byte supersets
// for reachable nfaAlt instructions so runBacktrack skips provably dead branches without
// pushing frames onto btStack (eliminating O(len(input)) stack growth on GREEDYDATA/NOTSPACE/DATA).
func (n *byteNFA) buildAltFirstSets(reachable []bool, dedup map[[2]uint64]uint16) {
	numInsts := len(n.insts)
	seenEpoch := make([]uint32, numInsts)
	var epoch uint32
	work := make([]uint32, 0, 32)
	budget := numInsts * 16
	if budget > 32768 {
		budget = 32768
	}

	internBM := func(bm [2]uint64) (uint16, bool) {
		if id, ok := dedup[bm]; ok {
			return id, true
		}
		if len(n.asciiSets) >= 65535 {
			return 0, false
		}
		id := uint16(len(n.asciiSets))
		n.asciiSets = append(n.asciiSets, bm)
		dedup[bm] = id
		return id, true
	}

	analyzeBranch := func(root uint32) (mayEmpty, mayConsume, mayNonASCII, mayFallback, aborted bool, bm [2]uint64) {
		epoch++
		work = append(work[:0], root)
		for len(work) > 0 {
			if budget <= 0 {
				return true, true, true, true, true, bm
			}
			budget--
			p := work[len(work)-1]
			work = work[:len(work)-1]
			if seenEpoch[p] == epoch {
				continue
			}
			seenEpoch[p] = epoch
			u := &n.insts[p]
			switch u.op {
			case nfaFail:
				continue
			case nfaFallback:
				return true, true, true, true, false, bm
			case nfaMatch:
				mayEmpty = true
			case nfaNop, nfaCapture, nfaEmpty:
				if seenEpoch[u.out] != epoch {
					work = append(work, u.out)
				}
			case nfaAlt:
				if seenEpoch[u.out] != epoch {
					work = append(work, u.out)
				}
				if seenEpoch[u.arg] != epoch {
					work = append(work, u.arg)
				}
			case nfaByte:
				mayConsume = true
				if u.hi >= 0x80 {
					mayNonASCII = true
				}
				if u.lo < 0x80 {
					hi := u.hi
					if hi > 0x7F {
						hi = 0x7F
					}
					for b := int(u.lo); b <= int(hi); b++ {
						bm[b>>6] |= uint64(1) << uint(b&63)
					}
				}
			case nfaSparse:
				mayConsume = true
				edges := n.edges[u.edgeOff : u.edgeOff+uint32(u.edgeLen)]
				if len(edges) > 0 && edges[len(edges)-1].hi >= 0x80 {
					mayNonASCII = true
				}
				if u.asciiID != 0 {
					s := n.asciiSets[u.asciiID]
					bm[0] |= s[0]
					bm[1] |= s[1]
				} else {
					for _, e := range edges {
						if e.lo >= 0x80 {
							break
						}
						hi := e.hi
						if hi > 0x7F {
							hi = 0x7F
						}
						for b := int(e.lo); b <= int(hi); b++ {
							bm[b>>6] |= uint64(1) << uint(b&63)
						}
					}
				}
			}
		}
		return mayEmpty, mayConsume, mayNonASCII, false, false, bm
	}

	const allASCII = ^uint64(0)

	// directASCIISelfLoop reports whether branchPC consumes a single ASCII byte (with no
	// capture, empty assertion, or fallback on ASCII) and jumps directly back to selfPC.
	directASCIISelfLoop := func(branchPC, selfPC uint32) ([2]uint64, bool) {
		var bm [2]uint64
		u := &n.insts[branchPC]
		if n.invEntryPC != 0 && u.op == nfaAlt && u.arg == n.invEntryPC {
			u = &n.insts[u.out]
		}
		switch u.op {
		case nfaByte:
			if u.out != selfPC || u.lo >= 0x80 {
				return bm, false
			}
			hi := u.hi
			if hi > 0x7F {
				hi = 0x7F
			}
			for b := int(u.lo); b <= int(hi); b++ {
				bm[b>>6] |= uint64(1) << uint(b&63)
			}
			return bm, true
		case nfaSparse:
			if u.out != selfPC || u.asciiID == 0 {
				return bm, false
			}
			return n.asciiSets[u.asciiID], true
		default:
			return bm, false
		}
	}

	for i := range n.insts {
		if !reachable[i] || n.insts[i].op != nfaAlt {
			continue
		}
		if n.invEntryPC != 0 && n.insts[i].arg == n.invEntryPC {
			continue
		}
		var flags, hiFlags uint8
		var outID, argID uint16
		var loopSafeID uint32

		outEmpty, outBytes, outNonASCII, outFB, outAborted, outBM := analyzeBranch(n.insts[i].out)
		if outAborted {
			return
		}
		if !outFB {
			if !outEmpty {
				flags |= altOutNoEmpty
			}
			if !outNonASCII {
				hiFlags |= altOutNoNonASCII
			}
			if !outBytes {
				flags |= altOutNoBytes
			} else if outBM[0] == 0 && outBM[1] == 0 {
				flags |= altOutASCII
			} else if outBM[0] != allASCII || outBM[1] != allASCII {
				if id, ok := internBM(outBM); ok {
					flags |= altOutASCII
					outID = id
				}
			}
		}

		argEmpty, argBytes, argNonASCII, argFB, argAborted, argBM := analyzeBranch(n.insts[i].arg)
		if argAborted {
			return
		}
		if !argFB {
			if !argEmpty {
				flags |= altArgNoEmpty
			}
			if !argNonASCII {
				hiFlags |= altArgNoNonASCII
			}
			if !argBytes {
				flags |= altArgNoBytes
			} else if argBM[0] == 0 && argBM[1] == 0 {
				flags |= altArgASCII
			} else if argBM[0] != allASCII || argBM[1] != allASCII {
				if id, ok := internBM(argBM); ok {
					flags |= altArgASCII
					argID = id
				}
			}
		}

		// Detect unambiguous 1-byte ASCII self-loops (both greedy out->self and lazy arg->self).
		// Any ASCII byte in safeBM advances directly to (self, pos+1) while proving the
		// opposite branch cannot succeed at pos (under requireExactEnd && pos < end).
		var safeBM [2]uint64
		if !argFB {
			if loopBM, ok := directASCIISelfLoop(n.insts[i].out, uint32(i)); ok {
				safeBM[0] = loopBM[0] &^ argBM[0]
				safeBM[1] = loopBM[1] &^ argBM[1]
			}
		}
		if safeBM[0] == 0 && safeBM[1] == 0 && !outFB {
			if loopBM, ok := directASCIISelfLoop(n.insts[i].arg, uint32(i)); ok {
				safeBM[0] = loopBM[0] &^ outBM[0]
				safeBM[1] = loopBM[1] &^ outBM[1]
			}
		}
		if safeBM[0] != 0 || safeBM[1] != 0 {
			if id, ok := internBM(safeBM); ok {
				flags |= altSelfLoop
				loopSafeID = uint32(id)
			}
		}

		n.insts[i].lo = flags
		n.insts[i].hi = hiFlags
		n.insts[i].asciiID = outID
		n.insts[i].edgeLen = argID
		n.insts[i].edgeOff = loopSafeID
	}
}

func (n *byteNFA) computeByteClasses() {
	// boundary[b] = true means byte b starts a new equivalence class.
	var boundary [256]bool
	boundary[0] = true

	markRange := func(lo, hi uint8) {
		boundary[lo] = true
		if hi < 255 {
			boundary[hi+1] = true
		}
	}

	for i := range n.insts {
		inst := &n.insts[i]
		switch inst.op {
		case nfaByte:
			markRange(inst.lo, inst.hi)
		case nfaSparse:
			edges := n.edges[inst.edgeOff : inst.edgeOff+uint32(inst.edgeLen)]
			for _, e := range edges {
				markRange(e.lo, e.hi)
			}
		}
	}

	if n.hasBeginLine || n.hasEndLine {
		markRange('\n', '\n')
		n.hasNLClass = true
	}
	if n.hasWordBoundary {
		markRange('0', '9')
		markRange('A', 'Z')
		markRange('_', '_')
		markRange('a', 'z')
	}

	classID := 0
	for b := 0; b < 256; b++ {
		if b > 0 && boundary[b] {
			classID++
		}
		n.byteClasses[b] = uint8(classID)
	}
	n.numClasses = classID + 1
	n.eoiClass = n.numClasses

	stride := 1
	shift := uint(0)
	for stride < n.numClasses+1 {
		stride <<= 1
		shift++
	}
	n.stride = stride
	n.strideShift = shift

	n.classRep = make([]uint8, n.numClasses)
	n.classIsWord = make([]bool, n.numClasses)
	seen := make([]bool, n.numClasses)
	for b := 0; b < 256; b++ {
		c := n.byteClasses[b]
		if !seen[c] {
			seen[c] = true
			n.classRep[c] = uint8(b)
			n.classIsWord[c] = isWordByte(uint8(b))
		}
	}
	n.nlClass = n.byteClasses['\n']
}

func (n *byteNFA) anchoredReachable() []bool {
	numInsts := len(n.insts)
	reachable := make([]bool, numInsts)
	stack := make([]uint32, 0, 64)
	push := func(pc uint32) {
		if int(pc) < numInsts && !reachable[pc] {
			if (n.invEntryPC != 0 && pc == n.invEntryPC) ||
				n.insts[pc].op == nfaFallback || n.insts[pc].op == nfaFail {
				return
			}
			reachable[pc] = true
			stack = append(stack, pc)
		}
	}
	push(n.anchoredStart)
	for len(stack) > 0 {
		pc := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		inst := &n.insts[pc]
		switch inst.op {
		case nfaAlt:
			push(inst.out)
			push(inst.arg)
		case nfaCapture, nfaEmpty, nfaByte, nfaNop:
			push(inst.out)
		case nfaSparse:
			for _, e := range n.edges[inst.edgeOff : inst.edgeOff+uint32(inst.edgeLen)] {
				push(e.out)
			}
		}
	}
	return reachable
}

func (n *byteNFA) computeBTVisIDs(reachable []bool) {
	inDeg := make([]uint32, len(n.insts))
	seenEpoch := make([]uint32, len(n.insts))
	inDeg[n.anchoredStart]++
	for i := range n.insts {
		if !reachable[i] {
			continue
		}
		inst := &n.insts[i]
		switch inst.op {
		case nfaAlt:
			inDeg[inst.out]++
			if (n.invEntryPC == 0 || inst.arg != n.invEntryPC) && inst.arg != inst.out {
				inDeg[inst.arg]++
			}
		case nfaCapture, nfaEmpty, nfaByte, nfaNop:
			inDeg[inst.out]++
		case nfaSparse:
			// Parallel disjoint byte ranges from the same nfaSparse cannot both fire at the
			// same byte position, so count each distinct target instruction only once per u.
			epoch := uint32(i + 1)
			for _, e := range n.edges[inst.edgeOff : inst.edgeOff+uint32(inst.edgeLen)] {
				if seenEpoch[e.out] != epoch {
					seenEpoch[e.out] = epoch
					inDeg[e.out]++
				}
			}
		}
	}
	vis := 0
	for i := range n.insts {
		op := n.insts[i].op
		if inDeg[i] >= 2 && op != nfaMatch && op != nfaFail && op != nfaFallback {
			n.insts[i].visID = int32(vis)
			vis++
		} else {
			n.insts[i].visID = -1
		}
	}
	n.numBTVis = vis
}

// buildReverseNFA reverses the anchored portion of fwd (excluding unanchored prefix
// and invalid-UTF-8 detector nodes) into a CSR-packed reverse NFA for Reverse Lazy DFA.
func buildReverseNFA(fwd *byteNFA) *revNFA {
	n := len(fwd.insts)
	reachable := fwd.anchoredReachable()

	forEachEdge := func(onEps func(u, dst uint32), onEmpty func(u, dst uint32, mask syntax.EmptyOp), onByte func(u, dst uint32, lo, hi uint8)) {
		for u := 0; u < n; u++ {
			if !reachable[u] {
				continue
			}
			inst := &fwd.insts[u]
			switch inst.op {
			case nfaAlt:
				if reachable[inst.out] {
					onEps(uint32(u), inst.out)
				}
				if reachable[inst.arg] {
					onEps(uint32(u), inst.arg)
				}
			case nfaCapture, nfaNop:
				if reachable[inst.out] {
					onEps(uint32(u), inst.out)
				}
			case nfaEmpty:
				if reachable[inst.out] {
					onEmpty(uint32(u), inst.out, syntax.EmptyOp(inst.arg))
				}
			case nfaByte:
				if reachable[inst.out] {
					onByte(uint32(u), inst.out, inst.lo, inst.hi)
				}
			case nfaSparse:
				for _, e := range fwd.edges[inst.edgeOff : inst.edgeOff+uint32(inst.edgeLen)] {
					if reachable[e.out] {
						onByte(uint32(u), e.out, e.lo, e.hi)
					}
				}
			}
		}
	}

	epsCount := make([]uint32, n)
	emptyCount := make([]uint32, n)
	byteCount := make([]uint32, n)
	forEachEdge(
		func(_, dst uint32) { epsCount[dst]++ },
		func(_, dst uint32, _ syntax.EmptyOp) { emptyCount[dst]++ },
		func(_, dst uint32, _, _ uint8) { byteCount[dst]++ },
	)

	rev := &revNFA{
		nfa:      fwd,
		startPC:  fwd.matchPC,
		matchPC:  fwd.anchoredStart,
		epsOff:   make([]uint32, n+1),
		emptyOff: make([]uint32, n+1),
		byteOff:  make([]uint32, n+1),
	}
	for i := 0; i < n; i++ {
		rev.epsOff[i+1] = rev.epsOff[i] + epsCount[i]
		rev.emptyOff[i+1] = rev.emptyOff[i] + emptyCount[i]
		rev.byteOff[i+1] = rev.byteOff[i] + byteCount[i]
	}

	rev.epsOut = make([]uint32, rev.epsOff[n])
	rev.emptyEdge = make([]revEmptyEdge, rev.emptyOff[n])
	rev.byteEdge = make([]byteRangeEdge, rev.byteOff[n])

	epsCur := append([]uint32(nil), rev.epsOff[:n]...)
	emptyCur := append([]uint32(nil), rev.emptyOff[:n]...)
	byteCur := append([]uint32(nil), rev.byteOff[:n]...)

	forEachEdge(
		func(u, dst uint32) {
			rev.epsOut[epsCur[dst]] = u
			epsCur[dst]++
		},
		func(u, dst uint32, mask syntax.EmptyOp) {
			rev.emptyEdge[emptyCur[dst]] = revEmptyEdge{mask: mask, out: u}
			emptyCur[dst]++
		},
		func(u, dst uint32, lo, hi uint8) {
			rev.byteEdge[byteCur[dst]] = byteRangeEdge{lo: lo, hi: hi, out: u}
			byteCur[dst]++
		},
	)
	return rev
}

// matchByte checks if a single byte b matches an nfaByte or nfaSparse instruction.
func (n *byteNFA) matchByte(inst *nfaInst, b uint8) (uint32, bool) {
	if inst.op == nfaByte {
		if b >= inst.lo && b <= inst.hi {
			return inst.out, true
		}
		return 0, false
	}
	edges := n.edges[inst.edgeOff : inst.edgeOff+uint32(inst.edgeLen)]
	// Fast ASCII prefix check (covers (?s:.) in 1 check and (?-s:.) in 2 checks).
	if b <= edges[0].hi {
		if b >= edges[0].lo {
			return edges[0].out, true
		}
		return 0, false
	}
	if len(edges) > 1 && b <= edges[1].hi {
		if b >= edges[1].lo {
			return edges[1].out, true
		}
		return 0, false
	}
	if len(edges) <= 8 {
		for i := 2; i < len(edges); i++ {
			if b < edges[i].lo {
				return 0, false
			}
			if b <= edges[i].hi {
				return edges[i].out, true
			}
		}
		return 0, false
	}
	lo, hi := 2, len(edges)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if b < edges[mid].lo {
			hi = mid
		} else if b > edges[mid].hi {
			lo = mid + 1
		} else {
			return edges[mid].out, true
		}
	}
	return 0, false
}

// --- Static AST Analysis: Sound Literal Extraction ---

func safeLiteralString(runes []rune, flags syntax.Flags) (string, bool) {
	if flags&syntax.FoldCase != 0 || len(runes) == 0 {
		return "", false
	}
	for _, r := range runes {
		if r == utf8.RuneError || r < 0 || r > unicode.MaxRune || (r >= 0xD800 && r <= 0xDFFF) {
			return "", false
		}
	}
	return string(runes), true
}

const maxLiteralBytes = 32

type litInfo struct {
	prefix    string
	suffix    string
	exact     bool
	bestReq   string
	bestScore int
}

// extractLiterals performs a single O(|AST|) bottom-up pass extracting both a sound
// literal prefix and the highest-selectivity sound required substring, capping all
// intermediate strings to maxLiteralBytes to prevent quadratic/cubic compile allocs.
func extractLiterals(re *syntax.Regexp) (prefix, required string) {
	info := analyzeLiterals(re)
	return info.prefix, info.bestReq
}

func capUTF8Prefix(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return string([]byte(s[:cut]))
}

func capUTF8Suffix(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return string([]byte(s[start:]))
}

func considerRequiredCandidate(best string, bestScore int, cand string) (string, int) {
	if len(cand) == 0 {
		return best, bestScore
	}
	s := capUTF8Prefix(cand, maxLiteralBytes)
	if len(s) == 0 {
		return best, bestScore
	}
	// If s starts with ASCII space and has a strong non-space tail (e.g. " status="),
	// also consider the trimmed tail so SIMD strings.Index doesn't anchor on common spaces.
	if s[0] == ' ' {
		start := 0
		for start < len(s) && s[start] == ' ' {
			start++
		}
		if len(s)-start >= 3 {
			trimmed := s[start:]
			if sc := scoreRequiredLiteral(trimmed); sc > bestScore {
				bestScore = sc
				best = trimmed
			}
		}
	}
	if sc := scoreRequiredLiteral(s); sc > bestScore {
		bestScore = sc
		best = s
	}
	return best, bestScore
}

func analyzeLiterals(re *syntax.Regexp) litInfo {
	if re == nil {
		return litInfo{}
	}
	switch re.Op {
	case syntax.OpLiteral:
		s, ok := safeLiteralString(re.Rune, re.Flags)
		if !ok {
			return litInfo{}
		}
		p := capUTF8Prefix(s, maxLiteralBytes)
		suf := capUTF8Suffix(s, maxLiteralBytes)
		best, sc := considerRequiredCandidate("", 0, p)
		if len(s) > maxLiteralBytes {
			best, sc = considerRequiredCandidate(best, sc, suf)
		}
		return litInfo{
			prefix:    p,
			suffix:    suf,
			exact:     len(s) <= maxLiteralBytes,
			bestReq:   best,
			bestScore: sc,
		}
	case syntax.OpEmptyMatch, syntax.OpBeginLine, syntax.OpEndLine,
		syntax.OpBeginText, syntax.OpEndText,
		syntax.OpWordBoundary, syntax.OpNoWordBoundary:
		return litInfo{exact: true}
	case syntax.OpCapture:
		if len(re.Sub) == 1 {
			return analyzeLiterals(re.Sub[0])
		}
	case syntax.OpPlus:
		if len(re.Sub) == 1 {
			c := analyzeLiterals(re.Sub[0])
			c.exact = false
			return c
		}
	case syntax.OpRepeat:
		if re.Min >= 1 && len(re.Sub) == 1 {
			c := analyzeLiterals(re.Sub[0])
			c.exact = false
			return c
		}
	case syntax.OpConcat:
		var prefBuf [maxLiteralBytes]byte
		prefLen := 0
		prefOpen := true
		allExact := true

		var runBuf [maxLiteralBytes * 2]byte
		runLen := 0

		bestReq := ""
		bestScore := 0

		appendCappedPrefix := func(dst []byte, curLen int, s string) (int, bool) {
			rem := len(dst) - curLen
			if rem <= 0 {
				return curLen, true
			}
			if len(s) <= rem {
				copy(dst[curLen:], s)
				return curLen + len(s), false
			}
			part := capUTF8Prefix(s, rem)
			copy(dst[curLen:], part)
			return curLen + len(part), true
		}

		for _, sub := range re.Sub {
			ci := analyzeLiterals(sub)
			if ci.bestScore > bestScore {
				bestReq = ci.bestReq
				bestScore = ci.bestScore
			}

			if prefOpen {
				var truncated bool
				prefLen, truncated = appendCappedPrefix(prefBuf[:], prefLen, ci.prefix)
				if !ci.exact || truncated {
					prefOpen = false
					allExact = false
				}
			}

			if ci.exact {
				if runLen+len(ci.prefix) <= len(runBuf) {
					copy(runBuf[runLen:], ci.prefix)
					runLen += len(ci.prefix)
				} else {
					bestReq, bestScore = considerRequiredCandidate(bestReq, bestScore, string(runBuf[:runLen]))
					// Keep trailing suffix of runBuf + ci.prefix within maxLiteralBytes.
					tmp := capUTF8Suffix(string(runBuf[:runLen])+ci.prefix, maxLiteralBytes)
					copy(runBuf[:], tmp)
					runLen = len(tmp)
				}
			} else {
				if len(ci.prefix) > 0 {
					if runLen > 0 {
						// Combine trailing run + ci.prefix without exceeding stack buffer.
						if runLen+len(ci.prefix) <= len(runBuf) {
							copy(runBuf[runLen:], ci.prefix)
							bestReq, bestScore = considerRequiredCandidate(bestReq, bestScore, string(runBuf[:runLen+len(ci.prefix)]))
						} else {
							bestReq, bestScore = considerRequiredCandidate(bestReq, bestScore, string(runBuf[:runLen]))
							bestReq, bestScore = considerRequiredCandidate(bestReq, bestScore, ci.prefix)
						}
					} else {
						bestReq, bestScore = considerRequiredCandidate(bestReq, bestScore, ci.prefix)
					}
				} else if runLen > 0 {
					bestReq, bestScore = considerRequiredCandidate(bestReq, bestScore, string(runBuf[:runLen]))
				}
				suf := capUTF8Suffix(ci.suffix, maxLiteralBytes)
				copy(runBuf[:], suf)
				runLen = len(suf)
			}
		}

		if runLen > 0 {
			bestReq, bestScore = considerRequiredCandidate(bestReq, bestScore, string(runBuf[:runLen]))
		}

		var prefix string
		if prefLen > 0 {
			prefix = string(prefBuf[:prefLen])
		}
		var suffix string
		if runLen > 0 {
			suffix = capUTF8Suffix(string(runBuf[:runLen]), maxLiteralBytes)
		}
		return litInfo{
			prefix:    prefix,
			suffix:    suffix,
			exact:     allExact,
			bestReq:   bestReq,
			bestScore: bestScore,
		}
	case syntax.OpAlternate:
		if len(re.Sub) == 0 {
			return litInfo{}
		}
		first := analyzeLiterals(re.Sub[0])
		commonPref := first.prefix
		commonSuf := first.suffix
		for _, sub := range re.Sub[1:] {
			if commonPref == "" && commonSuf == "" {
				break
			}
			ci := analyzeLiterals(sub)
			if commonPref != "" {
				commonPref = commonUTF8Prefix(commonPref, ci.prefix)
			}
			if commonSuf != "" {
				commonSuf = commonUTF8Suffix(commonSuf, ci.suffix)
			}
		}
		best, sc := considerRequiredCandidate("", 0, commonPref)
		best, sc = considerRequiredCandidate(best, sc, commonSuf)
		return litInfo{
			prefix:    commonPref,
			suffix:    commonSuf,
			exact:     false,
			bestReq:   best,
			bestScore: sc,
		}
	}
	return litInfo{}
}

func commonUTF8Prefix(a, b string) string {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	i := 0
	for i < n && a[i] == b[i] {
		i++
	}
	for i > 0 && i < len(a) && !utf8.RuneStart(a[i]) {
		i--
	}
	if i > 0 && !utf8.ValidString(a[:i]) {
		for i > 0 && !utf8.ValidString(a[:i]) {
			i--
		}
	}
	return a[:i]
}

func commonUTF8Suffix(a, b string) string {
	i, j := len(a), len(b)
	for i > 0 && j > 0 && a[i-1] == b[j-1] {
		i--
		j--
	}
	for i < len(a) && !utf8.RuneStart(a[i]) {
		i++
	}
	return a[i:]
}

func scoreRequiredLiteral(s string) int {
	if len(s) == 0 {
		return 0
	}
	nonSpace := 0
	hasPunct := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c != ' ' && c != '\t' {
			nonSpace++
		}
		if c > ' ' && c < 0x7f && !(c >= 'a' && c <= 'z') && !(c >= 'A' && c <= 'Z') && !(c >= '0' && c <= '9') {
			hasPunct = true
		}
	}
	if nonSpace == 0 {
		return 1 // pure whitespace has lowest selectivity
	}
	if len(s) == 1 && !hasPunct && s[0] < 0x80 {
		return 2 // single ASCII alphanumeric byte is weak
	}
	n := nonSpace
	if n > 16 {
		n = 16
	}
	score := n * 4
	if hasPunct {
		score += 8
	}
	if s[0] != ' ' {
		score += 4
	}
	return score
}
