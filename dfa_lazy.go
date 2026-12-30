package grok

import (
	"math/bits"
	"regexp/syntax"
)

type dfaStatus uint8

const (
	dfaNoMatch dfaStatus = iota
	dfaMatch
	dfaFallbackUTF8
	dfaFallbackThrash
)

const (
	lazyUnknown         uint32 = 0
	lazySpecialBit      uint32 = 0x80000000
	lazyMatchBit        uint32 = 0x40000000
	lazyOriginMatchBit  uint32 = 0x20000000
	lazyIdleBit         uint32 = 0x10000000 // canonical non-origin idle state eligible for mandatory prefix re-jump
	lazyDead            uint32 = 0x80000001
	lazyFallback        uint32 = 0x80000002 // invalid UTF-8 -> delegate to stdlib (not a thrash)
	lazyThrash          uint32 = 0x80000003 // cache flush/budget overflow -> thrash backoff
	lazyDeadMatch       uint32 = 0xC0000000 // terminal match (started at pos > startPos)
	lazyDeadMatchOrigin uint32 = 0xE0000000 // terminal match (strictly started at startPos)
	lazyOffsetMask      uint32 = 0x0FFFFFFF
	lazyOriginSentinel  uint32 = ^uint32(0) // separates startPos threads from later-start threads

	metaMatch       uint8 = 1 << 0
	metaWord        uint8 = 1 << 1
	metaNL          uint8 = 1 << 2
	metaBoundary    uint8 = 1 << 3
	metaOriginOnly  uint8 = 1 << 4 // all active PCs in this state originated strictly at startPos
	metaOriginMatch uint8 = 1 << 5 // the delayed match carried by metaMatch originated at startPos
	metaHasSentinel uint8 = 1 << 6 // state PCs are split by lazyOriginSentinel into origin | later
	metaIdle        uint8 = 1 << 7 // canonical non-origin idle state: meta==0 && pcs==[unanchoredStart]

	maxLazyDFAStates    = 2048
	maxLazyDFABytes     = 512 * 1024
	minBytesPerDFAState = 8   // cache-efficiency floor (bytes scanned per cached state)
	thrashBackoffInit   = 16  // per-cache exponential backoff on low-reuse overflow
	thrashBackoffMax    = 256 // max skip window before re-probing (always self-heals)
	lazyStateDescSize   = 24
)

type lazyStateDesc struct {
	keyOff uint32
	keyLen uint32
	hash   uint64
	meta   uint8
}

// lazyDFACache holds a bounded, per-goroutine-pooled Lazy DFA transition cache
// (used independently for Forward Leftmost-First DFA and Reverse Longest-Match DFA).
type lazyDFACache struct {
	stride      int
	strideShift uint
	maxStates   int
	numStates   int

	trans       []uint32        // flat transition table indexed by stateOffset + class
	states      []lazyStateDesc // 1-indexed (index 0 unused)
	keyPool     []uint32        // packed NFA PC slices for cached DFA states
	hashBuckets []uint32        // open-addressing hash table storing 1-based state indices
	hashMask    uint32
	startStates [8]uint32

	// Reusable scratch buffers for epsilon-closure & state stepping.
	epsVisited  []uint32
	epsGen      uint32
	nextVisited []uint32
	nextGen     uint32
	epsStack    []uint32
	nextPCs     []uint32
	statesBuf   [17]lazyStateDesc // inline backing for small patterns (reduces cold pool allocs)

	// Per-cache self-healing thrash backoff (no atomics, no permanent lockout).
	thrashSkip    uint32
	thrashBackoff uint32
}

func (c *lazyDFACache) init(numInsts, stride int, strideShift uint) {
	if c.stride != 0 {
		return
	}
	c.stride = stride
	c.strideShift = strideShift

	maxStates := maxLazyDFABytes/(stride*4) - 1
	if maxStates > maxLazyDFAStates {
		maxStates = maxLazyDFAStates
	}
	if maxStates < 1 {
		maxStates = 1
	}
	c.maxStates = maxStates

	hashCap := 16
	for hashCap < maxStates*2 {
		hashCap <<= 1
	}
	c.hashMask = uint32(hashCap - 1)

	initStates := 16
	if initStates > maxStates {
		initStates = maxStates
	}
	transCap := (initStates + 1) << strideShift
	keyCap := initStates * 8
	const stackCap = 64

	// Pack all initial uint32 buffers into one contiguous slab with 3-index slice caps
	// to minimize GC pressure on cold sync.Pool misses (2 allocs instead of 10).
	slabLen := hashCap + transCap + keyCap + numInsts*2 + stackCap*2
	slab := make([]uint32, slabLen)
	off := 0
	c.hashBuckets = slab[off : off+hashCap : off+hashCap]
	off += hashCap
	c.trans = slab[off : off+stride : off+transCap]
	off += transCap
	c.keyPool = slab[off : off : off+keyCap]
	off += keyCap
	c.epsVisited = slab[off : off+numInsts : off+numInsts]
	off += numInsts
	c.nextVisited = slab[off : off+numInsts : off+numInsts]
	off += numInsts
	c.epsStack = slab[off : off : off+stackCap]
	off += stackCap
	c.nextPCs = slab[off : off : off+stackCap]

	c.states = c.statesBuf[:1:len(c.statesBuf)]
	c.states[0] = lazyStateDesc{}
}

