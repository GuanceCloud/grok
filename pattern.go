package grok

import (
	"bufio"
	"errors"
	"fmt"
	"hash/fnv"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
)

const (
	GTypeStr    = "str"
	GTypeString = "string"
	GTypeInt    = "int"
	GTypeFloat  = "float"
	GTypeBool   = "bool"
)

const (
	maxCompiledRegexpCacheEntries = 4096
	maxCompiledRegexpCacheBytes   = 64 << 20 // combined key + compiled byteNFA budget
	maxCachedRegexpBytes          = 256 << 10
	maxDenormalizedPatternBytes   = 4 << 20
	maxDenormalizedMapBytes       = 32 << 20
	maxPatternExpansionDepth      = 128
	maxPatternRefsPerPattern      = 100000
	maxPatternFileLineBytes       = 4 << 20
)

var (
	ErrPatternTooLarge = errors.New("pattern expansion exceeded max size limit")
	ErrPatternTooDeep  = errors.New("pattern expansion exceeded max depth")
)

type GrokPattern struct {
	pattern      string
	denormalized string
	varbType     map[string]string
}

type patternRef struct {
	raw     string
	syntax  string
	alias   string
	varType string
}

type compiledRegexpMeta struct {
	re            *regexp.Regexp
	engine        *dfaEngine
	subMatchNames SubMatchName
	nameIndex     map[string]int

	denormalized string
	statsOnce    sync.Once
	stats        PatternStats
}

type cachedRegexpSlot struct {
	key      string
	meta     *compiledRegexpMeta
	memBytes int
	used     uint32
}

type compileCall struct {
	wg   sync.WaitGroup
	meta *compiledRegexpMeta
	err  error
}

type compiledRegexpCacheStore struct {
	mu         sync.RWMutex
	entries    map[string]int
	slots      []cachedRegexpSlot
	freeSlots  []int
	hand       int
	totalBytes int
	inflight   map[string]*compileCall
}

func (c *compiledRegexpCacheStore) get(key string) (*compiledRegexpMeta, bool) {
	c.mu.RLock()
	idx, ok := c.entries[key]
	if !ok {
		c.mu.RUnlock()
		return nil, false
	}
	meta := c.slots[idx].meta
	atomic.StoreUint32(&c.slots[idx].used, 1)
	c.mu.RUnlock()
	return meta, true
}

func (c *compiledRegexpCacheStore) getOrCompile(key string) (*compiledRegexpMeta, error) {
	return c.getOrCompileWith(key, compileRegexpMeta)
}

func (c *compiledRegexpCacheStore) getOrCompileWith(key string, compileFn func(string) (*compiledRegexpMeta, error)) (*compiledRegexpMeta, error) {
	if meta, ok := c.get(key); ok {
		return meta, nil
	}

	cacheable := len(key) <= maxCachedRegexpBytes

	c.mu.Lock()
	if idx, ok := c.entries[key]; ok {
		meta := c.slots[idx].meta
		atomic.StoreUint32(&c.slots[idx].used, 1)
		c.mu.Unlock()
		return meta, nil
	}
	if !cacheable {
		c.mu.Unlock()
		return compileFn(key)
	}
	if c.inflight == nil {
		c.inflight = make(map[string]*compileCall)
	}
	if call, ok := c.inflight[key]; ok {
		c.mu.Unlock()
		call.wg.Wait()
		return call.meta, call.err
	}

	call := &compileCall{}
	call.wg.Add(1)
	c.inflight[key] = call
	c.mu.Unlock()

	var (
		meta *compiledRegexpMeta
		err  error
		done bool
	)
	defer func() {
		if !done {
			r := recover()
			c.mu.Lock()
			delete(c.inflight, key)
			if r != nil {
				call.err = fmt.Errorf("compile regexp panic: %v", r)
			} else if call.err == nil {
				call.err = ErrNotCompiled
			}
			c.mu.Unlock()
			call.wg.Done()
			if r != nil {
				panic(r)
			}
		}
	}()

	meta, err = compileFn(key)

	c.mu.Lock()
	delete(c.inflight, key)
	if err == nil {
		meta = c.putLocked(key, meta)
	}
	call.meta = meta
	call.err = err
	c.mu.Unlock()

	done = true
	call.wg.Done()
	return meta, err
}

func (c *compiledRegexpCacheStore) putLocked(key string, meta *compiledRegexpMeta) *compiledRegexpMeta {
	if c.entries == nil {
		c.entries = make(map[string]int)
	}
	if idx, ok := c.entries[key]; ok {
		atomic.StoreUint32(&c.slots[idx].used, 1)
		return c.slots[idx].meta
	}

	entryBytes := len(key)
	if meta != nil && meta.engine != nil {
		entryBytes += meta.engine.memBytes()
	}
	for len(c.entries) >= maxCompiledRegexpCacheEntries ||
		(c.totalBytes+entryBytes > maxCompiledRegexpCacheBytes && len(c.entries) > 0) {
		c.evictOneLocked()
	}

	var idx int
	if n := len(c.freeSlots); n > 0 {
		idx = c.freeSlots[n-1]
		c.freeSlots = c.freeSlots[:n-1]
		c.slots[idx] = cachedRegexpSlot{key: key, meta: meta, memBytes: entryBytes, used: 0}
	} else {
		idx = len(c.slots)
		c.slots = append(c.slots, cachedRegexpSlot{key: key, meta: meta, memBytes: entryBytes, used: 0})
	}
	c.entries[key] = idx
	c.totalBytes += entryBytes
	return meta
}