func (c *lazyDFACache) capBytes() int {
	return cap(c.keyPool)*4 + cap(c.trans)*4 + cap(c.states)*lazyStateDescSize
}

func (c *lazyDFACache) reset(shrink bool) {
	c.numStates = 0
	oversized := shrink || c.capBytes() > maxLazyDFABytes
	initStates := 16
	if initStates > c.maxStates {
		initStates = c.maxStates
	}
	if oversized {
		c.states = c.statesBuf[:1:len(c.statesBuf)]
		c.states[0] = lazyStateDesc{}
		c.keyPool = nil
		c.trans = make([]uint32, c.stride, (initStates+1)<<c.strideShift)
	} else {
		c.states = c.states[:1]
		c.keyPool = c.keyPool[:0]
		if len(c.trans) > c.stride {
			c.trans = c.trans[:c.stride]
		}
	}
	for i := range c.hashBuckets {
		c.hashBuckets[i] = 0
	}
	for i := range c.startStates {
		c.startStates[i] = 0
	}
}

func (c *lazyDFACache) trimIfOversized() {
	if c.stride == 0 {
		return
	}
	if c.capBytes() > maxLazyDFABytes {
		c.reset(true)
	}
}

func (c *lazyDFACache) recordThrash() {
	c.reset(false)
	if c.thrashBackoff == 0 {
		c.thrashBackoff = thrashBackoffInit
	} else if c.thrashBackoff < thrashBackoffMax {
		c.thrashBackoff <<= 1
	}
	c.thrashSkip = c.thrashBackoff
}

func appendStatesBounded(states []lazyStateDesc, desc lazyStateDesc, maxElems int) []lazyStateDesc {
	need := len(states) + 1
	if need <= cap(states) {
		return append(states, desc)
	}
	newCap := cap(states) * 2
	if newCap < need {
		newCap = need
	}
	if maxElems > 0 && newCap > maxElems {
		newCap = maxElems
	}
	if newCap < need {
		newCap = need
	}
	grown := make([]lazyStateDesc, len(states), newCap)
	copy(grown, states)
	return append(grown, desc)
}

func appendKeyPoolBounded(pool, pcs []uint32, maxElems int) []uint32 {
	need := len(pool) + len(pcs)
	if need <= cap(pool) {
		return append(pool, pcs...)
	}
	newCap := cap(pool) * 2
	if newCap < need {
		newCap = need
	}
	if maxElems > 0 && newCap > maxElems {
		newCap = maxElems
	}
	if newCap < need {
		newCap = need
	}
	grown := make([]uint32, len(pool), newCap)
	copy(grown, pool)
	return append(grown, pcs...)
}

func (c *lazyDFACache) bumpEpsGen() uint32 {
	c.epsGen++
	if c.epsGen == 0 {
		for i := range c.epsVisited {
			c.epsVisited[i] = 0
		}
		c.epsGen = 1
	}
	return c.epsGen
}

func (c *lazyDFACache) bumpNextGen() uint32 {
	c.nextGen++
	if c.nextGen == 0 {
		for i := range c.nextVisited {
			c.nextVisited[i] = 0
		}
		c.nextGen = 1
	}
	return c.nextGen
}

func hashLazyState(meta uint8, pcs []uint32) uint64 {
	var h uint64 = 14695981039346656037
	h ^= uint64(meta)
	h *= 1099511628211
	for _, pc := range pcs {
		h ^= uint64(pc)
		h *= 1099511628211
	}
	return h
}

// internState looks up or allocates a DFA state for (meta, pcs).
// Returns (sid, flushed, ok). If cache thrashing exhibits low reuse (< minBytesPerDFAState
// bytes scanned per cached state), ok is false so the caller bails out cleanly.
func (c *lazyDFACache) internState(meta uint8, pcs []uint32, progress int, progressBase *int, flushes *int) (uint32, bool, bool) {
	h := hashLazyState(meta, pcs)
	mask := c.hashMask
	slot := uint32(h) & mask
	for {
		idx := c.hashBuckets[slot]
		if idx == 0 {
			break
		}
		st := &c.states[idx]
		if st.hash == h && st.meta == meta && int(st.keyLen) == len(pcs) {
			stored := c.keyPool[st.keyOff : st.keyOff+st.keyLen]
			same := true
			for i, pc := range pcs {
				if stored[i] != pc {
					same = false
					break
				}
			}
			if same {
				return c.encodeSID(idx, meta), false, true
			}
		}
		slot = (slot + 1) & mask
	}

	calcMinBytes := func(nextNumStates int) (int, int, int) {
		minKey := cap(c.keyPool) * 4
		if needKey := (len(c.keyPool) + len(pcs)) * 4; needKey > minKey {
			minKey = needKey
		}
		minState := cap(c.states) * lazyStateDescSize
		if needState := (nextNumStates + 1) * lazyStateDescSize; needState > minState {
			minState = needState
		}
		minTrans := cap(c.trans) * 4
		if needTrans := ((nextNumStates + 1) << c.strideShift) * 4; needTrans > minTrans {
			minTrans = needTrans
		}
		return minKey, minState, minTrans
	}

	flushed := false
	minKeyBytes, minStateBytes, minTransBytes := calcMinBytes(c.numStates + 1)
	if c.numStates >= c.maxStates || minKeyBytes+minStateBytes+minTransBytes > maxLazyDFABytes {
		bytesSinceFlush := progress - *progressBase
		lowReuse := c.numStates > 0 && bytesSinceFlush < c.numStates*minBytesPerDFAState
		if lowReuse {
			*flushes++
			if *flushes > 1 {
				return lazyThrash, true, false
			}
		}
		c.reset(false)
		*progressBase = progress
		flushed = true
		minKeyBytes, minStateBytes, minTransBytes = calcMinBytes(1)
		if minKeyBytes+minStateBytes+minTransBytes > maxLazyDFABytes {
			singleBytes := 2*lazyStateDescSize + (2<<c.strideShift)*4 + len(pcs)*4
			if singleBytes > maxLazyDFABytes {
				return lazyThrash, true, false
			}
			c.reset(true)
			minKeyBytes, minStateBytes, minTransBytes = calcMinBytes(1)
			if minKeyBytes+minStateBytes+minTransBytes > maxLazyDFABytes {
				return lazyThrash, true, false
			}
		}
		slot = uint32(h) & mask
	}

	c.numStates++
	idx := uint32(c.numStates)
	keyOff := uint32(len(c.keyPool))
	remKeyElems := (maxLazyDFABytes - minTransBytes - minStateBytes) / 4
	c.keyPool = appendKeyPoolBounded(c.keyPool, pcs, remKeyElems)
	maxStateElems := (maxLazyDFABytes - minTransBytes - cap(c.keyPool)*4) / lazyStateDescSize
	if maxStateElems > c.maxStates+1 {
		maxStateElems = c.maxStates + 1
	}
	c.states = appendStatesBounded(c.states, lazyStateDesc{
		keyOff: keyOff,
		keyLen: uint32(len(pcs)),
		hash:   h,
		meta:   meta,
	}, maxStateElems)
	c.hashBuckets[slot] = idx

	rowOff := int(idx) << c.strideShift
	rowEnd := rowOff + c.stride
	if rowEnd > cap(c.trans) {
		newCap := cap(c.trans) * 2
		if newCap < rowEnd {
			newCap = rowEnd
		}
		remTransElems := ((maxLazyDFABytes - cap(c.keyPool)*4 - cap(c.states)*lazyStateDescSize) / 4) &^ (c.stride - 1)
		maxLen := (c.maxStates + 1) << c.strideShift
		if remTransElems < maxLen {
			maxLen = remTransElems
		}
		if newCap > maxLen {
			newCap = maxLen
		}
		if newCap < rowEnd {
			newCap = rowEnd
		}
		grown := make([]uint32, rowEnd, newCap)
		copy(grown, c.trans)
		c.trans = grown
	} else {
		if rowEnd > len(c.trans) {
			c.trans = c.trans[:rowEnd]
		}
		row := c.trans[rowOff:rowEnd]
		for i := range row {
			row[i] = lazyUnknown
		}
	}

	return c.encodeSID(idx, meta), flushed, true
}

func (c *lazyDFACache) encodeSID(idx uint32, meta uint8) uint32 {
	sid := idx << c.strideShift
	if meta&metaMatch != 0 {
		sid |= lazySpecialBit | lazyMatchBit
		if meta&metaOriginMatch != 0 {
			sid |= lazyOriginMatchBit
		}
	} else if meta&metaIdle != 0 {
		sid |= lazySpecialBit | lazyIdleBit
	}
	return sid
}

// --- Forward Leftmost-First Lazy DFA ---

func forwardStartSlot(input string, startPos int, anchored bool) (int, uint8) {
	slot := 0
	if !anchored {
		slot = 4
	}
	if startPos == 0 {
		return slot + 0, metaBoundary | metaNL
	}
	prev := input[startPos-1]
	if prev == '\n' {
		return slot + 1, metaNL
	}
	if isWordByte(prev) {
		return slot + 2, metaWord
	}
	return slot + 3, 0
}

func maskForwardMeta(nfa *byteNFA, raw uint8) uint8 {
	var m uint8
	if nfa.hasBeginText && raw&metaBoundary != 0 {
		m |= metaBoundary
	}
	if nfa.hasBeginLine && raw&metaNL != 0 {
		m |= metaNL
	}
	if nfa.hasWordBoundary && raw&metaWord != 0 {
		m |= metaWord
	}
	return m
}