func (c *compiledRegexpCacheStore) evictOneLocked() {
	n := len(c.slots)
	if n == 0 || len(c.entries) == 0 {
		return
	}
	for {
		if c.hand >= n {
			c.hand = 0
		}
		slot := &c.slots[c.hand]
		idx := c.hand
		c.hand++
		if slot.meta == nil {
			continue
		}
		if atomic.LoadUint32(&slot.used) != 0 {
			atomic.StoreUint32(&slot.used, 0)
			continue
		}
		delete(c.entries, slot.key)
		c.totalBytes -= slot.memBytes
		*slot = cachedRegexpSlot{}
		c.freeSlots = append(c.freeSlots, idx)
		return
	}
}

func (c *compiledRegexpCacheStore) len() int {
	c.mu.RLock()
	n := len(c.entries)
	c.mu.RUnlock()
	return n
}

var compiledRegexpCache = compiledRegexpCacheStore{
	entries: make(map[string]int),
}

type PatternStorageIface interface {
	GetPattern(string) (*GrokPattern, bool)
	SetPattern(string, *GrokPattern)
}

type PatternStorage []map[string]*GrokPattern

func (p PatternStorage) GetPattern(pattern string) (*GrokPattern, bool) {
	for _, v := range p {
		if gp, ok := v[pattern]; ok && gp != nil {
			return gp, true
		}
	}
	return nil, false
}

func (p PatternStorage) SetPattern(patternAlias string, gp *GrokPattern) {
	if len(p) > 0 {
		if p[len(p)-1] == nil {
			p[len(p)-1] = make(map[string]*GrokPattern)
		}
		p[len(p)-1][patternAlias] = gp
	}
}

func (g *GrokPattern) Pattern() string {
	if g == nil {
		return ""
	}
	return g.pattern
}

func (g *GrokPattern) Denormalized() string {
	if g == nil {
		return ""
	}
	return g.denormalized
}

func (g *GrokPattern) TypedVar() map[string]string {
	if g == nil {
		return map[string]string{}
	}
	ret := make(map[string]string, len(g.varbType))
	for k, v := range g.varbType {
		ret[k] = v
	}
	return ret
}

func cloneGrokPattern(gp *GrokPattern) *GrokPattern {
	if gp == nil {
		return nil
	}
	cloned := &GrokPattern{
		pattern:      gp.pattern,
		denormalized: gp.denormalized,
	}
	if len(gp.varbType) > 0 {
		cloned.varbType = make(map[string]string, len(gp.varbType))
		for k, v := range gp.varbType {
			cloned.varbType[k] = v
		}
	}
	return cloned
}

func isWordByte(b byte) bool {
	return b == '_' || ('0' <= b && b <= '9') || ('A' <= b && b <= 'Z') || ('a' <= b && b <= 'z')
}

func isPatternName(s string) bool {
	if len(s) == 0 {
		return false
	}

	for i := 0; i < len(s); i++ {
		if isWordByte(s[i]) {
			continue
		}
		if (s[i] == '.' || s[i] == '-') && i > 0 && i < len(s)-1 && isWordByte(s[i-1]) && isWordByte(s[i+1]) {
			continue
		}
		return false
	}

	return true
}

func isPatternAlias(s string) bool {
	if len(s) == 0 {
		return false
	}

	for i := 0; i < len(s); i++ {
		if isWordByte(s[i]) || s[i] == '.' || s[i] == '-' {
			continue
		}
		return false
	}

	return true
}

func sanitizeAlias(alias string) string {
	needsSanitize := false
	for i := 0; i < len(alias); i++ {
		if !isWordByte(alias[i]) {
			needsSanitize = true
			break
		}
	}
	if !needsSanitize {
		return alias
	}
	buf := make([]byte, len(alias))
	for i := 0; i < len(alias); i++ {
		if isWordByte(alias[i]) {
			buf[i] = alias[i]
		} else {
			buf[i] = '_'
		}
	}
	return string(buf)
}

func parsePatternRef(spec string) (patternRef, bool, error) {
	ref := patternRef{raw: spec}

	firstSep := strings.IndexByte(spec, ':')
	if firstSep == -1 {
		if !isPatternName(spec) {
			return patternRef{}, false, nil
		}
		ref.syntax = spec
		return ref, true, nil
	}

	ref.syntax = spec[:firstSep]
	if !isPatternName(ref.syntax) {
		return patternRef{}, false, nil
	}

	rest := spec[firstSep+1:]
	if len(rest) == 0 {
		return patternRef{}, false, nil
	}

	secondSep := strings.IndexByte(rest, ':')
	if secondSep == -1 {
		if !isPatternAlias(rest) {
			return patternRef{}, false, nil
		}
		ref.alias = sanitizeAlias(rest)
		return ref, true, nil
	}

	alias := rest[:secondSep]
	if !isPatternAlias(alias) {
		return patternRef{}, false, nil
	}
	ref.alias = sanitizeAlias(alias)

	ref.varType = rest[secondSep+1:]
	if len(ref.varType) == 0 || !isPatternAlias(ref.varType) {
		return patternRef{}, false, nil
	}

	switch ref.varType {
	case GTypeString, GTypeStr, GTypeInt, GTypeFloat, GTypeBool:
		return ref, true, nil
	default:
		return patternRef{}, true, fmt.Errorf("invalid varb data type: `%s`", ref.varType)
	}
}