func (c *lazyDFACache) forwardStartState(nfa *byteNFA, input string, startPos int, anchored bool, progress int, progressBase *int, flushes *int) uint32 {
	slot, rawMeta := forwardStartSlot(input, startPos, anchored)
	if sid := c.startStates[slot]; sid != 0 {
		return sid
	}
	meta := maskForwardMeta(nfa, rawMeta)
	if anchored {
		meta |= metaOriginOnly
		c.nextPCs = append(c.nextPCs[:0], nfa.anchoredStart)
	} else {
		// Split threads started at startPos (before sentinel) from later-start threads
		// spawned via unanchoredLoop (after sentinel). This proves start == startPos
		// in 1 forward pass with zero false positives, eliminating Reverse DFA on origin matches.
		meta |= metaHasSentinel
		c.nextPCs = append(c.nextPCs[:0], nfa.anchoredStart, lazyOriginSentinel, nfa.unanchoredLoop)
	}
	sid, _, ok := c.internState(meta, c.nextPCs, progress, progressBase, flushes)
	if !ok {
		return lazyThrash
	}
	c.startStates[slot] = sid
	return sid
}

// forwardEmptyMask computes the exact syntax.EmptyOp at the boundary between
// curMeta's lookbehind context and the incoming byte class (or EOI).
func forwardEmptyMask(nfa *byteNFA, curMeta uint8, class int) (syntax.EmptyOp, uint8, bool, bool) {
	isEOI := class == nfa.eoiClass
	var emptyMask syntax.EmptyOp
	if curMeta&metaBoundary != 0 {
		emptyMask |= syntax.EmptyBeginText
	}
	if curMeta&metaNL != 0 {
		emptyMask |= syntax.EmptyBeginLine
	}
	var nextWord bool
	var repByte uint8
	if isEOI {
		emptyMask |= syntax.EmptyEndText | syntax.EmptyEndLine
	} else {
		repByte = nfa.classRep[class]
		if nfa.hasNLClass && uint8(class) == nfa.nlClass {
			emptyMask |= syntax.EmptyEndLine
		}
		nextWord = nfa.classIsWord[class]
	}
	if (curMeta&metaWord != 0) != nextWord {
		emptyMask |= syntax.EmptyWordBoundary
	} else {
		emptyMask |= syntax.EmptyNoWordBoundary
	}
	return emptyMask, repByte, nextWord, isEOI
}