func normalizeAnonymousCaptures(raw string) string {
	if len(raw) < 2 || strings.IndexByte(raw, '(') == -1 {
		return raw
	}

	for i := 0; i < len(raw); i++ {
		if raw[i] != '\\' || i+1 >= len(raw) {
			continue
		}
		if raw[i+1] >= '1' && raw[i+1] <= '9' {
			return raw
		}
		i++
	}

	var builder strings.Builder
	rewrote := false
	last := 0
	inClass := false
	classStart := false

	for i := 0; i < len(raw); i++ {
		switch raw[i] {
		case '\\':
			if !inClass && i+1 < len(raw) && raw[i+1] == 'Q' {
				end := strings.Index(raw[i+2:], `\E`)
				if end < 0 {
					if !rewrote {
						return raw
					}
					builder.WriteString(raw[last:])
					return builder.String()
				}
				i += end + 3
				continue
			}
			if i+1 < len(raw) {
				i++
			}
			classStart = false
		case '[':
			if !inClass {
				inClass = true
				classStart = true
				if i+1 < len(raw) && raw[i+1] == '^' {
					i++
				}
				continue
			}
			classStart = false
			if n := posixClassLen(raw[i:]); n > 0 {
				i += n - 1
				continue
			}
		case ']':
			if inClass && !classStart {
				inClass = false
			}
			classStart = false
		case '(':
			if inClass || (i+1 < len(raw) && raw[i+1] == '?') {
				classStart = false
				continue
			}
			if !rewrote {
				builder.Grow(len(raw) + 8)
				rewrote = true
			}
			builder.WriteString(raw[last:i])
			builder.WriteString("(?:")
			last = i + 1
		default:
			classStart = false
		}
	}

	if !rewrote {
		return raw
	}
	builder.WriteString(raw[last:])
	return builder.String()
}

func posixClassLen(s string) int {
	if len(s) < 5 || s[0] != '[' || s[1] != ':' {
		return 0
	}
	i := 2
	if s[i] == '^' {
		i++
	}
	start := i
	for i < len(s) && (('a' <= s[i] && s[i] <= 'z') || ('A' <= s[i] && s[i] <= 'Z')) {
		i++
	}
	if i == start || i+1 >= len(s) || s[i] != ':' || s[i+1] != ']' {
		return 0
	}
	return i + 2
}

func walkPatternRefs(input string, fn func(start, end int, ref patternRef) error) error {
	for i := 0; i < len(input); {
		start := strings.Index(input[i:], "%{")
		if start == -1 {
			return nil
		}
		start += i

		end := strings.IndexByte(input[start+2:], '}')
		if end == -1 {
			return nil
		}
		end += start + 2

		// Because end is the first '}' after start+2, any earlier '%{' before
		// the last '%{' in input[start+2:end] cannot form a valid reference
		// (names/aliases cannot contain '%' or '{'). Advance start to the
		// innermost '%{' so nested refs like "%{bad%{WORD:x}}" are still found
		// in a single O(N) pass.
		if inner := strings.LastIndex(input[start+2:end], "%{"); inner >= 0 {
			start += 2 + inner
		}

		ref, ok, err := parsePatternRef(input[start+2 : end])
		if err != nil {
			if strings.HasPrefix(err.Error(), "invalid varb data type: ") {
				return fmt.Errorf("pattern: `%%{%s}`: %w", input, err)
			}
			return err
		}
		if !ok {
			i = end + 1
			continue
		}

		if err := fn(start, end+1, ref); err != nil {
			return err
		}
		i = end + 1
	}

	return nil
}

func isNilStorage(s PatternStorageIface) bool {
	if s == nil {
		return true
	}
	if _, ok := s.(PatternStorage); ok {
		return false
	}
	rv := reflect.ValueOf(s)
	return rv.Kind() == reflect.Ptr && rv.IsNil()
}

func lookupPatternInStorages(storages []PatternStorageIface, syntax string) (*GrokPattern, bool) {
	for _, store := range storages {
		if isNilStorage(store) {
			continue
		}
		if gP, ok := store.GetPattern(syntax); ok && gP != nil {
			return gP, true
		}
	}
	return nil, false
}

// DenormalizePattern denormalizes the pattern to the regular expression.
func DenormalizePattern(input string, denormalized ...PatternStorageIface) (
	*GrokPattern, error,
) {
	if len(input) > maxDenormalizedPatternBytes {
		return nil, fmt.Errorf("%w: input exceeds %d bytes", ErrPatternTooLarge, maxDenormalizedPatternBytes)
	}

	input = normalizeAnonymousCaptures(input)
	if len(input) > maxDenormalizedPatternBytes {
		return nil, fmt.Errorf("%w: normalized pattern exceeds %d bytes", ErrPatternTooLarge, maxDenormalizedPatternBytes)
	}

	gPattern := &GrokPattern{
		pattern: input,
	}

	var builder strings.Builder
	last := 0
	outBytes := 0
	refCount := 0

	if err := walkPatternRefs(input, func(start, end int, ref patternRef) error {
		refCount++
		if refCount > maxPatternRefsPerPattern {
			return fmt.Errorf("%w: reference count exceeds %d", ErrPatternTooLarge, maxPatternRefsPerPattern)
		}

		gP, ok := lookupPatternInStorages(denormalized, ref.syntax)
		if !ok {
			return fmt.Errorf("no pattern found for %%{%s}", ref.syntax)
		}

		litLen := start - last
		wrapperLen := 4 // "(?:" + ")"
		if ref.alias != "" {
			wrapperLen = 6 + len(ref.alias) // "(?P<" + alias + ">" + ")"
		}
		expandedLen := len(gP.denormalized)
		remaining := maxDenormalizedPatternBytes - outBytes
		if litLen > remaining || wrapperLen > remaining-litLen || expandedLen > remaining-litLen-wrapperLen {
			return fmt.Errorf("%w: expanded pattern exceeds %d bytes", ErrPatternTooLarge, maxDenormalizedPatternBytes)
		}

		if len(gP.varbType) > 0 || ref.varType != "" {
			if gPattern.varbType == nil {
				gPattern.varbType = make(map[string]string, len(gP.varbType)+1)
			}
			for key, dtype := range gP.varbType {
				if _, ok := gPattern.varbType[key]; !ok {
					gPattern.varbType[key] = dtype
				}
			}

			if ref.varType != "" {
				switch ref.varType {
				case GTypeString, GTypeStr:
					gPattern.varbType[ref.alias] = GTypeStr
				case GTypeInt:
					gPattern.varbType[ref.alias] = GTypeInt
				case GTypeFloat:
					gPattern.varbType[ref.alias] = GTypeFloat
				case GTypeBool:
					gPattern.varbType[ref.alias] = GTypeBool
				}
			}
		}

		builder.WriteString(input[last:start])
		if ref.alias != "" {
			builder.WriteString("(?P<")
			builder.WriteString(ref.alias)
			builder.WriteString(">")
			builder.WriteString(gP.denormalized)
			builder.WriteString(")")
		} else {
			builder.WriteString("(?:")
			builder.WriteString(gP.denormalized)
			builder.WriteString(")")
		}
		outBytes += litLen + wrapperLen + expandedLen
		last = end
		return nil
	}); err != nil {
		return nil, err
	}

	if last == 0 {
		gPattern.denormalized = input
		return gPattern, nil
	}

	tailLen := len(input) - last
	if tailLen > maxDenormalizedPatternBytes-outBytes {
		return nil, fmt.Errorf("%w: expanded pattern exceeds %d bytes", ErrPatternTooLarge, maxDenormalizedPatternBytes)
	}

	builder.WriteString(input[last:])
	gPattern.denormalized = builder.String()
	return gPattern, nil
}

func CompilePattern(input string, denomalized PatternStorageIface) (*GrokRegexp, error) {
	gP, err := DenormalizePattern(input, denomalized)
	if err != nil {
		return nil, err
	}
	return compileDenormalizedPattern(gP)
}

func CompilePattern2(gP *GrokPattern, denomalized PatternStorageIface) (*GrokRegexp, error) {
	return compileDenormalizedPattern(gP)
}

func compileDenormalizedPattern(gP *GrokPattern) (*GrokRegexp, error) {
	if gP == nil {
		return nil, ErrNotCompiled
	}
	meta, err := loadCompiledRegexpMeta(gP.denormalized)
	if err != nil {
		return nil, err
	}

	valueKinds := make([]ValueKind, len(meta.subMatchNames.name))
	for i, name := range meta.subMatchNames.name {
		switch gP.varbType[name] {
		case GTypeInt:
			valueKinds[i] = ValueKindInt
		case GTypeFloat:
			valueKinds[i] = ValueKindFloat
		case GTypeBool:
			valueKinds[i] = ValueKindBool
		default:
			valueKinds[i] = ValueKindRaw
		}
	}

	return &GrokRegexp{
		grokPattern:   gP,
		re:            meta.re,
		engine:        meta.engine,
		meta:          meta,
		subMatchNames: meta.subMatchNames,
		nameIndex:     meta.nameIndex,
		valueKinds:    valueKinds,
		patternHash:   hashPattern(gP.pattern),
	}, nil
}

func hashPattern(pattern string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(pattern))
	return h.Sum64()
}

func loadCompiledRegexpMeta(denormalized string) (*compiledRegexpMeta, error) {
	return compiledRegexpCache.getOrCompile(denormalized)
}