// computeForwardNext computes the Leftmost-First Forward DFA transition from curOff on class.
func (c *lazyDFACache) computeForwardNext(nfa *byteNFA, curOff uint32, class int, progress int, progressBase *int, flushes *int) uint32 {
	curIdx := curOff >> c.strideShift
	st := c.states[curIdx]
	emptyMask, repByte, nextWord, isEOI := forwardEmptyMask(nfa, st.meta, class)

	epsGen := c.bumpEpsGen()
	nextGen := c.bumpNextGen()
	epsVisited := c.epsVisited
	nextVisited := c.nextVisited
	epsStack := c.epsStack[:0]
	nextPCs := c.nextPCs[:0]
	insts := nfa.insts

	curPCs := c.keyPool[st.keyOff : st.keyOff+st.keyLen]
	nextIsMatch := false
	inOrigin := st.meta&(metaOriginOnly|metaHasSentinel) != 0
	originNextCount := -1
	matchFromOrigin := false

	for _, startPC := range curPCs {
		if startPC == lazyOriginSentinel {
			inOrigin = false
			originNextCount = len(nextPCs)
			if originNextCount > 0 {
				nextPCs = append(nextPCs, lazyOriginSentinel)
			}
			continue
		}
		if epsVisited[startPC] == epsGen {
			continue
		}
		epsStack = append(epsStack[:0], startPC)
		hitMatch := false
		for len(epsStack) > 0 {
			top := len(epsStack) - 1
			p := epsStack[top]
			epsStack = epsStack[:top]
			if epsVisited[p] == epsGen {
				continue
			}
			epsVisited[p] = epsGen

			inst := &insts[p]
			switch inst.op {
			case nfaFail:
				continue
			case nfaMatch:
				nextIsMatch = true
				hitMatch = true
				epsStack = epsStack[:0]
			case nfaFallback:
				c.epsStack = epsStack[:0]
				c.nextPCs = nextPCs[:0]
				c.trans[curOff+uint32(class)] = lazyFallback
				return lazyFallback
			case nfaNop, nfaCapture:
				if epsVisited[inst.out] != epsGen {
					epsStack = append(epsStack, inst.out)
				}
			case nfaEmpty:
				req := syntax.EmptyOp(inst.arg)
				if emptyMask&req == req && epsVisited[inst.out] != epsGen {
					epsStack = append(epsStack, inst.out)
				}
			case nfaAlt:
				// Push lower-priority arg first so higher-priority out pops first.
				if epsVisited[inst.arg] != epsGen {
					epsStack = append(epsStack, inst.arg)
				}
				if epsVisited[inst.out] != epsGen {
					epsStack = append(epsStack, inst.out)
				}
			case nfaByte, nfaSparse:
				if !isEOI {
					if target, ok := nfa.matchByte(inst, repByte); ok {
						if insts[target].op == nfaFallback {
							c.epsStack = epsStack[:0]
							c.nextPCs = nextPCs[:0]
							c.trans[curOff+uint32(class)] = lazyFallback
							return lazyFallback
						}
						if nextVisited[target] != nextGen {
							nextVisited[target] = nextGen
							nextPCs = append(nextPCs, target)
						}
					}
				}
			}
		}
		if hitMatch {
			// Leftmost-First truncation: drop all lower-priority NFA threads after a match.
			if inOrigin {
				matchFromOrigin = true
			}
			break
		}
	}

	c.epsStack = epsStack[:0]

	var nextOriginMeta uint8
	if originNextCount > 0 {
		if len(nextPCs) == originNextCount+1 {
			// No later-start threads survived after the sentinel: collapse cleanly into origin-only!
			nextPCs = nextPCs[:originNextCount]
			nextOriginMeta = metaOriginOnly
		} else {
			nextOriginMeta = metaHasSentinel
		}
	} else if originNextCount < 0 && inOrigin {
		// Either already origin-only, or broke on an origin match before reaching the sentinel.
		nextOriginMeta = metaOriginOnly
	}

	c.nextPCs = nextPCs

	var nextSID uint32
	if len(nextPCs) == 0 {
		if nextIsMatch {
			if matchFromOrigin {
				nextSID = lazyDeadMatchOrigin
			} else {
				nextSID = lazyDeadMatch
			}
		} else {
			nextSID = lazyDead
		}
		c.trans[curOff+uint32(class)] = nextSID
		return nextSID
	}

	var nextMeta uint8 = nextOriginMeta
	if nextIsMatch {
		nextMeta |= metaMatch
		if matchFromOrigin {
			nextMeta |= metaOriginMatch
		}
	}
	if !isEOI {
		if nfa.hasWordBoundary && nextWord {
			nextMeta |= metaWord
		}
		if nfa.hasBeginLine && nfa.hasNLClass && uint8(class) == nfa.nlClass {
			nextMeta |= metaNL
		}
	}

	if nfa.canPrefixRejump && nextMeta == 0 && len(nextPCs) == 1 && nextPCs[0] == nfa.unanchoredStart {
		nextMeta = metaIdle
	}

	var flushed, ok bool
	nextSID, flushed, ok = c.internState(nextMeta, nextPCs, progress, progressBase, flushes)
	if !ok {
		return lazyThrash
	}
	if !flushed {
		c.trans[curOff+uint32(class)] = nextSID
	}
	return nextSID
}

// searchForward runs the Leftmost-First Forward Lazy DFA starting at startPos.
// Returns (endPos, provenStart, status), where provenStart >= 0 iff the winning
// Leftmost-First match is mathematically proven to begin at provenStart (allowing
// callers to skip Reverse Lazy DFA completely, even after a canonical idle re-jump).
// If stopAtFirstMatch is true (for boolean MatchString), it returns as soon as any match is seen.
func (c *lazyDFACache) searchForward(nfa *byteNFA, input string, startPos int, anchored bool, stopAtFirstMatch bool) (int, int, dfaStatus) {
	if c.thrashSkip > 0 {
		c.thrashSkip--
		return -1, -1, dfaFallbackThrash
	}
	c.init(len(nfa.insts), nfa.stride, nfa.strideShift)
	flushes := 0
	if c.numStates == 0 {
		flushes = 1
	}
	progressBase := startPos
	originPos := startPos
	s := c.forwardStartState(nfa, input, startPos, anchored, startPos, &progressBase, &flushes)
	if s == lazyThrash {
		c.recordThrash()
		return -1, -1, dfaFallbackThrash
	}
	if s == lazyFallback {
		return -1, -1, dfaFallbackUTF8
	}

	classes := &nfa.byteClasses
	trans := c.trans
	n := len(input)
	lastMatch := -1
	lastMatchStart := -1
	rejumpFails := 0
	at := startPos

	for at < n {
		for at+4 <= n {
			_ = input[at+3]
			next := trans[s+uint32(classes[input[at]])]
			if int32(next) <= 0 {
				break
			}
			s = next
			next = trans[s+uint32(classes[input[at+1]])]
			if int32(next) <= 0 {
				at++
				break
			}
			s = next
			next = trans[s+uint32(classes[input[at+2]])]
			if int32(next) <= 0 {
				at += 2
				break
			}
			s = next
			next = trans[s+uint32(classes[input[at+3]])]
			if int32(next) <= 0 {
				at += 3
				break
			}
			s = next
			at += 4
		}
		if at >= n {
			break
		}
		cls := int(classes[input[at]])
		next := trans[s+uint32(cls)]
		if int32(next) > 0 {
			s = next
			at++
			continue
		}
		if next == lazyUnknown {
			next = c.computeForwardNext(nfa, s, cls, at, &progressBase, &flushes)
			trans = c.trans
		}
		if next == lazyDead {
			c.thrashBackoff = 0
			if lastMatch >= 0 {
				return lastMatch, lastMatchStart, dfaMatch
			}
			return -1, -1, dfaNoMatch
		}
		if next == lazyFallback {
			return -1, -1, dfaFallbackUTF8
		}
		if next == lazyThrash {
			c.recordThrash()
			return -1, -1, dfaFallbackThrash
		}
		if next == lazyDeadMatchOrigin {
			c.thrashBackoff = 0
			return at, originPos, dfaMatch
		}
		if next == lazyDeadMatch {
			c.thrashBackoff = 0
			return at, -1, dfaMatch
		}
		if next&lazyMatchBit != 0 {
			lastMatch = at
			if next&lazyOriginMatchBit != 0 {
				lastMatchStart = originPos
			} else {
				lastMatchStart = -1
			}
			if stopAtFirstMatch {
				c.thrashBackoff = 0
				return at, lastMatchStart, dfaMatch
			}
			s = next & lazyOffsetMask
		} else if next&lazyIdleBit != 0 {
			// Entered canonical non-origin idle state [unanchoredStart] with no live
			// earlier threads and no lookbehind assertions: jump monotonically via
			// SIMD indexLiteral to the next occurrence of the mandatory literal prefix.
			s = next & lazyOffsetMask
			at++
			if !anchored && lastMatch < 0 && at < n && rejumpFails < 4 {
				pos := indexLiteral(input, nfa.literalPrefix, at)
				if pos < 0 {
					c.thrashBackoff = 0
					return -1, -1, dfaNoMatch
				}
				gap := pos - at
				if gap < 16 {
					rejumpFails++
				} else {
					rejumpFails = 0
				}
				if gap > 0 {
					progressBase += gap
					at = pos
					originPos = pos
					s = c.forwardStartState(nfa, input, pos, false, pos, &progressBase, &flushes)
					trans = c.trans
					if s == lazyThrash {
						c.recordThrash()
						return -1, -1, dfaFallbackThrash
					}
					if s == lazyFallback {
						return -1, -1, dfaFallbackUTF8
					}
				}
			}
			continue
		} else {
			s = next
		}
		at++
	}

	// Final EOI transition at len(input) to resolve 1-byte delayed matches and \z / $ / \b.
	eoiCls := nfa.eoiClass
	next := c.trans[s+uint32(eoiCls)]
	if next == lazyUnknown {
		next = c.computeForwardNext(nfa, s, eoiCls, n, &progressBase, &flushes)
	}
	if next == lazyFallback {
		return -1, -1, dfaFallbackUTF8
	}
	if next == lazyThrash {
		c.recordThrash()
		return -1, -1, dfaFallbackThrash
	}
	c.thrashBackoff = 0
	if next == lazyDeadMatchOrigin || next&lazyOriginMatchBit != 0 {
		return n, originPos, dfaMatch
	}
	if next == lazyDeadMatch || next&lazyMatchBit != 0 {
		return n, -1, dfaMatch
	}
	if lastMatch >= 0 {
		return lastMatch, lastMatchStart, dfaMatch
	}
	return -1, -1, dfaNoMatch
}

// --- Reverse Longest-Match Lazy DFA ---

func reverseStartSlot(input string, endPos int) (int, uint8) {
	if endPos == len(input) {
		return 0, metaBoundary | metaNL
	}
	next := input[endPos]
	if next == '\n' {
		return 1, metaNL
	}
	if isWordByte(next) {
		return 2, metaWord
	}
	return 3, 0
}

func maskReverseMeta(nfa *byteNFA, raw uint8) uint8 {
	var m uint8
	if nfa.hasEndText && raw&metaBoundary != 0 {
		m |= metaBoundary
	}
	if nfa.hasEndLine && raw&metaNL != 0 {
		m |= metaNL
	}
	if nfa.hasWordBoundary && raw&metaWord != 0 {
		m |= metaWord
	}
	return m
}

func (c *lazyDFACache) reverseStartState(rev *revNFA, input string, endPos int, progress int, progressBase *int, flushes *int) uint32 {
	slot, rawMeta := reverseStartSlot(input, endPos)
	if sid := c.startStates[slot]; sid != 0 {
		return sid
	}
	meta := maskReverseMeta(rev.nfa, rawMeta)
	c.nextPCs = append(c.nextPCs[:0], rev.startPC)
	sid, _, ok := c.internState(meta, c.nextPCs, progress, progressBase, flushes)
	if !ok {
		return lazyThrash
	}
	c.startStates[slot] = sid
	return sid
}