func compileRegexpMeta(denormalized string) (*compiledRegexpMeta, error) {
	re, err := regexp.Compile(denormalized)
	if err != nil {
		return nil, err
	}

	subexpNames := re.SubexpNames()
	subMatchNames := SubMatchName{
		name:        make([]string, 0, len(subexpNames)),
		subexpIndex: make([]int, 0, len(subexpNames)),
		subexpCount: len(subexpNames),
	}
	nameIndex := make(map[string]int, len(subexpNames))

	hasDup := false
	for i, name := range subexpNames {
		if name == "" {
			continue
		}

		if _, ok := nameIndex[name]; ok {
			hasDup = true
		} else {
			nameIndex[name] = len(subMatchNames.name)
		}

		subMatchNames.name = append(subMatchNames.name, name)
		subMatchNames.subexpIndex = append(subMatchNames.subexpIndex, i)
	}

	if hasDup {
		byName := make(map[string][]int, len(nameIndex))
		for slot, name := range subMatchNames.name {
			byName[name] = append(byName[name], subMatchNames.subexpIndex[slot])
		}
		dupIndices := make([][]int, len(subMatchNames.name))
		for slot, name := range subMatchNames.name {
			if idxs := byName[name]; len(idxs) > 1 {
				dupIndices[slot] = idxs
			}
		}
		subMatchNames.dupIndices = dupIndices
	}

	return &compiledRegexpMeta{
		re:            re,
		engine:        compileDFAEngine(denormalized, len(subexpNames)*2),
		subMatchNames: subMatchNames,
		nameIndex:     nameIndex,
		denormalized:  denormalized,
	}, nil
}

func LoadPatternsFromPath(path string) (map[string]string, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("invalid path : %s", path)
	}

	var files []string
	if fi.IsDir() {
		entries, err := os.ReadDir(path)
		if err != nil {
			return nil, err
		}
		files = make([]string, 0, len(entries))
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			fullPath := filepath.Join(path, entry.Name())
			info, err := os.Stat(fullPath)
			if err != nil {
				return nil, err
			}
			if info.IsDir() {
				continue
			}
			files = append(files, fullPath)
		}
	} else {
		files = []string{path}
	}

	filePatterns := map[string]string{}
	for _, fileName := range files {
		// TODO limit filepath range
		// nolint:gosec
		file, err := os.Open(fileName)
		if err != nil {
			return nil, err
		}

		scanner := bufio.NewScanner(file)
		scanner.Buffer(make([]byte, 0, 64*1024), maxPatternFileLineBytes)

		for scanner.Scan() {
			l := scanner.Text()
			if len(l) > 0 && l[0] != '#' {
				names := strings.SplitN(l, " ", 2)
				if len(names) == 2 {
					filePatterns[names[0]] = names[1]
				}
			}
		}

		scanErr := scanner.Err()
		closeErr := file.Close()
		if scanErr != nil {
			return nil, fmt.Errorf("read pattern file %s: %w", fileName, scanErr)
		}
		if closeErr != nil {
			return nil, closeErr
		}
	}
	return filePatterns, nil
}

// DenormalizePatternsFromMap denormalize pattern from map,
// will return a valid pattern:value map and an invalid pattern:error map.
func DenormalizePatternsFromMap(m map[string]string, denormalized ...map[string]*GrokPattern) (map[string]*GrokPattern, map[string]string) {
	resolved := make(map[string]*GrokPattern, len(m))
	resolvedDepth := make(map[string]int, len(m))
	invalid := make(map[string]string)
	failed := make(map[string]error)
	visiting := make(map[string]bool, len(m))
	stack := make([]string, 0, 8)
	storage := make(PatternStorage, 0, len(denormalized)+1)
	storage = append(storage, resolved)
	storage = append(storage, denormalized...)
	totalBytes := 0

	// resolve returns (dagHeight, err, depKind):
	//   depKind == -1: context-independent result (safe to memoize)
	//   depKind == -2: truncated due to recursion stack depth (do not poison shallow nodes)
	//   depKind >= 0:  active cycle anchored at stack[depKind]
	var resolve func(string) (int, error, int)
	resolve = func(name string) (int, error, int) {
		if _, ok := resolved[name]; ok {
			return resolvedDepth[name], nil, -1
		}
		if err, ok := failed[name]; ok {
			return 0, err, -1
		}
		if visiting[name] {
			start := 0
			for i := range stack {
				if stack[i] == name {
					start = i
					break
				}
			}
			line := strings.Join(append(append([]string{}, stack[start:]...), name), " -> ")
			return 0, fmt.Errorf("circular dependency: pattern %s", line), start
		}
		if len(stack) >= maxPatternExpansionDepth {
			return 0, fmt.Errorf("%w: pattern %s exceeds depth %d", ErrPatternTooDeep, name, maxPatternExpansionDepth), -2
		}

		value, ok := m[name]
		if !ok {
			return 0, fmt.Errorf("no pattern found for %%{%s}", name), -1
		}

		myIdx := len(stack)
		visiting[name] = true
		stack = append(stack, name)
		defer func() {
			stack = stack[:len(stack)-1]
			delete(visiting, name)
		}()

		depKind := -1
		maxChildHeight := -1
		if err := walkPatternRefs(value, func(_, _ int, ref patternRef) error {
			if _, ok := m[ref.syntax]; ok {
				childH, err, dk := resolve(ref.syntax)
				if err != nil {
					depKind = dk
					return err
				}
				if childH > maxChildHeight {
					maxChildHeight = childH
				}
				return nil
			}
			for _, de := range denormalized {
				if gp, ok := de[ref.syntax]; ok && gp != nil {
					return nil
				}
			}
			return fmt.Errorf("no pattern found for %%{%s}", ref.syntax)
		}); err != nil {
			if depKind == -1 {
				failed[name] = err
				return 0, err, -1
			}
			if depKind >= 0 {
				if myIdx == depKind {
					// Cycle closed at this anchor: do not memoize anchor itself
					// (so other cycle members still get their own root-based
					// cycle paths), but callers outside the cycle can memoize.
					return 0, err, -1
				}
				return 0, err, depKind
			}
			return 0, err, -2
		}

		myHeight := maxChildHeight + 1
		if myHeight >= maxPatternExpansionDepth {
			err := fmt.Errorf("%w: pattern %s exceeds depth %d", ErrPatternTooDeep, name, maxPatternExpansionDepth)
			failed[name] = err
			return 0, err, -1
		}

		gP, err := DenormalizePattern(value, storage)
		if err != nil {
			failed[name] = err
			return 0, err, -1
		}
		if len(gP.denormalized) > maxDenormalizedMapBytes-totalBytes {
			err = fmt.Errorf("%w: aggregate map expansion exceeds %d bytes", ErrPatternTooLarge, maxDenormalizedMapBytes)
			failed[name] = err
			return 0, err, -1
		}
		totalBytes += len(gP.denormalized)
		resolved[name] = gP
		resolvedDepth[name] = myHeight
		return myHeight, nil, -1
	}

	names := make([]string, 0, len(m))
	for name := range m {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		if _, err, _ := resolve(name); err != nil {
			invalid[name] = err.Error()
		}
	}

	return resolved, invalid
}