// computeReverseNext computes the Reverse Longest-Match DFA transition (NO truncation on match!).
func (c *lazyDFACache) computeReverseNext(rev *revNFA, curOff uint32, class int, progress int, progressBase *int, flushes *int) uint32 {
	nfa := rev.nfa
	curIdx := curOff >> c.strideShift
	st := c.states[curIdx]
	curMeta := st.meta
	isBOI := class == nfa.eoiClass

	var emptyMask syntax.EmptyOp
	if curMeta&metaBoundary != 0 {
		emptyMask |= syntax.EmptyEndText
	}
	if curMeta&metaNL != 0 {
		emptyMask |= syntax.EmptyEndLine
	}
	var leftWord bool
	var repByte uint8
	if isBOI {
		emptyMask |= syntax.EmptyBeginText | syntax.EmptyBeginLine
	} else {
		repByte = nfa.classRep[class]
		if nfa.hasNLClass && uint8(class) == nfa.nlClass {
			emptyMask |= syntax.EmptyBeginLine
		}
		leftWord = nfa.classIsWord[class]
	}
	rightWord := curMeta&metaWord != 0
	if leftWord != rightWord {
		emptyMask |= syntax.EmptyWordBoundary
	} else {
		emptyMask |= syntax.EmptyNoWordBoundary
	}

	epsGen := c.bumpEpsGen()
	nextGen := c.bumpNextGen()
	epsVisited := c.epsVisited
	nextVisited := c.nextVisited
	epsStack := c.epsStack[:0]
	nextPCs := c.nextPCs[:0]

	curPCs := c.keyPool[st.keyOff : st.keyOff+st.keyLen]
	nextIsMatch := false
	matchPC := rev.matchPC

	// Push curPCs in reverse onto the LIFO stack so pops visit ascending PCs.
	for i := len(curPCs) - 1; i >= 0; i-- {
		startPC := curPCs[i]
		if epsVisited[startPC] == epsGen {
			continue
		}
		epsStack = append(epsStack, startPC)
	}

	for len(epsStack) > 0 {
		top := len(epsStack) - 1
		p := epsStack[top]
		epsStack = epsStack[:top]
		if epsVisited[p] == epsGen {
			continue
		}
		epsVisited[p] = epsGen

		if p == matchPC {
			nextIsMatch = true
			// NO truncation in Reverse DFA: keep searching for the earliest (leftmost) start!
		}

		// Follow reverse epsilon edges.
		for _, dst := range rev.epsOut[rev.epsOff[p]:rev.epsOff[p+1]] {
			if epsVisited[dst] != epsGen {
				epsStack = append(epsStack, dst)
			}
		}

		// Follow reverse empty-width edges satisfied by emptyMask.
		for _, ee := range rev.emptyEdge[rev.emptyOff[p]:rev.emptyOff[p+1]] {
			if emptyMask&ee.mask == ee.mask && epsVisited[ee.out] != epsGen {
				epsStack = append(epsStack, ee.out)
			}
		}

		// Follow reverse byte edges matching repByte.
		if !isBOI {
			for _, be := range rev.byteEdge[rev.byteOff[p]:rev.byteOff[p+1]] {
				if repByte >= be.lo && repByte <= be.hi && nextVisited[be.out] != nextGen {
					nextVisited[be.out] = nextGen
					nextPCs = append(nextPCs, be.out)
				}
			}
		}
	}

	c.epsStack = epsStack[:0]
	c.nextPCs = nextPCs

	var nextSID uint32
	if len(nextPCs) == 0 {
		if nextIsMatch {
			nextSID = lazyDeadMatch
		} else {
			nextSID = lazyDead
		}
		c.trans[curOff+uint32(class)] = nextSID
		return nextSID
	}

	// Sort nextPCs in Reverse DFA (order is irrelevant for Longest-Match) so equivalent sets merge!
	sortUint32(nextPCs)

	var nextMeta uint8
	if nextIsMatch {
		nextMeta |= metaMatch
	}
	if !isBOI {
		if nfa.hasWordBoundary && leftWord {
			nextMeta |= metaWord
		}
		if nfa.hasEndLine && nfa.hasNLClass && uint8(class) == nfa.nlClass {
			nextMeta |= metaNL
		}
	}

	if nfa.canPrefixRejump && nextMeta == 0 && len(nextPCs) == 1 && nextPCs[0] == nfa.unanchoredStart {
		nextMeta = metaIdle
	}

	var flushed, ok bool
	nextSID, flushed, ok = c.internState(nextMeta, nextPCs, progress, progressBase, flushes)
	if !ok {
		return lazyThrash
	}
	if !flushed {
		c.trans[curOff+uint32(class)] = nextSID
	}
	return nextSID
}