func CopyDefalutPatterns() map[string]string {
	ret := make(map[string]string, len(defalutPatterns))
	for k, v := range defalutPatterns {
		ret[k] = v
	}
	return ret
}

// nolint:lll
var defalutPatterns = map[string]string{
	"USERNAME":             `[a-zA-Z0-9._-]+`,
	"USER":                 `%{USERNAME}`,
	"EMAILLOCALPART":       `[a-zA-Z][a-zA-Z0-9_.+-=:]+`,
	"EMAILADDRESS":         `%{EMAILLOCALPART}@%{HOSTNAME}`,
	"HTTPDUSER":            `%{EMAILADDRESS}|%{USER}`,
	"INT":                  `(?:[+-]?(?:[0-9]+))`,
	"BASE10NUM":            `(?:[+-]?(?:[0-9]+(?:\.[0-9]+)?)|\.[0-9]+)`,
	"NUMBER":               `(?:%{BASE10NUM})`,
	"BASE16NUM":            `(?:0[xX]?[0-9a-fA-F]+)`,
	"POSINT":               `\b(?:[1-9][0-9]*)\b`,
	"NONNEGINT":            `\b(?:[0-9]+)\b`,
	"WORD":                 `\b\w+\b`,
	"NOTSPACE":             `\S+`,
	"SPACE":                `\s*`,
	"DATA":                 `.*?`,
	"GREEDYDATA":           `.*`,
	"GREEDYLINES":          `(?s).*`, // make . match \n
	"QUOTEDSTRING":         `"(?:[^"\\]*(?:\\.[^"\\]*)*)"|\'(?:[^\'\\]*(?:\\.[^\'\\]*)*)\'`,
	"UUID":                 `[A-Fa-f0-9]{8}-(?:[A-Fa-f0-9]{4}-){3}[A-Fa-f0-9]{12}`,
	"MAC":                  `(?:%{CISCOMAC}|%{WINDOWSMAC}|%{COMMONMAC})`,
	"CISCOMAC":             `(?:(?:[A-Fa-f0-9]{4}\.){2}[A-Fa-f0-9]{4})`,
	"WINDOWSMAC":           `(?:(?:[A-Fa-f0-9]{2}-){5}[A-Fa-f0-9]{2})`,
	"COMMONMAC":            `(?:(?:[A-Fa-f0-9]{2}:){5}[A-Fa-f0-9]{2})`,
	"IPV6":                 `(?:[0-9A-Fa-f]{1,4}:(?:(?:[0-9A-Fa-f]{1,4}:(?:[0-9A-Fa-f]{1,4}:(?:[0-9A-Fa-f]{1,4}:(?:[0-9A-Fa-f]{1,4}:(?:[0-9A-Fa-f]{1,4}:[0-9A-Fa-f]{0,4}|(?::[0-9A-Fa-f]{1,4})?)|(?::[0-9A-Fa-f]{1,4}){0,2})|(?::[0-9A-Fa-f]{1,4}){0,3})|(?::[0-9A-Fa-f]{1,4}){0,4})|(?::[0-9A-Fa-f]{1,4}){0,5}):[0-9A-Fa-f]{1,4}|(?:[0-9A-Fa-f]{1,4}:(?:[0-9A-Fa-f]{1,4}:(?:[0-9A-Fa-f]{1,4}:(?:[0-9A-Fa-f]{1,4}:[0-9A-Fa-f]{0,4}|(?::[0-9A-Fa-f]{1,4})?)|(?::[0-9A-Fa-f]{1,4}){0,2})|(?::[0-9A-Fa-f]{1,4}){0,3})|(?::[0-9A-Fa-f]{1,4}){0,4}):(?:(?:2(?:5[0-5]|[0-4]\d)|(?:1\d|[1-9])?\d)(?:\.(?:2(?:5[0-5]|[0-4]\d)|(?:1\d|[1-9])?\d)){3})|(?:[0-9A-Fa-f]{1,4}:){0,6}:)|::(?:[0-9A-Fa-f]{1,4}(?::[0-9A-Fa-f]{1,4}){0,6}|(?:[0-9A-Fa-f]{1,4}:){0,5}(?:(?:2(?:5[0-5]|[0-4]\d)|(?:1\d|[1-9])?\d)(?:\.(?:2(?:5[0-5]|[0-4]\d)|(?:1\d|[1-9])?\d)){3})|))(?:%.+)?`,
	"IPV4":                 `(?:(?:25[0-5]|2[0-4][0-9]|[01]?[0-9][0-9]?)\.){3}(?:25[0-5]|2[0-4][0-9]|[01]?[0-9][0-9]?)`,
	"IP":                   `(?:%{IPV6}|%{IPV4})`,
	"HOSTNAME":             `\b(?:[0-9A-Za-z][0-9A-Za-z-]{0,62})(?:\.(?:[0-9A-Za-z][0-9A-Za-z-]{0,62}))*(?:\.?|\b)`,
	"HOST":                 `%{HOSTNAME}`,
	"IPORHOST":             `(?:%{IP}|%{HOSTNAME})`,
	"HOSTPORT":             `%{IPORHOST}:%{POSINT}`,
	"PATH":                 `(?:%{UNIXPATH}|%{WINPATH})`,
	"UNIXPATH":             `(?:/[\w_%!$@:.,-]?/?)(?:\S+)?`,
	"TTY":                  `(?:/dev/(?:pts|tty(?:[pq])?)(?:\w+)?/?(?:[0-9]+))`,
	"WINPATH":              `(?:[A-Za-z]:|\\)(?:\\[^\\?*]*)+`,
	"URIPROTO":             `[A-Za-z]+(?:\+[A-Za-z+]+)?`,
	"URIHOST":              `%{IPORHOST}(?::%{POSINT:port})?`,
	"URIPATH":              `(?:/[A-Za-z0-9$.+!*'(){},~:;=@#%_\-]*)+`,
	"URIPARAM":             `\?[A-Za-z0-9$.+!*'|(){},~@#%&/=:;_?\-\[\]<>]*`,
	"URIPATHPARAM":         `%{URIPATH}(?:%{URIPARAM})?`,
	"URI":                  `%{URIPROTO}://(?:%{USER}(?::[^@]*)?@)?(?:%{URIHOST})?(?:%{URIPATHPARAM})?`,
	"MONTH":                `\b(?:Jan(?:uary|uar)?|Feb(?:ruary|ruar)?|M(?:a|ä)?r(?:ch|z)?|Apr(?:il)?|Ma(?:y|i)?|Jun(?:e|i)?|Jul(?:y)?|Aug(?:ust)?|Sep(?:tember)?|O(?:c|k)?t(?:ober)?|Nov(?:ember)?|De(?:c|z)(?:ember)?)\b`,
	"MONTHNUM":             `(?:0?[1-9]|1[0-2])`,
	"MONTHNUM2":            `(?:0[1-9]|1[0-2])`,
	"MONTHDAY":             `(?:(?:0[1-9])|(?:[12][0-9])|(?:3[01])|[1-9])`,
	"DAY":                  `(?:Mon(?:day)?|Tue(?:sday)?|Wed(?:nesday)?|Thu(?:rsday)?|Fri(?:day)?|Sat(?:urday)?|Sun(?:day)?)`,
	"YEAR":                 `(?:\d\d){1,2}`,
	"HOUR":                 `(?:2[0123]|[01]?[0-9])`,
	"MINUTE":               `(?:[0-5][0-9])`,
	"SECOND":               `(?:(?:[0-5]?[0-9]|60)(?:[:.,][0-9]+)?)`,
	"TIME":                 `(?:[^0-9]?)%{HOUR}:%{MINUTE}(?::%{SECOND})(?:[^0-9]?)`,
	"DATE_US":              `%{MONTHNUM}[/-]%{MONTHDAY}[/-]%{YEAR}`,
	"DATE_EU":              `%{MONTHDAY}[./-]%{MONTHNUM}[./-]%{YEAR}`,
	"ISO8601_TIMEZONE":     `(?:Z|[+-]%{HOUR}(?::?%{MINUTE}))`,
	"ISO8601_SECOND":       `(?:%{SECOND}|60)`,
	"TIMESTAMP_ISO8601":    `%{YEAR}-%{MONTHNUM}-%{MONTHDAY}[T ]%{HOUR}:?%{MINUTE}(?::?%{SECOND})?%{ISO8601_TIMEZONE}?`,
	"DATE":                 `%{DATE_US}|%{DATE_EU}`,
	"DATESTAMP":            `%{DATE}[- ]%{TIME}`,
	"TZ":                   `(?:[PMCE][SD]T|UTC)`,
	"DATESTAMP_RFC822":     `%{DAY} %{MONTH} %{MONTHDAY} %{YEAR} %{TIME} %{TZ}`,
	"DATESTAMP_RFC2822":    `%{DAY}, %{MONTHDAY} %{MONTH} %{YEAR} %{TIME} %{ISO8601_TIMEZONE}`,
	"DATESTAMP_OTHER":      `%{DAY} %{MONTH} %{MONTHDAY} %{TIME} %{TZ} %{YEAR}`,
	"DATESTAMP_EVENTLOG":   `%{YEAR}%{MONTHNUM2}%{MONTHDAY}%{HOUR}%{MINUTE}%{SECOND}`,
	"HTTPDERROR_DATE":      `%{DAY} %{MONTH} %{MONTHDAY} %{TIME} %{YEAR}`,
	"SYSLOGTIMESTAMP":      `%{MONTH} +%{MONTHDAY} %{TIME}`,
	"PROG":                 `[\x21-\x5a\x5c\x5e-\x7e]+`,
	"SYSLOGPROG":           `%{PROG:program}(?:\[%{POSINT:pid}\])?`,
	"SYSLOGHOST":           `%{IPORHOST}`,
	"SYSLOGFACILITY":       `<%{NONNEGINT:facility}.%{NONNEGINT:priority}>`,
	"HTTPDATE":             `%{MONTHDAY}/%{MONTH}/%{YEAR}:%{TIME} %{INT}`,
	"QS":                   `%{QUOTEDSTRING}`,
	"SYSLOGBASE":           `%{SYSLOGTIMESTAMP:timestamp} (?:%{SYSLOGFACILITY} )?%{SYSLOGHOST:logsource} %{SYSLOGPROG}:`,
	"COMMONAPACHELOG":      `%{IPORHOST:clientip} %{HTTPDUSER:ident} %{USER:auth} \[%{HTTPDATE:timestamp}\] "(?:%{WORD:verb} %{NOTSPACE:request}(?: HTTP/%{NUMBER:httpversion})?|%{DATA:rawrequest})" %{NUMBER:response} (?:%{NUMBER:bytes}|-)`,
	"COMBINEDAPACHELOG":    `%{COMMONAPACHELOG} %{QS:referrer} %{QS:agent}`,
	"HTTPD20_ERRORLOG":     `\[%{HTTPDERROR_DATE:timestamp}\] \[%{LOGLEVEL:loglevel}\] (?:\[client %{IPORHOST:clientip}\] ){0,1}%{GREEDYDATA:errormsg}`,
	"HTTPD24_ERRORLOG":     `\[%{HTTPDERROR_DATE:timestamp}\] \[%{WORD:module}:%{LOGLEVEL:loglevel}\] \[pid %{POSINT:pid}:tid %{NUMBER:tid}\](?: \(%{POSINT:proxy_errorcode}\)%{DATA:proxy_errormessage}:)?(?: \[client %{IPORHOST:client}:%{POSINT:clientport}\])? %{DATA:errorcode}: %{GREEDYDATA:message}`,
	"HTTPD_ERRORLOG":       `%{HTTPD20_ERRORLOG}|%{HTTPD24_ERRORLOG}`,
	"LOGLEVEL":             `(?:[Aa]lert|ALERT|[Tt]race|TRACE|[Dd]ebug|DEBUG|[Nn]otice|NOTICE|[Ii]nfo|INFO|[Ww]arn?(?:ing)?|WARN?(?:ING)?|[Ee]rr?(?:or)?|ERR?(?:OR)?|[Cc]rit?(?:ical)?|CRIT?(?:ICAL)?|[Ff]atal|FATAL|[Ss]evere|SEVERE|EMERG(?:ENCY)?|[Ee]merg(?:ency)?)`,
	"COMMONENVOYACCESSLOG": `\[%{TIMESTAMP_ISO8601:timestamp}\] \"%{DATA:method} (?:%{URIPATH:uri_path}(?:%{URIPARAM:uri_param})?|%{DATA:}) %{DATA:protocol}\" %{NUMBER:status_code} %{DATA:response_flags} %{NUMBER:bytes_received} %{NUMBER:bytes_sent} %{NUMBER:duration} (?:%{NUMBER:upstream_service_time}|%{DATA:tcp_service_time}) \"%{DATA:forwarded_for}\" \"%{DATA:user_agent}\" \"%{DATA:request_id}\" \"%{DATA:authority}\" \"%{DATA:upstream_service}\"`,
}

var defalutDenormalizedPatterns map[string]*GrokPattern = func() map[string]*GrokPattern {
	patterns := CopyDefalutPatterns()
	dePs, _ := DenormalizePatternsFromMap(patterns)
	return dePs
}()

func CopyDenormalizedDefalutPatterns() map[string]*GrokPattern {
	m := make(map[string]*GrokPattern, len(defalutDenormalizedPatterns))
	for k, v := range defalutDenormalizedPatterns {
		m[k] = cloneGrokPattern(v)
	}
	return m
}