// searchReverse scans backward from endPos (with exact lookahead context in full input)
// to find the leftmost (minimum) match start <= endPos.
func (c *lazyDFACache) searchReverse(rev *revNFA, input string, endPos int) (int, dfaStatus) {
	if c.thrashSkip > 0 {
		c.thrashSkip--
		return -1, dfaFallbackThrash
	}
	nfa := rev.nfa
	c.init(len(nfa.insts), nfa.stride, nfa.strideShift)
	flushes := 0
	if c.numStates == 0 {
		flushes = 1
	}
	progressBase := 0
	s := c.reverseStartState(rev, input, endPos, 0, &progressBase, &flushes)
	if s == lazyThrash {
		c.recordThrash()
		return -1, dfaFallbackThrash
	}
	if s == lazyFallback {
		return -1, dfaFallbackUTF8
	}

	classes := &nfa.byteClasses
	trans := c.trans
	bestStart := -1

	for at := endPos - 1; at >= 0; at-- {
		cls := int(classes[input[at]])
		next := trans[s+uint32(cls)]
		if int32(next) > 0 {
			s = next
			continue
		}
		if next == lazyUnknown {
			next = c.computeReverseNext(rev, s, cls, endPos-1-at, &progressBase, &flushes)
			trans = c.trans
		}
		if next == lazyDead {
			c.thrashBackoff = 0
			if bestStart >= 0 {
				return bestStart, dfaMatch
			}
			return -1, dfaNoMatch
		}
		if next == lazyFallback {
			return -1, dfaFallbackUTF8
		}
		if next == lazyThrash {
			c.recordThrash()
			return -1, dfaFallbackThrash
		}
		if next == lazyDeadMatch {
			c.thrashBackoff = 0
			return at + 1, dfaMatch
		}
		if next&lazyMatchBit != 0 {
			bestStart = at + 1
			s = next & lazyOffsetMask
		} else {
			s = next
		}
	}

	// Final BOI (pos == 0) transition to resolve 1-byte delayed matches at start of input.
	boiCls := nfa.eoiClass
	next := c.trans[s+uint32(boiCls)]
	if next == lazyUnknown {
		next = c.computeReverseNext(rev, s, boiCls, endPos, &progressBase, &flushes)
	}
	if next == lazyFallback {
		return -1, dfaFallbackUTF8
	}
	if next == lazyThrash {
		c.recordThrash()
		return -1, dfaFallbackThrash
	}
	c.thrashBackoff = 0
	if next == lazyDeadMatch || next&lazyMatchBit != 0 {
		return 0, dfaMatch
	}
	if bestStart >= 0 {
		return bestStart, dfaMatch
	}
	return -1, dfaNoMatch
}

// sortUint32 sorts a in-place with zero allocations in O(k log k) worst-case time
// (insertion sort for small slices <= 24, introsort with heapsort fallback for larger).
func sortUint32(a []uint32) {
	if len(a) <= 24 {
		insertionSortUint32(a)
		return
	}
	maxDepth := 2 * bits.Len(uint(len(a)))
	introSortUint32(a, maxDepth)
}

func insertionSortUint32(a []uint32) {
	for i := 1; i < len(a); i++ {
		v := a[i]
		j := i - 1
		for j >= 0 && a[j] > v {
			a[j+1] = a[j]
			j--
		}
		a[j+1] = v
	}
}

func introSortUint32(a []uint32, maxDepth int) {
	for len(a) > 24 {
		if maxDepth == 0 {
			heapSortUint32(a)
			return
		}
		maxDepth--
		p := partitionUint32(a)
		if p < len(a)-1-p {
			introSortUint32(a[:p], maxDepth)
			a = a[p+1:]
		} else {
			introSortUint32(a[p+1:], maxDepth)
			a = a[:p]
		}
	}
	insertionSortUint32(a)
}

func partitionUint32(a []uint32) int {
	lo, hi := 0, len(a)-1
	mid := int(uint(lo+hi) >> 1)
	// Median-of-three pivot selection placed at a[hi].
	if a[mid] < a[lo] {
		a[lo], a[mid] = a[mid], a[lo]
	}
	if a[hi] < a[lo] {
		a[lo], a[hi] = a[hi], a[lo]
	}
	if a[mid] < a[hi] {
		a[mid], a[hi] = a[hi], a[mid]
	}
	pivot := a[hi]
	i := lo
	for j := lo; j < hi; j++ {
		if a[j] <= pivot {
			a[i], a[j] = a[j], a[i]
			i++
		}
	}
	a[i], a[hi] = a[hi], a[i]
	return i
}

func heapSortUint32(a []uint32) {
	n := len(a)
	for i := n/2 - 1; i >= 0; i-- {
		siftDownUint32(a, i, n)
	}
	for end := n - 1; end > 0; end-- {
		a[0], a[end] = a[end], a[0]
		siftDownUint32(a, 0, end)
	}
}

func siftDownUint32(a []uint32, root, end int) {
	for {
		child := 2*root + 1
		if child >= end {
			return
		}
		if child+1 < end && a[child] < a[child+1] {
			child++
		}
		if a[root] >= a[child] {
			return
		}
		a[root], a[child] = a[child], a[root]
		root = child
	}
}
